package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// sideTape is an agent tape of the given trials by task: 'p' a pass, 'w' a
// wrong answer, 'e' an env end.
func sideTape(name string, results map[string]string, edit func(*tape.Tape)) NamedTape {
	var recs []tape.EvalRecord
	trials := 0
	for _, id := range missing(results, nil) {
		trials = max(trials, len(results[id]))
		for i, c := range results[id] {
			r := tape.EvalRecord{Suite: SuiteName, ItemID: id, Family: "fix", Trial: i, Outcome: tape.OutcomeWrong, Scores: map[string]bool{"": c == 'p'}}
			switch c {
			case 'p':
				r.Outcome = tape.OutcomePass
			case 'e':
				r.Outcome, r.Error = tape.OutcomeEnv, "boom"
			}
			req, _ := json.Marshal(map[string]any{"messages": []any{map[string]string{"role": "user", "content": "do " + id}}})
			r.Turns = []tape.AgentTurn{{Request: req}}
			recs = append(recs, r)
		}
	}
	rows := Summarize(recs, Pins{Trials: trials, Revision: "2", SHA: "set", PromptSHA: "p", MaxTurns: 28}, func(k, n int) (float64, float64) { return 0, 1 })
	rows[0].Metrics[MetricPlanned] = float64(len(recs))
	tp := &tape.Tape{Evals: recs, Summary: tape.RunSummary{Mode: tape.ModeEval, Eval: &tape.EvalSummary{Suites: rows, Thinking: "default", MaxTokens: 4096, Sandbox: "container"}}}
	if edit != nil {
		edit(tp)
	}
	return NamedTape{Name: name, Tape: tp}
}

func fakeWilson(k, n int) (float64, float64) { return float64(k) / 100, float64(n) / 100 }
func fakeMcNemar(b, c int) float64           { return float64(10*b+c) / 1000 }

func TestCompareCountsTasksByTheMajorityOfTrials(t *testing.T) {
	base := sideTape("q8", map[string]string{"a": "ppw", "b": "pww", "c": "ppp", "d": "pp", "e": "eee"}, nil)
	other := sideTape("q4", map[string]string{"a": "www", "b": "ppe", "c": "ppp", "d": "pw", "e": "ppp"}, nil)
	tab, err := Compare([]NamedTape{base, other}, fakeWilson, fakeMcNemar)
	if err != nil {
		t.Fatal(err)
	}
	// q8 solved a, c, d; q4 b, c. d is a tie in q4, and e has no verdict in q8.
	a, b := tab.Rows[0], tab.Rows[1]
	if a.Solved != 3 || a.N != 4 || a.Diff != nil || a.P != nil || a.WilsonLo != 0.03 || a.WilsonHi != 0.04 {
		t.Errorf("baseline row %+v", a)
	}
	if b.Solved != 2 || b.N != 4 || *b.Diff != -25 || fmt.Sprint(b.OnlyBaseline, b.OnlyThis) != "[a d] [b]" || *b.P != 0.021 {
		t.Errorf("row %+v diff %v p %v", b, *b.Diff, *b.P)
	}
	if fmt.Sprint(tab.LeftOut) != "[e]" {
		t.Errorf("left out %v", tab.LeftOut)
	}
	text := tab.Text()
	for _, want := range []string{
		"the majority of its trials passed", "q8 is the baseline", "4 tasks with a verdict in every tape",
		"| q8 | 3/4 | 75.0 % | [3.0, 4.0] | baseline | | | |",
		"| q4 | 2/4 | 50.0 % | [2.0, 4.0] | -25.0 | 2 | 1 | 0.021 |",
		"only q8 solved, against q4: a, d", "only q4 solved, against q8: b", "left out, no verdict in some tape: e",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the table lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "not corrected") {
		t.Errorf("one comparison needs no note on several:\n%s", text)
	}
}

