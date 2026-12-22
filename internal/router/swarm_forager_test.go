package router

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/andrewbakercloudscale/claude-burst/internal/config"
)

// A lane in forager_routing mode over three free routes.
func foragerLaneServer(t *testing.T, pick string, sticky int, statuses ...int) (*Server, []*atomic.Int32) {
	t.Helper()
	primary, _ := swarmPrimary(t, false)
	cfg := config.Default()
	cfg.Primary = config.RouteConfig{Provider: "oauth-passthrough", BaseURL: primary.URL, FailoverStrategy: "subscription-limit"}
	var counts []*atomic.Int32
	var names []string
	for i, st := range statuses {
		srv, n := swarmRoute(t, st, `{"error":{"message":"Insufficient credits"}}`)
		name := fmt.Sprintf("free%d", i)
		cfg.FallbackRoutes = append(cfg.FallbackRoutes, swarmRC(t, name, srv))
		counts = append(counts, n)
		names = append(names, name)
	}
	lane := helpersLane(names...)
	lane.Mode = config.ModeForager
	cfg.Swarm.HiveWorkers = []config.HiveLaneConfig{lane}
	cfg.Swarm.ForagerRouting = &config.ForagerConfig{Pick: pick, StickyMinutes: sticky}
	return swarmServer(t, cfg), counts
}

func TestForagerRoundRobinSpreadsSessions(t *testing.T) {
	s, counts := foragerLaneServer(t, config.PickRoundRobin, 0, 200, 200, 200)
	for i := 0; i < 3; i++ {
		if rr := swarmSendAs(t, s, "claude-haiku-4-5", fmt.Sprintf("session-%d", i)); rr.Code != 200 {
			t.Fatalf("%d: %d %s", i, rr.Code, rr.Body)
		}
	}
	for i, n := range counts {
		if n.Load() != 1 {
			t.Fatalf("route %d served %d, want each route once", i, n.Load())
		}
	}
}

func TestForagerSessionSticksUntilRouteRests(t *testing.T) {
	s, counts := foragerLaneServer(t, config.PickRoundRobin, 30, 200, 200)
	for i := 0; i < 3; i++ {
		swarmSendAs(t, s, "claude-haiku-4-5", "one")
	}
	if counts[0].Load() != 3 || counts[1].Load() != 0 {
		t.Fatalf("calls %d/%d, want the session to stay on route 0", counts[0].Load(), counts[1].Load())
	}
	s.restRoute(s.lanes[0].order[0], busyRest, "test")
	swarmSendAs(t, s, "claude-haiku-4-5", "one")
	if counts[1].Load() != 1 {
		t.Fatal("the session did not move when its route rested")
	}
}

func TestForagerMostHeadroom(t *testing.T) {
	s, _ := foragerLaneServer(t, config.PickMostHeadroom, -1, 200, 200, 200)
	g := s.lanes[0].forager
	m := g.members
	// No route has sent headers: round robin decides.
	if got := s.pickRoute(g, ""); got != m[0] {
		t.Fatalf("no headers: picked %d, want round robin's %d", got, m[0])
	}
	s.noteHeadroom(m[0], http.Header{"X-Ratelimit-Remaining-Requests": {"5"}})
	s.noteHeadroom(m[2], http.Header{"X-Ratelimit-Remaining-Requests": {"90"}})
	if got := s.pickRoute(g, ""); got != m[2] {
		t.Fatalf("picked %d, want route %d with the most left", got, m[2])
	}
	s.restRoute(m[2], busyRest, "test")
	// The middle route sent nothing, so counts as the average (47.5) and beats 5.
	if got := s.pickRoute(g, ""); got != m[1] {
		t.Fatalf("picked %d, want route 1 at the average", got)
	}
}

// Overflow in forager_routing over a subset: a failed route leads to the
// rest of the group, then to the routes outside it.
func TestForagerOverflowFailsOverGroupThenOutside(t *testing.T) {
	primary, _ := swarmPrimary(t, true)
	a, an := swarmRoute(t, http.StatusPaymentRequired, `{"error":{"message":"Insufficient credits"}}`)
	b, bn := swarmRoute(t, http.StatusTooManyRequests, `{"error":{"message":"slow down"}}`)
	c, cn := swarmRoute(t, 200, "")
	cfg := config.Default()
	cfg.Primary = config.RouteConfig{Provider: "oauth-passthrough", BaseURL: primary.URL, FailoverStrategy: "subscription-limit"}
	cfg.Secondary = swarmRC(t, "outside", c)
	cfg.FallbackRoutes = []config.RouteConfig{swarmRC(t, "a-free", a), swarmRC(t, "b-free", b)}
	cfg.Swarm.OverflowMode = config.ModeForager
	cfg.Swarm.ForagerRouting = &config.ForagerConfig{Routes: []string{"a-free", "b-free"}, Pick: config.PickRoundRobin}
	s := swarmServer(t, cfg)
	if rr := swarmSendAs(t, s, "claude-opus-5-5", "x"); rr.Code != 200 {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	if an.Load() != 1 || bn.Load() != 1 || cn.Load() != 1 {
		t.Fatalf("calls a=%d b=%d outside=%d, want 1 each", an.Load(), bn.Load(), cn.Load())
	}
}

func TestForagerRefusesPrimary(t *testing.T) {
	cfg := config.Default()
	cfg.Swarm.OverflowMode = config.ModeForager
	cfg.Swarm.ForagerRouting = &config.ForagerConfig{Routes: []string{"primary"}, Pick: config.PickRoundRobin}
	if err := cfg.ValidateSwarm(); err == nil {
		t.Fatal("the primary was accepted in forager_routing.routes")
	}
	cfg.Swarm.ForagerRouting = &config.ForagerConfig{}
	if err := cfg.ValidateSwarm(); err == nil {
		t.Fatal("forager_routing without a pick was accepted")
	}
}
