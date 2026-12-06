package eval

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// Cap-bound rows and a comparison (2026-12-07): the headline of a cap-bound
// row ranks how long a model thinks against its cap, so a pair with one is
// refused by name, and compared at the common budget only when asked.

// answers is the tokens each tiny KMMLU question costs and whether it is
// answered right: q -> {answer letter, completion tokens}.
type answer struct {
	letter string
	tokens int
}

func askedTape(t *testing.T, cap int, thinking string, table map[string]answer) *tape.Tape {
	t.Helper()
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		for q, a := range table {
			if strings.Contains(p, "\n\n"+q+"\n\n") {
				return 200, chatReply(a.letter, "", "stop", a.tokens, nil)
			}
		}
		return 200, chatReply("?", "", "stop", 10, nil)
	})
	opts := defaultOpts(t, s, tinyDir(t))
	opts.MaxTokens, opts.Thinking = cap, thinking
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return tp
}

// The answers of tinyKMMLU: q1 B, q2 C, q3 D, q4 A.
func twoCapBoundTapes(t *testing.T) (*tape.Tape, *tape.Tape) {
	// A (cap 2000): q1 right at 600 tokens, q2 right at 1500
	a := askedTape(t, 2000, "", map[string]answer{"q1": {"B", 600}, "q2": {"C", 1500}, "q3": {"A", 100}, "q4": {"B", 100}})
	// B (cap 1000): q1 right at 600, q3 right at 700
	b := askedTape(t, 1000, "", map[string]answer{"q1": {"B", 600}, "q2": {"A", 100}, "q3": {"D", 700}, "q4": {"B", 100}})
	return a, b
}

func TestPairedRefusesACapBoundPairByName(t *testing.T) {
	a, b := twoCapBoundTapes(t) // both under the 4096 floor, thinking default
	_, err := Paired(a, b)
	var cb *CapBoundError
	if !errors.As(err, &cb) {
		t.Fatalf("err %v", err)
	}
	if len(cb.Rows) != 2 || cb.Common != 1000 {
		t.Errorf("rows %+v common %d", cb.Rows, cb.Common)
	}
	for _, want := range []string{
		"kmmlu in the first tape (cap-bound: 0 of 4 items hit the cap (max_tokens 2000), and the cap is below the 4096-token floor)",
		"kmmlu in the second tape",
		"--allow-cap-bound to compare at the common budget of 1000 output tokens",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal lacks %q:\n%v", want, err)
		}
	}
}

func TestPairedRefusesWhenEitherRowIsCapBound(t *testing.T) {
	big := askedTape(t, 8192, "", map[string]answer{"q1": {"B", 600}, "q2": {"C", 1500}})
	small, _ := twoCapBoundTapes(t)
	var cb *CapBoundError
	if _, err := Paired(big, small); !errors.As(err, &cb) || len(cb.Rows) != 1 || cb.Rows[0].Tape != "second" {
		t.Errorf("the second tape alone is cap-bound: %v", err)
	}
	if _, err := Paired(small, big); !errors.As(err, &cb) || len(cb.Rows) != 1 || cb.Rows[0].Tape != "first" {
		t.Errorf("the first tape alone is cap-bound: %v", err)
	}
}

func TestPairedPairsTwoRowsThatAreNotCapBoundByTheirHeadline(t *testing.T) {
	a := askedTape(t, 8192, "", map[string]answer{"q1": {"B", 600}, "q2": {"C", 1500}})
	b := askedTape(t, 8192, "", map[string]answer{"q1": {"B", 600}, "q2": {"A", 100}})
	rows, err := Paired(a, b)
	if err != nil || len(rows) != 1 || rows[0].Budget != 0 || rows[0].OnlyA != 1 {
		t.Errorf("rows %+v err %v", rows, err)
	}
	// the flag changes nothing for a pair with no cap-bound row
	rows2, err := PairedWith(a, b, PairedOptions{AllowCapBound: true})
	if err != nil || rows2[0] != rows[0] {
		t.Errorf("with the flag: %+v %v", rows2, err)
	}
}

func TestPairedAtTheCommonBudgetCountsItemsThatFinishedWithinIt(t *testing.T) {
	a, b := twoCapBoundTapes(t)
	rows, err := PairedWith(a, b, PairedOptions{AllowCapBound: true})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	r := rows[0]
	// at 1000 tokens A has q1 (600); its q2 took 1500. B has q1 and q3 (700).
	if r.Budget != 1000 || r.N != 4 || r.Both != 1 || r.OnlyA != 0 || r.OnlyB != 1 || r.Neither != 2 {
		t.Errorf("row %+v", r)
	}
	// by the headlines A has 2 of 4 and B has 2 of 4: the two would tie, and
	// at the budget B is ahead by the item A needed more tokens for
	if a.Summary.Eval.Suites[0].Correct != 2 || b.Summary.Eval.Suites[0].Correct != 2 {
		t.Fatal("fixture: both tapes score 2 of 4")
	}
	table := PairedTable("A", "B", rows)
	if !strings.Contains(table, "at the common budget of 1000 output tokens") || !strings.Contains(table, "cap-bound") {
		t.Errorf("the table does not say what it compares:\n%s", table)
	}
}

