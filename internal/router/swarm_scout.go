package router

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/andrewbakercloudscale/claude-burst/internal/config"
	"github.com/andrewbakercloudscale/claude-burst/internal/metrics"
)

// Scout Dispatch sends one request to two or three free routes at once and
// keeps the first real answer. It breaks, on purpose and only for speed,
// the rule that a request sent once is never sent again: each request runs,
// and uses free allowance, two or three times. So it is off by default,
// limited to routes marked free and to small requests, and the losers'
// input is recorded as scout waste.

const swarmScout = "scout_dispatch"

var errScoutLost = errors.New("another scout answered first")

// scoutRace is one request's race: the first scout to produce content wins.
type scoutRace struct {
	won    atomic.Int32 // 0 nobody yet; else winner's number + 1
	w      http.ResponseWriter
	cancel []context.CancelFunc
}

// scoutWriter holds one scout's reply until it is real content, then either
// becomes the client's writer (the winner) or discards everything.
type scoutWriter struct {
	race   *scoutRace
	n      int
	stream bool
	// inputTokens estimates the request's input, recorded as waste if
	// this scout loses.
	inputTokens int64
	header      http.Header
	status      int
	buf         bytes.Buffer
	won         bool
	lost        atomic.Bool
}

func (sw *scoutWriter) Header() http.Header {
	if sw.won {
		return sw.race.w.Header()
	}
	return sw.header
}

func (sw *scoutWriter) WriteHeader(code int) {
	if sw.won {
		sw.race.w.WriteHeader(code)
		return
	}
	if sw.status == 0 {
		sw.status = code
	}
}

// hasContent: a non-streamed success is content as soon as its body is
// written; a stream only once a content block appears, since its headers
// (and message_start) can come quickly and still be followed by an error.
func (sw *scoutWriter) hasContent() bool {
	if sw.status != 0 && sw.status != http.StatusOK {
		return false
	}
	if !sw.stream {
		return sw.buf.Len() > 0
	}
	b := sw.buf.Bytes()
	return bytes.Contains(b, []byte("content_block_delta")) || bytes.Contains(b, []byte("content_block_start"))
}

func (sw *scoutWriter) Write(p []byte) (int, error) {
	if sw.won {
		return sw.race.w.Write(p)
	}
	if sw.lost.Load() || sw.race.won.Load() != 0 {
		sw.lost.Store(true)
		return 0, errScoutLost
	}
	sw.buf.Write(p)
	if !sw.hasContent() || !sw.race.won.CompareAndSwap(0, int32(sw.n+1)) {
		if sw.race.won.Load() != 0 {
			sw.lost.Store(true)
			return 0, errScoutLost
		}
		return len(p), nil
	}
	// This scout won: stop the others at once, then hand over what it held.
	for i, c := range sw.race.cancel {
		if i != sw.n {
			c()
		}
	}
	sw.won = true
	dst := sw.race.w.Header()
	for k, v := range sw.header {
		dst[k] = v
	}
	status := sw.status
	if status == 0 {
		status = http.StatusOK
	}
	sw.race.w.WriteHeader(status)
	if _, err := sw.race.w.Write(sw.buf.Bytes()); err != nil {
		return 0, err
	}
	sw.buf.Reset()
	return len(p), nil
}

func (sw *scoutWriter) Flush() {
	if sw.won {
		if fl, ok := sw.race.w.(http.Flusher); ok {
			fl.Flush()
		}
	}
}

type scoutKey struct{}

// scoutWaste reports, for a scout that lost, what it is recorded as having
// used: at least its whole input, which the provider was sent.
func scoutWaste(ctx context.Context) (int64, bool) {
	sw, ok := ctx.Value(scoutKey{}).(*scoutWriter)
	if !ok || sw.race.won.Load() == 0 || sw.race.won.Load() == int32(sw.n+1) {
		return 0, false
	}
	return sw.inputTokens, true
}