func TestCompareRefusesWhatIsNotTheSameRun(t *testing.T) {
	results := map[string]string{"a": "p", "b": "w"}
	base := sideTape("base", results, nil)
	for want, other := range map[string]NamedTape{
		"the task sets differ":             sideTape("x", results, func(tp *tape.Tape) { tp.Summary.Eval.Suites[0].DataSHA256 = "other" }),
		"revision 3":                       sideTape("x", results, func(tp *tape.Tape) { tp.Summary.Eval.Suites[0].DataRevision = "3" }),
		"the seeds differ (4, baseline 0)": sideTape("x", results, func(tp *tape.Tape) { tp.Summary.Eval.Seed = 4 }),
		"the thinking modes differ (off":   sideTape("x", results, func(tp *tape.Tape) { tp.Summary.Eval.Thinking = "off" }),
		"the temperatures differ":          sideTape("x", results, func(tp *tape.Tape) { tp.Summary.Eval.Temperature = 0.5 }),
		"system prompt or the tool schema": sideTape("x", results, func(tp *tape.Tape) { tp.Summary.Eval.Suites[0].Agent.PromptSHA = "q" }),
		"the turn caps differ":             sideTape("x", results, func(tp *tape.Tape) { tp.Summary.Eval.Suites[0].Agent.MaxTurns = 3 }),
		"was not asked the tasks b":        sideTape("x", map[string]string{"a": "p"}, nil),
		"the baseline was not asked":       sideTape("x", map[string]string{"a": "p", "b": "p", "c": "p"}, nil),
		"the task a was generated with oth": sideTape("x", results, func(tp *tape.Tape) {
			tp.Evals[0].Turns[0].Request = []byte(`{"messages":[{"role":"user","content":"z"}]}`)
		}),
	} {
		_, err := Compare([]NamedTape{base, other}, fakeWilson, fakeMcNemar)
		var mm *TableMismatchError
		if !errors.As(err, &mm) || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), "x does not compare with the baseline base: ") {
			t.Errorf("want a refusal with %q, got %v", want, err)
		}
	}
	if _, err := Compare([]NamedTape{base}, fakeWilson, fakeMcNemar); err == nil {
		t.Error("one tape is no comparison")
	}
	plain := NamedTape{Name: "kmmlu run", Tape: &tape.Tape{Summary: tape.RunSummary{Mode: tape.ModeEval, Eval: &tape.EvalSummary{Suites: []tape.EvalSuiteSummary{{Suite: "kmmlu"}}}}}}
	if _, err := Compare([]NamedTape{base, plain}, fakeWilson, fakeMcNemar); err == nil || !strings.Contains(err.Error(), "kmmlu run holds no agent episodes") {
		t.Errorf("a tape of another suite: %v", err)
	}
	if _, err := Compare([]NamedTape{base, sideTape("x", map[string]string{"a": "e", "b": "e"}, nil)}, fakeWilson, fakeMcNemar); err == nil || !strings.Contains(err.Error(), "no task has a verdict") {
		t.Errorf("no common verdict: %v", err)
	}
}

func TestCompareSaysWhatDiffersWithoutRefusing(t *testing.T) {
	base := sideTape("base", map[string]string{"a": "p", "b": "w"}, nil)
	short := sideTape("short", map[string]string{"a": "p"}, func(tp *tape.Tape) {
		tp.Summary.Eval.Suites[0].Metrics[MetricPlanned] = 2 // stopped before b
		tp.Summary.Eval.MaxTokens = 1000
		tp.Summary.Eval.Suites[0].Metrics[MetricRequestCap] = 60
	})
	thrice := sideTape("thrice", map[string]string{"a": "ppp", "b": "ppp"}, nil)
	tab, err := Compare([]NamedTape{base, short, thrice}, fakeWilson, fakeMcNemar)
	if err != nil {
		t.Fatal(err)
	}
	if tab.Rows[0].N != 1 || fmt.Sprint(tab.LeftOut) != "[b]" {
		t.Errorf("n %d left out %v", tab.Rows[0].N, tab.LeftOut)
	}
	text := tab.Text()
	for _, want := range []string{"trials per task differ: base 1, short 1, thrice 3", "max_tokens per turn differ: base 4096, short 1000", "request timeouts differ: base none, short 60 s", "ended before the last planned episode: short", "the 2 p-values are each tape against the baseline and are not corrected"} {
		if !strings.Contains(text, want) {
			t.Errorf("the table lacks %q:\n%s", want, text)
		}
	}
}
