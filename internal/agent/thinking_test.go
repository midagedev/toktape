package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// reasoned is a reply with a reasoning field; reasoningTokens < 0 leaves the
// usage block without a reasoning count (a server that reports none).
func reasoned(content, reasoning, finish string, reasoningTokens int, calls ...callSpec) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		var tcs []map[string]any
		for i, c := range calls {
			tcs = append(tcs, map[string]any{"id": "c" + string(rune('0'+i)), "type": "function", "function": map[string]any{"name": c.name, "arguments": c.args}})
		}
		msg := map[string]any{"role": "assistant", "content": content, "reasoning_content": reasoning}
		if tcs != nil {
			msg["tool_calls"] = tcs
		}
		usage := map[string]any{"prompt_tokens": 100, "completion_tokens": 200}
		if reasoningTokens >= 0 {
			usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": reasoningTokens}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg, "finish_reason": finish}}, "usage": usage})
	}
}

// TestLengthWithNoCallIsBudgetNotNoDone: a turn that spends the cap on
// reasoning and makes no call is a cap hit and a no-answer turn. FAIL-first:
// without the CapCut rule the episode ends no-done.
func TestLengthWithNoCallIsBudgetNotNoDone(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t, reasoned("", strings.Repeat("hmm ", 50), "length", 190))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeBudget {
		t.Fatalf("outcome %q, want budget", rec.Outcome)
	}
	if !rec.NoAnswer {
		t.Errorf("the episode ended on a no-answer turn and the record does not say so")
	}
	tt := rec.Turns[0]
	if !tt.ReasoningKnown || tt.ReasoningTokens != 190 || tt.FinishReason != "length" {
		t.Errorf("turn: %+v", tt)
	}
	o := Observe([]tape.EvalRecord{rec})
	if o.CapHitTurns != 1 || o.NoAnswerTurns != 1 || o.NoAnswerEpisodes != 1 || o.ReasoningTurns != 1 {
		t.Errorf("observed %+v", o)
	}
}

// A reply that stops by its own choice with prose stays no-done even when it
// carried reasoning: only the cap makes budget.
func TestStopWithReasoningAndProseIsStillNoDone(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t, reasoned("I am finished.", "thinking", "stop", 10))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeNoDone || rec.NoAnswer {
		t.Fatalf("outcome %q no-answer %v", rec.Outcome, rec.NoAnswer)
	}
}

func TestReclassifyCap(t *testing.T) {
	cut := tape.AgentTurn{FinishReason: "length", Calls: []tape.AgentCall{{Validity: tape.CallMalformed}}}
	bare := tape.AgentTurn{FinishReason: "length"}
	ok := tape.AgentTurn{FinishReason: "length", Calls: []tape.AgentCall{{Validity: tape.CallExecuted}}}
	stop := tape.AgentTurn{FinishReason: "stop"}
	for _, c := range []struct {
		name    string
		outcome string
		last    tape.AgentTurn
		want    string
	}{
		{"no-done after a bare length turn", tape.OutcomeNoDone, bare, tape.OutcomeBudget},
		{"format after a cut call", tape.OutcomeFormat, cut, tape.OutcomeBudget},
		{"format after a call the model got wrong", tape.OutcomeFormat, stop, tape.OutcomeFormat},
		{"no-done after a stop", tape.OutcomeNoDone, stop, tape.OutcomeNoDone},
		{"a pass is not re-derived", tape.OutcomePass, bare, tape.OutcomePass},
		{"an executed call before the cap is not cut", tape.OutcomeNoDone, ok, tape.OutcomeNoDone},
	} {
		r := tape.EvalRecord{Outcome: c.outcome, Turns: []tape.AgentTurn{c.last}}
		if got := ReclassifyCap(r); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func requestBodies(f *fakeServer) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.requests...)
}