func TestPairedAtTheCommonBudgetNeedsBothCaps(t *testing.T) {
	a, b := twoCapBoundTapes(t)
	a.Summary.Eval.MaxTokens = 0
	dropCurve(a) // an older tape: the summary row holds no curve, so no cap
	for i := range a.Evals {
		a.Evals[i].Request = nil
	}
	// the row is still cap-bound by its own counts: cut items and no cap to name
	a.Summary.Eval.Suites[0].Metrics["cap_hits"] = 2
	if _, err := Paired(a, b); err == nil || !strings.Contains(err.Error(), "max_tokens ?") {
		t.Errorf("an unknown cap prints ?: %v", err)
	}
	_, err := PairedWith(a, b, PairedOptions{AllowCapBound: true})
	if err == nil || !strings.Contains(err.Error(), "recorded no cap") {
		t.Errorf("err %v", err)
	}
}

// A thinking-off run is built to answer short: a small cap with no cut item
// is not cap-bound, so the old 16-token tapes still pair.
func TestPairedStillPairsThinkingOffTapesWithASmallCap(t *testing.T) {
	a, b := pairedTapes(t)
	if _, err := Paired(a, b); err != nil {
		t.Errorf("%v", err)
	}
}

// At the run's own cap the pair counts what the headline counts (ttfix,
// 2026-12-07): B's cap is the common budget, and its q3 was scored right with
// finish=stop although the server reported 1,200 tokens against a cap of
// 1,000. Before, the length decided at the cap too, and the item was lost to
// the one tape whose headline had it right.
func TestPairedAtTheCommonBudgetKeepsTheSmallerCapTapesHeadline(t *testing.T) {
	a := askedTape(t, 2000, "", map[string]answer{"q1": {"B", 600}, "q2": {"A", 100}, "q3": {"A", 100}, "q4": {"B", 100}})
	b := askedTape(t, 1000, "", map[string]answer{"q1": {"B", 600}, "q2": {"A", 100}, "q3": {"D", 1200}, "q4": {"B", 100}})
	if got := b.Summary.Eval.Suites[0].Correct; got != 2 {
		t.Fatalf("fixture: B's headline is 2 of 4, got %d", got)
	}
	rows, err := PairedWith(a, b, PairedOptions{AllowCapBound: true})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	if r := rows[0]; r.Budget != 1000 || r.N != 4 || r.Both != 1 || r.OnlyA != 0 || r.OnlyB != 1 || r.Neither != 2 {
		t.Errorf("row %+v: q1 both, q3 only B (B's headline counts it), the other two neither", r)
	}
}

// A length the server did not report is placed the same way for both tapes
// (ttfix, 2026-12-07). Rule: an item of unknown length counts at a budget only
// when it finished and the budget is at least its run's cap. At the common
// budget under the larger cap, a correct, finished item of unknown length in
// the larger-cap tape may or may not have fit: it is left out of the pair on
// both sides and counted, not scored wrong on one side. Before, the other
// tape had it right, and the pair read a difference nobody measured.
func TestPairedLeavesOutAnItemWhoseLengthIsUnknownInTheLargerCapTape(t *testing.T) {
	// A (cap 2000): q1 right with no usage; q2 right at 1500; q3 wrong; q4 wrong with no usage
	a := askedTape(t, 2000, "", map[string]answer{"q1": {"B", 0}, "q2": {"C", 1500}, "q3": {"A", 100}, "q4": {"B", 0}})
	// B (cap 1000): q1 right at 600; q3 right at 700
	b := askedTape(t, 1000, "", map[string]answer{"q1": {"B", 600}, "q2": {"A", 100}, "q3": {"D", 700}, "q4": {"B", 100}})
	if a.Summary.Eval.Suites[0].Metrics["tokens_unknown"] != 2 {
		t.Fatalf("fixture: A reports no usage on two items: %v", a.Summary.Eval.Suites[0].Metrics)
	}
	rows, err := PairedWith(a, b, PairedOptions{AllowCapBound: true})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	// q1 is left out of both; q4 is wrong in A whatever its length, so it stays
	r := rows[0]
	if r.Budget != 1000 || r.N != 3 || r.Both != 0 || r.OnlyA != 0 || r.OnlyB != 1 || r.Neither != 2 || r.Unplaced != 1 {
		t.Errorf("row %+v: q1 left out (1), q3 only B, q2 and q4 neither", r)
	}
	table := PairedTable("A", "B", rows)
	flat := strings.Join(strings.Fields(table), " ")
	if !strings.Contains(flat, "Left out of the pair") || !strings.Contains(flat, "kmmlu 1") || !strings.Contains(flat, "not scored wrong") {
		t.Errorf("the table does not print what it left out:\n%s", table)
	}
}

// The mirror: an item of unknown length in the tape with the smaller cap is at
// its own cap at the common budget, and counts when it finished.
func TestPairedCountsAnUnknownLengthItemOfTheSmallerCapTapeAtItsCap(t *testing.T) {
	a := askedTape(t, 2000, "", map[string]answer{"q1": {"B", 600}, "q2": {"A", 100}, "q3": {"A", 100}, "q4": {"B", 100}})
	b := askedTape(t, 1000, "", map[string]answer{"q1": {"B", 0}, "q2": {"A", 100}, "q3": {"A", 100}, "q4": {"B", 100}})
	rows, err := PairedWith(a, b, PairedOptions{AllowCapBound: true})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	if r := rows[0]; r.N != 4 || r.Both != 1 || r.OnlyA != 0 || r.OnlyB != 0 || r.Unplaced != 0 {
		t.Errorf("row %+v: q1 is right in both, nothing is left out", r)
	}
	if table := PairedTable("A", "B", rows); strings.Contains(table, "Left out") {
		t.Errorf("nothing was left out:\n%s", table)
	}
}
