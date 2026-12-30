package eval

import (
	"fmt"
	"strings"

	"github.com/midagedev/toktape/internal/budget"
	"github.com/midagedev/toktape/internal/tape"
)

// PairedRow is one suite of a paired comparison: the items both runs answered,
// split by which run got them right.
type PairedRow struct {
	Suite                          string
	N, Both, OnlyA, OnlyB, Neither int
	AccA, AccB                     float64 // percent
	Diff                           float64 // percent, A minus B
	P                              float64 // McNemar exact, two-sided
	// Budget is the common budget in output tokens the row was paired at (an
	// item right only when correct and finished within it); 0 is the headline.
	Budget int
	// Unplaced is the items both tapes answered that were left out of the pair
	// at the common budget, because one tape's standing for them is not known
	// (see budgetVerdicts); they are in neither N, nor any other count.
	Unplaced int
}

// PairedMismatchError is two tapes whose suite was asked of different items.
type PairedMismatchError struct{ Suite, A, B string }

func (e *PairedMismatchError) Error() string {
	return fmt.Sprintf("the %s suite was asked of different items: data sha256 %s in the first tape, %s in the second", e.Suite, e.A, e.B)
}

// PairedThinkingError is two tapes run under different thinking modes: their
// accuracies are of different things (a model that reasoned against one that
// did not), so they are never paired.
type PairedThinkingError struct{ A, B string }

func (e *PairedThinkingError) Error() string {
	return fmt.Sprintf("the two tapes ran under different thinking modes: thinking %s in the first tape, thinking %s in the second; a paired comparison needs the same mode (rerun one with --thinking %s)", e.A, e.B, ThinkingModeOf(e.A))
}

// ThinkingModeOf is the mode part of a thinking label ("off (requested),
// reasoning unknown" is mode "off").
func ThinkingModeOf(label string) string {
	if i := strings.Index(label, " ("); i >= 0 {
		return label[:i]
	}
	return label
}

// ThinkingLabel is how a tape's thinking mode reads. A tape from before
// --thinking (the field at "off", no observed-reasoning record and no token
// cap recorded) reads as "off (requested), reasoning unknown".
func ThinkingLabel(e *tape.EvalSummary) string {
	if e == nil || e.Thinking == "" {
		return "?"
	}
	if e.Thinking == tape.ThinkingOff && e.MaxTokens == 0 && e.ReasoningItems == 0 && e.ReasoningKnown == 0 {
		return "off (requested), reasoning unknown"
	}
	return e.Thinking
}

// verdicts is a suite's decided items of a tape by id: the primary rule's
// score (the plus tests for HumanEval), errored items left out.
func verdicts(tp *tape.Tape, suite string) map[string]bool {
	out := map[string]bool{}
	for _, r := range tp.Evals {
		if r.Suite == suite && r.Error == "" {
			out[r.ItemID] = r.Scores[primaryKey(suite, r)]
		}
	}
	return out
}

// suiteSHA is the data hash a tape records for a suite ("" when it has none).
func suiteSHA(tp *tape.Tape, suite string) string {
	if tp.Summary.Eval == nil {
		return ""
	}
	for _, s := range tp.Summary.Eval.Suites {
		if s.Suite == suite {
			return s.DataSHA256
		}
	}
	return ""
}

// PairedOptions are the choices of a paired comparison.
type PairedOptions struct {
	// AllowCapBound pairs a cap-bound row at the common budget instead of
	// refusing it.
	AllowCapBound bool
}

// CapBoundRow is one headline row a comparison refused: which tape, which
// suite, and the verdict that made it cap-bound.
type CapBoundRow struct {
	Tape  string // "first" or "second" of a pair, a table's label for the tape
	Suite string
	Bound budget.Bound
}

// CapBoundError is a comparison with a cap-bound row (2026-12-07). The
// headline of a cap-bound row ranks how long a model thinks against a cap, so
// two of them, or one of them against a row that is not, are not a comparison
// of how well the models answer.
type CapBoundError struct {
	Rows []CapBoundRow
	// Common is the budget the tapes can be compared at, the smallest of
	// their caps; 0 when a tape recorded none.
	Common int
}

func (e *CapBoundError) Error() string {
	var parts []string
	for _, r := range e.Rows {
		parts = append(parts, fmt.Sprintf("%s in the %s tape (%s)", r.Suite, r.Tape, r.Bound.Line()))
	}
	msg := "a cap-bound row is not paired by its headline score: " + strings.Join(parts, "; ") +
		"; its score ranks how long the model thinks against the cap, not how well it answers"
	if e.Common > 0 {
		return msg + fmt.Sprintf("; rerun with a larger --max-tokens, or pass --allow-cap-bound to compare at the common budget of %d output tokens", e.Common)
	}
	return msg + "; rerun with a larger --max-tokens"
}