func TestThinkingSwitchesOnTheRequest(t *testing.T) {
	inst := instance(t, "tool-io-1")
	for _, c := range []struct {
		th         Thinking
		effort     any
		kwargs     any
		wantKwargs bool
	}{
		{Thinking{}, nil, nil, false},
		{Thinking{Mode: tape.ThinkingDefault}, nil, nil, false},
		{Thinking{Mode: tape.ThinkingOff}, "none", map[string]any{"enable_thinking": false}, true},
		{Thinking{Mode: "high"}, "high", nil, false},
	} {
		f := newFake(t, answer("ok", "stop"))
		cfg := toolCfg(t, f)
		cfg.Thinking = c.th
		cfg.RunEpisode(context.Background(), inst, 0, 0)
		req := requestBodies(f)[0]
		if got := req["reasoning_effort"]; got != c.effort {
			t.Errorf("%q: reasoning_effort %v, want %v", c.th.Mode, got, c.effort)
		}
		kw, has := req["chat_template_kwargs"]
		if has != c.wantKwargs || (has && kw.(map[string]any)["enable_thinking"] != false) {
			t.Errorf("%q: chat_template_kwargs %v", c.th.Mode, kw)
		}
	}
}

func propsServer(t *testing.T, body string, status int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/props" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestResolveThinking(t *testing.T) {
	ctx := context.Background()
	srv := propsServer(t, `{"chat_template_caps":{"reasoning_effort_levels":["low","medium","high"]}}`, 200)
	// The words that need no server never ask one.
	for _, w := range []string{"", "default", "off"} {
		th, err := ResolveThinking(ctx, nil, "http://127.0.0.1:1", w)
		if err != nil || (w == "off" && th.Mode != tape.ThinkingOff) || (w != "off" && th.Mode != tape.ThinkingDefault) {
			t.Errorf("%q: %+v %v", w, th, err)
		}
	}
	th, err := ResolveThinking(ctx, nil, srv.URL+"/v1", "medium")
	if err != nil || th.Mode != "medium" {
		t.Errorf("a listed level (base with /v1): %+v %v", th, err)
	}
	th, err = ResolveThinking(ctx, nil, srv.URL, "max")
	if err != nil || th.Mode != "high" || th.Requested != "max" {
		t.Errorf("max is the highest listed level: %+v %v", th, err)
	}
	if _, err := ResolveThinking(ctx, nil, srv.URL, "xhigh"); err == nil || !strings.Contains(err.Error(), "low, medium, high") {
		t.Errorf("an unlisted level is refused naming the listed ones: %v", err)
	}
	none := propsServer(t, `{"chat_template_caps":{}}`, 200)
	for _, w := range []string{"high", "max"} {
		if _, err := ResolveThinking(ctx, nil, none.URL, w); err == nil || !strings.Contains(err.Error(), "lists no reasoning_effort levels") {
			t.Errorf("%s on a server with no levels: %v", w, err)
		}
	}
	if _, err := ResolveThinking(ctx, nil, propsServer(t, "no", 404).URL, "high"); err == nil {
		t.Errorf("a server with no /props cannot be asked a level")
	}
}

func TestHighestLevelOrder(t *testing.T) {
	if got := HighestLevel([]string{"high", "low", "xhigh", "medium"}); got != "xhigh" {
		t.Errorf("got %q", got)
	}
	if got := HighestLevel([]string{"a", "b"}); got != "b" {
		t.Errorf("unknown names keep list order: %q", got)
	}
}

func TestReasoningCountUnknownIsNotZero(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t, reasoned("done?", "some thinking", "stop", -1))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Turns[0].ReasoningKnown || rec.ReasoningKnown {
		t.Fatalf("the server reported no count: %+v", rec.Turns[0])
	}
	o := Observe([]tape.EvalRecord{rec})
	if _, ok := o.ReasoningShare(); ok || o.ReasoningTurns != 1 {
		t.Errorf("share must be unknown (n/a), reasoning turns 1: %+v", o)
	}
	line := ObservedLine(o, tape.ThinkingDefault)
	if !strings.Contains(line, "n/a of output tokens") || strings.Contains(line, " 0 %") {
		t.Errorf("line %q", line)
	}
	// With the count, the share prints.
	f = newFake(t, reasoned("x", "y", "stop", 150))
	rec = toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	o = Observe([]tape.EvalRecord{rec})
	if s, ok := o.ReasoningShare(); !ok || s != 0.75 {
		t.Errorf("150 of 200: %v %v", s, ok)
	}
	if line := ObservedLine(o, tape.ThinkingDefault); !strings.Contains(line, "75 % of output tokens") {
		t.Errorf("line %q", line)
	}
}

