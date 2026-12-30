package card

import (
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// agentExample is an agent run of three trials: made-up figures, one family
// with an env episode.
func agentExample(trials int) *tape.RunSummary {
	s := evalExample()
	row := func(family string, n, k, errors int) tape.EvalSuiteSummary {
		return tape.EvalSuiteSummary{Suite: "agent", Family: family, N: n, Correct: k, Errors: errors, WilsonLo: 0.566, WilsonHi: 0.873,
			Agent:   &tape.AgentSuiteSummary{Tasks: 28, Trials: trials, Outcomes: map[string]int{}},
			Metrics: map[string]float64{agentFirstN: 28, agentFirstSolved: 21}}
	}
	all := row("", 83, 60, 1)
	all.Agent.Outcomes = map[string]int{tape.OutcomePass: 60, tape.OutcomeWrong: 9, tape.OutcomeBudget: 8, tape.OutcomeFormat: 4, tape.OutcomeNoDone: 2}
	all.Metrics[agentMedianTurns], all.Metrics[agentMedianCalls] = 7.5, 9
	all.Metrics[agentSolvedTokens], all.Metrics[agentSolvedWall] = 2134, 126
	all.Metrics[agentTurns] = 640
	upper := row("", 60, 40, 0)
	upper.Variant = "rungs 2-4"
	s.Eval = &tape.EvalSummary{Thinking: "high", Seed: 3, MaxTokens: 65536, Sandbox: "container", ReasoningItems: 600, ReasoningKnown: 640, ReasoningTokens: 30, OutputTokens: 100, CapHits: 1,
		Suites: []tape.EvalSuiteSummary{all, upper, row("tool-io", 15, 15, 0), row("fix", 14, 7, 1)}}
	s.Warnings = []string{"stopped after 84 of 90 episodes: interrupted by SIGTERM"}
	return s
}

func TestAgentCard(t *testing.T) {
	out := Text(agentExample(3))
	for _, want := range []string{
		"qwen.gguf [llama-server, Q4_K_M] / thinking high",
		"Solved        60/83  72.3 %, first trials 21/28 [56.6, 87.3]",
		"28 tasks · 3 trials each · interval of first trials",
		"Ended         solved 60 · wrong 9 · budget 8 · format 4 · no-done 2",
		"Not in n      env 1 · the server or the sandbox failed",
		"Episode       median 7.5 turns · 9 tool calls",
		"Solved one    median 2,134 output tokens · 2.1 min",
		"tool-io       15/15  100.0 %",
		"fix           7/14  50.0 %, first trials 21/28 [56.6, 87.3] · env 1",
		"Request       temperature 0 · seed 3 · thinking high",
		"Cap           65,536 tokens a turn, reasoning and answer",
		"Observed      reasoning on 600 of 640 turns · 30 % of output tokens",
		"1 turn ended on the token cap",
		"Commands      ran in a container sandbox",
		"! stopped after 84 of 90 episodes: interrupted by SIGTERM",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the card lacks %q:\n%s", want, out)
		}
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if Width(line) != CardWidth {
			t.Errorf("line %d is %d columns: %q", i, Width(line), line)
		}
	}
	if strings.Contains(out, "rungs 2-4") || strings.Contains(out, "answer letter") || strings.Contains(out, "…") {
		t.Errorf("the card prints a row or a note of another suite:\n%s", out)
	}

	one := agentExample(1)
	if out := Text(one); !strings.Contains(out, "Solved        60/83  72.3 % [56.6, 87.3]") || !strings.Contains(out, "one trial each") {
		t.Errorf("one trial:\n%s", out)
	}
	one.Eval.Thinking, one.Eval.ReasoningKnown = tape.ThinkingOff, 0
	if out := Text(one); !strings.Contains(out, "Observed      off requested, reasoning on 600 of 640 turns") || !strings.Contains(out, "share of output tokens n/a") || strings.Contains(out, "…") {
		t.Errorf("a server that reports no reasoning count:\n%s", out)
	}
	// What a tape does not hold is "?" and never 0.
	for i := range one.Eval.Suites {
		one.Eval.Suites[i].Metrics = nil
	}
	if out := Text(one); !strings.Contains(out, "median ? turns · ? tool calls") || !strings.Contains(out, "median ? output tokens · ?") {
		t.Errorf("a tape without the medians:\n%s", out)
	}
}

// A tape of the other suites keeps the eval card, byte for byte.
func TestAgentCardLeavesTheOtherSuitesAlone(t *testing.T) {
	s := evalExample()
	if isAgentRun(s.Eval) || !strings.Contains(Text(s), "mmlupro     74.5 % [70.1, 78.5] n=420") {
		t.Errorf("an eval tape took the agent card:\n%s", Text(s))
	}
}
