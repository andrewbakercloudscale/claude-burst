package router

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/andrewbakercloudscale/claude-burst/internal/config"
)

const okChat = `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`

// fakeRoute is an openai-compatible provider that answers status with body
// and counts its calls. 200 answers okChat.
func swarmRoute(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("content-type", "application/json")
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write([]byte(okChat))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// fakePrimary answers like Anthropic: ok, or a plan-limit refusal.
func swarmPrimary(t *testing.T, refuse bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("content-type", "application/json")
		if refuse {
			w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"plan limit"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func swarmRC(t *testing.T, name string, srv *httptest.Server) config.RouteConfig {
	t.Helper()
	t.Setenv(strings.ToUpper(strings.ReplaceAll(name, "-", "_"))+"_SWARM_TEST_API_KEY", "fake")
	return config.RouteConfig{Provider: "openai-compatible", BaseURL: srv.URL, Model: "free-model", KeychainService: "claude-burst-" + name + "-swarm-test", Name: name}
}

func swarmServer(t *testing.T, cfg config.Config) *Server {
	t.Helper()
	if err := cfg.ValidateSwarm(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	s, err := New(cfg, filepath.Join(dir, "state.json"), filepath.Join(dir, "metrics.jsonl"), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func swarmSend(t *testing.T, s *Server, model string) *httptest.ResponseRecorder {
	t.Helper()
	return swarmSendAs(t, s, model, "")
}

func swarmSendAs(t *testing.T, s *Server, model, session string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer oauth-token")
	if session != "" {
		req.Header.Set("x-claude-code-session-id", session)
	}
	s.ServeHTTP(rr, req)
	return rr
}

func helpersLane(routes ...string) config.HiveLaneConfig {
	return config.HiveLaneConfig{Name: "helpers", MatchModels: []string{"claude-haiku-*"}, Routes: routes, Mode: config.ModeInOrder}
}

func TestHiveLaneSendsMatchedModelOnly(t *testing.T) {
	primary, pn := swarmPrimary(t, false)
	groq, gn := swarmRoute(t, 200, "")
	cfg := config.Default()
	cfg.Primary = config.RouteConfig{Provider: "oauth-passthrough", BaseURL: primary.URL, FailoverStrategy: "subscription-limit"}
	cfg.FallbackRoutes = []config.RouteConfig{swarmRC(t, "groq-free", groq)}
	cfg.Swarm.HiveWorkers = []config.HiveLaneConfig{helpersLane("groq-free")}
	s := swarmServer(t, cfg)

	if rr := swarmSend(t, s, "claude-haiku-4-5"); rr.Code != 200 {
		t.Fatalf("haiku: %d %s", rr.Code, rr.Body)
	}
	if gn.Load() != 1 || pn.Load() != 0 {
		t.Fatalf("haiku went lane=%d primary=%d, want the lane", gn.Load(), pn.Load())
	}
	if rr := swarmSend(t, s, "claude-opus-5-5"); rr.Code != 200 {
		t.Fatalf("opus: %d %s", rr.Code, rr.Body)
	}
	if gn.Load() != 1 || pn.Load() != 1 {
		t.Fatalf("opus went lane=%d primary=%d, want the primary", gn.Load(), pn.Load())
	}
}

// A route out of credit in a lane rests for overflow too: resting is keyed
// by route identity, not by position.
func TestHiveLaneRestsRouteEverywhere(t *testing.T) {
	primary, _ := swarmPrimary(t, true)
	broke, bn := swarmRoute(t, http.StatusPaymentRequired, `{"error":{"message":"Insufficient credits"}}`)
	groq, gn := swarmRoute(t, 200, "")
	cfg := config.Default()
	cfg.Primary = config.RouteConfig{Provider: "oauth-passthrough", BaseURL: primary.URL, FailoverStrategy: "subscription-limit"}
	cfg.Secondary = swarmRC(t, "openrouter-free", broke)
	cfg.FallbackRoutes = []config.RouteConfig{swarmRC(t, "groq-free", groq)}
	cfg.Swarm.HiveWorkers = []config.HiveLaneConfig{helpersLane("openrouter-free", "groq-free")}
	s := swarmServer(t, cfg)

	if rr := swarmSend(t, s, "claude-haiku-4-5"); rr.Code != 200 {
		t.Fatalf("lane: %d %s", rr.Code, rr.Body)
	}
	if bn.Load() != 1 || gn.Load() != 1 {
		t.Fatalf("lane calls broke=%d groq=%d, want 1 and 1", bn.Load(), gn.Load())
	}
	// The main session is refused and overflows: the rested route is skipped.
	for i := 0; i < 2; i++ {
		if rr := swarmSend(t, s, "claude-opus-5-5"); rr.Code != 200 {
			t.Fatalf("overflow %d: %d %s", i, rr.Code, rr.Body)
		}
	}
	if bn.Load() != 1 {
		t.Fatalf("the out-of-credit route was called %d times, want once (rested everywhere)", bn.Load())
	}
	if s.awake(0) {
		t.Fatal("route 0 should be resting")
	}
}

func TestHiveLaneWhenExhausted(t *testing.T) {
	for _, tc := range []struct {
		when       string
		wantStatus int
		wantPrim   int32
	}{
		{config.ExhaustedPrimary, 200, 1},
		{config.ExhaustedError, http.StatusPaymentRequired, 0},
	} {
		t.Run(tc.when, func(t *testing.T) {
			primary, pn := swarmPrimary(t, false)
			broke, _ := swarmRoute(t, http.StatusPaymentRequired, `{"error":{"message":"Insufficient credits"}}`)
			cfg := config.Default()
			cfg.Primary = config.RouteConfig{Provider: "oauth-passthrough", BaseURL: primary.URL, FailoverStrategy: "subscription-limit"}
			cfg.FallbackRoutes = []config.RouteConfig{swarmRC(t, "broke-free", broke)}
			lane := helpersLane("broke-free")
			lane.WhenExhausted = tc.when
			cfg.Swarm.HiveWorkers = []config.HiveLaneConfig{lane}
			s := swarmServer(t, cfg)
			if rr := swarmSend(t, s, "claude-haiku-4-5"); rr.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", rr.Code, tc.wantStatus, rr.Body)
			}
			if pn.Load() != tc.wantPrim {
				t.Fatalf("primary calls %d, want %d", pn.Load(), tc.wantPrim)
			}
			// Now every lane route rests: the next request goes straight
			// to the exhausted path.
			if rr := swarmSend(t, s, "claude-haiku-4-5"); tc.when == config.ExhaustedPrimary && rr.Code != 200 {
				t.Fatalf("second request: %d", rr.Code)
			}
		})
	}
}

// No swarm block: a helper-agent model goes exactly where it went before.
func TestNoSwarmBlockRoutesAsBefore(t *testing.T) {
	primary, pn := swarmPrimary(t, false)
	groq, gn := swarmRoute(t, 200, "")
	cfg := config.Default()
	cfg.Primary = config.RouteConfig{Provider: "oauth-passthrough", BaseURL: primary.URL, FailoverStrategy: "subscription-limit"}
	cfg.FallbackRoutes = []config.RouteConfig{swarmRC(t, "groq-free", groq)}
	s := swarmServer(t, cfg)
	if s.lanes != nil {
		t.Fatal("lanes built without a swarm block")
	}
	for _, m := range []string{"claude-haiku-4-5", "claude-opus-5-5"} {
		if rr := swarmSend(t, s, m); rr.Code != 200 {
			t.Fatalf("%s: %d", m, rr.Code)
		}
	}
	if pn.Load() != 2 || gn.Load() != 0 {
		t.Fatalf("primary=%d groq=%d, want 2 and 0", pn.Load(), gn.Load())
	}
}
