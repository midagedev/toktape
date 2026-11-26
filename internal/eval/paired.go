package eval

import (
	"fmt"
	"strings"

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

// Paired runs McNemar's exact test per suite on the items both tapes
// answered. Two accuracies over the same questions are judged by the items
// the runs disagree on, not by two overlapping intervals. It refuses a tape
// that is not an eval tape and a suite whose items differ (DataSHA256).
func Paired(a, b *tape.Tape) ([]PairedRow, error) {
	for i, tp := range []*tape.Tape{a, b} {
		if !tp.Summary.IsEval() {
			return nil, fmt.Errorf("the %s tape is not an eval tape (mode %q)", []string{"first", "second"}[i], tp.Summary.Mode)
		}
	}
	if ta, tb := ThinkingModeOf(ThinkingLabel(a.Summary.Eval)), ThinkingModeOf(ThinkingLabel(b.Summary.Eval)); ta != tb {
		return nil, &PairedThinkingError{A: ThinkingLabel(a.Summary.Eval), B: ThinkingLabel(b.Summary.Eval)}
	}
	var rows []PairedRow
	for _, suite := range AllSuites {
		sa, sb := suiteSHA(a, suite), suiteSHA(b, suite)
		if sa == "" || sb == "" {
			continue
		}
		if sa != sb {
			return nil, &PairedMismatchError{Suite: suite, A: sa, B: sb}
		}
		if r, ok := PairedRowOf(suite, verdicts(a, suite), verdicts(b, suite)); ok {
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("the two tapes share no suite with answered items")
	}
	return rows, nil
}

// PairedTable is summary.py's paired table.
func PairedTable(labelA, labelB string, rows []PairedRow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Paired, %s (A) against %s (B), items both answered; McNemar exact two-sided p.\n\n", labelA, labelB)
	b.WriteString("| task | n | both | only A | only B | neither | acc A | acc B | A - B | McNemar p |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|\n")
	for i, r := range rows {
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %.1f %% | %.1f %% | %+.1f | %.3f |", r.Suite, r.N, r.Both, r.OnlyA, r.OnlyB, r.Neither, r.AccA, r.AccB, r.Diff, r.P)
		if i < len(rows)-1 {
			b.WriteByte('\n')
		}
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
