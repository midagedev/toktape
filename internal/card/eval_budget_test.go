package card

import (
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/budget"
	"github.com/midagedev/toktape/internal/tape"
)

// The budget curve and the cap-bound mark (2026-12-07). The summary below is
// built the way eval.Run writes a row: the counts of budget.Build beside the
// cost metrics.

// budgetItems is a 60-item row: 20 short right answers, 8 longer ones, 8 wrong
// ones, and 24 the cap of 4096 cut.
func budgetItems(cut int) []budget.Item {
	var its []budget.Item
	for i := 0; i < 20; i++ {
		its = append(its, budget.Item{Correct: true, Tokens: 300 + 40*i})
	}
	for i := 0; i < 8; i++ {
		its = append(its, budget.Item{Correct: true, Tokens: 1500 + 250*i})
	}
	for i := 0; i < 8+(24-cut); i++ {
		its = append(its, budget.Item{Tokens: 400 + 50*i})
	}
	for i := 0; i < cut; i++ {
		its = append(its, budget.Item{Capped: true, Tokens: 4096})
	}
	return its
}

func budgetRow(suite string, its []budget.Item, cap int) tape.EvalSuiteSummary {
	ok, cut := 0, 0
	for _, it := range its {
		if it.Correct {
			ok++
		}
		if it.Capped {
			cut++
		}
	}
	lo, hi := wilson(ok, len(its))
	m := budget.Build(its, cap).Metrics()
	m["cap_hits"], m["no_answer"], m["median_output_tokens"], m["median_wall_s"] = float64(cut), float64(cut), 900, 12
	return tape.EvalSuiteSummary{Suite: suite, DataSHA256: strings.Repeat("c", 64), N: len(its), Correct: ok, WilsonLo: lo, WilsonHi: hi, Metrics: m}
}

// flat is a card with its frame and line breaks folded out, so a sentence the
// card wrapped can be looked for whole.
func flat(card string) string {
	return strings.Join(strings.Fields(strings.NewReplacer("│", " ").Replace(card)), " ")
}

func evalCapBoundExample() *tape.RunSummary {
	s := evalDefaultExample()
	e := s.Eval
	e.MaxTokens, e.Sandbox = 4096, ""
	e.CapHits, e.NoAnswer = 24+2, 24+2
	e.ReasoningItems, e.ReasoningKnown, e.ReasoningTokens, e.OutputTokens = 110, 120, 150_000, 190_000
	e.Suites = []tape.EvalSuiteSummary{
		budgetRow("kmmlu", budgetItems(24), 4096),
		budgetRow("mmlupro", budgetItems(2), 4096),
	}
	return s
}

func TestCapBoundRowIsMarkedAndSaysWhy(t *testing.T) {
	out := Text(evalCapBoundExample())
	for _, want := range []string{
		"kmmlu       46.7 %* [",
		"mmlupro     46.7 % [", // 2 of 60 cut is under 5 %: no mark
		"* kmmlu: cap-bound: 24 of 60 items hit the cap (max_tokens 4096); the cut items count as wrong",
		"! mmlupro: 2 ended on the 4,096-token cap and count as wrong",
	} {
		// the card wraps a long line: compare with the break folded out
		if !strings.Contains(flat(out), strings.Join(strings.Fields(want), " ")) {
			t.Errorf("the card lacks %q:\n%s", want, out)
		}
	}
	// the cap-bound line replaces the plain cap line of the same suite
	if strings.Contains(out, "! kmmlu: 24 ended on") {
		t.Errorf("a cap-bound row says its cuts twice:\n%s", out)
	}
	if strings.Contains(out, "* mmlupro") {
		t.Errorf("a row under the threshold is marked:\n%s", out)
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := Width(line); w != CardWidth {
			t.Errorf("line %d is %d columns, want %d: %q", i, w, CardWidth, line)
		}
	}
}

