package autocompact

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewbakercloudscale/claude-burst/internal/metrics"
)

const readPrice = 0.5 / 1_000_000 // USD per cached token

var now = time.Date(2026, 10, 5, 12, 0, 0, 0, time.Local)

// swapped is a compaction of session s that left `after`, replaced
// `before`, cost usd and then ran `turns` turns growing g a turn, ending
// long enough ago to be judged.
func swapped(s string, before, after int64, usd float64, turns int, g int64) metrics.CompactionRun {
	at := now.Add(-48 * time.Hour)
	return metrics.CompactionRun{Session: s, Model: "m", At: at, Last: at.Add(time.Hour), Swapped: true,
		Before: before, Start: after, End: after + int64(turns)*g, Turns: turns, CostUSD: usd}
}

func inputs(runs ...metrics.CompactionRun) Inputs {
	return Inputs{Runs: runs, Now: now,
		Resolve:   func(s string) (string, string) { return "repo-" + s[:1], "/src/repo-" + s[:1] },
		ReadPrice: func(string) float64 { return readPrice }}
}

var bounds = Bounds{Floor: 100_000, Ceiling: 300_000}

func empty() State { return State{Repos: map[string]*Repo{}} }

func TestOptimalIsWhereTheCostPerTurnIsLowest(t *testing.T) {
	const after, growth, extra = 70_000, 2_000, 400_000
	best := Optimal(after, growth, extra, 0)
	at := func(x int64) float64 { return costPerTurn(x, after, growth, readPrice, float64(extra)*readPrice) }
	for _, other := range []int64{best - 20_000, best + 20_000, 100_000, 300_000} {
		if at(other) < at(best) {
			t.Fatalf("%dk costs $%.5f a turn, less than the optimum %dk at $%.5f", other/1000, at(other), best/1000, at(best))
		}
	}
	// Dearer compactions, faster growth and failures all move it later.
	if Optimal(after, growth, 4*extra, 0) <= best || Optimal(after, 4*growth, extra, 0) <= best || Optimal(after, growth, extra, 0.5) <= best {
		t.Fatal("a dearer compaction, faster growth or failures must each raise the optimum")
	}
	if Optimal(after, 0, extra, 0) != 0 {
		t.Fatal("no growth, nothing to optimise")
	}
}

func TestTheFirstLearnedThresholdIsTheTargetAndLaterOnesMoveATenthADay(t *testing.T) {
	runs := []metrics.CompactionRun{
		swapped("a1", 400_000, 70_000, 0.40, 120, 2_000),
		swapped("a2", 400_000, 70_000, 0.40, 120, 2_000),
		swapped("a3", 400_000, 70_000, 0.40, 120, 2_000),
	}
	st := Learn(empty(), inputs(runs...), bounds, true)
	r := st.Repos["/src/repo-a"]
	if r == nil || r.Target <= bounds.Floor || r.Target >= bounds.Ceiling {
		t.Fatalf("target %+v, want one between the floor and the ceiling", r)
	}
	if r.Threshold != r.Target || r.Previous != bounds.Ceiling {
		t.Fatalf("first learned: threshold %d previous %d, want the target %d from the ceiling", r.Threshold, r.Previous, r.Target)
	}
	if r.Target%round != 0 || r.Compactions != 3 || r.AfterTokens != 70_000 || r.GrowthTurn != 2_000 {
		t.Fatalf("inputs %+v", r)
	}
	if got := st.Thresholds()["/src/repo-a"]; got != r.Target {
		t.Fatalf("thresholds %v", st.Thresholds())
	}
	// The same day again changes nothing.
	again := Learn(st, inputs(runs...), bounds, true)
	if again.Repos["/src/repo-a"].Threshold != r.Threshold {
		t.Fatal("stepped twice in one day")
	}
	// Next day the context grows four times as fast: the target jumps, the
	// threshold moves a tenth.
	fast := []metrics.CompactionRun{
		swapped("a1", 400_000, 70_000, 0.40, 120, 8_000),
		swapped("a2", 400_000, 70_000, 0.40, 120, 8_000),
		swapped("a3", 400_000, 70_000, 0.40, 120, 8_000),
	}
	in := inputs(fast...)
	in.Now = now.Add(24 * time.Hour)
	for i := range in.Runs {
		in.Runs[i].At, in.Runs[i].Last = in.Runs[i].At.Add(24*time.Hour), in.Runs[i].Last.Add(24*time.Hour)
	}
	next := Learn(st, in, bounds, true).Repos["/src/repo-a"]
	if next.Target <= r.Target {
		t.Fatalf("faster growth must raise the target: %d then %d", r.Target, next.Target)
	}
	if want := roundTo(r.Threshold + int64(float64(r.Threshold)*stepShare)); next.Threshold != want || next.Previous != r.Threshold {
		t.Fatalf("threshold %d (previous %d), want one tenth up from %d: %d", next.Threshold, next.Previous, r.Threshold, want)
	}
	// Not stepping (the fixed mode) leaves the threshold alone.
	if got := Learn(st, in, bounds, false).Repos["/src/repo-a"].Threshold; got != r.Threshold {
		t.Fatalf("stepped with the mode off: %d", got)
	}
}

