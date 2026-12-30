package eval

import (
	"fmt"
	"slices"
	"strings"

	"github.com/midagedev/toktape/internal/tape"
)

// The comparison table: several eval tapes against the first of them, which is
// the baseline. Every figure of a comparison is paired.go's; this file only
// repeats the pair for each tape and lines the rows up.

// TableRow is one tape's result on one suite.
type TableRow struct {
	Suite string `json:"suite"`
	// Variant is the rule the row is scored by: "plus" for humaneval, "" for a
	// suite with one rule.
	Variant  string `json:"variant,omitempty"`
	Label    string `json:"label"`
	RunID    string `json:"run_id"`
	Baseline bool   `json:"baseline"`
	// N is the items the tape answered and Correct those it got right; the
	// interval is Wilson's 95 % of Correct/N, in percent as Score is.
	N        int     `json:"n"`
	Correct  int     `json:"correct"`
	Score    float64 `json:"score_pct"`
	WilsonLo float64 `json:"wilson_lo_pct"`
	WilsonHi float64 `json:"wilson_hi_pct"`
	// MedianTokens is the median output tokens per item that reported usage;
	// nil when none did.
	MedianTokens *float64 `json:"median_output_tokens"`
	// Versus is the comparison with the baseline; nil on the baseline's own row
	// and for two tapes with no item both answered.
	Versus *TableVersus `json:"versus_baseline,omitempty"`
}

// TableVersus is a row against the baseline, over the items both answered.
type TableVersus struct {
	N            int     `json:"n"`
	Both         int     `json:"both"`
	OnlyBaseline int     `json:"only_baseline"`
	OnlyThis     int     `json:"only_this"`
	Neither      int     `json:"neither"`
	Diff         float64 `json:"diff_points"` // this minus the baseline
	P            float64 `json:"mcnemar_p"`
	// Unplaced is PairedRow's: the items left out at the common budget.
	Unplaced int `json:"unplaced,omitempty"`
}

// EvalTable is the rows of a comparison, suite by suite, the baseline first.
type EvalTable struct {
	Baseline string `json:"baseline"`
	// Budget is the common budget in output tokens every score was read at
	// (PairedOptions.AllowCapBound); 0 is the headline.
	Budget int        `json:"budget,omitempty"`
	Rows   []TableRow `json:"rows"`
	// Comparisons is how many p values the table holds.
	Comparisons int `json:"comparisons"`
	// Notes are what a reader has to know beside the figures.
	Notes []string `json:"notes"`
}

