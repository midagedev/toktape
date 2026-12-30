package eval

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// tableTape is an eval tape of one KMMLU suite: verdicts is one letter an item,
// "+" right, "-" wrong, "e" no answer (an error), "c" cut by the cap; every
// answered item reports tokens output tokens.
func tableTape(id, verdicts string, tokens, cap int) *tape.Tape {
	tp := &tape.Tape{Summary: tape.RunSummary{ID: id, Mode: tape.ModeEval, Concurrency: 1,
		Eval: &tape.EvalSummary{Thinking: ThinkingDefaultMode, MaxTokens: cap}}}
	for i, v := range verdicts {
		r := tape.EvalRecord{Index: i, Suite: SuiteKMMLU, ItemID: fmt.Sprint(i), Scores: map[string]bool{"": v == '+'}, CompletionTokens: tokens, FinishReason: "stop"}
		switch v {
		case 'e':
			r.Error, r.Scores, r.CompletionTokens = "HTTP 400", nil, 0
		case 'c':
			r.FinishReason, r.CompletionTokens = "length", cap
		}
		tp.Evals = append(tp.Evals, r)
	}
	d := &Dataset{Suite: SuiteKMMLU, SHA256: strings.Repeat("a", 64), MC: make([]MCItem, len(verdicts))}
	tp.Summary.Eval.Suites = summarise(d, tp.Evals, cap)
	return tp
}

// By hand, over ten items: the baseline gets 6 right and b 8, with 1 only the
// baseline's and 3 only b's: +20.0 points, p = 2*(C(4,0)+C(4,1))/2^4 = 0.625.
// c gets 5 right, 1 only the baseline's and none only its own: -10.0, p = 1.
func threeTapes() ([]*tape.Tape, []string) {
	return []*tape.Tape{
		tableTape("run-a", "++++++----", 100, 8192),
		tableTape("run-b", "+++++-+++-", 140, 8192),
		tableTape("run-c", "+++++-----", 90, 8192),
	}, []string{"a.gguf", "b.gguf", "c.gguf"}
}