func TestOffRequestedThatStillReasonsSaysSo(t *testing.T) {
	o := Observed{Turns: 10, ReasoningTurns: 7}
	if line := ObservedLine(o, tape.ThinkingOff); !strings.Contains(line, "off requested, reasoning seen on 7 of 10 turns") {
		t.Errorf("line %q", line)
	}
	if line := ObservedLine(Observed{Turns: 4}, tape.ThinkingOff); !strings.Contains(line, "no reasoning seen") {
		t.Errorf("line %q", line)
	}
}

func TestBudgetStopsStartingAndNamesWhatItLeftOut(t *testing.T) {
	hostPython(t)
	tasks, _ := Tasks()
	sel, _ := Select(tasks, "tool-io-1,tool-io-2,fix-1")
	f := newFake(t, func(w http.ResponseWriter) { time.Sleep(150 * time.Millisecond); answer("stopped", "stop")(w) })
	cfg := toolCfg(t, f)
	res, err := cfg.RunBudgeted(context.Background(), RunOptions{Tasks: sel, Trials: 2, Budget: 100 * time.Millisecond})
	if err != nil || !res.BudgetHit || len(res.Records) != 1 {
		t.Fatalf("records %d, budget hit %v, err %v", len(res.Records), res.BudgetHit, err)
	}
	by := res.SkippedByFamily()
	if by["tool-io"] != 3 || by["fix"] != 2 || len(res.Skipped) != 5 {
		t.Errorf("skipped %v (%d)", by, len(res.Skipped))
	}
	var buf bytes.Buffer
	rows := Summarize(res.Records, Pins{Trials: 2}, func(k, n int) (float64, float64) { return 0, 1 })
	WriteReport(&buf, res.Records, rows, Meta{Model: "m", Thinking: "default", Trials: 2, Skipped: by, BudgetHit: true, Budget: time.Second})
	for _, want := range []string{"NOT RUN   5 episodes", "tool-io 3", "fix 2", "m / thinking default", "budget was reached"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, buf.String())
		}
	}
}

