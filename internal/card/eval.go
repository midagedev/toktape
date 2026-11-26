package card

import (
	"fmt"
	"strings"

	"github.com/midagedev/toktape/internal/tape"
)

// The eval card (2026-11-24) is what an eval run prints: no token stream, so
// no Decode or TTFT, but the accuracy of each suite with the interval it
// carries. A single number without its interval is never printed: a few hundred
// items move several points between runs, and the Wilson 95 % interval is the
// width of that. It uses the decision card's frame and reads RunSummary.Eval
// only, so a tape from another engine on the same suites reads the same way.

// evalLabelW is the narrowest suite column: "humaneval+" is the longest of
// the default suites. A card that holds kogen's rows widens it to its longest
// label ("kogen/follow").
const evalLabelW = 10

// kogenHealth is the verdict every kogen reply gets for its bytes. It prints
// as the engine-health line, not as an accuracy row.
const kogenHealth = "health"

// EvalSuiteLabel is the name a suite row wears: HumanEval's two test sets are
// "humaneval" (the base tests) and "humaneval+" (the plus tests); kogen's
// rows are "kogen" (every item), "kogen/<family>" and "kogen:<scorer>" (a
// verdict every reply gets).
func EvalSuiteLabel(s tape.EvalSuiteSummary) string {
	switch {
	case s.Suite == "humaneval" && s.Variant == "plus":
		return "humaneval+"
	case s.Suite == "kogen" && s.Family != "":
		return "kogen/" + s.Family
	case s.Suite == "kogen" && s.Variant != "":
		return "kogen:" + s.Variant
	}
	return s.Suite
}

// EvalSuiteLine is one suite's row: "mmlupro     74.5 % [70.1, 78.5] n=420".
// A suite with no answered item has no figure: its accuracy is "?".
func EvalSuiteLine(s tape.EvalSuiteSummary) string { return evalSuiteLine(s, evalLabelW) }

func evalSuiteLine(s tape.EvalSuiteSummary, labelW int) string {
	label := fmt.Sprintf("%-*s", labelW, EvalSuiteLabel(s))
	if s.N == 0 {
		return fmt.Sprintf("%s  %s  n=0", label, unknown)
	}
	return fmt.Sprintf("%s  %.1f %% [%.1f, %.1f] n=%d", label,
		100*float64(s.Correct)/float64(s.N), 100*s.WilsonLo, 100*s.WilsonHi, s.N)
}

