package budget

import (
	"reflect"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

func TestPointsAreTheStandardBudgetsUpToTheCapAndNeverAbove(t *testing.T) {
	for _, c := range []struct {
		cap  int
		want []int
	}{
		{0, nil},
		{512, []int{512}},
		{1024, []int{1024}},
		{1500, []int{1024, 1500}},
		{4096, []int{1024, 2048, 4096}},
		{16384, []int{1024, 2048, 4096, 8192, 16384}},
		{65536, []int{1024, 2048, 4096, 8192, 16384, 32768, 65536}},
	} {
		got := Points(c.cap)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("Points(%d) = %v, want %v", c.cap, got, c.want)
		}
		for _, b := range got {
			if b > c.cap {
				t.Errorf("Points(%d) holds %d, above the cap", c.cap, b)
			}
		}
	}
}

func TestLabel(t *testing.T) {
	for b, want := range map[int]string{1024: "1k", 4096: "4k", 32768: "32k", 65536: "64k", 1500: "1,500", 700: "700", 100000: "100,000"} {
		if got := Label(b); got != want {
			t.Errorf("Label(%d) = %q, want %q", b, got, want)
		}
	}
}

// An item counts at a budget when it is correct, was not cut by the cap, and
// is no longer than the budget. A cut item never counts, whatever its length.
func TestWithin(t *testing.T) {
	const cap = 4096
	for _, c := range []struct {
		name string
		it   Item
		b    int
		want bool
	}{
		{"correct and short", Item{Correct: true, Tokens: 800}, 1024, true},
		{"correct and exactly the budget", Item{Correct: true, Tokens: 1024}, 1024, true},
		{"correct and one token over", Item{Correct: true, Tokens: 1025}, 1024, false},
		{"wrong and short", Item{Tokens: 100}, 4096, false},
		{"cut by the cap is never right", Item{Correct: true, Capped: true, Tokens: 4096}, 4096, false},
		{"unknown length is not placed below the cap", Item{Correct: true}, 2048, false},
		{"unknown length counts at the cap", Item{Correct: true}, cap, true},
		// A timed-out item has no length, which counts at the cap for a
		// correct one: the flag, not the missing length, keeps it out.
		{"timed out is in no budget, the cap included", Item{Correct: true, TimedOut: true}, cap, false},
		{"timed out is in no budget, the largest included", Item{Correct: true, TimedOut: true}, 1 << 20, false},
		// ttfix, 2026-12-07: at the run's own cap the curve is the headline,
		// whatever completion_tokens says. A server can report more than the cap
		// on a reply it ended with finish=stop (a count that includes the
		// template's tokens, or a draft's); the headline scored that item right,
		// so the last point must too. Below the cap the length still decides.
		{"over-reported length counts at the cap", Item{Correct: true, Tokens: cap + 900}, cap, true},
		{"over-reported length counts above the cap", Item{Correct: true, Tokens: cap + 900}, cap + 1000, true},
		{"over-reported length is over any smaller budget", Item{Correct: true, Tokens: cap + 900}, 2048, false},
		{"over-reported but cut is never right", Item{Correct: true, Capped: true, Tokens: cap + 900}, cap, false},
	} {
		if got := c.it.Within(c.b, cap); got != c.want {
			t.Errorf("%s: Within(%d) = %v, want %v", c.name, c.b, got, c.want)
		}
	}
}

func items(correct, wrong int, tokens ...int) []Item {
	var out []Item
	for i := 0; i < correct; i++ {
		out = append(out, Item{Correct: true, Tokens: tokens[i%len(tokens)]})
	}
	for i := 0; i < wrong; i++ {
		out = append(out, Item{Tokens: 50})
	}
	return out
}

func TestBuildCurve(t *testing.T) {
	its := []Item{
		{Correct: true, Tokens: 300},
		{Correct: true, Tokens: 900},
		{Correct: true, Tokens: 2000},
		{Correct: true, Tokens: 3500},
		{Tokens: 400},
		{Capped: true, Tokens: 4096},
	}
	c := Build(its, 4096)
	if c.N != 6 || c.Cap != 4096 || c.Unknown != 0 {
		t.Fatalf("curve %+v", c)
	}
	want := []Point{{1024, 2}, {2048, 3}, {4096, 4}}
	if !reflect.DeepEqual(c.Points, want) {
		t.Errorf("points %v, want %v", c.Points, want)
	}
	// the last point is the run's own cap: it equals the headline's correct count
	if last := c.Points[len(c.Points)-1]; last.Budget != 4096 || last.Correct != 4 {
		t.Errorf("last point %+v is not the headline (4 correct)", last)
	}
	// a curve never goes down as the budget grows
	for i := 1; i < len(c.Points); i++ {
		if c.Points[i].Correct < c.Points[i-1].Correct {
			t.Errorf("curve falls at %d: %v", c.Points[i].Budget, c.Points)
		}
	}
	// 6 usage figures: 300 400 900 2000 3500 4096; median is the mean of 900 and 2000
	if c.P50 != 1450 || c.P90 != 4096 {
		t.Errorf("p50 %v p90 %v, want 1450 and 4096", c.P50, c.P90)
	}
}

