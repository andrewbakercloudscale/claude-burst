package router

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrewbakercloudscale/claude-burst/internal/config"
)

// streamRoute streams "text" after delay; with text "" it sends headers and
// then ends the stream with no content. cancelled is set when the request's
// context ends before the reply is done.
func streamRoute(t *testing.T, delay time.Duration, text string) (*httptest.Server, *atomic.Int32, *atomic.Bool) {
	t.Helper()
	var n atomic.Int32
	var cancelled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			cancelled.Store(true)
			return
		case <-time.After(delay):
		}
		if text == "" {
			_, _ = io.WriteString(w, `data: {"error":{"message":"upstream overloaded"}}`+"\n\n")
			return
		}
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", text)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, &n, &cancelled
}

func scoutServer(t *testing.T, sc *config.ScoutConfig, servers ...*httptest.Server) (*Server, string) {
	t.Helper()
	primary, _ := swarmPrimary(t, false)
	cfg := config.Default()
	cfg.Primary = config.RouteConfig{Provider: "oauth-passthrough", BaseURL: primary.URL, FailoverStrategy: "subscription-limit"}
	var names []string
	for i, srv := range servers {
		rc := swarmRC(t, fmt.Sprintf("scout%d", i), srv)
		rc.Free = true
		cfg.FallbackRoutes = append(cfg.FallbackRoutes, rc)
		names = append(names, rc.Name)
	}
	lane := helpersLane(names...)
	lane.Mode = config.ModeScout
	lane.WhenExhausted = config.ExhaustedError
	cfg.Swarm.HiveWorkers = []config.HiveLaneConfig{lane}
	cfg.Swarm.ScoutDispatch = sc
	if err := cfg.ValidateSwarm(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	mpath := filepath.Join(dir, "metrics.jsonl")
	s, err := New(cfg, filepath.Join(dir, "state.json"), mpath, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	return s, mpath
}

func scoutSend(s *Server, ctx context.Context, body string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/v1/messages", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer oauth-token")
	s.ServeHTTP(rr, req)
	return rr
}

const scoutBody = `{"model":"claude-haiku-4-5","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`

func scoutWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal(what)
}

func TestScoutFirstContentWinsAndLosersAreCancelled(t *testing.T) {
	fast, _, _ := streamRoute(t, 0, "fast answer")
	slow, _, slowCancelled := streamRoute(t, 5*time.Second, "slow answer")
	s, mpath := scoutServer(t, nil, fast, slow)
	rr := scoutSend(s, context.Background(), scoutBody)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "fast answer") || strings.Contains(rr.Body.String(), "slow answer") {
		t.Fatalf("status %d body %s", rr.Code, rr.Body)
	}
	scoutWait(t, "the losing scout was not cancelled", slowCancelled.Load)
	scoutWait(t, "no scout waste in metrics", func() bool {
		b, _ := os.ReadFile(mpath)
		return strings.Contains(string(b), "scout waste") && strings.Contains(string(b), `"swarm":"scout_dispatch"`)
	})
}

func TestScoutHeadersThenErrorDoesNotWin(t *testing.T) {
	quickFail, _, _ := streamRoute(t, 0, "")
	real, _, _ := streamRoute(t, 150*time.Millisecond, "real answer")
	s, _ := scoutServer(t, nil, quickFail, real)
	rr := scoutSend(s, context.Background(), scoutBody)
	if !strings.Contains(rr.Body.String(), "real answer") {
		t.Fatalf("the route with only headers won: %d %s", rr.Code, rr.Body)
	}
}

func TestScoutSkipsBigRequests(t *testing.T) {
	a, an, _ := streamRoute(t, 0, "a")
	b, bn, _ := streamRoute(t, 0, "b")
	s, _ := scoutServer(t, &config.ScoutConfig{MaxInputTokens: 10}, a, b)
	big := strings.Replace(scoutBody, `"hi"`, `"`+strings.Repeat("word ", 50)+`"`, 1)
	if rr := scoutSend(s, context.Background(), big); rr.Code != 200 {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	if an.Load() != 1 || bn.Load() != 0 {
		t.Fatalf("calls a=%d b=%d: a big request was scouted", an.Load(), bn.Load())
	}
}

func TestScoutCancelledByClient(t *testing.T) {
	a, _, ac := streamRoute(t, 5*time.Second, "a")
	b, _, bc := streamRoute(t, 5*time.Second, "b")
	s, _ := scoutServer(t, nil, a, b)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	scoutSend(s, ctx, scoutBody)
	scoutWait(t, "scouts kept running after Claude Code cancelled", func() bool { return ac.Load() && bc.Load() })
}

func TestScoutValidation(t *testing.T) {
	base := func() config.Config {
		c := config.Default()
		c.FallbackRoutes = []config.RouteConfig{
			{Provider: "openai-compatible", BaseURL: "https://a", Model: "m", KeychainService: "claude-burst-a", Name: "free-a", Free: true},
			{Provider: "openai-compatible", BaseURL: "https://b", Model: "m", KeychainService: "claude-burst-b", Name: "paid-b"},
		}
		l := helpersLane("free-a", "paid-b")
		l.Mode = config.ModeScout
		c.Swarm.HiveWorkers = []config.HiveLaneConfig{l}
		return c
	}
	if err := base().ValidateSwarm(); err == nil || !strings.Contains(err.Error(), "free") {
		t.Fatalf("a paid route was accepted: %v", err)
	}
	c := base()
	c.Swarm.ScoutDispatch = &config.ScoutConfig{AllowPaid: true}
	if err := c.ValidateSwarm(); err != nil {
		t.Fatalf("allow_paid did not let the paid route in: %v", err)
	}
	c.Swarm.HiveWorkers[0].Routes = []string{"primary"}
	if err := c.ValidateSwarm(); err == nil {
		t.Fatal("the primary was accepted for scout_dispatch")
	}
	c = base()
	c.Swarm.ScoutDispatch = &config.ScoutConfig{AllowPaid: true, MaxParallel: 4}
	if err := c.ValidateSwarm(); err == nil {
		t.Fatal("max_parallel 4 was accepted")
	}
}