// EvalSuiteCost is what an item of the suite cost, beside its score:
// "med 1.2k tok · 31 s". "" when the run recorded neither (an older tape).
func EvalSuiteCost(s tape.EvalSuiteSummary) string {
	var parts []string
	if v, ok := s.Metrics["median_output_tokens"]; ok && v > 0 {
		if v >= 1000 {
			parts = append(parts, fmt.Sprintf("%.1fk tok", v/1000))
		} else {
			parts = append(parts, fmt.Sprintf("%.0f tok", v))
		}
	}
	if v, ok := s.Metrics["median_wall_s"]; ok {
		if v >= 90 {
			parts = append(parts, fmt.Sprintf("%.1f min", v/60))
		} else {
			parts = append(parts, fmt.Sprintf("%.0f s", v))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "med " + strings.Join(parts, " · ")
}

// EvalThinkingLabel is how the run's thinking mode reads. A tape from before
// --thinking (the field at "off", and neither a token cap nor an observed
// reasoning record) reads "off (requested), reasoning unknown".
func EvalThinkingLabel(e *tape.EvalSummary) string {
	if e == nil || e.Thinking == "" {
		return unknown
	}
	if evalUnobserved(e) && e.Thinking == tape.ThinkingOff {
		return "off (requested), reasoning unknown"
	}
	return e.Thinking
}

// evalUnobserved is true for a tape that recorded no observed reasoning and
// no token cap: one made before the thinking standard.
func evalUnobserved(e *tape.EvalSummary) bool {
	return e.MaxTokens == 0 && e.ReasoningItems == 0 && e.ReasoningKnown == 0
}

// EvalRowName is what a result is called: "model [server, quant] / thinking
// <mode>". The mode is part of the name, because two results compare only in
// the same mode.
func EvalRowName(s *tape.RunSummary) string {
	kind := string(s.Server.Kind)
	if kind == "" {
		kind = unknown
	}
	return fmt.Sprintf("%s [%s, %s] / thinking %s", orUnknown(ModelLabel(s.Model)), kind, orUnknown(s.Model.Quant), rowThinking(s.Eval))
}

// rowThinking is the mode as the row's name carries it: an older tape's
// "reasoning unknown" is the Observed line's to say, not the name's.
func rowThinking(e *tape.EvalSummary) string {
	if l := EvalThinkingLabel(e); e != nil && evalUnobserved(e) && e.Thinking == tape.ThinkingOff {
		return "off (requested)"
	} else {
		return l
	}
}

// evalAsked is the items the run answered: each suite once, from its own row.
func evalAsked(e *tape.EvalSummary) int {
	n := 0
	for _, s := range e.Suites {
		if s.Suite == "kogen" && (s.Family != "" || s.Variant != "") {
			continue
		}
		if s.Variant == "plus" {
			continue // humaneval's second row is the same items
		}
		n += s.N
	}
	return n
}

// EvalObserved is what came back, whatever the run asked: the items that
// carried reasoning and its share of the output tokens. With no usage
// reported the share is n/a, never 0.
func EvalObserved(e *tape.EvalSummary) string {
	if evalUnobserved(e) {
		return "reasoning unknown (this tape recorded none)"
	}
	var head string
	if e.Thinking == tape.ThinkingOff && e.ReasoningItems > 0 {
		head = fmt.Sprintf("off requested, reasoning seen on %d items", e.ReasoningItems)
	} else {
		head = fmt.Sprintf("reasoning on %d of %d items", e.ReasoningItems, evalAsked(e))
	}
	if e.ReasoningKnown == 0 || e.OutputTokens == 0 {
		return head + ", reasoning share of output tokens n/a"
	}
	out := fmt.Sprintf("%s, %.0f %% of output tokens", head, 100*float64(e.ReasoningTokens)/float64(e.OutputTokens))
	if e.ReasoningKnown < evalAsked(e) {
		out += fmt.Sprintf(" (usage on %d)", e.ReasoningKnown)
	}
	return out
}

// kogenLines are the two lines kogen adds under its rows: the leak line (the
// replies that held a run of another script) and the engine-health line (a
// broken byte is the engine's fault, so it is reported apart and must be 0).
func kogenLines(e *tape.EvalSummary) []string {
	var all, health *tape.EvalSuiteSummary
	for i := range e.Suites {
		s := &e.Suites[i]
		switch {
		case s.Suite != "kogen":
		case s.Family == "" && s.Variant == "":
			all = s
		case s.Variant == kogenHealth:
			health = s
		}
	}
	var out []string
	if all != nil && all.Metrics != nil {
		m := all.Metrics
		replies, stayN := int(m["replies"]), int(m["replies_stay"])
		leak, stay := int(m["leak_replies"]), int(m["leak_replies_stay"])
		out = append(out, wrapMarked("", fmt.Sprintf("leak runs: %d of %d replies (%d runs) · stay %d/%d · other %d/%d",
			leak, replies, int(m["leak_runs_total"]), stay, stayN, leak-stay, replies-stayN))...)
	}
	if health != nil && health.N > 0 {
		faults := health.Metrics["byte_faults"] * float64(health.N)
		out = append(out, wrapMarked("", fmt.Sprintf("engine health: byte_faults %g over %d replies, %d replies clean", faults, health.N, health.Correct))...)
	}
	return out
}

// thinkingMode is the mode word of a thinking label: "off (requested),
// reasoning unknown" is mode "off".
func thinkingMode(label string) string {
	if i := strings.Index(label, " ("); i >= 0 {
		return label[:i]
	}
	return label
}

// evalNotes are the facts a reader needs beside the figures, each from the
// summary: what was sent, where the code ran, and every count that qualifies a
// row (a reply with no answer letter, an item that got no answer, reasoning
// that came back with thinking off).
func evalNotes(e *tape.EvalSummary) []string {
	var out []string
	parts := []string{fmt.Sprintf("temperature %g", e.Temperature), fmt.Sprintf("seed %d", e.Seed),
		"thinking " + thinkingMode(EvalThinkingLabel(e))}
	out = append(out, field("Request", speedLabelW, " · ", parts...)...)
	if e.MaxTokens > 0 {
		out = append(out, field("Cap", speedLabelW, " · ", groupThousands(e.MaxTokens)+" tokens, reasoning and answer")...)
	}
	out = append(out, field("Observed", speedLabelW, " · ", EvalObserved(e))...)
	if e.Sandbox != "" {
		out = append(out, field("Code", speedLabelW, " · ", "ran in a "+e.Sandbox+" sandbox")...)
	}
	return out
}

// EvalQualifiers is one line per count that qualifies a suite's row, empty
// when none does. HumanEval's two rows share their counts, so they are said
// once, under the suite's name.
func EvalQualifiers(e *tape.EvalSummary) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range e.Suites {
		if seen[s.Suite] {
			continue
		}
		seen[s.Suite] = true
		if s.ParseFail > 0 {
			what := "replies had no answer letter and count as wrong"
			if s.Suite == "humaneval" {
				what = "replies had no code block, so the whole reply was run"
			}
			out = append(out, fmt.Sprintf("%s: %d %s", s.Suite, s.ParseFail, what))
		}
		if s.Errors > 0 {
			out = append(out, fmt.Sprintf("%s: %d items got no answer and are not in n", s.Suite, s.Errors))
		}
		if s.ThinkLeak > 0 {
			out = append(out, fmt.Sprintf("%s: %d replies carried reasoning although thinking was asked off", s.Suite, s.ThinkLeak))
		}
		cap := "the token cap"
		if e.MaxTokens > 0 {
			cap = "the " + groupThousands(e.MaxTokens) + "-token cap"
		}
		if n := int(s.Metrics["cap_hits"]); n > 0 {
			out = append(out, fmt.Sprintf("%s: %d ended on %s and count as wrong", s.Suite, n, cap))
		}
		if n := int(s.Metrics["no_answer"]); n > 0 {
			out = append(out, fmt.Sprintf("%s: %d had reasoning and no answer text and count as wrong", s.Suite, n))
		}
	}
	return out
}

// evalText renders the text card of an eval run.
func evalText(s *tape.RunSummary) string {
	e := s.Eval
	if e == nil {
		e = &tape.EvalSummary{}
	}
	labelW := evalLabelW
	for _, suite := range e.Suites {
		labelW = max(labelW, Width(EvalSuiteLabel(suite)))
	}
	figures := wrapMarked("", EvalRowName(s))
	rows := 0
	for _, suite := range e.Suites {
		if suite.Suite == "kogen" && suite.Variant == kogenHealth {
			continue // printed as the engine-health line
		}
		line := evalSuiteLine(suite, labelW)
		if cost := EvalSuiteCost(suite); cost != "" {
			line += "  " + cost
		}
		figures = append(figures, line)
		rows++
	}
	if rows == 0 {
		figures = append(figures, "no suite "+unknown)
	}
	figures = append(figures, kogenLines(e)...)
	sections := [][]string{
		{headerLine(s)},
		identitySection(s),
		figures,
	}
	tail := evalNotes(e)
	for _, q := range EvalQualifiers(e) {
		tail = append(tail, wrapMarked("! ", q)...)
	}
	for _, w := range s.Warnings {
		tail = append(tail, wrapMarked("! ", w)...)
	}
	if note := strings.TrimSpace(s.Note); note != "" {
		tail = append(tail, wrapMarked("", note)...)
	}
	sections = append(sections, tail, []string{center(footerText, innerWidth)})
	return decisionFrame(sections)
}
