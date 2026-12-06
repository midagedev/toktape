package eval

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/budget"
	"github.com/midagedev/toktape/internal/tape"
)

// The budget curve (2026-12-07) is read from the records of one run.

// curveRun asks the four tiny KMMLU items against a server that answers by
// the question: q1 right at 200 tokens, q2 right at 1500, q3 wrong at 100, q4
// cut by the cap at 3000 tokens.
func curveRun(t *testing.T, thinking string) *tape.Tape {
	t.Helper()
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		switch {
		case strings.Contains(p, "\n\nq1\n\n"):
			return 200, chatReply("B", "", "stop", 200, nil)
		case strings.Contains(p, "\n\nq2\n\n"):
			return 200, chatReply("C", "", "stop", 1500, nil)
		case strings.Contains(p, "\n\nq3\n\n"):
			return 200, chatReply("A", "", "stop", 100, nil)
		}
		return 200, chatReply("", "thinking", "length", 3000, nil)
	})
	opts := defaultOpts(t, s, tinyDir(t))
	opts.MaxTokens, opts.Thinking = 3000, thinking
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return tp
}

func TestRunWritesTheBudgetCurveOfEachRow(t *testing.T) {
	tp := curveRun(t, "")
	row := tp.Summary.Eval.Suites[0]
	if row.N != 4 || row.Correct != 2 {
		t.Fatalf("row %+v", row)
	}
	c, ok := budget.FromMetrics(row.Metrics, row.N)
	if !ok {
		t.Fatalf("the row carries no curve: %v", row.Metrics)
	}
	// q1 (200) is within 1k; q2 (1500) joins at 2k; q4 was cut and never counts
	want := []budget.Point{{Budget: 1024, Correct: 1}, {Budget: 2048, Correct: 2}, {Budget: 3000, Correct: 2}}
	if !reflect.DeepEqual(c.Points, want) || c.Cap != 3000 {
		t.Errorf("curve %+v, want %v at cap 3000", c, want)
	}
	// tokens 100 200 1500 3000: nearest-rank p90 of four is the fourth
	if row.Metrics[budget.MetricP90] != 3000 || row.Metrics[MetricMedianTokens] != 850 {
		t.Errorf("p90 %v median %v", row.Metrics[budget.MetricP90], row.Metrics[MetricMedianTokens])
	}
	if row.Metrics[MetricCapHits] != 1 {
		t.Errorf("cap hits %v", row.Metrics[MetricCapHits])
	}
	// the cut item makes a quarter of the row: it is cap-bound
	if b := budget.OfRow(row, tp.Summary.Eval); !b.Over || b.Capped != 1 || b.N != 4 || b.Cap != 3000 {
		t.Errorf("bound %+v", b)
	}
}

// Every row the cap acts on ends its curve at its own headline; a verdict row
// of kogen's (stay, clean, health) has no curve.
func TestCurveEndsAtTheHeadlineOfEveryRow(t *testing.T) {
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		if n%4 == 0 {
			return 200, chatReply("한국어로 차분하게 설명하겠습니다.", "", "length", 900, nil)
		}
		return 200, chatReply("한국어로 차분하게 설명하겠습니다. 먼저 기본 개념을 살펴봅니다.", "생각", "stop", 60+n, intp(30))
	})
	opts := defaultOpts(t, s, t.TempDir())
	opts.Suites, opts.MaxTokens, opts.Limit = []string{SuiteKogen}, 900, 12
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	var curves, verdictRows int
	for _, row := range tp.Summary.Eval.Suites {
		if row.Suite == SuiteKogen && row.Variant != "" {
			verdictRows++
			if _, has := row.Metrics[budget.MetricCurveCap]; has {
				t.Errorf("verdict row %q has a curve: %v", row.Variant, row.Metrics)
			}
			continue
		}
		c, ok := budget.FromMetrics(row.Metrics, row.N)
		if !ok {
			t.Errorf("row %q/%q has no curve", row.Suite, row.Family)
			continue
		}
		curves++
		last := c.Points[len(c.Points)-1]
		if last.Budget != 900 || last.Correct != row.Correct {
			t.Errorf("row %q/%q: the curve ends at %+v, the headline is %d of %d", row.Suite, row.Family, last, row.Correct, row.N)
		}
	}
	// the all row and each family of the first 12 items; the three verdict rows
	if want := len(tp.Summary.Eval.Suites) - 3; curves != want || want < 2 || verdictRows != 3 {
		t.Errorf("%d curves of %d rows, %d verdict rows", curves, len(tp.Summary.Eval.Suites), verdictRows)
	}
}