// A timed-out item (2026-12-07) is in N, in no point, and not one whose usage
// was missing: the headline is over every item, the timed-out one included.
func TestBuildKeepsATimedOutItemInNAndInNoPoint(t *testing.T) {
	its := []Item{
		{Correct: true, Tokens: 300},
		{Correct: true, Tokens: 1500},
		{Tokens: 400},
		{TimedOut: true},
		{TimedOut: true},
	}
	c := Build(its, 2048)
	if c.N != 5 || c.TimedOut != 2 || c.Unknown != 0 {
		t.Fatalf("curve %+v: n 5, 2 timed out, none unknown", c)
	}
	want := []Point{{1024, 1}, {2048, 2}}
	if !reflect.DeepEqual(c.Points, want) {
		t.Errorf("points %v, want %v", c.Points, want)
	}
	if c.P50 != 400 || c.P90 != 1500 {
		t.Errorf("percentiles are over the three reported lengths: %v %v", c.P50, c.P90)
	}
	m := c.Metrics()
	m[MetricTimedOut] = 2 // the row's count is the sum of the records' flags (eval.suiteCost)
	back, ok := FromMetrics(m, 5)
	if !ok || back.TimedOut != 2 {
		t.Errorf("round trip %+v %v", back, ok)
	}
}

func TestBuildCountsUnknownLengthsAtTheCapOnly(t *testing.T) {
	its := []Item{{Correct: true, Tokens: 200}, {Correct: true}, {Correct: true}, {}}
	c := Build(its, 2048)
	if c.Unknown != 3 {
		t.Errorf("unknown %d, want 3", c.Unknown)
	}
	if got, _ := c.At(1024); got != 1 {
		t.Errorf("at 1k = %d, want only the item with a length", got)
	}
	if got, _ := c.At(2048); got != 3 {
		t.Errorf("at the cap = %d, want the headline's 3", got)
	}
	if c.P50 != 200 || c.P90 != 200 {
		t.Errorf("percentiles over the one reported length: %v %v", c.P50, c.P90)
	}
}

func TestPercentile(t *testing.T) {
	ten := []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	if got := Percentile(ten, 90); got != 90 {
		t.Errorf("p90 of ten = %v, nearest rank 9 is 90", got)
	}
	if got := Percentile(ten, 50); got != 55 {
		t.Errorf("median of ten = %v, want 55", got)
	}
	if got := Percentile([]float64{7}, 90); got != 7 {
		t.Errorf("p90 of one = %v", got)
	}
	if got := Percentile(nil, 90); got != 0 {
		t.Errorf("no item is unknown (0), got %v", got)
	}
	// the input is not reordered
	in := []float64{3, 1, 2}
	Percentile(in, 90)
	if !reflect.DeepEqual(in, []float64{3, 1, 2}) {
		t.Errorf("Percentile sorted its input: %v", in)
	}
}

func TestMetricsRoundTrip(t *testing.T) {
	c := Build(items(3, 2, 300, 1500, 3000), 4096)
	m := c.Metrics()
	m["median_output_tokens"] = c.P50
	back, ok := FromMetrics(m, c.N)
	if !ok {
		t.Fatalf("no curve back from %v", m)
	}
	if !reflect.DeepEqual(back.Points, c.Points) || back.Cap != c.Cap || back.P90 != c.P90 || back.N != c.N {
		t.Errorf("round trip lost figures:\n got %+v\nwant %+v", back, c)
	}
	if _, ok := FromMetrics(map[string]float64{"cap_hits": 3}, 60); ok {
		t.Error("a row with no curve metrics has no curve")
	}
}

