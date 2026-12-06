package card

import (
	"strings"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// evalExample is an eval run of the four suite rows with the figures of the
// ds41-flash-q3km run in modelbench's py-results (the intervals are
// summary.py's wilson()).
func evalExample() *tape.RunSummary {
	hash := strings.Repeat("a", 64)
	return &tape.RunSummary{
		ID: "20261124-100000-qwen", ToktapeVersion: "test", Mode: tape.ModeEval, Concurrency: 1,
		StartedAt: time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC), FinishedAt: time.Date(2026, 11, 24, 11, 0, 0, 0, time.UTC),
		Server: tape.ServerInfo{Kind: tape.ServerLlamaCPP, URL: "http://127.0.0.1:8080"},
		Model:  tape.ModelInfo{FileName: "qwen.gguf", Quant: "Q4_K_M"},
		Eval: &tape.EvalSummary{
			Temperature: 0, Seed: 0, Thinking: "off", Sandbox: "container",
			Suites: []tape.EvalSuiteSummary{
				{Suite: "kmmlu", DataSHA256: hash, N: 450, Correct: 328, WilsonLo: 0.6860078010945482, WilsonHi: 0.7678951995431262, ParseFail: 1},
				{Suite: "mmlupro", DataSHA256: hash, N: 420, Correct: 313, WilsonLo: 0.7014737512007398, WilsonHi: 0.7845570409348964, ParseFail: 1},
				{Suite: "humaneval", Variant: "base", DataSHA256: hash, N: 164, Correct: 158, WilsonLo: 0.9224898674196531, WilsonHi: 0.9831266650694995},
				{Suite: "humaneval", Variant: "plus", DataSHA256: hash, N: 164, Correct: 151, WilsonLo: 0.8691122253448447, WilsonHi: 0.9530922580992546},
			},
		},
	}
}

func TestEvalSuiteLines(t *testing.T) {
	s := evalExample()
	for i, want := range []string{
		"kmmlu       72.9 % [68.6, 76.8] n=450",
		"mmlupro     74.5 % [70.1, 78.5] n=420",
		"humaneval   96.3 % [92.2, 98.3] n=164",
		"humaneval+  92.1 % [86.9, 95.3] n=164",
	} {
		if got := EvalSuiteLine(s.Eval.Suites[i], s.Eval); got != want {
			t.Errorf("line %d = %q, want %q", i, got, want)
		}
	}
	if got := EvalSuiteLine(tape.EvalSuiteSummary{Suite: "kmmlu"}, s.Eval); got != "kmmlu       ?  n=0" {
		t.Errorf("a suite with no answered item has no figure: %q", got)
	}
}

func TestEvalTextIsTheEvalCard(t *testing.T) {
	out := Text(evalExample())
	for _, want := range []string{
		"mmlupro     74.5 % [70.1, 78.5] n=420",
		"humaneval+  92.1 % [86.9, 95.3] n=164",
		"Request       temperature 0 · seed 0 · thinking off",
		"Code          ran in a container sandbox",
		"! kmmlu: 1 replies had no answer letter and count as wrong",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the card lacks %q:\n%s", want, out)
		}
	}
	// nothing of the token card: this run streamed no token
	for _, bad := range []string{"Decode", "TTFT", "Context", "MEMORY", "FLAGS", "Prefill", "tok/s"} {
		if strings.Contains(out, bad) {
			t.Errorf("the eval card contains %q:\n%s", bad, out)
		}
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := Width(line); w != CardWidth {
			t.Errorf("line %d is %d columns, want %d: %q", i, w, CardWidth, line)
		}
	}
}

func TestEvalTextGolden(t *testing.T) {
	golden(t, "eval-example.txt", []byte(Text(evalExample())))
}

func TestEvalQualifiersSayEachCountOnce(t *testing.T) {
	e := evalExample().Eval
	e.Suites[2].ParseFail, e.Suites[3].ParseFail = 2, 2
	e.Suites[1].Errors, e.Suites[1].ThinkLeak = 3, 4
	got := strings.Join(EvalQualifiers(e), "\n")
	want := strings.Join([]string{
		"kmmlu: 1 replies had no answer letter and count as wrong",
		"mmlupro: 1 replies had no answer letter and count as wrong",
		"mmlupro: 3 items got no answer and are not in n",
		"mmlupro: 4 replies carried reasoning although thinking was asked off",
		"humaneval: 2 replies had no code block, so the whole reply was run",
	}, "\n")
	if got != want {
		t.Errorf("qualifiers:\n%s\nwant:\n%s", got, want)
	}
	if q := EvalQualifiers(&tape.EvalSummary{}); len(q) != 0 {
		t.Errorf("a clean run has none: %v", q)
	}
}

func TestEvalTextWithoutAnySummaryPrintsQuestionMarks(t *testing.T) {
	out := Text(&tape.RunSummary{Mode: tape.ModeEval, Concurrency: 1})
	if !strings.Contains(out, "no suite ?") || !strings.Contains(out, "thinking ?") {
		t.Errorf("unknown is `?`:\n%s", out)
	}
}

func TestEvalJSONAndMarkdown(t *testing.T) {
	s := evalExample()
	b, err := JSON(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "no_proc_view") || !strings.Contains(string(b), `"caveats": []`) || !strings.Contains(string(b), `"mode": "eval"`) {
		t.Errorf("an eval tape's JSON carries a token-stream caveat:\n%s", b)
	}
	md := Markdown(s)
	if strings.Contains(md, "llama-bench") || strings.Contains(md, "Reproduce") {
		t.Errorf("an eval tape's markdown carries the token-stream table:\n%s", md)
	}
}

func TestEvalSuiteLabel(t *testing.T) {
	for _, c := range []struct {
		s    tape.EvalSuiteSummary
		want string
	}{
		{tape.EvalSuiteSummary{Suite: "humaneval", Variant: "plus"}, "humaneval+"},
		{tape.EvalSuiteSummary{Suite: "humaneval", Variant: "base"}, "humaneval"},
		{tape.EvalSuiteSummary{Suite: "kmmlu"}, "kmmlu"},
	} {
		if got := EvalSuiteLabel(c.s); got != c.want {
			t.Errorf("EvalSuiteLabel(%+v) = %q, want %q", c.s, got, c.want)
		}
	}
}