func TestBoundsAndEvidence(t *testing.T) {
	// Tiny summaries and slow growth: the optimum is under the floor.
	low := []metrics.CompactionRun{
		swapped("a1", 200_000, 20_000, 0.11, 400, 100),
		swapped("a2", 200_000, 20_000, 0.11, 400, 100),
		swapped("a3", 200_000, 20_000, 0.11, 400, 100),
	}
	r := Learn(empty(), inputs(low...), bounds, true).Repos["/src/repo-a"]
	if r.Target != bounds.Floor || !strings.Contains(r.Reason, "held at 100k") {
		t.Fatalf("target %d reason %q, want the floor", r.Target, r.Reason)
	}
	// Dear compactions and fast growth: over the ceiling.
	high := []metrics.CompactionRun{
		swapped("b1", 900_000, 150_000, 6, 400, 20_000),
		swapped("b2", 900_000, 150_000, 6, 400, 20_000),
		swapped("b3", 900_000, 150_000, 6, 400, 20_000),
	}
	r = Learn(empty(), inputs(high...), bounds, true).Repos["/src/repo-b"]
	if r.Target != bounds.Ceiling || !strings.Contains(r.Reason, "fixed Compact at of 300k") {
		t.Fatalf("target %d reason %q, want the ceiling", r.Target, r.Reason)
	}
	// Two compactions are not enough to learn from.
	r = Learn(empty(), inputs(low[:2]...), bounds, true).Repos["/src/repo-a"]
	if r.Target != 0 || r.Threshold != 0 || !strings.Contains(r.Reason, "2 of the 3") {
		t.Fatalf("too little evidence: %+v", r)
	}
	// A repository that was never compacted is not listed at all.
	plain := metrics.CompactionRun{Session: "c1", Model: "m", At: now, Last: now, Start: 10_000, End: 90_000, Turns: 40}
	if st := Learn(empty(), inputs(plain), bounds, true); len(st.Repos) != 0 {
		t.Fatalf("listed %v", st.Repos)
	}
	// Bounds moved by the user apply at once, without a step.
	st := State{Repos: map[string]*Repo{"/x": {Root: "/x", Threshold: 120_000, Target: 120_000, SteppedOn: now.Format("2006-01-02")}}}
	if got := Learn(st, inputs(), Bounds{Floor: 150_000, Ceiling: 300_000}, true).Repos["/x"].Threshold; got != 150_000 {
		t.Fatalf("a raised floor left the threshold at %d", got)
	}
}

