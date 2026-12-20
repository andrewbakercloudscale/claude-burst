package config

import (
	"strings"
	"testing"
)

func swarmCfg(lane HiveLaneConfig) Config {
	c := Default()
	c.Secondary = RouteConfig{Provider: "openai-compatible", BaseURL: "https://x", Model: "m", KeychainService: "claude-burst-openrouter"}
	c.FallbackRoutes = []RouteConfig{
		{Provider: "openai-compatible", BaseURL: "https://y", Model: "m", KeychainService: "claude-burst-groq", Name: "groq-free"},
		{Provider: "oauth-passthrough", BaseURL: "https://api.anthropic.com", Name: "login"},
	}
	c.Swarm.HiveWorkers = []HiveLaneConfig{lane}
	return c
}

func TestRouteIDs(t *testing.T) {
	c := swarmCfg(HiveLaneConfig{})
	if got := strings.Join(c.RouteIDs(), ","); got != "openrouter,groq-free,login" {
		t.Fatalf("ids %s", got)
	}
	if c.RouteIndex("secondary") != 0 || c.RouteIndex("groq-free") != 1 || c.RouteIndex("nope") != -1 {
		t.Fatal("RouteIndex")
	}
	c.FallbackRoutes = append(c.FallbackRoutes, RouteConfig{Provider: "openai-compatible", BaseURL: "https://z", Model: "m", KeychainService: "claude-burst-openrouter"})
	if ids := c.RouteIDs(); ids[3] != "openrouter-2" {
		t.Fatalf("duplicate name not made unique: %v", ids)
	}
}

func TestValidateSwarm(t *testing.T) {
	ok := HiveLaneConfig{Name: "h", MatchModels: []string{"claude-haiku-*"}, Routes: []string{"groq-free", "secondary"}, Mode: ModeInOrder}
	if err := swarmCfg(ok).ValidateSwarm(); err != nil {
		t.Fatal(err)
	}
	if err := Default().ValidateSwarm(); err != nil {
		t.Fatalf("no swarm block: %v", err)
	}
	bad := map[string]func(*HiveLaneConfig){
		"choose a mode":   func(l *HiveLaneConfig) { l.Mode = "" },
		"unknown mode":    func(l *HiveLaneConfig) { l.Mode = "fastest" },
		"the primary":     func(l *HiveLaneConfig) { l.Routes = []string{"primary"} },
		"Anthropic login": func(l *HiveLaneConfig) { l.Routes = []string{"login"} },
		"no active route": func(l *HiveLaneConfig) { l.Routes = []string{"cerebras"} },
		"when_exhausted":  func(l *HiveLaneConfig) { l.WhenExhausted = "retry" },
		"match_models":    func(l *HiveLaneConfig) { l.MatchModels = nil },
		"routes is empty": func(l *HiveLaneConfig) { l.Routes = nil },
	}
	for want, mutate := range bad {
		l := ok
		mutate(&l)
		err := swarmCfg(l).ValidateSwarm()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
	l := ok
	l.Mode = ""
	if err := swarmCfg(l).ValidateSwarm(); !strings.Contains(err.Error(), "available: in_order") {
		t.Errorf("missing mode should list the modes: %v", err)
	}
}

func TestSwarmWarnsOnMainSessionModels(t *testing.T) {
	for _, pat := range []string{"claude-opus-*", "claude-fable-*", "claude-*", "*"} {
		c := swarmCfg(HiveLaneConfig{Name: "h", MatchModels: []string{pat}})
		if len(c.SwarmWarnings()) == 0 {
			t.Errorf("no warning for %q", pat)
		}
	}
	if w := swarmCfg(HiveLaneConfig{Name: "h", MatchModels: []string{"claude-haiku-*"}}).SwarmWarnings(); len(w) != 0 {
		t.Errorf("haiku warned: %v", w)
	}
}