func TestBudgetCurveIsPrintedUpToTheCapAndEndsAtTheHeadline(t *testing.T) {
	e := evalCapBoundExample().Eval
	lines := EvalBudget(e)
	got := strings.Join(lines, "\n")
	for _, want := range []string{
		"Budget        correct within B output tokens, over n",
		// derived from budgetItems: 19 of the 20 short answers are <= 1024 tokens
		// (300+40i), 3 of the 8 longer ones <= 2048 (1500, 1750, 2000), all 28 <= 4096
		"kmmlu: 1k 31.7 % · 2k 38.3 % · 4k 46.7 % (cap)",
		"p50 900 tok · p90 4.0k tok",
		"mmlupro: 1k 31.7 % · 2k 38.3 % · 4k 46.7 % (cap)",
	} {
		if !strings.Contains(strings.Join(strings.Fields(got), " "), strings.Join(strings.Fields(want), " ")) {
			t.Errorf("the curve lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "8k") || strings.Contains(got, "16k") {
		t.Errorf("a point above the run's cap:\n%s", got)
	}
	// the last point is the headline: 28 of 60 is 46.7 %, on the row and on the curve
	if !strings.Contains(got, "4k 46.7 % (cap)") || e.Suites[0].Correct != 28 {
		t.Errorf("the curve does not end at the headline:\n%s", got)
	}
	// a row of a tape from before the curve has none, and the card prints none
	old := evalDefaultExample().Eval
	if l := EvalBudget(old); len(l) != 0 {
		t.Errorf("a tape with no curve prints one: %v", l)
	}
	if strings.Contains(Text(evalDefaultExample()), "Budget") {
		t.Error("the plain example card grew a Budget line")
	}
}

func TestBudgetCurveSaysWhenUsageIsMissing(t *testing.T) {
	its := budgetItems(0)
	its[0].Tokens, its[1].Tokens = 0, 0
	e := evalCapBoundExample().Eval
	e.Suites = []tape.EvalSuiteSummary{budgetRow("kmmlu", its, 4096)}
	if got := strings.Join(EvalBudget(e), "\n"); !strings.Contains(got, "no usage on 2") {
		t.Errorf("a missing token count is not said:\n%s", got)
	}
}

// A cap under the floor marks a row that cut nothing, except for a run that
// asked thinking off, whose short replies are the design.
func TestCapUnderTheFloorMarksARowWithNoCut(t *testing.T) {
	s := evalCapBoundExample()
	s.Eval.MaxTokens = 1024
	s.Eval.Suites = []tape.EvalSuiteSummary{budgetRow("kmmlu", budgetItems(0)[:60], 1024)}
	s.Eval.Suites[0].Metrics["cap_hits"] = 0
	out := Text(s)
	if !strings.Contains(flat(out), "kmmlu: cap-bound: 0 of 60 items hit the cap (max_tokens 1024), and the cap is below the 4096-token floor") {
		t.Errorf("the floor is not said:\n%s", out)
	}
	s.Eval.Thinking = tape.ThinkingOff
	if strings.Contains(Text(s), "cap-bound") {
		t.Errorf("a thinking-off run with no cut item is not cap-bound:\n%s", Text(s))
	}
}

// The row line judges a row by the run's own mode (ttfix, 2026-12-07): a
// thinking-off run with a small cap and no cut item is not marked, a thinking
// run is, and with no run there is no mode to mark by.
func TestEvalSuiteLineJudgesByTheRunsMode(t *testing.T) {
	row := budgetRow("kmmlu", budgetItems(0)[:60], 1024)
	row.Metrics["cap_hits"] = 0
	e := &tape.EvalSummary{Thinking: tape.ThinkingOff, MaxTokens: 1024}
	if got := EvalSuiteLine(row, e); strings.Contains(got, "*") {
		t.Errorf("a thinking-off run with no cut item is not marked: %q", got)
	}
	e.Thinking = tape.ThinkingDefault
	if got := EvalSuiteLine(row, e); !strings.Contains(got, "%*") {
		t.Errorf("a thinking run under the floor is marked: %q", got)
	}
	if got := EvalSuiteLine(row, nil); strings.Contains(got, "*") {
		t.Errorf("with no run there is no mode, so no floor: %q", got)
	}
	// cut items mark a row whatever the mode
	row.Metrics["cap_hits"] = 10
	if got := EvalSuiteLine(row, &tape.EvalSummary{Thinking: tape.ThinkingOff, MaxTokens: 1024}); !strings.Contains(got, "%*") {
		t.Errorf("10 cut items of 60 mark a thinking-off row too: %q", got)
	}
}

func TestCapBoundTextGolden(t *testing.T) {
	golden(t, "eval-capbound-example.txt", []byte(Text(evalCapBoundExample())))
}

func TestCapBoundAgentAndVerdictRowsAreNotMarked(t *testing.T) {
	e := evalKogenExample().Eval
	for i := range e.Suites {
		e.Suites[i].Metrics["cap_hits"] = 30 // every row, as if all were cut
	}
	got := strings.Join(EvalCapBound(e), "\n")
	for _, bad := range []string{"kogen:stay", "kogen:clean", "kogen:health"} {
		if strings.Contains(got, bad) {
			t.Errorf("%s is a verdict every reply gets, not a score the cap acts on:\n%s", bad, got)
		}
	}
	if !strings.Contains(got, "kogen: cap-bound") || !strings.Contains(got, "kogen/follow: cap-bound") {
		t.Errorf("the suite and family rows are cap-bound:\n%s", got)
	}
}

// A timed-out item (2026-12-07) is counted apart on the card beside the cap
// and no-answer counts, and the curve says it is in no point. The row is built
// as eval.Run writes it: the item in n and not correct, the count in Metrics.
func TestTimedOutItemsAreCountedApartOnTheCardAndTheCurve(t *testing.T) {
	its := budgetItems(2)
	// replace the last two wrong answers by two that never got a reply
	its[len(its)-3], its[len(its)-4] = budget.Item{TimedOut: true}, budget.Item{TimedOut: true}
	s := evalCapBoundExample()
	row := budgetRow("kmmlu", its, 4096)
	row.Metrics[budget.MetricTimedOut] = 2
	s.Eval.Suites = []tape.EvalSuiteSummary{row}
	out := Text(s)
	for _, want := range []string{
		"! kmmlu: 2 got no reply within the per-item wall limit and count as wrong",
		"2 timed out, in no point",
	} {
		if !strings.Contains(flat(out), strings.Join(strings.Fields(want), " ")) {
			t.Errorf("the card lacks %q:\n%s", want, out)
		}
	}
	// no timeouts, no line: the plain example card says nothing of them
	if strings.Contains(Text(evalCapBoundExample()), "timed out") || strings.Contains(Text(evalCapBoundExample()), "wall limit") {
		t.Error("a card with no timed-out item mentions them")
	}
	// a card from before the count has no key, and prints no line
	delete(row.Metrics, budget.MetricTimedOut)
	if l := EvalQualifiers(&tape.EvalSummary{Suites: []tape.EvalSuiteSummary{row}}); strings.Contains(strings.Join(l, "\n"), "wall limit") {
		t.Errorf("qualifiers %v", l)
	}
}

// The k of a printed token count is 1024, the same as the budget labels of its
// line, so the p90 of a run capped at 4k reads "4.0k", not "4.1k".
func TestEvalTokensUsesK1024(t *testing.T) {
	for v, want := range map[float64]string{820: "820", 1000: "1000", 1023: "1023", 1024: "1.0k", 1536: "1.5k", 4096: "4.0k", 65536: "64.0k"} {
		got := evalTokens(v)
		if got != want {
			t.Errorf("evalTokens(%v) = %q, want %q", v, got, want)
		}
		if v >= 1024 && int(v)%1024 == 0 {
			if label := budget.Label(int(v)); !strings.HasPrefix(got, strings.TrimSuffix(label, "k")+".") {
				t.Errorf("evalTokens(%v) = %q does not read as the budget label %q", v, got, label)
			}
		}
	}
}