// The buffer sits on top of the cheapest size, and a reseat takes a
// threshold already in use straight to the new target the same day.
func TestTheBufferRaisesTheTargetAndAReseatAppliesItAtOnce(t *testing.T) {
	runs := []metrics.CompactionRun{
		swapped("a1", 400_000, 70_000, 0.40, 120, 2_000),
		swapped("a2", 400_000, 70_000, 0.40, 120, 2_000),
		swapped("a3", 400_000, 70_000, 0.40, 120, 2_000),
	}
	plain := Learn(empty(), inputs(runs...), bounds, true)
	base := plain.Repos["/src/repo-a"].Target
	b := bounds
	b.BufferPercent = 20
	// The same day, already stepped: the threshold stays where it was.
	same := Learn(plain, inputs(runs...), b, true).Repos["/src/repo-a"]
	if same.Target <= base || same.Threshold != base {
		t.Fatalf("target %d (was %d), threshold %d", same.Target, base, same.Threshold)
	}
	if d := same.Target - base*120/100; d < -round || d > round {
		t.Fatalf("target %d, want about a fifth over %d", same.Target, base)
	}
	if !strings.Contains(same.Reason, "plus the 20% buffer") {
		t.Fatalf("reason %q", same.Reason)
	}
	plain.Reseat()
	if got := Learn(plain, inputs(runs...), b, true).Repos["/src/repo-a"]; got.Threshold != got.Target || got.Target != same.Target {
		t.Fatalf("after a reseat: threshold %d target %d", got.Threshold, got.Target)
	}
}

// A failure is a compaction that lost money, and that alone.
func TestFailuresAreCompactionsThatLostMoney(t *testing.T) {
	// Each saves (400k-70k) * $0.5/M = $0.165 a turn against $0.40.
	paid := swapped("a1", 400_000, 70_000, 0.40, 120, 2_000)  // saved $19.80
	lost := swapped("a2", 400_000, 70_000, 0.40, 2, 2_000)    // saved $0.33
	running := swapped("a3", 400_000, 70_000, 0.40, 1, 2_000) // still going: not judged
	running.Last = now.Add(-time.Minute)
	in := inputs(paid, paid, lost, running)
	in.Failed = []metrics.SummaryFailure{
		{Session: "a4", At: now, USD: 0.20, Note: "compaction summary incomplete: the stream broke off"},
		{Session: "a5", At: now, USD: 0, Note: "compaction summary failed: dial"}, // never billed: nothing lost
	}
	in.Outcomes = []Outcome{{Time: now, Session: "a6", Kind: OutcomeUnused}, {Time: now, Session: "a7", Kind: OutcomeEnded}}
	f := Learn(empty(), in, bounds, true).Repos["/src/repo-a"].Failures
	if f.Unpaid != 1 || f.SummaryFailed != 1 || f.Unused != 1 || f.Ended != 1 {
		t.Fatalf("failures %+v", f)
	}
	// Four swapped, one summary paid for and failed, one never used.
	if f.Attempts != 6 || f.Count() != 3 || f.Rate != 0.5 {
		t.Fatalf("%d of %d, rate %v", f.Count(), f.Attempts, f.Rate)
	}
	// $0.40 less the $0.33 it saved, and the $0.20 failed call.
	if d := f.LostUSD - (0.40 - 0.33 + 0.20); d > 1e-9 || d < -1e-9 {
		t.Fatalf("lost $%.4f", f.LostUSD)
	}
}

func TestMostCompactionsLosingMoneyGoesBackToTheFixedCompactAt(t *testing.T) {
	lost := swapped("a1", 400_000, 70_000, 0.40, 2, 2_000)
	grow := metrics.CompactionRun{Session: "a9", Model: "m", At: now.Add(-72 * time.Hour), Last: now.Add(-71 * time.Hour), Start: 20_000, End: 220_000, Turns: 100}
	r := Learn(empty(), inputs(lost, lost, lost, lost, grow), bounds, true).Repos["/src/repo-a"]
	if r.Failures.Unpaid != 4 || r.Target != bounds.Ceiling || !strings.Contains(r.Reason, "4 of 4 compactions lost money") {
		t.Fatalf("%+v", r)
	}
	// Failures short of that still raise the target.
	ok := swapped("b1", 400_000, 70_000, 0.40, 120, 2_000)
	clean := Learn(empty(), inputs(ok, ok, ok, ok), bounds, true).Repos["/src/repo-b"]
	in := inputs(ok, ok, ok, ok)
	in.Outcomes = []Outcome{{Time: now, Session: "b7", Kind: OutcomeUnused}, {Time: now, Session: "b8", Kind: OutcomeUnused}}
	some := Learn(empty(), in, bounds, true).Repos["/src/repo-b"]
	if some.Target <= clean.Target {
		t.Fatalf("two unused summaries of six must raise the target: %d then %d", clean.Target, some.Target)
	}
}