func TestSummarizeRungRowsAndCutCalls(t *testing.T) {
	mk := func(id, fam string, rung int, outcome string, checks [2]float64) tape.EvalRecord {
		r := tape.EvalRecord{ItemID: id, Family: fam, Outcome: outcome, Scores: map[string]bool{"": outcome == tape.OutcomePass},
			Metrics: map[string]float64{"rung": float64(rung)}, Elapsed: time.Second}
		if checks[1] > 0 {
			r.Metrics["checks_passed"], r.Metrics["checks_total"] = checks[0], checks[1]
		}
		r.Turns = []tape.AgentTurn{{CompletionTokens: 10}}
		return r
	}
	cut := mk("u3", "build", 3, tape.OutcomeBudget, [2]float64{30, 40})
	cut.Turns = []tape.AgentTurn{{FinishReason: "length", Calls: []tape.AgentCall{{Validity: tape.CallMalformed}}},
		{Calls: []tape.AgentCall{{Validity: tape.CallMalformed}, {Validity: tape.CallMalformed}}}}
	recs := []tape.EvalRecord{
		mk("f0", "tool-io", 0, tape.OutcomePass, [2]float64{}), mk("f1", "fix", 1, tape.OutcomePass, [2]float64{}),
		mk("u2", "spec", 2, tape.OutcomePass, [2]float64{40, 40}), cut, mk("u4", "build", 4, tape.OutcomeWrong, [2]float64{10, 40}),
	}
	rows := Summarize(recs, Pins{Trials: 1}, func(k, n int) (float64, float64) { return float64(k), float64(n) })
	var upper, floor *tape.EvalSuiteSummary
	for i := range rows {
		switch rows[i].Variant {
		case VariantUpper:
			upper = &rows[i]
		case VariantFloor:
			floor = &rows[i]
		}
	}
	if upper == nil || floor == nil || upper.N != 3 || upper.Correct != 1 || floor.N != 2 || floor.Correct != 2 {
		t.Fatalf("rung rows: upper %+v floor %+v", upper, floor)
	}
	if f := upper.Metrics["checks_fraction"]; f < 0.66 || f > 0.67 { // (1 + 3/4 + 1/4) / 3 over episodes of 40 checks
		t.Errorf("checks_fraction %v", f)
	}
	if c := upper.Agent.Calls; c[CallLabelCut] != 1 || c[tape.CallMalformed] != 2 {
		t.Errorf("only the last call of a length turn is a cut call: %v", c)
	}
	var buf bytes.Buffer
	WriteReport(&buf, recs, rows, Meta{Model: "m", Thinking: "default", Trials: 1})
	for _, want := range []string{"HEADLINE  upper rungs (2-4) completion 1/3", "FLOOR     tool-call health, rungs 0-1: 2/2", "per rung  rung 0 1/1 | rung 1 1/1 | rung 2 1/1 | rung 3 0/1 | rung 4 0/1"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, buf.String())
		}
	}
}

func TestRepeatsPrintPassFractionAndTheTemperatureNote(t *testing.T) {
	mk := func(id string, trial int, ok bool) tape.EvalRecord {
		oc := tape.OutcomeWrong
		if ok {
			oc = tape.OutcomePass
		}
		return tape.EvalRecord{ItemID: id, Family: "fix", Trial: trial, Outcome: oc, Scores: map[string]bool{"": ok}, Metrics: map[string]float64{"rung": 3}}
	}
	recs := []tape.EvalRecord{mk("a", 0, true), mk("a", 1, false), mk("b", 0, true), mk("b", 1, true)}
	rows := Summarize(recs, Pins{Trials: 2}, func(k, n int) (float64, float64) { return 0, 1 })
	var buf bytes.Buffer
	WriteReport(&buf, recs, rows, Meta{Model: "m", Thinking: "default", Trials: 2})
	for _, want := range []string{"per task  pass fraction over trials: a 1/2, b 2/2", "pass-all  1 of 2 tasks that ran all 2 trials", "at temperature 0 a server may still return the same reply"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, buf.String())
		}
	}
}

func TestSelectUpperAndFloor(t *testing.T) {
	tasks, _ := Tasks()
	up, err := Select(tasks, "upper")
	if err != nil {
		t.Fatal(err)
	}
	fl, _ := Select(tasks, "floor")
	if len(up)+len(fl) != len(tasks) || len(fl) != 8 {
		t.Errorf("upper %d floor %d of %d", len(up), len(fl), len(tasks))
	}
	for _, tk := range up {
		if tk.Rung < UpperRung {
			t.Errorf("%s (rung %d) is not upper", tk.ID, tk.Rung)
		}
	}
}

func TestRowNameCarriesTheMode(t *testing.T) {
	m := Meta{Model: "qwen", Server: "bloomery-serve 0.3.17", Thinking: "xhigh", Requested: "max"}
	if got := m.RowName(); got != "qwen [bloomery-serve 0.3.17] / thinking xhigh (asked max)" {
		t.Errorf("row name %q", got)
	}
	if got := (Meta{Model: "q", Thinking: "default"}).RowName(); got != "q / thinking default" {
		t.Errorf("row name %q", got)
	}
}