// Table compares each tape with the first one, on every suite the two share.
// labels name the tapes, one each. It refuses what PairedWith refuses. With a
// cap-bound row and AllowCapBound every figure of the table is read at one
// budget, the smallest cap of all the tapes, so the rows compare with each
// other and not only with the baseline.
func Table(tapes []*tape.Tape, labels []string, opts PairedOptions) (*EvalTable, error) {
	if len(tapes) < 2 || len(labels) != len(tapes) {
		return nil, fmt.Errorf("a table needs two eval tapes or more and a label for each, got %d tapes and %d labels", len(tapes), len(labels))
	}
	for i, tp := range tapes {
		if !tp.Summary.IsEval() || tp.Summary.Eval == nil {
			return nil, fmt.Errorf("%s is not an eval tape (mode %q)", labels[i], tp.Summary.Mode)
		}
	}
	base := tapes[0]
	shared := make([][]string, len(tapes)) // by tape, the suites it shares with the baseline
	for i := 1; i < len(tapes); i++ {
		var err error
		if shared[i], err = sharedSuites(base, tapes[i]); err != nil {
			return nil, fmt.Errorf("%s (first) against %s (second): %w", labels[0], labels[i], err)
		}
	}
	var suites []string
	for _, s := range AllSuites {
		if slices.ContainsFunc(shared, func(have []string) bool { return slices.Contains(have, s) }) {
			suites = append(suites, s)
		}
	}
	common, err := budgetOf(opts, capBoundRows(suites, labels, tapes...), tapes...)
	if err != nil {
		return nil, err
	}

	t := &EvalTable{Baseline: labels[0], Budget: common, Notes: []string{}}
	versus := make([]map[string]*TableVersus, len(tapes))
	for i := 1; i < len(tapes); i++ {
		rows, err := pairRows(base, tapes[i], shared[i], common)
		if err != nil {
			return nil, fmt.Errorf("%s (first) against %s (second): %w", labels[0], labels[i], err)
		}
		versus[i] = map[string]*TableVersus{}
		for _, r := range rows {
			t.Comparisons++
			versus[i][r.Suite] = &TableVersus{
				N: r.N, Both: r.Both, OnlyBaseline: r.OnlyA, OnlyThis: r.OnlyB, Neither: r.Neither,
				Diff: 100 * float64(r.OnlyB-r.OnlyA) / float64(r.N), P: r.P, Unplaced: r.Unplaced,
			}
		}
	}
	for _, suite := range suites {
		baseN := 0
		for i, tp := range tapes {
			if i > 0 && !slices.Contains(shared[i], suite) {
				t.Notes = append(t.Notes, fmt.Sprintf("%s was not asked of %s.", suite, labels[i]))
				continue
			}
			row := tableRow(tp, suite, common)
			row.Label, row.Baseline = labels[i], i == 0
			if i == 0 {
				baseN = row.N
			} else {
				row.Versus = versus[i][suite]
				t.Notes = append(t.Notes, pairNote(row, baseN)...)
			}
			t.Rows = append(t.Rows, row)
		}
	}
	for i := 1; i < len(tapes); i++ {
		for _, s := range AllSuites {
			if suiteSHA(tapes[i], s) != "" && !slices.Contains(suites, s) {
				t.Notes = append(t.Notes, fmt.Sprintf("%s of %s is not in the table: the baseline was not asked it.", s, labels[i]))
			}
		}
	}
	if n := ParallelNote(labels, tapes); n != "" {
		t.Notes = append(t.Notes, n)
	}
	if t.Comparisons > 1 {
		t.Notes = append(t.Notes, fmt.Sprintf("%d comparisons: the p values are not corrected for the number of comparisons.", t.Comparisons))
	}
	return t, nil
}

// tableRow is a tape's own figures on a suite at the budget (0 is the headline).
func tableRow(tp *tape.Tape, suite string, common int) TableRow {
	row := TableRow{Suite: suite, Variant: primaryVariant(suite), RunID: tp.Summary.ID}
	right, unplaced := verdictsAt(tp, suite, common)
	for id, ok := range right {
		if unplaced[id] {
			continue
		}
		row.N++
		if ok {
			row.Correct++
		}
	}
	if row.N > 0 {
		row.Score = 100 * float64(row.Correct) / float64(row.N)
	}
	lo, hi := Wilson(row.Correct, row.N)
	// The bound of n of n is 1 but for the last bit of a float.
	row.WilsonLo, row.WilsonHi = max(100*lo, 0), min(100*hi, 100)
	var mine []tape.EvalRecord
	for _, r := range tp.Evals {
		if r.Suite == suite {
			mine = append(mine, r)
		}
	}
	if m, ok := suiteCost(mine, 0)[MetricMedianTokens]; ok {
		row.MedianTokens = &m
	}
	return row
}

// pairNote says when a row's difference is not over the items of the two scores
// beside it: the pair holds only the items both tapes answered.
func pairNote(row TableRow, baseN int) []string {
	v := row.Versus
	if v == nil {
		return []string{fmt.Sprintf("%s: %s and the baseline share no answered item, so they are not compared.", row.Suite, row.Label)}
	}
	var out []string
	if v.N != row.N || v.N != baseN {
		out = append(out, fmt.Sprintf("%s: %s is compared with the baseline over the %d items both answered; the scores are each tape's own (n %d, baseline n %d).", row.Suite, row.Label, v.N, row.N, baseN))
	}
	if v.Unplaced > 0 {
		out = append(out, fmt.Sprintf("%s: %d items of the pair with %s are left out: correct, with no output length reported, so whether they fit the common budget is not known.", row.Suite, v.Unplaced, row.Label))
	}
	return out
}