func TestSessionsThatEndBeforeACompactionPaysGoBackToTheFixedCompactAt(t *testing.T) {
	// Each run paid, but only just: far short of twice the payback.
	short := swapped("a1", 150_000, 70_000, 0.40, 10, 2_000)
	grow := metrics.CompactionRun{Session: "a9", Model: "m", At: now.Add(-72 * time.Hour), Last: now.Add(-71 * time.Hour), Start: 20_000, End: 220_000, Turns: 100}
	r := Learn(empty(), inputs(short, short, short, grow), bounds, true).Repos["/src/repo-a"]
	if r.Target != bounds.Ceiling || !strings.Contains(r.Reason, "sessions go on 10 turns") {
		t.Fatalf("%+v", r)
	}
}

// The target is the latest size a turn can afford, not the cheapest: far
// fewer compactions for a little more a turn (slackShare) at most.
func TestTheTargetIsTheLatestSizeWithinTheSlack(t *testing.T) {
	const after, growth, extraUSD = 70_000, 2_000, 0.30
	cheapest := Optimal(after, growth, int64(extraUSD/readPrice), 0)
	late := Latest(cheapest, after, growth, readPrice, extraUSD)
	limit := costPerTurn(cheapest, after, growth, readPrice, extraUSD) * (1 + slackShare)
	if late <= cheapest || costPerTurn(late, after, growth, readPrice, extraUSD) > limit || costPerTurn(late+round, after, growth, readPrice, extraUSD) <= limit {
		t.Fatalf("cheapest %d, late %d", cheapest, late)
	}
	// A cycle at the late size is at least half as long again.
	if float64(late-after) < 1.5*float64(cheapest-after) {
		t.Fatalf("cheapest %d, late %d: not much later", cheapest, late)
	}
	ok := swapped("a1", 250_000, after, 0.40, 120, growth)
	r := Learn(empty(), inputs(ok, ok, ok), bounds, true).Repos["/src/repo-a"]
	if r.Target <= roundTo(Optimal(r.AfterTokens, r.GrowthTurn, 0, 0)) || !strings.Contains(r.Reason, fmt.Sprintf("as late as costs no more than %d%% more a turn", int(slackShare*100))) {
		t.Fatalf("%+v", r)
	}
}

// A compaction whose turns saved more than it cost still lost money when
// the conversation then went back to its full history and wrote all of it
// to the cache again.
func TestGoingBackToTheFullHistoryIsCountedAgainstACompaction(t *testing.T) {
	ok := swapped("a1", 250_000, 70_000, 0.40, 120, 2_000)
	back := ok
	back.BackUSD = 16.70
	r := Learn(empty(), inputs(ok, ok, back), bounds, true).Repos["/src/repo-a"]
	saved := readPrice * float64(250_000-70_000) * 120
	if saved <= 0.40 || saved >= 0.40+16.70 {
		t.Fatalf("the test's own figures: saved %.2f", saved)
	}
	if r.Failures.Unpaid != 1 || math.Abs(r.Failures.LostUSD-(0.40+16.70-saved)) > 0.001 {
		t.Fatalf("%+v", r.Failures)
	}
}

func TestStateAndOutcomesSurviveTheFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "learned.json")
	if st := Load(p); st.Repos == nil || len(st.Repos) != 0 {
		t.Fatalf("no file: %+v", st)
	}
	want := State{Repos: map[string]*Repo{"/x": {Root: "/x", Name: "x", Threshold: 150_000, Target: 140_000, Reason: "r"}}}
	if err := Save(p, want); err != nil {
		t.Fatal(err)
	}
	if got := Load(p).Repos["/x"]; got == nil || got.Threshold != 150_000 || got.Reason != "r" {
		t.Fatalf("read back %+v", got)
	}
	log := filepath.Join(dir, "outcomes.jsonl")
	if AppendOutcome("", Outcome{Session: "s"}) != nil || len(ReadOutcomes("", now)) != 0 {
		t.Fatal("no path must be no log")
	}
	for _, o := range []Outcome{{Time: now.Add(-time.Hour), Session: "old", Kind: OutcomeUnused}, {Time: now.Add(time.Hour), Session: "new", Kind: OutcomeEnded}} {
		if err := AppendOutcome(log, o); err != nil {
			t.Fatal(err)
		}
	}
	got := ReadOutcomes(log, now)
	if len(got) != 1 || got[0].Session != "new" || got[0].Kind != OutcomeEnded {
		t.Fatalf("outcomes since now: %+v", got)
	}
}

