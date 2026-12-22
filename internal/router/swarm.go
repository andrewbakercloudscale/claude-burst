package router

import (
	"context"
	"log"
	"net/http"
	"path"
	"time"

	"github.com/andrewbakercloudscale/claude-burst/internal/config"
)

// Claude Burst Swarm. The main session (the Queen, in the docs) stays on the
// subscription; Swarm never moves it. Hive Workers lanes send helper-agent
// requests, recognised by the model they ask for, down their own chain of
// free or cheap routes. Lanes reuse the overflow routes (s.fallbacks), their
// translation, pruning, out-of-credit detection and resting: a route that
// rests, rests everywhere it is used.

// Swarm parts, as recorded in metrics.
const swarmHive = "hive_workers"

type hiveLane struct {
	name          string
	patterns      []string
	order         []int // indices into s.fallbacks
	mode          string
	whenExhausted string
	prune         bool
	forager       *foragerGroup // set when mode is forager_routing
}

// buildLanes resolves each lane's route names to fallbacks indices. built
// maps a config.ActiveRoutes index to its fallbacks index (-1: not built).
// A lane left with no usable route is dropped, with a log line.
func buildLanes(cfg config.Config, built []int, logger *log.Logger) []*hiveLane {
	var lanes []*hiveLane
	for _, lc := range cfg.Swarm.HiveWorkers {
		lane := &hiveLane{name: lc.Name, patterns: lc.MatchModels, mode: lc.Mode,
			whenExhausted: lc.Exhausted(), prune: lc.PruneOn()}
		for _, name := range lc.Routes {
			ci := cfg.RouteIndex(name)
			if ci < 0 || ci >= len(built) || built[ci] < 0 {
				logger.Printf("swarm lane=%q route=%q not in use (not configured or could not be built)", lc.Name, name)
				continue
			}
			lane.order = append(lane.order, built[ci])
		}
		if len(lane.order) == 0 {
			logger.Printf("swarm lane=%q has no usable route; its requests take the normal path", lc.Name)
			continue
		}
		if lc.Mode == config.ModeForager {
			lane.forager = newForagerGroup("lane:"+lc.Name, lane.order, nil, cfg.Swarm.ForagerRouting)
		}
		lanes = append(lanes, lane)
	}
	return lanes
}

// laneFor returns the first lane whose patterns match model, or nil.
func (s *Server) laneFor(model string) *hiveLane {
	if model == "" {
		return nil
	}
	for _, lane := range s.lanes {
		for _, pat := range lane.patterns {
			if ok, _ := path.Match(pat, model); ok {
				return lane
			}
		}
	}
	return nil
}

// routeWalk is a request's place in a Swarm group of routes.
type routeWalk struct {
	part      string
	lane      *hiveLane
	order     []int
	pos       int
	exhausted func(http.ResponseWriter) // nil: the last error goes back to the client
}

type walkKey struct{}

func withWalk(in *http.Request, wk routeWalk) *http.Request {
	return in.WithContext(context.WithValue(in.Context(), walkKey{}, wk))
}

func walkFrom(in *http.Request) (routeWalk, bool) {
	wk, ok := in.Context().Value(walkKey{}).(routeWalk)
	return wk, ok
}

type pruneOffKey struct{}

// pruneOff reports whether this request's lane switched overflow pruning off.
func pruneOff(ctx context.Context) bool {
	off, _ := ctx.Value(pruneOffKey{}).(bool)
	return off
}

// swarmPart is the Swarm part handling this request, or "".
func swarmPart(in *http.Request) string {
	if wk, ok := walkFrom(in); ok {
		return wk.part
	}
	return ""
}

func (wk routeWalk) note(s *Server) string {
	if wk.lane == nil {
		return wk.part + " route=" + s.routeID(wk.order[wk.pos])
	}
	return wk.part + " lane=" + wk.lane.name + " route=" + s.routeID(wk.order[wk.pos])
}

func (wk routeWalk) laneName() string {
	if wk.lane == nil {
		return ""
	}
	return wk.lane.name
}