func TestJudgeThresholds(t *testing.T) {
	for _, c := range []struct {
		name          string
		capped, n, cp int
		thinking      string
		over, floor   bool
	}{
		{"exactly 5 % is bound", 3, 60, 16384, "default", true, false},
		{"just under 5 % is not", 2, 60, 16384, "default", false, false},
		{"no cut item, big cap", 0, 60, 16384, "default", false, false},
		{"cap below the floor with no cut item is still bound", 0, 60, 1024, "default", false, true},
		{"cap at the floor is not below it", 0, 60, 4096, "default", false, false},
		{"thinking off with a small cap and no cut is not bound", 0, 60, 16, "off", false, false},
		{"thinking off with cut items is bound by them", 10, 60, 16, "off", true, false},
		{"no item answered is no verdict", 0, 0, 1024, "default", false, false},
		{"unknown cap is no floor", 0, 60, 0, "default", false, false},
	} {
		b := Judge(c.capped, c.n, c.cp, c.thinking)
		if b.Over != c.over || b.Floor != c.floor || b.Is() != (c.over || c.floor) {
			t.Errorf("%s: %+v, want over %v floor %v", c.name, b, c.over, c.floor)
		}
	}
}

func TestLine(t *testing.T) {
	if got, want := Judge(29, 60, 1024, "default").Line(),
		"cap-bound: 29 of 60 items hit the cap (max_tokens 1024), and the cap is below the 4096-token floor"; got != want {
		t.Errorf("line %q, want %q", got, want)
	}
	if got, want := Judge(8, 45, 4096, "default").Line(), "cap-bound: 8 of 45 items hit the cap (max_tokens 4096)"; got != want {
		t.Errorf("line %q, want %q", got, want)
	}
	if got, want := Judge(8, 45, 0, "default").Line(), "cap-bound: 8 of 45 items hit the cap (max_tokens ?)"; got != want {
		t.Errorf("an unknown cap prints ?: %q, want %q", got, want)
	}
}

func TestAccuracyRowsAndOfRow(t *testing.T) {
	e := &tape.EvalSummary{Thinking: "default", MaxTokens: 1024}
	row := tape.EvalSuiteSummary{Suite: "kmmlu", N: 60, Metrics: map[string]float64{"cap_hits": 29}}
	if b := OfRow(row, e); !b.Is() || b.Cap != 1024 || b.Capped != 29 || b.N != 60 {
		t.Errorf("kmmlu row %+v", b)
	}
	for _, r := range []tape.EvalSuiteSummary{
		{Suite: "kogen", Variant: "stay", N: 45, Metrics: map[string]float64{"cap_hits": 30}},
		{Suite: "agent", N: 30, Metrics: map[string]float64{"cap_hits": 30}},
		{Suite: "kmmlu", N: 30, Agent: &tape.AgentSuiteSummary{}, Metrics: map[string]float64{"cap_hits": 30}},
	} {
		if OfRow(r, e).Is() || Accuracy(r) {
			t.Errorf("%s/%s is not an accuracy row the cap acts on", r.Suite, r.Variant)
		}
	}
	// a tape that recorded no cap reads it from the curve it was read at
	old := tape.EvalSuiteSummary{Suite: "kmmlu", N: 60, Metrics: map[string]float64{"cap_hits": 0, MetricCurveCap: 16}}
	if got := RowCap(old, &tape.EvalSummary{}); got != 16 {
		t.Errorf("RowCap = %d, want the curve's 16", got)
	}
}

// The last point of a curve is the headline whatever the tokens say (ttfix,
// 2026-12-07): the headline counts every correct item that was not cut.
func TestTheLastPointIsTheHeadlineWhateverTheTokensSay(t *testing.T) {
	its := []Item{
		{Correct: true, Tokens: 300},
		{Correct: true, Tokens: 4096 + 700}, // finish=stop with a count over the cap
		{Correct: true},                     // no usage
		{Tokens: 400},
		{Capped: true, Tokens: 4096},
	}
	c := Build(its, 4096)
	if last := c.Points[len(c.Points)-1]; last.Budget != 4096 || last.Correct != 3 {
		t.Errorf("last point %+v, the headline is 3 correct", last)
	}
}

// An item is placed at a budget when its standing there is known: a correct,
// finished item of unknown length under its run's cap is the one that is not.
func TestPlaced(t *testing.T) {
	const cap = 4096
	for _, c := range []struct {
		name string
		it   Item
		b    int
		want bool
	}{
		{"known length", Item{Correct: true, Tokens: 800}, 1024, true},
		{"unknown length, correct, under the cap: not placed", Item{Correct: true}, 1024, false},
		{"unknown length, correct, at the cap: it finished, so it is within", Item{Correct: true}, cap, true},
		{"unknown length, wrong: wrong at any budget", Item{}, 1024, true},
		{"unknown length, cut: wrong at any budget", Item{Capped: true, Correct: true}, 1024, true},
		{"timed out: wrong at any budget", Item{TimedOut: true}, 1024, true},
	} {
		if got := c.it.Placed(c.b, cap); got != c.want {
			t.Errorf("%s: Placed(%d) = %v, want %v", c.name, c.b, got, c.want)
		}
	}
}