// One loss among compactions that paid is a failure rate, not an alarm: the
// threshold stays where the day's step left it. Two in a row are a size
// that is wrong now: a tenth more, once, at once. A compaction that pays
// ends the streak.
func TestOnlyAStreakOfLossesRaisesTheThresholdAtOnce(t *testing.T) {
	at := func(r metrics.CompactionRun, hoursAgo int) metrics.CompactionRun {
		r.At = now.Add(-time.Duration(hoursAgo) * time.Hour)
		r.Last = r.At.Add(time.Hour)
		return r
	}
	paid := swapped("a1", 400_000, 70_000, 0.40, 120, 2_000)
	lost := swapped("a4", 400_000, 70_000, 0.40, 2, 2_000) // 2 turns: it did not save what it cost
	good := []metrics.CompactionRun{at(paid, 90), at(paid, 80), at(paid, 70)}
	wide := Bounds{Floor: 100_000, Ceiling: 600_000}
	st := Learn(empty(), inputs(good...), wide, true)
	before := st.Repos["/src/repo-a"].Threshold
	if before <= 0 || before >= wide.Ceiling {
		t.Fatalf("want a learned threshold below the ceiling, got %d", before)
	}

	one := append(append([]metrics.CompactionRun(nil), good...), at(lost, 60))
	r := Learn(st, inputs(one...), wide, false).Repos["/src/repo-a"]
	if r.Failures.Unpaid != 1 || r.Failures.Streak != 1 {
		t.Fatalf("want 1 loss, a streak of 1, got %+v", r.Failures)
	}
	if r.Threshold != before || strings.Contains(r.Reason, "lost money") {
		t.Fatalf("one loss must not move the threshold at once: %d then %d (%s)", before, r.Threshold, r.Reason)
	}
	// The failure rate alone moves the target, and by far less than a tenth.
	if clean := st.Repos["/src/repo-a"].Target; r.Target < clean || r.Target >= clean*110/100 {
		t.Fatalf("one loss of four: target %d then %d", clean, r.Target)
	}

	two := append(append([]metrics.CompactionRun(nil), one...), at(lost, 50))
	r = Learn(st, inputs(two...), wide, false).Repos["/src/repo-a"]
	if r.Failures.Streak != 2 || r.Threshold <= before || r.Threshold != r.Target || r.Previous != before {
		t.Fatalf("two in a row: want the threshold up at once from %d, got threshold %d target %d previous %d (%+v)", before, r.Threshold, r.Target, r.Previous, r.Failures)
	}
	if !strings.Contains(r.Reason, "plus 10% because the last 2 compactions lost money") {
		t.Fatalf("the reason must say so: %s", r.Reason)
	}
	twoTarget := r.Target

	// A third loss adds no second tenth: only what the failure rate says.
	three := append(append([]metrics.CompactionRun(nil), two...), at(lost, 40))
	r = Learn(st, inputs(three...), wide, false).Repos["/src/repo-a"]
	if r.Failures.Streak != 3 || r.Target >= twoTarget*110/100 {
		t.Fatalf("a longer streak must not add a tenth each time: %d then %d", twoTarget, r.Target)
	}

	// A compaction that pays ends the streak: no tenth, nothing at once.
	ended := append(append([]metrics.CompactionRun(nil), two...), at(paid, 40))
	r = Learn(st, inputs(ended...), wide, false).Repos["/src/repo-a"]
	if r.Failures.Streak != 0 || r.Failures.Unpaid != 2 || r.Threshold != before || strings.Contains(r.Reason, "lost money") {
		t.Fatalf("after one that paid: %+v threshold %d (%s)", r.Failures, r.Threshold, r.Reason)
	}
}