func TestTableComparesEachTapeWithTheFirst(t *testing.T) {
	tapes, labels := threeTapes()
	tb, err := Table(tapes, labels, PairedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range tb.Rows {
		got = append(got, strings.Join(r.Cells(), " | "))
	}
	want := []string{
		"kmmlu | a.gguf | 10 | 60.0 % | [31.3, 83.2] | - | - | - | - | 100",
		"kmmlu | b.gguf | 10 | 80.0 % | [49.0, 94.3] | +20.0 | 1 | 3 | 0.625 | 140",
		"kmmlu | c.gguf | 10 | 50.0 % | [23.7, 76.3] | -10.0 | 1 | 0 | 1.000 | 90",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !tb.Rows[0].Baseline || tb.Rows[1].Baseline || tb.Rows[0].Versus != nil || tb.Comparisons != 2 || tb.Budget != 0 || tb.Baseline != "a.gguf" {
		t.Errorf("table %+v", tb)
	}
	if len(tb.Notes) != 1 || tb.Notes[0] != "2 comparisons: the p values are not corrected for the number of comparisons." {
		t.Errorf("notes %q", tb.Notes)
	}
}

// The table's comparison is --paired's: the same counts and the same p.
func TestTableAgreesWithPaired(t *testing.T) {
	tapes, labels := threeTapes()
	tb, err := Table(tapes, labels, PairedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(tapes); i++ {
		p, err := Paired(tapes[0], tapes[i])
		if err != nil {
			t.Fatal(err)
		}
		v := tb.Rows[i].Versus
		if v.N != p[0].N || v.Both != p[0].Both || v.OnlyBaseline != p[0].OnlyA || v.OnlyThis != p[0].OnlyB || v.Neither != p[0].Neither || v.P != p[0].P || v.Diff != -p[0].Diff {
			t.Errorf("tape %d: %+v against --paired's %+v", i, v, p[0])
		}
	}
}

func TestTableOfTwoTapesOverOneSuiteSaysNothingOfCorrection(t *testing.T) {
	tapes, labels := threeTapes()
	tb, err := Table(tapes[:2], labels[:2], PairedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if tb.Comparisons != 1 || len(tb.Notes) != 0 {
		t.Errorf("one comparison needs no note: %+v", tb.Notes)
	}
	// no difference prints +0.0, never -0.0
	same, err := Table([]*tape.Tape{tapes[0], tapes[0]}, labels[:2], PairedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if c := same.Rows[1].Cells(); c[5] != "+0.0" || c[8] != "1.000" {
		t.Errorf("a tape against itself: %v", c)
	}
}

// An item one tape has no answer for is in neither side of the pair, and the
// table says that the difference is not over the scores' own items.
func TestTableSaysWhenThePairHoldsFewerItemsThanTheScores(t *testing.T) {
	tapes := []*tape.Tape{tableTape("a", "++++--", 10, 8192), tableTape("b", "e+++--", 10, 8192)}
	tb, err := Table(tapes, []string{"a", "b"}, PairedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r := tb.Rows[1]; r.N != 5 || r.Versus.N != 5 || r.Versus.OnlyBaseline != 0 || r.Versus.Diff != 0 {
		t.Errorf("row %+v versus %+v", r, r.Versus)
	}
	if len(tb.Notes) != 1 || !strings.Contains(tb.Notes[0], "over the 5 items both answered") || !strings.Contains(tb.Notes[0], "n 5, baseline n 6") {
		t.Errorf("notes %q", tb.Notes)
	}
}

func TestTableNamesASuiteThatIsNotCompared(t *testing.T) {
	addMMLU := func(tp *tape.Tape) {
		tp.Evals = append(tp.Evals, tape.EvalRecord{Suite: SuiteMMLUPro, ItemID: "m", Scores: map[string]bool{"": true}, CompletionTokens: 5, FinishReason: "stop"})
		tp.Summary.Eval.Suites = append(tp.Summary.Eval.Suites, tape.EvalSuiteSummary{Suite: SuiteMMLUPro, DataSHA256: "x", N: 1, Correct: 1})
	}
	tapes, labels := threeTapes()
	addMMLU(tapes[0])
	addMMLU(tapes[1])
	tb, err := Table(tapes, labels, PairedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tb.Rows) != 5 || !strings.Contains(strings.Join(tb.Notes, "\n"), "mmlupro was not asked of c.gguf.") {
		t.Errorf("%d rows, notes %q", len(tb.Rows), tb.Notes)
	}
	tapes, labels = threeTapes()
	addMMLU(tapes[2])
	if tb, err = Table(tapes, labels, PairedOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(tb.Rows) != 3 || !strings.Contains(strings.Join(tb.Notes, "\n"), "mmlupro of c.gguf is not in the table: the baseline was not asked it.") {
		t.Errorf("%d rows, notes %q", len(tb.Rows), tb.Notes)
	}
}

func TestTableRefusesWhatPairedRefuses(t *testing.T) {
	tapes, labels := threeTapes()
	tapes[2].Summary.Eval.Suites[0].DataSHA256 = strings.Repeat("0", 64)
	var items *PairedMismatchError
	if _, err := Table(tapes, labels, PairedOptions{}); !errors.As(err, &items) || !strings.Contains(err.Error(), "a.gguf (first) against c.gguf (second)") {
		t.Errorf("different items: %v", err)
	}

	tapes, labels = threeTapes()
	tapes[1].Summary.Eval.Thinking = tape.ThinkingOff
	var mode *PairedThinkingError
	if _, err := Table(tapes, labels, PairedOptions{}); !errors.As(err, &mode) || !strings.Contains(err.Error(), "b.gguf") {
		t.Errorf("different thinking modes: %v", err)
	}

	tapes, labels = threeTapes()
	tapes[1].Summary.Eval.Suites[0].Suite = SuiteMMLUPro
	if _, err := Table(tapes, labels, PairedOptions{}); err == nil || !strings.Contains(err.Error(), "share no suite") {
		t.Errorf("no shared suite: %v", err)
	}

	tapes, labels = threeTapes()
	tapes[1] = &tape.Tape{Summary: tape.RunSummary{Mode: tape.ModeDecision}}
	if _, err := Table(tapes, labels, PairedOptions{}); err == nil || !strings.Contains(err.Error(), "b.gguf is not an eval tape") {
		t.Errorf("not an eval tape: %v", err)
	}
	if _, err := Table(tapes[:1], labels[:1], PairedOptions{}); err == nil {
		t.Error("one tape is no table")
	}
}

// One cap-bound row puts the whole table at one budget, the smallest cap: b is
// not cap-bound, and its row is read at that budget too, so b and c compare.
func TestTableAtTheCommonBudget(t *testing.T) {
	long := tableTape("b", "++++++++++", 6000, 16384)
	for i := 0; i < 4; i++ {
		long.Evals[i].CompletionTokens = 1000 // four of b's ten fit in 5,000
	}
	tapes := []*tape.Tape{tableTape("a", "++++++----", 100, 16384), long, tableTape("c", "+++ccccccc", 100, 5000)}
	labels := []string{"a", "b", "c"}
	var bound *CapBoundError
	if _, err := Table(tapes, labels, PairedOptions{}); !errors.As(err, &bound) || bound.Common != 5000 || len(bound.Rows) != 1 || bound.Rows[0].Tape != "c" {
		t.Fatalf("err = %v, want c's row refused with the common budget 5000", err)
	}
	tb, err := Table(tapes, labels, PairedOptions{AllowCapBound: true})
	if err != nil {
		t.Fatal(err)
	}
	if tb.Budget != 5000 || tb.Rows[0].Correct != 6 || tb.Rows[1].Correct != 4 || tb.Rows[2].Correct != 3 {
		t.Errorf("budget %d, correct %d %d %d, want 5000 and 6 4 3", tb.Budget, tb.Rows[0].Correct, tb.Rows[1].Correct, tb.Rows[2].Correct)
	}
	if v := tb.Rows[1].Versus; v.OnlyBaseline != 2 || v.OnlyThis != 0 || v.Diff != -20 {
		t.Errorf("b against a at the budget: %+v", v)
	}
	if !strings.Contains(tb.Head(), "common budget of 5000 output tokens") {
		t.Errorf("head %q", tb.Head())
	}
}

func TestTableNamesADifferenceInParallel(t *testing.T) {
	tapes, labels := threeTapes()
	tapes[1].Summary.Concurrency = 4
	tapes[2].Summary.Concurrency = 0 // recorded none: one at a time
	tb, err := Table(tapes, labels, PairedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Join(tb.Notes, "\n"); !strings.Contains(n, "Items in flight differ: a.gguf 1, b.gguf 4, c.gguf 1. A server that batches streams may answer differently") {
		t.Errorf("notes %q", n)
	}
	if n := ParallelNote(labels[:1], tapes[:1]); n != "" {
		t.Errorf("no difference, no note: %q", n)
	}
}

func TestTableMarkdown(t *testing.T) {
	tapes, labels := threeTapes()
	labels[1] = "b|x.gguf"
	tb, err := Table(tapes, labels, PairedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := `Against a.gguf, the baseline. Only base and only this are the items one of the two got right, over the items both answered; McNemar exact two-sided p.

| suite | file | n | score | 95 % interval | diff | only base | only this | McNemar p | median tok |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| kmmlu | a.gguf | 10 | 60.0 % | [31.3, 83.2] | - | - | - | - | 100 |
| kmmlu | b\|x.gguf | 10 | 80.0 % | [49.0, 94.3] | +20.0 | 1 | 3 | 0.625 | 140 |
| kmmlu | c.gguf | 10 | 50.0 % | [23.7, 76.3] | -10.0 | 1 | 0 | 1.000 | 90 |

- 2 comparisons: the p values are not corrected for the number of comparisons.
`
	if got := tb.Markdown(); got != want {
		t.Errorf("markdown:\n%s\nwant:\n%s", got, want)
	}
}

// The score of a row is the headline of the tape's own card.
func TestTableScoreIsTheTapesHeadline(t *testing.T) {
	a, b := pairedTapes(t)
	b.Evals[3].Error = "HTTP 400"
	b.Summary.Eval.Suites = summarise(&Dataset{Suite: SuiteKMMLU, SHA256: a.Summary.Eval.Suites[0].DataSHA256, MC: make([]MCItem, 4)}, b.Evals, 16)
	tb, err := Table([]*tape.Tape{a, b}, []string{"a", "b"}, PairedOptions{AllowCapBound: true})
	if err != nil {
		t.Fatal(err)
	}
	for i, tp := range []*tape.Tape{a, b} {
		h, r := tp.Summary.Eval.Suites[0], tb.Rows[i]
		if r.N != h.N || r.Correct != h.Correct || r.WilsonLo != 100*h.WilsonLo || r.WilsonHi != 100*h.WilsonHi || *r.MedianTokens != h.Metrics[MetricMedianTokens] {
			t.Errorf("row %+v against the headline %+v", r, h)
		}
	}
}

func TestTableIntervalStaysInRange(t *testing.T) {
	for _, n := range []int{3, 10, 60} {
		all, none := tableTape("all", strings.Repeat("+", n), 10, 8192), tableTape("none", strings.Repeat("-", n), 10, 8192)
		tb, err := Table([]*tape.Tape{all, none}, []string{"all", "none"}, PairedOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if hi, lo := tb.Rows[0].WilsonHi, tb.Rows[1].WilsonLo; hi > 100 || lo < 0 {
			t.Errorf("n %d: up to %v and from %v", n, hi, lo)
		}
	}
}