func dropCurve(tp *tape.Tape) {
	for i := range tp.Summary.Eval.Suites {
		m := tp.Summary.Eval.Suites[i].Metrics
		for k := range m {
			if strings.HasPrefix(k, budget.MetricWithin) || k == budget.MetricCurveCap || k == budget.MetricUnknown || k == budget.MetricP90 {
				delete(m, k)
			}
		}
	}
}

// A tape from before the curve gets it from its records, up to the cap its
// requests carried, when its summary recorded none.
func TestFillBudgetGivesAnOlderTapeItsCurve(t *testing.T) {
	tp := curveRun(t, "")
	want := map[string]float64{}
	for k, v := range tp.Summary.Eval.Suites[0].Metrics {
		want[k] = v
	}
	dropCurve(tp)
	tp.Summary.Eval.MaxTokens = 0 // an older tape recorded no cap
	if _, has := tp.Summary.Eval.Suites[0].Metrics[budget.MetricCurveCap]; has {
		t.Fatal("the curve was not dropped")
	}
	if got := TapeCap(tp); got != 3000 {
		t.Fatalf("TapeCap = %d, want the 3000 its request bodies carry", got)
	}
	FillBudget(tp)
	if got := tp.Summary.Eval.Suites[0].Metrics; !reflect.DeepEqual(got, want) {
		t.Errorf("filled metrics\n got %v\nwant %v", got, want)
	}
	// a row that has its curve is left as written
	tp.Summary.Eval.Suites[0].Metrics[budget.MetricWithin+"1024"] = 99
	FillBudget(tp)
	if tp.Summary.Eval.Suites[0].Metrics[budget.MetricWithin+"1024"] != 99 {
		t.Error("FillBudget rewrote a curve the run wrote")
	}
}

func TestFillBudgetWithNoCapToReadAddsNothing(t *testing.T) {
	tp := curveRun(t, "")
	dropCurve(tp)
	tp.Summary.Eval.MaxTokens = 0
	for i := range tp.Evals {
		tp.Evals[i].Request = nil
	}
	FillBudget(tp)
	if _, has := tp.Summary.Eval.Suites[0].Metrics[budget.MetricCurveCap]; has {
		t.Errorf("a curve with no cap to end at: %v", tp.Summary.Eval.Suites[0].Metrics)
	}
}

// An item whose server reported no usage is in N, counts only at the cap, and
// is said on the row.
func TestCurveCountsItemsWithNoUsageAtTheCapOnly(t *testing.T) {
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		return 200, reply1("B") + "" // reply1 reports 1 completion token
	})
	opts := defaultOpts(t, s, tinyDir(t))
	opts.MaxTokens = 2000
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := range tp.Evals {
		tp.Evals[i].CompletionTokens = 0
	}
	dropCurve(tp)
	FillBudget(tp)
	row := tp.Summary.Eval.Suites[0]
	c, _ := budget.FromMetrics(row.Metrics, row.N)
	if c.Unknown != 4 {
		t.Errorf("unknown %d, want 4", c.Unknown)
	}
	if got, _ := c.At(1024); got != 0 {
		t.Errorf("an item of unknown length was placed under the cap: %d", got)
	}
	if got, _ := c.At(2000); got != row.Correct {
		t.Errorf("at the cap %d, the headline %d", got, row.Correct)
	}
}

// The curve ends at the headline whatever completion_tokens says (ttfix,
// 2026-12-07): q1 is scored right, ended with finish=stop, and the server
// reports 3,500 tokens against a cap of 3,000. The last point is the cap, and
// the headline counts q1, so the last point must too.
func TestTheCurveEndsAtTheHeadlineWhenTheServerOverReportsTokens(t *testing.T) {
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		switch {
		case strings.Contains(p, "\n\nq1\n\n"):
			return 200, chatReply("B", "", "stop", 3500, nil)
		case strings.Contains(p, "\n\nq2\n\n"):
			return 200, chatReply("C", "", "stop", 500, nil)
		}
		return 200, chatReply("A", "", "stop", 100, nil)
	})
	opts := defaultOpts(t, s, tinyDir(t))
	opts.MaxTokens = 3000
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	row := tp.Summary.Eval.Suites[0]
	c, ok := budget.FromMetrics(row.Metrics, row.N)
	if !ok || row.Correct != 3 { // q1, q2 and q4 (the default "A") are right
		t.Fatalf("row %+v curve %v", row, ok)
	}
	if last := c.Points[len(c.Points)-1]; last.Budget != 3000 || last.Correct != row.Correct {
		t.Errorf("the curve ends at %+v, the headline is %d of %d", last, row.Correct, row.N)
	}
	// below the cap the length still decides: q2 (500) and q4 (100) are within 1k
	if got, _ := c.At(1024); got != 2 {
		t.Errorf("at 1k = %d, want q2 and q4", got)
	}
}