// replay is a repository's requests replayed at each size: usd by size in
// thousands, every size having compacted 5 times.
func replay(requests int, actual float64, usd map[int64]float64) metrics.StrategyRepo {
	m := metrics.StrategyRepo{}
	m.Requests, m.Actual.USD = requests, actual
	for at := int64(100); at <= 500; at += 25 {
		z := metrics.StrategySize{At: at * 1000}
		z.USD, z.Compactions = usd[at], 5
		if z.USD == 0 {
			z.USD = 1000
		}
		m.Sizes = append(m.Sizes, z)
	}
	return m
}

// A repository with requests enough takes its size from their replay: the
// latest size within the slack of the cheapest, with no buffer on top,
// whatever the formula says, at once and again whenever it moves. It needs
// no compaction of its own to learn from.
func TestAReplayedSizeIsTakenAtOnceAndBeatsTheFormula(t *testing.T) {
	b := Bounds{Floor: 100_000, Ceiling: 500_000, Start: 300_000, BufferPercent: 20}
	in := inputs(metrics.CompactionRun{Session: "a1", Model: "m", At: now.Add(-48 * time.Hour), Last: now.Add(-47 * time.Hour), Start: 50_000, End: 90_000, Turns: 20})
	// Cheapest at 150k; 175k and 200k are within 5% of it, 225k is not.
	in.Measured = map[string]metrics.StrategyRepo{"/src/repo-a": replay(1000, 140, map[int64]float64{125: 110, 150: 100, 175: 103, 200: 104.9, 225: 106, 300: 120})}
	st := Learn(empty(), in, b, true)
	r := st.Repos["/src/repo-a"]
	if r == nil || r.Target != 200_000 || r.Threshold != 200_000 || r.Previous != 300_000 {
		t.Fatalf("%+v, want 200k at once from the starting size", r)
	}
	if m := r.Measured; m == nil || m.CheapestAt != 150_000 || m.LatestAt != 200_000 || m.ActualUSD != 140 || m.Requests != 1000 {
		t.Fatalf("measured %+v", r.Measured)
	}
	if !strings.Contains(r.Reason, "cheapest at 150k ($100.00), as late as costs no more than 5% more: 200k ($104.90)") || strings.Contains(r.Reason, "buffer") {
		t.Fatalf("reason %q", r.Reason)
	}
	// The same day the replay moves by more than a tenth: so does the size.
	in.Measured["/src/repo-a"] = replay(1000, 140, map[int64]float64{125: 100, 150: 120})
	if r = Learn(st, in, b, true).Repos["/src/repo-a"]; r.Threshold != 125_000 || r.Previous != 200_000 {
		t.Fatalf("threshold %d previous %d, want 125k from 200k", r.Threshold, r.Previous)
	}
	// Not stepping (the intelligent mode is off) leaves the threshold be.
	if r = Learn(st, in, b, false).Repos["/src/repo-a"]; r.Threshold != 200_000 || r.Target != 125_000 {
		t.Fatalf("no step: threshold %d target %d", r.Threshold, r.Target)
	}
	// Too few requests, or a cheapest size that hardly compacted: nothing
	// is taken from the replay and the repository is not listed.
	few := replay(minMeasuredRequests-1, 140, map[int64]float64{150: 100})
	rare := replay(1000, 140, map[int64]float64{150: 100})
	for i := range rare.Sizes {
		rare.Sizes[i].Compactions = MinCompactions - 1
	}
	for name, m := range map[string]metrics.StrategyRepo{"few requests": few, "few compactions": rare} {
		in.Measured["/src/repo-a"] = m
		if got := Learn(empty(), in, b, true).Repos["/src/repo-a"]; got != nil {
			t.Fatalf("%s: %+v, want nothing learned", name, got)
		}
	}
}