// nextAwakeIn is the first position at or after from in order whose route
// is awake, or -1.
func (s *Server) nextAwakeIn(order []int, from int) int {
	for i := from; i < len(order); i++ {
		if s.awake(order[i]) {
			return i
		}
	}
	return -1
}

// forwardLane sends a request down a Hive Workers lane. normal is the path
// the request takes when the lane is exhausted and when_exhausted is
// "primary".
func (s *Server) forwardLane(w http.ResponseWriter, r *http.Request, body []byte, lane *hiveLane, normal func(http.ResponseWriter)) {
	rid := requestIDFrom(r.Context())
	order := lane.order
	if lane.forager != nil {
		order = s.foragerOrder(lane.forager, r.Header.Get("x-claude-code-session-id"))
	}
	wk := routeWalk{part: swarmHive, lane: lane, order: order}
	if lane.whenExhausted == config.ExhaustedPrimary {
		wk.exhausted = normal
	}
	if scoutMode(lane.mode) {
		in := r
		if !lane.prune {
			in = in.WithContext(context.WithValue(in.Context(), pruneOffKey{}, true))
		}
		s.scoutDispatch(w, in, body, order, lane, wk.exhausted, swarmHive+" lane="+lane.name)
		return
	}
	pos := s.nextAwakeIn(order, 0)
	if pos < 0 {
		s.logger.Printf("req=%s swarm part=%s lane=%q every route resting -> %s", rid, swarmHive, lane.name, lane.whenExhausted)
		if wk.exhausted != nil {
			traceRoute(r.Context(), "primary", "every route in Hive Workers lane "+lane.name+" is resting")
			wk.exhausted(w)
			return
		}
		http.Error(w, "every route in Hive Workers lane "+lane.name+" is resting", http.StatusServiceUnavailable)
		return
	}
	wk.pos = pos
	in := withWalk(r, wk)
	if !lane.prune {
		in = in.WithContext(context.WithValue(in.Context(), pruneOffKey{}, true))
	}
	traceRoute(r.Context(), "secondary", "Hive Workers lane "+lane.name+" matched the model")
	s.logger.Printf("req=%s swarm part=%s lane=%q mode=%s route=%s index=%d", rid, swarmHive, lane.name, lane.mode, s.routeID(order[pos]), order[pos]+2)
	s.forward(w, in, body, "secondary", s.fallbacks[order[pos]], nil, false, wk.note(s), nil)
}

// advanceWalk rests the route that just failed and tries the next awake one
// in the walk. When none is left it takes the walk's exhausted path, or
// returns false so the failure goes back to the client.
func (s *Server) advanceWalk(w http.ResponseWriter, in *http.Request, body []byte, model string, start time.Time, status int, reason string, rest time.Duration, wk routeWalk) bool {
	index := wk.order[wk.pos]
	s.restRoute(index, rest, reason)
	rid := requestIDFrom(in.Context())
	next := s.nextAwakeIn(wk.order, wk.pos+1)
	if next < 0 {
		if wk.exhausted == nil {
			return false
		}
		s.logger.Printf("req=%s swarm part=%s lane=%q route=%s reason=%q -> lane exhausted, taking the normal path", rid, wk.part, wk.laneName(), s.routeID(index), reason)
		s.writeMetric(in, "secondary", s.fallbacks[index].Name(), model, model, status, start, tokenUsage{}, "", 0,
			wk.note(s)+" failed; lane exhausted: "+reason, "")
		wk.exhausted(w)
		return true
	}
	p := s.fallbacks[wk.order[next]]
	s.logger.Printf("req=%s fallback route=%s index=%d reason=%q -> trying route=%s index=%d",
		rid, s.fallbacks[index].Name(), index+2, reason, p.Name(), wk.order[next]+2)
	s.writeMetric(in, "secondary", s.fallbacks[index].Name(), model, model, status, start, tokenUsage{}, "", 0,
		wk.note(s)+" failed before response; trying "+s.routeID(wk.order[next])+": "+reason, "")
	wk.pos = next
	in = withWalk(in, wk)
	s.forward(w, in, body, "secondary", p, nil, false, wk.note(s), nil)
	return true
}
