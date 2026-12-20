package config

import (
	"fmt"
	"path"
	"strings"
	"time"
)

// SwarmConfig is Claude Burst Swarm: ways to spread work across free and
// cheap providers. With no swarm block, routing is exactly as before.
//
// The main Claude session (the Queen, in the docs) is never moved by Swarm:
// only the existing overflow does that, when the subscription runs out.
type SwarmConfig struct {
	// HiveWorkers are lanes for helper-agent requests, matched by the model
	// they ask for, each with its own chain of routes.
	HiveWorkers []HiveLaneConfig `json:"hive_workers,omitempty"`
	// OverflowMode is how overflow shares its routes: absent keeps today's
	// in-order walk; "forager_routing" spreads sessions across them.
	OverflowMode string `json:"overflow_mode,omitempty"`
	// ForagerRouting tunes Forager Routing, for overflow and for lanes
	// whose mode is forager_routing.
	ForagerRouting *ForagerConfig `json:"forager_routing,omitempty"`
	// ScoutDispatch tunes Scout Dispatch, for overflow and for lanes whose
	// mode is scout_dispatch.
	ScoutDispatch *ScoutConfig `json:"scout_dispatch,omitempty"`
}

// ScoutConfig tunes Scout Dispatch: one request sent to two or three free
// routes at once, the first real answer kept and the others cancelled.
type ScoutConfig struct {
	MaxParallel    int  `json:"max_parallel,omitempty"`     // default 2, at most 3
	MaxInputTokens int  `json:"max_input_tokens,omitempty"` // default 60000; larger requests go in order
	AllowPaid      bool `json:"allow_paid,omitempty"`
}

// Scout Dispatch limits.
const (
	ScoutParallelCap      = 3
	defaultScoutParallel  = 2
	defaultScoutMaxTokens = 60000
)

// Parallel is max_parallel with the default and the cap applied.
func (c *ScoutConfig) Parallel() int {
	if c == nil || c.MaxParallel <= 0 {
		return defaultScoutParallel
	}
	if c.MaxParallel > ScoutParallelCap {
		return ScoutParallelCap
	}
	return c.MaxParallel
}

// InputTokenLimit is max_input_tokens with the default applied.
func (c *ScoutConfig) InputTokenLimit() int {
	if c == nil || c.MaxInputTokens <= 0 {
		return defaultScoutMaxTokens
	}
	return c.MaxInputTokens
}

// ForagerConfig tunes Forager Routing.
type ForagerConfig struct {
	// Routes is the overflow group (lanes use their own routes). Empty
	// means the secondary plus every fallback route.
	Routes []string `json:"routes,omitempty"`
	// Pick is how a route is chosen: "round_robin" or "most_headroom".
	// Required: Swarm never picks it for you. See ForagerPicks.
	Pick string `json:"pick"`
	// StickyMinutes keeps a session on its route while that route is
	// awake. Default 30; 0 is the default too, so -1 turns it off.
	StickyMinutes int `json:"sticky_minutes,omitempty"`
}

// Sticky is how long a session keeps its route.
func (f ForagerConfig) Sticky() time.Duration {
	switch {
	case f.StickyMinutes < 0:
		return 0
	case f.StickyMinutes == 0:
		return 30 * time.Minute
	}
	return time.Duration(f.StickyMinutes) * time.Minute
}

// Forager Routing picks.
const (
	PickRoundRobin   = "round_robin"
	PickMostHeadroom = "most_headroom"
)

// ForagerPicks are the ways Forager Routing can choose a route.
var ForagerPicks = []string{PickRoundRobin, PickMostHeadroom}

// HiveLaneConfig is one Hive Workers lane.
type HiveLaneConfig struct {
	Name string `json:"name,omitempty"`
	// MatchModels are wildcard patterns (path.Match syntax, for example
	// "claude-haiku-*") for the model a request asks for.
	MatchModels []string `json:"match_models"`
	// Routes name the lane's routes, in order: "secondary" or a route name
	// from fallback_routes (see RouteID).
	Routes []string `json:"routes"`
	// Mode is how the lane's routes are shared. Required: Swarm never picks
	// a mode for you. See LaneModes.
	Mode string `json:"mode"`
	// WhenExhausted: "primary" (default) sends the request down the normal
	// path once every lane route failed or is resting; "error" returns the
	// last error to Claude Code.
	WhenExhausted string `json:"when_exhausted,omitempty"`
	// Prune applies overflow pruning (secondary_pruning) to lane requests.
	// Default true.
	Prune *bool `json:"prune,omitempty"`
}

// Swarm mode and when_exhausted values.
const (
	ModeInOrder         = "in_order"
	ModeForager         = "forager_routing"
	ModeScout           = "scout_dispatch"
	ExhaustedPrimary    = "primary"
	ExhaustedError      = "error"
	SecondaryRouteAlias = "secondary"
)