// The bounds hold a replayed size as they hold a modelled one, and the
// guards against compactions that lose money still apply.
func TestAReplayedSizeStaysInsideTheBoundsAndTheGuards(t *testing.T) {
	b := Bounds{Floor: 150_000, Ceiling: 250_000, Start: 200_000}
	in := inputs(metrics.CompactionRun{Session: "a1", Model: "m", At: now.Add(-48 * time.Hour), Last: now.Add(-47 * time.Hour), Start: 50_000, End: 90_000, Turns: 20})
	// Cheapest of all at 100k and nearly as cheap at 400k: both outside.
	in.Measured = map[string]metrics.StrategyRepo{"/src/repo-a": replay(1000, 140, map[int64]float64{100: 50, 175: 100, 200: 104, 400: 51})}
	r := Learn(empty(), in, b, true).Repos["/src/repo-a"]
	if r == nil || r.Measured.CheapestAt != 175_000 || r.Threshold != 200_000 {
		t.Fatalf("%+v, want the cheapest inside the bounds (175k) and the latest within its slack (200k)", r)
	}
	// Most compactions losing money, and more than the replayed size saves
	// over the ceiling ($1 here): back to the ceiling all the same.
	var runs []metrics.CompactionRun
	for i := 0; i < 4; i++ {
		runs = append(runs, swapped(fmt.Sprintf("a%d", i), 200_000, 90_000, 0.50, 3, 1_000))
	}
	in2 := inputs(runs...)
	in2.Measured = map[string]metrics.StrategyRepo{"/src/repo-a": replay(1000, 140, map[int64]float64{100: 50, 175: 100, 200: 104, 250: 105, 400: 51})}
	if r = Learn(empty(), in2, b, true).Repos["/src/repo-a"]; r.Target != b.Ceiling || !strings.Contains(r.Reason, "lost money") {
		t.Fatalf("target %d (%s), want the ceiling", r.Target, r.Reason)
	}
	// The same losses beside a size that saves far more than they cost
	// stay on the replay's size, a tenth up for the streak of losses.
	in2.Measured = in.Measured
	if r = Learn(empty(), in2, b, true).Repos["/src/repo-a"]; r.Target != 220_000 || !strings.Contains(r.Reason, "so it stays") {
		t.Fatalf("target %d (%s), want the replay's 200k and a tenth", r.Target, r.Reason)
	}
}

// A compaction's cost beyond reading the history is pooled in tokens, so
// a repository whose latest run was on a cheaper model is not priced as if
// every compaction had been: on 16 Oct 2026 a Haiku run last quadrupled
// claude-burst's payback and sent it from 175k to 500k.
func TestTheLatestRunsModelDoesNotRepriceTheOthers(t *testing.T) {
	cheap := func(string) float64 { return readPrice }
	priced := func(last string) Inputs {
		var runs []metrics.CompactionRun
		for i := 0; i < 4; i++ {
			runs = append(runs, swapped(fmt.Sprintf("a%d", i), 300_000, 70_000, 0.40, 40, 2_000))
		}
		h := swapped("a9", 300_000, 70_000, 0.10, 40, 2_000)
		h.Model, h.Last = last, h.Last.Add(time.Minute)
		in := inputs(append(runs, h)...)
		in.ReadPrice = func(m string) float64 {
			if m == "haiku" {
				return readPrice / 4
			}
			return cheap(m)
		}
		return in
	}
	same := Learn(empty(), priced("m"), bounds, true).Repos["/src/repo-a"]
	haiku := Learn(empty(), priced("haiku"), bounds, true).Repos["/src/repo-a"]
	if haiku.PaybackTurn != same.PaybackTurn || haiku.Target != same.Target {
		t.Fatalf("latest on a cheaper model: payback %d target %d, want %d and %d as with the same model", haiku.PaybackTurn, haiku.Target, same.PaybackTurn, same.Target)
	}
}

// A replayed size is not sent back to the fixed Compact at because
// sessions end soon after a compaction: the replay charged every size for
// the turns its sessions really ran.
func TestAReplayedSizeIsNotOverruledByThePaybackGuard(t *testing.T) {
	b := Bounds{Floor: 100_000, Ceiling: 500_000, Start: 300_000}
	short := swapped("a1", 150_000, 70_000, 0.40, 10, 2_000)
	grow := metrics.CompactionRun{Session: "a9", Model: "m", At: now.Add(-72 * time.Hour), Last: now.Add(-71 * time.Hour), Start: 20_000, End: 220_000, Turns: 100}
	in := inputs(short, short, short, grow)
	if r := Learn(empty(), in, b, true).Repos["/src/repo-a"]; r.Target != b.Ceiling {
		t.Fatalf("formula: target %d, want the guard to send it to the ceiling", r.Target)
	}
	in.Measured = map[string]metrics.StrategyRepo{"/src/repo-a": replay(1000, 140, map[int64]float64{150: 100, 175: 103, 500: 160})}
	if r := Learn(empty(), in, b, true).Repos["/src/repo-a"]; r.Target != 175_000 || strings.Contains(r.Reason, "back to the fixed") {
		t.Fatalf("replayed: target %d (%s), want the replay's 175k", r.Target, r.Reason)
	}
}