// commonBudget is the largest budget every tape can speak for: the smallest of
// their caps. 0 when one recorded none.
func commonBudget(tapes ...*tape.Tape) int {
	common := 0
	for i, tp := range tapes {
		c := TapeCap(tp)
		if c <= 0 {
			return 0
		}
		if i == 0 || c < common {
			common = c
		}
	}
	return common
}

// headlineRow is the summary row a suite's score is read from: the plus tests
// for HumanEval, kogen's row over every item, the suite's one row otherwise.
func headlineRow(tp *tape.Tape, suite string) (tape.EvalSuiteSummary, bool) {
	for _, s := range tp.Summary.Eval.Suites {
		if s.Suite == suite && s.Family == "" && s.Variant == primaryVariant(suite) {
			return s, true
		}
	}
	return tape.EvalSuiteSummary{}, false
}

// budgetVerdicts is verdicts at a budget: an item is right when it is correct
// and finished within b output tokens (budget.Item.Within), by the cap of the
// run that asked it. unplaced holds the items whose standing at b is not known
// (budget.Item.Placed): correct, finished, and no length reported, in a run
// whose cap is above b.
//
// Rule for a pair (ttfix, 2026-12-07): an item of unknown length counts at a
// budget only when it finished and the budget is at least its run's cap. At the
// common budget, which is the smaller of the two caps, the tape with the smaller
// cap is at its own cap, so its unknown-length items count by the headline. The
// tape with the larger cap is under its cap, so a correct unknown-length item
// there may or may not have fit: PairedWith leaves it out of the pair on both
// sides and counts it, and does not score it wrong on one side only.
func budgetVerdicts(tp *tape.Tape, suite string, b int) (verdicts, unplaced map[string]bool) {
	verdicts, unplaced = map[string]bool{}, map[string]bool{}
	cap := TapeCap(tp)
	for _, r := range tp.Evals {
		if r.Suite != suite || r.Error != "" {
			continue
		}
		it := budget.Item{Correct: r.Scores[primaryKey(suite, r)], Capped: r.FinishReason == "length", TimedOut: TimedOut(r), Tokens: r.CompletionTokens}
		verdicts[r.ItemID] = it.Within(b, cap)
		if !it.Placed(b, cap) {
			unplaced[r.ItemID] = true
		}
	}
	return verdicts, unplaced
}

// leaveOut removes from both verdict maps every item that is unplaced in
// either tape, and returns how many of them both tapes had.
func leaveOut(va, vb, ua, ub map[string]bool) int {
	left := 0
	for _, u := range []map[string]bool{ua, ub} {
		for id := range u {
			_, inA := va[id]
			_, inB := vb[id]
			if inA && inB {
				left++
			}
			delete(va, id)
			delete(vb, id)
		}
	}
	return left
}

// Paired runs McNemar's exact test per suite on the items both tapes
// answered. Two accuracies over the same questions are judged by the items
// the runs disagree on, not by two overlapping intervals. It refuses a tape
// that is not an eval tape, a suite whose items differ (DataSHA256), two
// thinking modes, and a cap-bound row (CapBoundError).
func Paired(a, b *tape.Tape) ([]PairedRow, error) { return PairedWith(a, b, PairedOptions{}) }

// PairedWith is Paired with options. With AllowCapBound and a cap-bound row
// in the pair, every suite is paired at the common budget instead of by its
// headline: the two runs' caps differ, and a score at a budget only one of
// them could reach is no comparison.
func PairedWith(a, b *tape.Tape, opts PairedOptions) ([]PairedRow, error) {
	for i, tp := range []*tape.Tape{a, b} {
		if !tp.Summary.IsEval() {
			return nil, fmt.Errorf("the %s tape is not an eval tape (mode %q)", []string{"first", "second"}[i], tp.Summary.Mode)
		}
	}
	shared, err := sharedSuites(a, b)
	if err != nil {
		return nil, err
	}
	common, err := budgetOf(opts, capBoundRows(shared, []string{"first", "second"}, a, b), a, b)
	if err != nil {
		return nil, err
	}
	return pairRows(a, b, shared, common)
}

// sharedSuites is the suites two eval tapes can be compared on, in AllSuites'
// order: the ones both hold. It refuses two thinking modes, and a suite whose
// items differ.
func sharedSuites(a, b *tape.Tape) ([]string, error) {
	if ta, tb := ThinkingModeOf(ThinkingLabel(a.Summary.Eval)), ThinkingModeOf(ThinkingLabel(b.Summary.Eval)); ta != tb {
		return nil, &PairedThinkingError{A: ThinkingLabel(a.Summary.Eval), B: ThinkingLabel(b.Summary.Eval)}
	}
	var shared []string
	for _, suite := range AllSuites {
		sa, sb := suiteSHA(a, suite), suiteSHA(b, suite)
		if sa == "" || sb == "" {
			continue
		}
		if sa != sb {
			return nil, &PairedMismatchError{Suite: suite, A: sa, B: sb}
		}
		shared = append(shared, suite)
	}
	return shared, nil
}