// PruneOn reports whether the lane prunes, which it does unless switched off.
func (l HiveLaneConfig) PruneOn() bool { return l.Prune == nil || *l.Prune }

// LaneModes are the modes a lane can use, in the order the docs list them.
var LaneModes = []string{ModeInOrder, ModeForager, ModeScout}

// OverflowModes are the modes overflow_mode can name.
var OverflowModes = []string{ModeInOrder, ModeForager, ModeScout}

// Exhausted is when_exhausted with the default filled in.
func (l HiveLaneConfig) Exhausted() string {
	if l.WhenExhausted == "" {
		return ExhaustedPrimary
	}
	return l.WhenExhausted
}

// ActiveRoutes are the overflow routes in live order: the secondary first,
// then the fallback_routes that are not disabled. The router builds its
// fallbacks from this same list.
func (c Config) ActiveRoutes() []RouteConfig {
	routes := make([]RouteConfig, 0, 1+len(c.FallbackRoutes))
	if c.Secondary.Provider != "" && c.Secondary.Provider != ProviderNone {
		routes = append(routes, c.Secondary)
	}
	for _, rc := range c.FallbackRoutes {
		if rc.Disabled {
			continue
		}
		if rc.Provider != "" && rc.Provider != ProviderNone {
			routes = append(routes, rc)
		}
	}
	return routes
}

// defaultRouteName is the name a route has had until now: the provider
// label the router logs it under.
func defaultRouteName(rc RouteConfig) string {
	switch rc.Provider {
	case "", "oauth-passthrough":
		return "anthropic"
	case "openai-compatible":
		ks := rc.KeychainService
		if ks == "" {
			ks = "claude-burst-together"
		}
		if label := strings.TrimPrefix(ks, "claude-burst-"); label != "" {
			return label
		}
		return "openai-compatible"
	}
	return rc.Provider
}

// RouteIDs names each of ActiveRoutes, uniquely: its configured name, or
// its default name, with "-2", "-3" ... added where two would clash. Resting
// is keyed by this name, so a route out of credit rests everywhere it is
// used.
func (c Config) RouteIDs() []string {
	routes := c.ActiveRoutes()
	ids := make([]string, len(routes))
	seen := map[string]int{}
	for i, rc := range routes {
		id := rc.Name
		if id == "" {
			id = defaultRouteName(rc)
		}
		seen[id]++
		if n := seen[id]; n > 1 {
			id = fmt.Sprintf("%s-%d", id, n)
		}
		ids[i] = id
	}
	return ids
}

// RouteIndex finds a named route in ActiveRoutes. "secondary" always means
// the first one.
func (c Config) RouteIndex(name string) int {
	ids := c.RouteIDs()
	if name == SecondaryRouteAlias && len(ids) > 0 && c.Secondary.Provider != "" && c.Secondary.Provider != ProviderNone {
		return 0
	}
	for i, id := range ids {
		if id == name {
			return i
		}
	}
	return -1
}

// carriesLogin reports whether a route sends the user's Anthropic login.
func carriesLogin(rc RouteConfig) bool {
	return rc.Provider == "" || rc.Provider == "oauth-passthrough"
}