// The replay is checked against the bill, and a size whose replayed cost
// is closer to the cheapest than the replay's measured error stays: the
// replay cannot tell them apart. With the replay close to the bill, the
// same difference moves the size as before.
func TestASizeStaysWhileTheReplayCannotTellItFromTheCheapest(t *testing.T) {
	b := Bounds{Floor: 100_000, Ceiling: 500_000, Start: 300_000}
	in := inputs(metrics.CompactionRun{Session: "a1", Model: "m", At: now.Add(-48 * time.Hour), Last: now.Add(-47 * time.Hour), Start: 50_000, End: 90_000, Turns: 20})
	// The repository is on 125k, 8% above the cheapest at 150k.
	prior := State{Repos: map[string]*Repo{"/src/repo-a": {Root: "/src/repo-a", Threshold: 125_000}}}
	measured := func(planned, billed float64) map[string]metrics.StrategyRepo {
		m := replay(1000, 140, map[int64]float64{125: 108, 150: 100, 175: 103, 250: 108})
		m.Track = &metrics.StrategyTrack{Planned: metrics.StrategyCost{USD: planned}}
		m.Track.Requests, m.Track.Actual.USD = 1000, billed
		return map[string]metrics.StrategyRepo{"/src/repo-a": m}
	}
	// The bill 12% over the replay: 8% is inside its error, 250k stays.
	in.Measured = measured(100, 112)
	r := Learn(prior, in, b, true).Repos["/src/repo-a"]
	if r.Threshold != 125_000 || r.Measured.Error < 0.119 || r.Measured.Error > 0.121 || r.Measured.PlannedUSD != 100 || r.Measured.BilledUSD != 112 {
		t.Fatalf("threshold %d measured %+v, want 125k kept on a 12%% error", r.Threshold, r.Measured)
	}
	if !strings.Contains(r.Reason, "predicted $100.00 for the sizes in force and the bill was $112.00 (12% apart), so 125k stays") {
		t.Fatalf("reason %q", r.Reason)
	}
	// The bill 2% over: the replay is trusted, and the size moves to the
	// latest within the slack of the cheapest.
	in.Measured = measured(100, 102)
	if r = Learn(prior, in, b, true).Repos["/src/repo-a"]; r.Threshold != 175_000 {
		t.Fatalf("threshold %d, want 175k on a 2%% error", r.Threshold)
	}
	// Too little on record to check: as before, it moves.
	in.Measured = measured(100, 112)
	in.Measured["/src/repo-a"].Track.Requests = minMeasuredRequests - 1
	if r = Learn(prior, in, b, true).Repos["/src/repo-a"]; r.Threshold != 175_000 || r.Measured.Error != 0 {
		t.Fatalf("threshold %d error %v, want 175k with nothing checked", r.Threshold, r.Measured.Error)
	}
	// A size later than the latest one the replay allows is never held,
	// however large the error: the same 8% above the cheapest, at 250k.
	in.Measured = measured(100, 112)
	later := State{Repos: map[string]*Repo{"/src/repo-a": {Root: "/src/repo-a", Threshold: 250_000}}}
	if r = Learn(later, in, b, true).Repos["/src/repo-a"]; r.Threshold != 175_000 || strings.Contains(r.Reason, "stays") {
		t.Fatalf("threshold %d (%s), want 175k: 250k is past the latest size", r.Threshold, r.Reason)
	}
	// An error past the cap does not hold a size far from the cheapest.
	m := measured(100, 160)
	m["/src/repo-a"].Sizes[1].USD = 125 // 125k, 25% above the cheapest
	in.Measured = m
	if r = Learn(prior, in, b, true).Repos["/src/repo-a"]; r.Threshold != 175_000 {
		t.Fatalf("threshold %d, want 175k: a 60%% error is capped at %v", r.Threshold, maxReplayError)
	}
}
