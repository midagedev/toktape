package eval

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// The want table lines are summary.py's for ds41-flash-q3km against
// ds41-flash-q3km-p2 over py-results.
func TestPairedTableMatchesSummaryPy(t *testing.T) {
	mk := func(both, onlyA, onlyB, neither int) (a, b map[string]bool) {
		a, b = map[string]bool{}, map[string]bool{}
		i := 0
		add := func(n int, x, y bool) {
			for ; n > 0; n-- {
				id := fmt.Sprint(i)
				a[id], b[id] = x, y
				i++
			}
		}
		add(both, true, true)
		add(onlyA, true, false)
		add(onlyB, false, true)
		add(neither, false, false)
		return
	}
	ka, kb := mk(318, 10, 7, 115)
	k, ok := PairedRowOf(SuiteKMMLU, ka, kb)
	if !ok {
		t.Fatal("no row")
	}
	pa, pb := mk(298, 15, 10, 97)
	p, _ := PairedRowOf(SuiteMMLUPro, pa, pb)
	got := PairedTable("ds41-flash-q3km", "ds41-flash-q3km-p2", []PairedRow{k, p})
	want := `Paired, ds41-flash-q3km (A) against ds41-flash-q3km-p2 (B), items both answered; McNemar exact two-sided p.

| task | n | both | only A | only B | neither | acc A | acc B | A - B | McNemar p |
|---|---|---|---|---|---|---|---|---|---|
| kmmlu | 450 | 318 | 10 | 7 | 115 | 72.9 % | 72.2 % | +0.7 | 0.629 |
| mmlupro | 420 | 298 | 15 | 10 | 97 | 74.5 % | 73.3 % | +1.2 | 0.424 |`
	if got != want {
		t.Errorf("table:\n%s\nwant:\n%s", got, want)
	}
}

func TestPairedRowOfSharesOnlyTheCommonItems(t *testing.T) {
	a := map[string]bool{"1": true, "2": false, "3": true, "only-a": true}
	b := map[string]bool{"1": true, "2": true, "3": false, "only-b": true}
	r, ok := PairedRowOf(SuiteKMMLU, a, b)
	if !ok || r.N != 3 || r.Both != 1 || r.OnlyA != 1 || r.OnlyB != 1 || r.Neither != 0 {
		t.Errorf("row %+v", r)
	}
	if _, ok := PairedRowOf(SuiteKMMLU, map[string]bool{"x": true}, map[string]bool{"y": true}); ok {
		t.Error("two runs with no common item have no row")
	}
}

// two tapes from the same data, one answering every kmmlu item right and one
// the first two wrong.
func pairedTapes(t *testing.T) (*tape.Tape, *tape.Tape) {
	t.Helper()
	dir := tinyDir(t)
	run := func(table map[string]string) *tape.Tape {
		s := newStub(t, `{"thinking_off":"both"}`, byQuestion(table))
		tp, err := Run(context.Background(), baseOpts(t, s, dir))
		if err != nil {
			t.Fatal(err)
		}
		return tp
	}
	a := run(map[string]string{"q1": "B", "q2": "C", "q3": "D", "q4": "A"})
	b := run(map[string]string{"q1": "A", "q2": "A", "q3": "D", "q4": "A"})
	return a, b
}

func TestPairedOverTwoRuns(t *testing.T) {
	a, b := pairedTapes(t)
	rows, err := Paired(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows %+v", rows)
	}
	r := rows[0]
	if r.Suite != SuiteKMMLU || r.N != 4 || r.Both != 2 || r.OnlyA != 2 || r.OnlyB != 0 || r.Neither != 0 || r.AccA != 100 || r.AccB != 50 || r.Diff != 50 || r.P != McNemarExact(2, 0) {
		t.Errorf("row %+v", r)
	}
}

func TestPairedLeavesErroredItemsOut(t *testing.T) {
	a, b := pairedTapes(t)
	b.Evals[0].Error = "HTTP 400"
	rows, err := Paired(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].N != 3 {
		t.Errorf("an item one run never answered is not paired: %+v", rows[0])
	}
}

func TestPairedRefusesTapesAskedOfDifferentItems(t *testing.T) {
	a, b := pairedTapes(t)
	b.Summary.Eval.Suites[0].DataSHA256 = strings.Repeat("0", 64)
	rows, err := Paired(a, b)
	var mismatch *PairedMismatchError
	if !errors.As(err, &mismatch) || rows != nil {
		t.Fatalf("rows %v err %v, want a PairedMismatchError", rows, err)
	}
	if mismatch.Suite != SuiteKMMLU || mismatch.A != a.Summary.Eval.Suites[0].DataSHA256 || mismatch.B != strings.Repeat("0", 64) {
		t.Errorf("mismatch %+v", mismatch)
	}
	for _, want := range []string{"kmmlu suite", "different items", "data sha256"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestPairedRefusesATapeThatIsNotAnEvalTape(t *testing.T) {
	a, _ := pairedTapes(t)
	other := &tape.Tape{Summary: tape.RunSummary{Mode: tape.ModeDecision}}
	if _, err := Paired(a, other); err == nil || !strings.Contains(err.Error(), "second tape is not an eval tape") {
		t.Errorf("err = %v", err)
	}
	if _, err := Paired(other, a); err == nil || !strings.Contains(err.Error(), "first tape is not an eval tape") {
		t.Errorf("err = %v", err)
	}
}

func TestPairedWithNoSharedSuiteIsRefused(t *testing.T) {
	a, b := pairedTapes(t)
	b.Summary.Eval.Suites[0].Suite = SuiteMMLUPro
	if _, err := Paired(a, b); err == nil || !strings.Contains(err.Error(), "share no suite") {
		t.Errorf("err = %v", err)
	}
}