// ValidateSwarm refuses a swarm block that cannot work or would put the
// subscription where Swarm must never put it.
func (c Config) ValidateSwarm() error {
	for i, lane := range c.Swarm.HiveWorkers {
		label := lane.Name
		if label == "" {
			label = fmt.Sprintf("#%d", i+1)
		}
		if len(lane.MatchModels) == 0 {
			return fmt.Errorf("swarm.hive_workers %s: match_models is empty", label)
		}
		for _, pat := range lane.MatchModels {
			if _, err := path.Match(pat, ""); err != nil {
				return fmt.Errorf("swarm.hive_workers %s: bad pattern %q: %v", label, pat, err)
			}
		}
		if len(lane.Routes) == 0 {
			return fmt.Errorf("swarm.hive_workers %s: routes is empty", label)
		}
		if err := c.checkSwarmRoutes("swarm.hive_workers "+label, lane.Routes); err != nil {
			return err
		}
		if lane.Mode == "" {
			return fmt.Errorf("swarm.hive_workers %s: choose a mode (available: %s)", label, strings.Join(LaneModes, ", "))
		}
		if !validLaneMode(lane.Mode) {
			return fmt.Errorf("swarm.hive_workers %s: unknown mode %q (available: %s)", label, lane.Mode, strings.Join(LaneModes, ", "))
		}
		switch lane.Exhausted() {
		case ExhaustedPrimary, ExhaustedError:
		default:
			return fmt.Errorf("swarm.hive_workers %s: when_exhausted must be %q or %q", label, ExhaustedPrimary, ExhaustedError)
		}
	}
	if m := c.Swarm.OverflowMode; m != "" && !contains(OverflowModes, m) {
		return fmt.Errorf("swarm.overflow_mode: unknown mode %q (available: %s)", m, strings.Join(OverflowModes, ", "))
	}
	if c.usesMode(ModeForager) {
		f := c.Swarm.ForagerRouting
		if f == nil || f.Pick == "" {
			return fmt.Errorf("swarm.forager_routing: choose a pick (available: %s)", strings.Join(ForagerPicks, ", "))
		}
	}
	if m := c.Swarm.OverflowMode; m == ModeForager || m == ModeScout {
		// The whole overflow group: no route in it may carry the login.
		group := c.RouteIDs()
		if f := c.Swarm.ForagerRouting; m == ModeForager && f != nil && len(f.Routes) > 0 {
			group = f.Routes
		}
		if err := c.checkSwarmRoutes("swarm.overflow_mode "+m, group); err != nil {
			return err
		}
	}
	if sc := c.Swarm.ScoutDispatch; sc != nil && sc.MaxParallel > ScoutParallelCap {
		return fmt.Errorf("swarm.scout_dispatch: max_parallel is at most %d", ScoutParallelCap)
	}
	allowPaid := c.Swarm.ScoutDispatch != nil && c.Swarm.ScoutDispatch.AllowPaid
	if !allowPaid {
		routes, ids := c.ActiveRoutes(), c.RouteIDs()
		paid := func(where string, names []string) error {
			for _, name := range names {
				if i := c.RouteIndex(name); i >= 0 && !routes[i].Free {
					return fmt.Errorf("%s: scout_dispatch sends each request two or three times, so it uses only routes marked \"free\": true; route %q is not (set swarm.scout_dispatch.allow_paid to allow paid routes)", where, name)
				}
			}
			return nil
		}
		for _, l := range c.Swarm.HiveWorkers {
			if l.Mode == ModeScout {
				if err := paid("swarm.hive_workers "+l.Name, l.Routes); err != nil {
					return err
				}
			}
		}
		if c.Swarm.OverflowMode == ModeScout {
			if err := paid("swarm.overflow_mode", ids); err != nil {
				return err
			}
		}
	}
	if f := c.Swarm.ForagerRouting; f != nil {
		if f.Pick != "" && !contains(ForagerPicks, f.Pick) {
			return fmt.Errorf("swarm.forager_routing: unknown pick %q (available: %s)", f.Pick, strings.Join(ForagerPicks, ", "))
		}
		if err := c.checkSwarmRoutes("swarm.forager_routing", f.Routes); err != nil {
			return err
		}
	}
	return nil
}

// usesMode reports whether overflow or any lane uses mode.
func (c Config) usesMode(mode string) bool {
	if c.Swarm.OverflowMode == mode {
		return true
	}
	for _, l := range c.Swarm.HiveWorkers {
		if l.Mode == mode {
			return true
		}
	}
	return false
}

// checkSwarmRoutes refuses route names that are unknown, the primary, or a
// route that sends the user's Anthropic login.
func (c Config) checkSwarmRoutes(where string, names []string) error {
	routes := c.ActiveRoutes()
	for _, name := range names {
		if name == "primary" {
			return fmt.Errorf("%s: the primary (the subscription) can never be a Swarm route", where)
		}
		idx := c.RouteIndex(name)
		if idx < 0 {
			return fmt.Errorf("%s: no active route named %q (names: secondary, %s)", where, name, strings.Join(c.RouteIDs(), ", "))
		}
		if carriesLogin(routes[idx]) {
			return fmt.Errorf("%s: route %q sends your Anthropic login, and Swarm never uses it", where, name)
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func validLaneMode(m string) bool { return contains(LaneModes, m) }

// mainSessionProbes are model names the main session uses. A lane pattern
// matching any of them would send the main session to free providers.
var mainSessionProbes = []string{"claude-opus-4-7", "claude-opus-5-5", "claude-opus-x", "claude-fable-5-2", "claude-fable-x"}

// SwarmWarnings lists lane patterns that match a main-session model.
func (c Config) SwarmWarnings() []string {
	probes := append([]string{}, mainSessionProbes...)
	for k := range c.FallbackChain {
		probes = append(probes, k)
	}
	var out []string
	for _, lane := range c.Swarm.HiveWorkers {
		for _, pat := range lane.MatchModels {
			low := strings.ToLower(pat)
			hit := strings.HasPrefix(low, "claude-opus") || strings.HasPrefix(low, "claude-fable")
			for _, m := range probes {
				if ok, _ := path.Match(pat, m); ok {
					hit = true
					break
				}
			}
			if hit {
				out = append(out, fmt.Sprintf("swarm.hive_workers %q: pattern %q matches a main-session model (Opus, Fable or a fallback_chain model), so the main session would go to free providers", lane.Name, pat))
			}
		}
	}
	return out
}
