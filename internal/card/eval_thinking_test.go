package card

import (
	"math"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// evalDefaultExample is a run of the thinking standard (2026-11-26): no
// thinking switch sent, a 16384-token cap, reasoning observed on most items.
func evalDefaultExample() *tape.RunSummary {
	s := evalExample()
	s.Model = tape.ModelInfo{FileName: "ernie-5.5-flash.gguf", Quant: "Q4_K_M"}
	e := s.Eval
	e.Thinking, e.MaxTokens = tape.ThinkingDefault, 16384
	e.ReasoningItems, e.ReasoningKnown, e.ReasoningTokens, e.OutputTokens = 1010, 1034, 2_900_000, 3_400_000
	e.CapHits, e.NoAnswer = 11, 7
	cost := func(cap, noans, tok, wall float64) map[string]float64 {
		return map[string]float64{"cap_hits": cap, "no_answer": noans, "median_output_tokens": tok, "median_wall_s": wall}
	}
	e.Suites[0].Metrics, e.Suites[0].ParseFail = cost(6, 4, 2400, 61), 0
	e.Suites[1].Metrics, e.Suites[1].ParseFail = cost(5, 3, 3100, 78), 0
	e.Suites[2].Metrics = cost(0, 0, 1800, 45)
	e.Suites[3].Metrics = cost(0, 0, 1800, 45)
	return s
}

func TestEvalRowNameCarriesTheThinkingMode(t *testing.T) {
	for _, c := range []struct {
		thinking string
		old      bool
		want     string
	}{
		{"default", false, "ernie-5.5-flash.gguf [llama-server, Q4_K_M] / thinking default"},
		{"off", false, "ernie-5.5-flash.gguf [llama-server, Q4_K_M] / thinking off"},
		{"high", false, "ernie-5.5-flash.gguf [llama-server, Q4_K_M] / thinking high"},
		{"off", true, "ernie-5.5-flash.gguf [llama-server, Q4_K_M] / thinking off (requested)"},
	} {
		s := evalDefaultExample()
		s.Eval.Thinking = c.thinking
		if c.old {
			s.Eval.MaxTokens, s.Eval.ReasoningItems, s.Eval.ReasoningKnown = 0, 0, 0
		}
		if got := EvalRowName(s); got != c.want {
			t.Errorf("%s old=%v: row name %q, want %q", c.thinking, c.old, got, c.want)
		}
	}
}

func TestEvalObservedLine(t *testing.T) {
	asked := 450 + 420 + 164 // each suite once: humaneval's plus row is the same items
	for _, c := range []struct {
		name string
		edit func(e *tape.EvalSummary)
		want string
	}{
		{"default with usage", func(e *tape.EvalSummary) {}, "reasoning on 1010 of 1034 items, 85 % of output tokens"},
		{"no usage reported is n/a, not 0", func(e *tape.EvalSummary) { e.ReasoningKnown, e.ReasoningTokens, e.OutputTokens = 0, 0, 0 }, "reasoning on 1010 of 1034 items, reasoning share of output tokens n/a"},
		{"usage on some items only", func(e *tape.EvalSummary) { e.ReasoningKnown = 500 }, "reasoning on 1010 of 1034 items, 85 % of output tokens (usage on 500)"},
		{"off that still reasoned", func(e *tape.EvalSummary) { e.Thinking = "off"; e.ReasoningItems = 12 }, "off requested, reasoning seen on 12 items, 85 % of output tokens"},
		{"off with none seen", func(e *tape.EvalSummary) { e.Thinking = "off"; e.ReasoningItems = 0 }, "reasoning on 0 of 1034 items, 85 % of output tokens"},
		{"an older tape recorded none", func(e *tape.EvalSummary) {
			e.Thinking, e.MaxTokens, e.ReasoningItems, e.ReasoningKnown = "off", 0, 0, 0
		}, "reasoning unknown (this tape recorded none)"},
	} {
		e := evalDefaultExample().Eval
		c.edit(e)
		if got := EvalObserved(e); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := evalAsked(evalDefaultExample().Eval); got != asked {
		t.Errorf("asked %d, want %d", got, asked)
	}
}

func TestEvalCostBesideEachScore(t *testing.T) {
	out := Text(evalDefaultExample())
	for _, want := range []string{
		"kmmlu       72.9 % [68.6, 76.8] n=450  med 2.4k tok · 61 s",
		"mmlupro     74.5 % [70.1, 78.5] n=420  med 3.1k tok · 78 s",
		"humaneval+  92.1 % [86.9, 95.3] n=164  med 1.8k tok · 45 s",
		"Request       temperature 0 · seed 0 · thinking default",
		"Cap           16,384 tokens, reasoning and answer",
		"! kmmlu: 6 ended on the 16,384-token cap and count as wrong",
		"! kmmlu: 4 had reasoning and no answer text and count as wrong",
		"! mmlupro: 5 ended on the 16,384-token cap and count as wrong",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the card lacks %q:\n%s", want, out)
		}
	}
	if got := EvalSuiteCost(tape.EvalSuiteSummary{}); got != "" {
		t.Errorf("an older tape has no cost: %q", got)
	}
	if got := EvalSuiteCost(tape.EvalSuiteSummary{Metrics: map[string]float64{"median_output_tokens": 640, "median_wall_s": 130}}); got != "med 640 tok · 2.2 min" {
		t.Errorf("cost %q", got)
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := Width(line); w != CardWidth {
			t.Errorf("line %d is %d columns, want %d: %q", i, w, CardWidth, line)
		}
	}
}

func TestEvalDefaultTextGolden(t *testing.T) {
	golden(t, "eval-default-example.txt", []byte(Text(evalDefaultExample())))
}

// evalKogenExample is a kogen run's summary the way eval.Run writes it.
func evalKogenExample() *tape.RunSummary {
	s := evalDefaultExample()
	s.Eval.Sandbox = ""
	s.Eval.ReasoningItems, s.Eval.ReasoningKnown, s.Eval.ReasoningTokens, s.Eval.OutputTokens = 38, 40, 41_000, 60_000
	h := strings.Repeat("b", 64)
	row := func(family, variant string, n, ok int, m map[string]float64) tape.EvalSuiteSummary {
		lo, hi := wilson(ok, n)
		return tape.EvalSuiteSummary{Suite: "kogen", Family: family, Variant: variant, DataSHA256: h, N: n, Correct: ok, WilsonLo: lo, WilsonHi: hi, Metrics: m}
	}
	// 2026-12-07: the one cut item is the stay family's. Before, every row
	// said cap_hits 1 (one per family row, four over ten-item rows), a figure
	// the run could not have written; with the cap-bound rule it would have
	// marked four rows for one cut item.
	cost := func(extra map[string]float64) map[string]float64 {
		m := map[string]float64{"cap_hits": 1, "no_answer": 0, "median_output_tokens": 1500, "median_wall_s": 38}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	none := map[string]float64{"cap_hits": 0}
	s.Eval.Suites = []tape.EvalSuiteSummary{
		row("", "", 40, 28, cost(map[string]float64{"replies": 40, "replies_stay": 10, "leak_replies": 5, "leak_replies_stay": 2, "leak_runs_total": 7})),
		row("stay", "", 10, 9, cost(nil)),
		row("follow", "", 10, 6, cost(none)),
		row("facts", "", 10, 7, cost(none)),
		row("clean", "", 10, 6, cost(none)),
		row("", "stay", 40, 36, cost(nil)),
		row("", "clean", 40, 33, cost(nil)),
		row("", "health", 40, 40, map[string]float64{"byte_faults": 0}),
	}
	return s
}

func TestEvalKogenRowsAndLines(t *testing.T) {
	out := Text(evalKogenExample())
	for _, want := range []string{
		"kogen         70.0 % [54.6, 81.9] n=40  med 1.5k tok · 38 s",
		"kogen/follow  60.0 % [31.3, 83.2] n=10  med 1.5k tok · 38 s",
		"kogen:clean   82.5 % [68.1, 91.3] n=40  med 1.5k tok · 38 s",
		"leak runs: 5 of 40 replies (7 runs) · stay 2/10 · other 3/30",
		"engine health: byte_faults 0 over 40 replies, 40 replies clean",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the card lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "kogen:health") {
		t.Errorf("health prints as its own line, not a row:\n%s", out)
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := Width(line); w != CardWidth {
			t.Errorf("line %d is %d columns, want %d: %q", i, w, CardWidth, line)
		}
	}
}

func TestEvalKogenTextGolden(t *testing.T) {
	golden(t, "eval-kogen-example.txt", []byte(Text(evalKogenExample())))
}

// wilson is the 95 % Wilson interval, as internal/eval.Wilson computes it.
func wilson(k, n int) (float64, float64) {
	const z = 1.959963984540054
	p, nf := float64(k)/float64(n), float64(n)
	d := 1 + z*z/nf
	c := p + z*z/(2*nf)
	r := z * math.Sqrt(p*(1-p)/nf+z*z/(4*nf*nf))
	return (c - r) / d, (c + r) / d
}
