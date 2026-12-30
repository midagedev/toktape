package card

import (
	"fmt"
	"sort"
	"strings"

	"github.com/midagedev/toktape/internal/tape"
)

// The card of a `toktape agent` run. It is an eval tape whose items are
// episodes, so it keeps the eval card's frame and row name, and prints what an
// episode has instead of what an answer has: how it ended, its turns, its tool
// calls, and what a solved one cost.

// Metric names internal/agent records on a summary row.
const (
	agentMedianTurns  = "median_turns"
	agentMedianCalls  = "median_calls"
	agentSolvedTokens = "median_out_tokens_pass"
	agentSolvedWall   = "median_wall_s_pass"
	agentTurns        = "turns_answered"
	agentFirstN       = "first_trial_n"
	agentFirstSolved  = "first_trial_correct"
)

// agentOutcomes are the endings of an episode in n, in the order the card
// prints them, by the name the card gives each.
var agentOutcomes = []struct{ key, name string }{
	{tape.OutcomePass, "solved"}, {tape.OutcomeWrong, "wrong"}, {tape.OutcomeBudget, "budget"},
	{tape.OutcomeFormat, "format"}, {tape.OutcomeNoDone, "no-done"},
}

// agentRow is the suite's own row of an agent run, nil when the summary has none.
func agentRow(e *tape.EvalSummary) *tape.EvalSuiteSummary {
	for i := range e.Suites {
		if r := &e.Suites[i]; r.Agent != nil && r.Family == "" && r.Variant == "" {
			return r
		}
	}
	return nil
}

func isAgentRun(e *tape.EvalSummary) bool { return agentRow(e) != nil }

// agentScore is a row's score: "21/28  75.0 % [56.6, 87.3]". The interval is
// over the first trials alone, so a run of several prints their count beside it:
// "60/84  71.4 %, first trials 21/28 [56.6, 87.3]".
func agentScore(r *tape.EvalSuiteSummary) string {
	if r.N == 0 {
		return unknown + "  n=0"
	}
	score := fmt.Sprintf("%d/%d  %.1f %%", r.Correct, r.N, 100*float64(r.Correct)/float64(r.N))
	first, known := r.Metrics[agentFirstN]
	switch {
	case r.Agent.Trials <= 1 || !known:
		return fmt.Sprintf("%s [%.1f, %.1f]", score, 100*r.WilsonLo, 100*r.WilsonHi)
	case first == 0:
		return score + ", no first trial in n"
	}
	return fmt.Sprintf("%s, first trials %.0f/%.0f [%.1f, %.1f]", score, r.Metrics[agentFirstSolved], first, 100*r.WilsonLo, 100*r.WilsonHi)
}

// agentMedian is a median the row may not hold: "?" then.
func agentMedian(r *tape.EvalSuiteSummary, key string, show func(float64) string) string {
	v, ok := r.Metrics[key]
	if !ok {
		return unknown
	}
	return show(v)
}

