package card

import (
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/eval/toolcall"
	"github.com/midagedev/toktape/internal/tape"
)

// evalToolsExample is a made-up tools run of sixty items, four in flight: 53
// right, seven wrong under four codes.
func evalToolsExample() *tape.RunSummary {
	s := evalExample()
	s.Concurrency = 4
	s.Eval = &tape.EvalSummary{Thinking: tape.ThinkingDefault, MaxTokens: 8192, OutputTokens: 3000, ReasoningKnown: 60}
	row := func(family string, n, correct int, fails map[string]float64) {
		m := map[string]float64{"median_output_tokens": 40, "median_wall_s": 2}
		for code, k := range fails {
			m[toolcall.MetricFail+code] = k
		}
		s.Eval.Suites = append(s.Eval.Suites, tape.EvalSuiteSummary{Suite: "tools", Family: family, N: n, Correct: correct, WilsonLo: 0.5, WilsonHi: 0.99, Metrics: m})
	}
	row("", 60, 53, map[string]float64{"no_call": 2, "wrong_args": 3, "extra_call": 1, "called_when_not_needed": 1})
	row("args", 10, 9, map[string]float64{"wrong_args": 1})
	row("pick", 10, 10, nil)
	row("two", 10, 7, map[string]float64{"no_call": 2, "extra_call": 1})
	row("none", 10, 9, map[string]float64{"called_when_not_needed": 1})
	row("escape", 10, 8, map[string]float64{"wrong_args": 2})
	row("result", 10, 10, nil)
	return s
}

func TestEvalToolsCard(t *testing.T) {
	s := evalToolsExample()
	out := Text(s)
	flat := strings.Join(strings.Fields(strings.NewReplacer("│", " ", "|", " ").Replace(out)), " ")
	for _, want := range []string{
		"tools 88.3 % [50.0, 99.0] n=60",
		"tools/args 90.0 %", "tools/pick 100.0 %", "tools/two 70.0 %", "tools/none 90.0 %", "tools/escape 80.0 %", "tools/result 100.0 %",
		"tools: 7 of 60 wrong · no_call 2 (two 2) · wrong_args 3 (args 1, escape 2) · extra_call 1 (two 1) · called_when_not_needed 1 (none 1)",
		"reasoning on 0 of 60 items", // the families are the same sixty items
		"Parallel 4 items in flight",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("the card lacks %q:\n%s", want, out)
		}
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := Width(line); w != CardWidth {
			t.Errorf("line %d is %d columns, want %d: %q", i, w, CardWidth, line)
		}
	}
	golden(t, "eval-tools-example.txt", []byte(out))
}

// A run of one item at a time, and a run without the tools suite, print neither
// line: the cards of older tapes stay as they were.
func TestEvalCardWithoutTheNewLines(t *testing.T) {
	for _, n := range []int{0, 1} {
		s := evalExample()
		s.Concurrency = n
		if out := Text(s); strings.Contains(out, "in flight") || strings.Contains(out, "wrong ·") {
			t.Errorf("concurrency %d:\n%s", n, out)
		}
	}
	if got := toolsLines(&tape.EvalSummary{Suites: []tape.EvalSuiteSummary{{Suite: "tools", N: 3, Correct: 3}}}); len(got) != 1 || got[0] != "tools: 0 of 3 wrong" {
		t.Errorf("a clean run: %q", got)
	}
	if got := toolsLines(&tape.EvalSummary{Suites: []tape.EvalSuiteSummary{{Suite: "tools"}}}); got != nil {
		t.Errorf("no answered item, no line: %q", got)
	}
}
