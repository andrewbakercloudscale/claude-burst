package router

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/andrewbakercloudscale/claude-burst/internal/config"
)

// Forager Routing spreads conversations across a group of routes instead of
// using them up one after another, and keeps each conversation on the route
// it was given. A request's order is built once: the picked route, the rest
// of the group, then the routes outside it; the usual walk (advanceWalk)
// moves along it as routes fail.

const swarmForager = "forager_routing"

type foragerGroup struct {
	key     string // round-robin counter and stickiness are per group
	members []int  // indices into s.fallbacks
	outside []int  // tried after the group, in their usual order
	pick    string
	sticky  time.Duration
}

type stickEntry struct {
	index int
	until time.Time
}

type foragerState struct {
	mu       sync.Mutex
	next     map[string]int
	stick    map[string]stickEntry
	headroom map[string]float64 // route id -> what its rate-limit headers last said was left
}

func newForagerGroup(key string, members, outside []int, fc *config.ForagerConfig) *foragerGroup {
	g := &foragerGroup{key: key, members: members, outside: outside, pick: config.PickRoundRobin, sticky: 30 * time.Minute}
	if fc != nil {
		g.pick, g.sticky = fc.Pick, fc.Sticky()
	}
	return g
}

// buildOverflowForager returns the overflow group when overflow_mode is
// forager_routing, else nil (overflow walks in order, as before).
func buildOverflowForager(cfg config.Config, built []int, n int) *foragerGroup {
	if cfg.Swarm.OverflowMode != config.ModeForager {
		return nil
	}
	in := map[int]bool{}
	var members []int
	if f := cfg.Swarm.ForagerRouting; f != nil && len(f.Routes) > 0 {
		for _, name := range f.Routes {
			if ci := cfg.RouteIndex(name); ci >= 0 && ci < len(built) && built[ci] >= 0 && !in[built[ci]] {
				in[built[ci]] = true
				members = append(members, built[ci])
			}
		}
	} else {
		for i := 0; i < n; i++ {
			in[i] = true
			members = append(members, i)
		}
	}
	var outside []int
	for i := 0; i < n; i++ {
		if !in[i] {
			outside = append(outside, i)
		}
	}
	if len(members) == 0 {
		return nil
	}
	return newForagerGroup("overflow", members, outside, cfg.Swarm.ForagerRouting)
}

// foragerOrder is this request's order of routes for group g.
func (s *Server) foragerOrder(g *foragerGroup, session string) []int {
	picked := s.pickRoute(g, session)
	order := make([]int, 0, len(g.members)+len(g.outside))
	if picked >= 0 {
		order = append(order, picked)
	}
	for _, i := range g.members {
		if i != picked {
			order = append(order, i)
		}
	}
	return append(order, g.outside...)
}

// pickRoute chooses an awake route in g for session, or -1 if every
// member rests.
func (s *Server) pickRoute(g *foragerGroup, session string) int {
	now := time.Now()
	st := &s.forager
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.next == nil {
		st.next, st.stick, st.headroom = map[string]int{}, map[string]stickEntry{}, map[string]float64{}
	}
	key := g.key + "\x00" + session
	if g.sticky > 0 && session != "" {
		if e, ok := st.stick[key]; ok && now.Before(e.until) && memberOf(g.members, e.index) && s.awake(e.index) {
			return e.index
		}
	}
	var awake []int
	for _, i := range g.members {
		if s.awake(i) {
			awake = append(awake, i)
		}
	}
	if len(awake) == 0 {
		return -1
	}
	picked := -1
	if g.pick == config.PickMostHeadroom {
		picked = s.mostHeadroomLocked(g.members, awake)
	}
	if picked < 0 {
		start := st.next[g.key]
		for k := 0; k < len(g.members); k++ {
			pos := (start + k) % len(g.members)
			if i := g.members[pos]; s.awake(i) {
				picked = i
				st.next[g.key] = pos + 1
				break
			}
		}
	}
	if g.sticky > 0 && session != "" {
		if len(st.stick) > 4096 {
			for k, e := range st.stick {
				if now.After(e.until) {
					delete(st.stick, k)
				}
			}
		}
		st.stick[key] = stickEntry{index: picked, until: now.Add(g.sticky)}
	}
	return picked
}

// mostHeadroomLocked picks the awake route whose rate-limit headers last
// showed the most left. A route that never sent them counts as the average
// of the group's routes that did; with none, -1 (round robin decides).
func (s *Server) mostHeadroomLocked(members, awake []int) int {
	var sum float64
	var known int
	for _, i := range members {
		if v, ok := s.forager.headroom[s.routeID(i)]; ok {
			sum += v
			known++
		}
	}
	if known == 0 {
		return -1
	}
	avg := sum / float64(known)
	best, bestV := -1, -1.0
	for _, i := range awake {
		v, ok := s.forager.headroom[s.routeID(i)]
		if !ok {
			v = avg
		}
		if v > bestV {
			best, bestV = i, v
		}
	}
	return best
}

// noteHeadroom records what a route's rate-limit headers say is left:
// remaining requests where sent, else remaining tokens.
func (s *Server) noteHeadroom(index int, h http.Header) {
	raw := h.Get("x-ratelimit-remaining-requests")
	if raw == "" {
		raw = h.Get("x-ratelimit-remaining-tokens")
	}
	v, err := strconv.ParseFloat(raw, 64)
	if raw == "" || err != nil {
		return
	}
	s.forager.mu.Lock()
	if s.forager.headroom == nil {
		s.forager.next, s.forager.stick, s.forager.headroom = map[string]int{}, map[string]stickEntry{}, map[string]float64{}
	}
	s.forager.headroom[s.routeID(index)] = v
	s.forager.mu.Unlock()
}

// currentRoute is the fallbacks index this request is on, if any.
func currentRoute(in *http.Request) (int, bool) {
	if wk, ok := walkFrom(in); ok {
		return wk.order[wk.pos], true
	}
	return fallbackRouteIndex(in)
}

func memberOf(list []int, i int) bool {
	for _, x := range list {
		if x == i {
			return true
		}
	}
	return false
}

// forwardOverflowForager sends an overflow request by Forager Routing.
func (s *Server) forwardOverflowForager(w http.ResponseWriter, in *http.Request, body []byte, note string) {
	g := s.overflowForager
	order := s.foragerOrder(g, in.Header.Get("x-claude-code-session-id"))
	pos := s.nextAwakeIn(order, 0)
	if pos < 0 {
		pos = 0 // as forwardFallback: every route rests, so try the first anyway
	}
	wk := routeWalk{part: swarmForager, order: order, pos: pos}
	s.logger.Printf("req=%s swarm part=%s route=%s index=%d", requestIDFrom(in.Context()), swarmForager, s.routeID(order[pos]), order[pos]+2)
	s.forward(w, withWalk(in, wk), body, "secondary", s.fallbacks[order[pos]], nil, false, note+"; "+wk.note(s), nil)
}