// A call the cap cut, and then the model stops with prose: the episode is the
// cap's (budget). A length turn whose call ran, and then a prose stop, is the
// model's own stop (no-done). The loop and the tape reprint read one function
// (EndState), so both cases are held for each.
func TestCapCutThenProseIsBudget(t *testing.T) {
	inst := instance(t, "tool-io-2")
	f := newFake(t, answer("", "length", callSpec{ToolWriteFile, `{"path": "site/a.html", "content": "<html><scr`}), answer("I give up.", "stop"))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeBudget {
		t.Fatalf("live: %q, want budget", rec.Outcome)
	}
	again := rec
	again.Outcome = tape.OutcomeFormat // what stage 1 recorded
	if got := ReclassifyCap(again); got != tape.OutcomeBudget {
		t.Errorf("reprint: %q, want budget", got)
	}
}

func TestLengthAfterAWholeCallThenProseIsNoDone(t *testing.T) {
	inst := instance(t, "tool-io-2")
	f := newFake(t, answer("", "length", call(ToolReadFile, map[string]string{"path": "nothing.txt"})), answer("All done, nothing to do.", "stop"))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeNoDone {
		t.Fatalf("live: %q, want no-done", rec.Outcome)
	}
	if got := ReclassifyCap(rec); got != tape.OutcomeNoDone {
		t.Errorf("reprint: %q, want no-done", got)
	}
}

func TestEndStateLatestEventWins(t *testing.T) {
	bad := tape.AgentCall{Validity: tape.CallSchema}
	good := tape.AgentCall{Validity: tape.CallExecuted}
	cut := tape.AgentTurn{FinishReason: "length", Calls: []tape.AgentCall{{Validity: tape.CallMalformed}}}
	for _, c := range []struct {
		name         string
		turns        []tape.AgentTurn
		pending, cap bool
	}{
		{"nothing", nil, false, false},
		{"a bad call", []tape.AgentTurn{{Calls: []tape.AgentCall{bad}}}, true, false},
		{"a bad call then a good one", []tape.AgentTurn{{Calls: []tape.AgentCall{bad}}, {Calls: []tape.AgentCall{good}}}, false, false},
		{"a cut call", []tape.AgentTurn{cut}, false, true},
		{"a cut call then a good one", []tape.AgentTurn{cut, {Calls: []tape.AgentCall{good}}}, false, false},
		{"a cut call then a bad one", []tape.AgentTurn{cut, {Calls: []tape.AgentCall{bad}}}, true, false},
		{"a bad call then a bare length turn", []tape.AgentTurn{{Calls: []tape.AgentCall{bad}}, {FinishReason: "length"}}, false, true},
		{"call-as-text", []tape.AgentTurn{{CallAsText: true}}, true, false},
		{"call-as-text cut by the cap", []tape.AgentTurn{{CallAsText: true, FinishReason: "length"}}, false, true},
		{"a transport error turn is no event", []tape.AgentTurn{{Error: "x", FinishReason: "length"}}, false, false},
	} {
		if p, k := EndState(c.turns); p != c.pending || k != c.cap {
			t.Errorf("%s: pending %v cap %v, want %v %v", c.name, p, k, c.pending, c.cap)
		}
	}
}

func TestDeclaredChecks(t *testing.T) {
	declared := &Task{Checks: 40}
	for _, c := range []struct {
		task          *Task
		v             Verdict
		passed, total int
	}{
		{declared, Verdict{Passed: 31, Total: 40}, 31, 40},
		{declared, Verdict{Detail: "spec.py does not exist"}, 0, 40}, // an early exit still counts, as 0 of 40
		{declared, Verdict{Passed: 3, Total: 7}, 0, 40},
		{&Task{}, Verdict{Passed: 2, Total: 3}, 2, 3},
		{&Task{}, Verdict{}, 0, 0},
	} {
		if p, n := declaredChecks(c.task, c.v); p != c.passed || n != c.total {
			t.Errorf("%+v %+v: %d/%d, want %d/%d", c.task, c.v, p, n, c.passed, c.total)
		}
	}
}
