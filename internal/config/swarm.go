package config

import (
	"fmt"
	"path"
	"strings"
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
}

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
	ExhaustedPrimary    = "primary"
	ExhaustedError      = "error"
	SecondaryRouteAlias = "secondary"
)

// PruneOn reports whether the lane prunes, which it does unless switched off.
func (l HiveLaneConfig) PruneOn() bool { return l.Prune == nil || *l.Prune }

// LaneModes are the modes a lane can use, in the order the docs list them.
var LaneModes = []string{ModeInOrder}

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
	routes := c.ActiveRoutes()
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
		for _, name := range lane.Routes {
			if name == "primary" {
				return fmt.Errorf("swarm.hive_workers %s: the primary (the subscription) cannot be a lane route", label)
			}
			idx := c.RouteIndex(name)
			if idx < 0 {
				return fmt.Errorf("swarm.hive_workers %s: no active route named %q (names: secondary, %s)", label, name, strings.Join(c.RouteIDs(), ", "))
			}
			if carriesLogin(routes[idx]) {
				return fmt.Errorf("swarm.hive_workers %s: route %q sends your Anthropic login, and Swarm never uses it", label, name)
			}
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
	return nil
}

func validLaneMode(m string) bool {
	for _, x := range LaneModes {
		if x == m {
			return true
		}
	}
	return false
}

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