func agentCount(v float64) string { return strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0") }

func agentWall(v float64) string {
	if v >= 90 {
		return fmt.Sprintf("%.1f min", v/60)
	}
	if v < 10 {
		return fmt.Sprintf("%.1f s", v)
	}
	return fmt.Sprintf("%.0f s", v)
}

// agentObserved is what the turns showed of reasoning, whatever the run asked:
// the turns that carried it, and its share of the output tokens.
func agentObserved(e *tape.EvalSummary, r *tape.EvalSuiteSummary) []string {
	head := fmt.Sprintf("reasoning on %s", plural(e.ReasoningItems, "turn"))
	if n, ok := r.Metrics[agentTurns]; ok {
		head = fmt.Sprintf("reasoning on %d of %s", e.ReasoningItems, plural(int(n), "turn"))
	}
	if e.Thinking == tape.ThinkingOff && e.ReasoningItems > 0 {
		head = "off requested, " + head
	}
	if e.ReasoningKnown == 0 || e.OutputTokens == 0 {
		return []string{head, "share of output tokens n/a"}
	}
	return []string{head, fmt.Sprintf("%.0f %% of output tokens", 100*float64(e.ReasoningTokens)/float64(e.OutputTokens))}
}

// agentText renders the text card of an agent run.
func agentText(s *tape.RunSummary) string {
	e := s.Eval
	r := agentRow(e)
	a := r.Agent

	figures := wrapMarked("", EvalRowName(s))
	figures = append(figures, field("Solved", speedLabelW, " · ", agentScore(r))...)
	if a.Trials > 1 {
		figures = append(figures, field("", speedLabelW, " · ", plural(a.Tasks, "task"), fmt.Sprintf("%d trials each", a.Trials), "interval of first trials")...)
	} else {
		figures = append(figures, field("", speedLabelW, " · ", plural(a.Tasks, "task"), "one trial each", "95 % interval")...)
	}
	known := map[string]bool{tape.OutcomeEnv: true}
	var ends []string
	for _, o := range agentOutcomes {
		known[o.key] = true
		if n := a.Outcomes[o.key]; n > 0 {
			ends = append(ends, fmt.Sprintf("%s %d", o.name, n))
		}
	}
	var other []string
	for k, n := range a.Outcomes { // an ending this build has no name for still counts in n
		if !known[k] {
			other = append(other, fmt.Sprintf("%s %d", k, n))
		}
	}
	sort.Strings(other)
	if ends = append(ends, other...); len(ends) == 0 {
		ends = []string{unknown}
	}
	figures = append(figures, field("Ended", speedLabelW, " · ", ends...)...)
	if r.Errors > 0 {
		figures = append(figures, field("Not in n", speedLabelW, " · ", fmt.Sprintf("env %d", r.Errors), "the server or the sandbox failed")...)
	}
	figures = append(figures, field("Episode", speedLabelW, " · ",
		"median "+agentMedian(r, agentMedianTurns, agentCount)+" turns",
		agentMedian(r, agentMedianCalls, agentCount)+" tool calls")...)
	figures = append(figures, field("Solved one", speedLabelW, " · ",
		"median "+agentMedian(r, agentSolvedTokens, func(v float64) string { return groupThousands(int(v + 0.5)) })+" output tokens",
		agentMedian(r, agentSolvedWall, agentWall))...)

	var families []string
	for i := range e.Suites {
		if f := &e.Suites[i]; f.Agent != nil && f.Family != "" {
			line := field(f.Family, speedLabelW, " · ", agentScore(f))
			if f.Errors > 0 {
				line = field(f.Family, speedLabelW, " · ", agentScore(f), fmt.Sprintf("env %d", f.Errors))
			}
			families = append(families, line...)
		}
	}

	tail := field("Request", speedLabelW, " · ", fmt.Sprintf("temperature %g", e.Temperature), fmt.Sprintf("seed %d", e.Seed), "thinking "+EvalThinkingLabel(e))
	if e.MaxTokens > 0 {
		tail = append(tail, field("Cap", speedLabelW, " · ", groupThousands(e.MaxTokens)+" tokens a turn, reasoning and answer")...)
	}
	tail = append(tail, field("Observed", speedLabelW, " · ", agentObserved(e, r)...)...)
	if e.CapHits > 0 {
		tail = append(tail, field("", speedLabelW, " · ", plural(e.CapHits, "turn")+" ended on the token cap")...)
	}
	if e.Sandbox != "" {
		tail = append(tail, field("Commands", speedLabelW, " · ", "ran in a "+e.Sandbox+" sandbox")...)
	}
	for _, w := range s.Warnings {
		tail = append(tail, wrapMarked("! ", w)...)
	}
	if note := strings.TrimSpace(s.Note); note != "" {
		tail = append(tail, wrapMarked("", note)...)
	}

	sections := [][]string{{headerLine(s)}, identitySection(s), figures}
	if len(families) > 0 {
		sections = append(sections, families)
	}
	return decisionFrame(append(sections, tail, []string{center(footerText, innerWidth)}))
}