// capBoundRows is the cap-bound headline rows of the tapes among the suites,
// suite by suite; names is what the refusal calls each tape.
func capBoundRows(suites, names []string, tapes ...*tape.Tape) []CapBoundRow {
	var out []CapBoundRow
	for _, suite := range suites {
		for i, tp := range tapes {
			row, ok := headlineRow(tp, suite)
			if !ok {
				continue
			}
			if bd := budget.OfRow(row, tp.Summary.Eval); bd.Is() {
				out = append(out, CapBoundRow{Tape: names[i], Suite: suite, Bound: bd})
			}
		}
	}
	return out
}

// budgetOf is the budget the tapes are compared at: 0, the headline, when no
// row is cap-bound; with one, the common budget when the options allow it and a
// CapBoundError when they do not.
func budgetOf(opts PairedOptions, bound []CapBoundRow, tapes ...*tape.Tape) (int, error) {
	if len(bound) == 0 {
		return 0, nil
	}
	common := commonBudget(tapes...)
	if !opts.AllowCapBound {
		return 0, &CapBoundError{Rows: bound, Common: common}
	}
	if common == 0 {
		return 0, fmt.Errorf("--allow-cap-bound pairs at the common budget of the two caps, and a tape recorded no cap")
	}
	return common, nil
}

// pairRows is the row of every shared suite, at the budget (0 is the headline).
func pairRows(a, b *tape.Tape, shared []string, common int) ([]PairedRow, error) {
	var rows []PairedRow
	for _, suite := range shared {
		va, ua := verdictsAt(a, suite, common)
		vb, ub := verdictsAt(b, suite, common)
		left := leaveOut(va, vb, ua, ub)
		if r, ok := PairedRowOf(suite, va, vb); ok {
			r.Budget, r.Unplaced = common, left
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("the two tapes share no suite with answered items")
	}
	return rows, nil
}

// verdictsAt is a suite's verdicts at a budget, or at the headline (budget 0),
// where every item is placed.
func verdictsAt(tp *tape.Tape, suite string, common int) (out, unplaced map[string]bool) {
	if common > 0 {
		return budgetVerdicts(tp, suite, common)
	}
	return verdicts(tp, suite), nil
}

// PairedTable is summary.py's paired table.
func PairedTable(labelA, labelB string, rows []PairedRow) string {
	var b strings.Builder
	if len(rows) > 0 && rows[0].Budget > 0 {
		fmt.Fprintf(&b, "Paired, %s (A) against %s (B), items both answered, at the common budget of %d output tokens: an item is right only when it is correct and finished within the budget. The headline scores are not compared, because a row is cap-bound. McNemar exact two-sided p.\n\n", labelA, labelB, rows[0].Budget)
	} else {
		fmt.Fprintf(&b, "Paired, %s (A) against %s (B), items both answered; McNemar exact two-sided p.\n\n", labelA, labelB)
	}
	b.WriteString("| task | n | both | only A | only B | neither | acc A | acc B | A - B | McNemar p |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|\n")
	for i, r := range rows {
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %.1f %% | %.1f %% | %+.1f | %.3f |", r.Suite, r.N, r.Both, r.OnlyA, r.OnlyB, r.Neither, r.AccA, r.AccB, r.Diff, r.P)
		if i < len(rows)-1 {
			b.WriteByte('\n')
		}
	}
	var left []string
	for _, r := range rows {
		if r.Unplaced > 0 {
			left = append(left, fmt.Sprintf("%s %d", r.Suite, r.Unplaced))
		}
	}
	if len(left) > 0 {
		fmt.Fprintf(&b, "\n\nLeft out of the pair, by suite: %s. These items are correct in the tape with the larger cap, which reported no output length for them, so whether they fit the common budget is not known; they are dropped from both tapes, not scored wrong on one side.", strings.Join(left, ", "))
	}
	return b.String()
}

// PairedRowOf is one suite's row from the two runs' verdicts by item id: the
// items both answered, split by which run got them right. ok is false when
// they share no item.
func PairedRowOf(suite string, va, vb map[string]bool) (PairedRow, bool) {
	var r PairedRow
	for id, x := range va {
		y, both := vb[id]
		if !both {
			continue
		}
		r.N++
		switch {
		case x && y:
			r.Both++
		case x:
			r.OnlyA++
		case y:
			r.OnlyB++
		}
	}
	if r.N == 0 {
		return r, false
	}
	r.Suite = suite
	r.Neither = r.N - r.Both - r.OnlyA - r.OnlyB
	n := float64(r.N)
	r.AccA = 100 * float64(r.Both+r.OnlyA) / n
	r.AccB = 100 * float64(r.Both+r.OnlyB) / n
	r.Diff = 100 * float64(r.OnlyA-r.OnlyB) / n
	r.P = McNemarExact(r.OnlyA, r.OnlyB)
	return r, true
}
