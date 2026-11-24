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

// evalLabelW is the width of the suite column: "humaneval+" is the longest.
const evalLabelW = 10

// EvalSuiteLabel is the name a suite row wears: HumanEval's two test sets are
// "humaneval" (the base tests) and "humaneval+" (the plus tests).
func EvalSuiteLabel(s tape.EvalSuiteSummary) string {
	if s.Suite == "humaneval" && s.Variant == "plus" {
		return "humaneval+"
	}
	return s.Suite
}

// EvalSuiteLine is one suite's row: "mmlupro     74.5 % [70.1, 78.5] n=420".
// A suite with no answered item has no figure: its accuracy is "?".
func EvalSuiteLine(s tape.EvalSuiteSummary) string {
	label := fmt.Sprintf("%-*s", evalLabelW, EvalSuiteLabel(s))
	if s.N == 0 {
		return fmt.Sprintf("%s  %s  n=0", label, unknown)
	}
	return fmt.Sprintf("%s  %.1f %% [%.1f, %.1f] n=%d", label,
		100*float64(s.Correct)/float64(s.N), 100*s.WilsonLo, 100*s.WilsonHi, s.N)
}

// evalNotes are the facts a reader needs beside the figures, each from the
// summary: what was sent, where the code ran, and every count that qualifies a
// row (a reply with no answer letter, an item that got no answer, reasoning
// that came back with thinking off).
func evalNotes(e *tape.EvalSummary) []string {
	var out []string
	thinking := e.Thinking
	if thinking == "" {
		thinking = unknown
	}
	out = append(out, field("Request", speedLabelW, " · ",
		fmt.Sprintf("temperature %g", e.Temperature), fmt.Sprintf("seed %d", e.Seed), "thinking "+thinking)...)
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
	}
	return out
}

// evalText renders the text card of an eval run.
func evalText(s *tape.RunSummary) string {
	e := s.Eval
	if e == nil {
		e = &tape.EvalSummary{}
	}
	var figures []string
	for _, suite := range e.Suites {
		figures = append(figures, EvalSuiteLine(suite))
	}
	if len(figures) == 0 {
		figures = []string{"no suite " + unknown}
	}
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