// scoutDispatch races a request across the first awake routes of order.
// When the request is too big, or fewer than two routes are awake, the
// walk goes in order instead. When every scout fails, the rest of order is
// walked in order, then exhausted (or the last scout's failure is
// returned).
func (s *Server) scoutDispatch(w http.ResponseWriter, in *http.Request, body []byte, order []int, lane *hiveLane, exhausted func(http.ResponseWriter), note string) {
	rid := requestIDFrom(in.Context())
	sc := s.cfg.Swarm.ScoutDispatch
	var scouts, rest []int
	for _, i := range order {
		if len(scouts) < sc.Parallel() && s.awake(i) {
			scouts = append(scouts, i)
		} else {
			rest = append(rest, i)
		}
	}
	tooBig := len(body)/metrics.BytesPerToken > sc.InputTokenLimit()
	if tooBig || len(scouts) < 2 {
		s.logger.Printf("req=%s swarm part=%s in order (too_big=%v awake_scouts=%d)", rid, swarmScout, tooBig, len(scouts))
		s.walkInOrder(w, in, body, order, lane, exhausted, swarmScout, note)
		return
	}

	race := &scoutRace{w: w}
	ctxs := make([]context.Context, len(scouts))
	for k := range scouts {
		ctxs[k], race.cancel = withCancel(in.Context(), race.cancel)
	}
	defer func() {
		for _, c := range race.cancel {
			c()
		}
	}()
	writers := make([]*scoutWriter, len(scouts))
	stream := wantsStream(body)
	var wg sync.WaitGroup
	for k, idx := range scouts {
		writers[k] = &scoutWriter{race: race, n: k, stream: stream, header: http.Header{}, inputTokens: int64(len(body) / metrics.BytesPerToken)}
		// No exhausted path: a failing scout is rested by the walk and its
		// error is held by its writer, never shown unless every scout fails.
		wk := routeWalk{part: swarmScout, lane: lane, order: []int{idx}}
		sin := withWalk(in.WithContext(context.WithValue(ctxs[k], scoutKey{}, writers[k])), wk)
		wg.Add(1)
		go func(k, idx int) {
			defer wg.Done()
			s.forward(writers[k], sin, body, "secondary", s.fallbacks[idx], nil, false, note+"; "+wk.note(s), nil)
		}(k, idx)
	}
	names := make([]string, len(scouts))
	for k, idx := range scouts {
		names[k] = s.routeID(idx)
	}
	s.logger.Printf("req=%s swarm part=%s scouts=%v", rid, swarmScout, names)
	wg.Wait()
	if n := race.won.Load(); n != 0 {
		s.logger.Printf("req=%s swarm part=%s winner=%s", rid, swarmScout, names[n-1])
		return
	}
	if in.Context().Err() != nil {
		return // Claude Code went away: every scout was cancelled with it
	}
	s.logger.Printf("req=%s swarm part=%s every scout failed -> %d more route(s) in order", rid, swarmScout, len(rest))
	if len(rest) > 0 {
		s.walkInOrder(w, in, body, rest, lane, exhausted, swarmScout, note)
		return
	}
	if exhausted != nil {
		exhausted(w)
		return
	}
	// Return the last scout's failure as it came.
	last := writers[len(writers)-1]
	for k, v := range last.header {
		w.Header()[k] = v
	}
	status := last.status
	if status == 0 {
		status = http.StatusBadGateway
	}
	w.WriteHeader(status)
	_, _ = w.Write(last.buf.Bytes())
}

func withCancel(parent context.Context, cancels []context.CancelFunc) (context.Context, []context.CancelFunc) {
	ctx, c := context.WithCancel(parent)
	return ctx, append(cancels, c)
}

// walkInOrder walks order as in_order does.
func (s *Server) walkInOrder(w http.ResponseWriter, in *http.Request, body []byte, order []int, lane *hiveLane, exhausted func(http.ResponseWriter), part, note string) {
	pos := s.nextAwakeIn(order, 0)
	if pos < 0 {
		if exhausted != nil {
			exhausted(w)
			return
		}
		pos = 0
	}
	wk := routeWalk{part: part, lane: lane, order: order, pos: pos, exhausted: exhausted}
	s.forward(w, withWalk(in, wk), body, "secondary", s.fallbacks[order[pos]], nil, false, note+"; "+wk.note(s), nil)
}

// scoutMode reports whether mode is scout_dispatch.
func scoutMode(mode string) bool { return mode == config.ModeScout }