// ParallelNote names the tapes' items in flight when they are not the same: a
// server that batches streams may answer differently than one stream at a
// time, so a difference in score may come from there. "" when they agree.
func ParallelNote(labels []string, tapes []*tape.Tape) string {
	same := true
	parts := make([]string, len(tapes))
	for i, tp := range tapes {
		same = same && inFlight(tp) == inFlight(tapes[0])
		parts[i] = fmt.Sprintf("%s %d", labels[i], inFlight(tp))
	}
	if same {
		return ""
	}
	return "Items in flight differ: " + strings.Join(parts, ", ") + ". A server that batches streams may answer differently than one stream at a time."
}

// inFlight is the --parallel a tape was run with; a tape that recorded none
// asked one item at a time.
func inFlight(tp *tape.Tape) int { return max(tp.Summary.Concurrency, 1) }

// SuiteTitle is the suite as a row names it: "humaneval+" for the plus tests,
// which decide that suite, as the card names them.
func (r TableRow) SuiteTitle() string {
	if r.Suite == SuiteHumanEval && r.Variant == "plus" {
		return "humaneval+"
	}
	return r.Suite
}

// Head is the line above the rows.
func (t *EvalTable) Head() string {
	s := fmt.Sprintf("Against %s, the baseline. Only base and only this are the items one of the two got right, over the items both answered; McNemar exact two-sided p.", t.Baseline)
	if t.Budget > 0 {
		s += fmt.Sprintf(" Every score is read at the common budget of %d output tokens: an item is right only when it is correct and finished within the budget. The headline scores are not compared, because a row is cap-bound.", t.Budget)
	}
	return s
}

// TableHeader is the column names of Cells.
var TableHeader = []string{"suite", "file", "n", "score", "95 % interval", "diff", "only base", "only this", "McNemar p", "median tok"}

// Cells is a row as printed. A figure that is not known is "?"; the baseline's
// comparison cells are "-", because it is not compared with itself.
func (r TableRow) Cells() []string {
	score, interval := "?", "?"
	if r.N > 0 {
		score = fmt.Sprintf("%.1f %%", r.Score)
		interval = fmt.Sprintf("[%.1f, %.1f]", r.WilsonLo, r.WilsonHi)
	}
	tok := "?"
	if r.MedianTokens != nil {
		tok = fmt.Sprintf("%.0f", *r.MedianTokens)
	}
	diff, onlyBase, onlyThis, p := "-", "-", "-", "-"
	if v := r.Versus; v != nil {
		diff, onlyBase, onlyThis, p = fmt.Sprintf("%+.1f", v.Diff), fmt.Sprint(v.OnlyBaseline), fmt.Sprint(v.OnlyThis), fmt.Sprintf("%.3f", v.P)
	}
	return []string{r.SuiteTitle(), r.Label, fmt.Sprint(r.N), score, interval, diff, onlyBase, onlyThis, p, tok}
}

// Markdown is the table to paste, its head above it and its notes under it.
func (t *EvalTable) Markdown() string {
	var b strings.Builder
	b.WriteString(t.Head() + "\n\n")
	b.WriteString("| " + strings.Join(TableHeader, " | ") + " |\n")
	b.WriteString("|---|---|" + strings.Repeat("---:|", len(TableHeader)-2) + "\n")
	for _, r := range t.Rows {
		cells := r.Cells()
		for i, c := range cells {
			cells[i] = strings.ReplaceAll(c, "|", `\|`)
		}
		b.WriteString("| " + strings.Join(cells, " | ") + " |\n")
	}
	for i, n := range t.Notes {
		if i == 0 {
			b.WriteByte('\n')
		}
		b.WriteString("- " + n + "\n")
	}
	return b.String()
}
