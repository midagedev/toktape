package eval

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/kogen"
	"github.com/midagedev/toktape/internal/tape"
)

// chatReply is a chat completion with reasoning fields and usage details. A
// nil reasoningTokens sends no completion_tokens_details at all.
func chatReply(content, reasoning, finish string, completion int, reasoningTokens *int) string {
	msg := map[string]any{"content": content}
	if reasoning != "" {
		msg["reasoning_content"] = reasoning
	}
	usage := map[string]any{"prompt_tokens": 40, "completion_tokens": completion}
	if reasoningTokens != nil {
		usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": *reasoningTokens}
	}
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": msg, "finish_reason": finish}},
		"usage":   usage,
	})
	return string(b)
}

func intp(n int) *int { return &n }

// defaultOpts is baseOpts with no thinking option and the 16384-token cap
// these tests were written under. Since 2026-12-07 a plain `toktape eval` has
// no fixed cap (it is auto, autocap_test.go); the tests below that pin a
// request's or a record's cap name 16384 explicitly instead of leaning on a
// default that moved, and TestDefaultModeSendsNoThinkingSwitch pins the auto
// default itself.
func defaultOpts(t *testing.T, s *stub, dir string) Options {
	o := baseOpts(t, s, dir)
	o.Thinking, o.MaxTokens = "", 16384
	return o
}

// FAIL-first: before --thinking, every request carried the off switches and
// a 16-token cap.
func TestDefaultModeSendsNoThinkingSwitch(t *testing.T) {
	// a template that cannot turn thinking off is no obstacle: nothing is turned off
	s := newStub(t, `{"thinking_off":"neither"}`, byQuestion(map[string]string{"q1": "B"}))
	// no cap named: auto. This stub's /props reports no context, so auto is
	// the ceiling (2026-12-07: the default was 16384 before; FAIL-first in
	// autocap_test.go, where the old default fails the context-bound cases).
	opts := defaultOpts(t, s, tinyDir(t))
	opts.MaxTokens = 0
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	for i, b := range s.bodies {
		for _, bad := range []string{"reasoning_effort", "chat_template_kwargs"} {
			if _, has := b[bad]; has {
				t.Errorf("request %d carries %s: %v", i, bad, b)
			}
		}
		if b["max_tokens"] != float64(CapCeiling) {
			t.Errorf("request %d max_tokens %v", i, b["max_tokens"])
		}
	}
	e := tp.Summary.Eval
	if e.Thinking != tape.ThinkingDefault || e.MaxTokens != CapCeiling {
		t.Errorf("summary thinking %q max_tokens %d", e.Thinking, e.MaxTokens)
	}
	if want := RequestBodyFor("stub-model.gguf", KMMLUPrompt(MCItem{Question: "q1", Options: []string{"w", "x", "y", "z"}}), CapCeiling, ThinkingPlan{}); string(tp.Evals[0].Request) != string(want) {
		t.Errorf("record 0 request\n got %s\nwant %s", tp.Evals[0].Request, want)
	}
	if strings.Contains(string(want0(t)), "reasoning_effort") {
		t.Error("the default body has a thinking field")
	}
}

func want0(t *testing.T) []byte { return RequestBodyFor("m", "p", 16384, ThinkingPlan{}) }

func TestOffModeSendsTodaysFields(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, byQuestion(map[string]string{"q1": "B"}))
	opts := defaultOpts(t, s, tinyDir(t))
	opts.Thinking = "off"
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	b := s.bodies[0]
	kw, _ := b["chat_template_kwargs"].(map[string]any)
	if b["reasoning_effort"] != "none" || kw["enable_thinking"] != false || len(kw) != 1 {
		t.Errorf("off body %v", b)
	}
	if tp.Summary.Eval.Thinking != "off" {
		t.Errorf("thinking %q", tp.Summary.Eval.Thinking)
	}
	if string(RequestBody("m", "p", 16)) != `{"model":"m","messages":[{"role":"user","content":"p"}],"temperature":0,"seed":0,"max_tokens":16,"stream":false,"reasoning_effort":"none","chat_template_kwargs":{"enable_thinking":false}}` {
		t.Errorf("the off body moved: %s", RequestBody("m", "p", 16))
	}
}

func TestLevelModeSendsReasoningEffortOnlyForAListedLevel(t *testing.T) {
	props := `{"reasoning_effort_levels":["low","medium","high"]}`
	s := newStub(t, props, byQuestion(map[string]string{"q1": "B"}))
	opts := defaultOpts(t, s, tinyDir(t))
	opts.Thinking = "medium"
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	b := s.bodies[0]
	if b["reasoning_effort"] != "medium" || b["chat_template_kwargs"] != nil {
		t.Errorf("level body %v", b)
	}
	if tp.Summary.Eval.Thinking != "medium" {
		t.Errorf("thinking %q", tp.Summary.Eval.Thinking)
	}

	// max is the highest listed level, and the tape says which
	s = newStub(t, props, byQuestion(map[string]string{}))
	opts = defaultOpts(t, s, tinyDir(t))
	opts.Thinking = "max"
	tp, err = Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if s.bodies[0]["reasoning_effort"] != "high" || tp.Summary.Eval.Thinking != "high" || !strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), "highest listed level, high") {
		t.Errorf("max: %v thinking %q warnings %v", s.bodies[0], tp.Summary.Eval.Thinking, tp.Summary.Warnings)
	}

	for name, c := range map[string]struct{ props, mode, want string }{
		"unlisted level": {props, "xhigh", `lists reasoning_effort_levels low, medium, high, not "xhigh"`},
		"no levels":      {`{"thinking_off":"both"}`, "high", "lists no reasoning_effort_levels"},
		"max, no levels": {`{}`, "max", "lists no reasoning_effort_levels"},
		"no /props":      {``, "high", "could not be read"},
	} {
		s := newStub(t, c.props, byQuestion(map[string]string{}))
		opts := defaultOpts(t, s, tinyDir(t))
		opts.Thinking = c.mode
		tp, err := Run(context.Background(), opts)
		var le *ThinkingLevelError
		if !errors.As(err, &le) || tp != nil || !strings.Contains(err.Error(), c.want) || len(s.bodies) != 0 {
			t.Errorf("%s: tape %v err %v, %d requests", name, tp != nil, err, len(s.bodies))
		}
	}
}

func TestReasoningWithoutAnswerTextIsNoAnswer(t *testing.T) {
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		switch {
		case strings.Contains(p, "q1"): // reasoning field, empty answer, the model stopped there
			return 200, chatReply("", "let me think", "stop", 300, intp(300))
		case strings.Contains(p, "q2"): // the cap ran out inside the reasoning
			return 200, chatReply("", "still thinking", "length", 16384, intp(16384))
		case strings.Contains(p, "q3"): // reasoning, then an answer
			return 200, chatReply("D", "so D", "stop", 120, intp(119))
		}
		return 200, chatReply("A", "", "stop", 1, intp(0)) // no reasoning at all
	})
	tp, err := Run(context.Background(), defaultOpts(t, s, tinyDir(t)))
	if err != nil {
		t.Fatal(err)
	}
	r := tp.Evals
	if !r[0].NoAnswer || r[0].Scores[""] || r[0].ParseFail || r[0].FinishReason != "stop" || r[0].ReasoningTokens != 300 || !r[0].ReasoningKnown {
		t.Errorf("reasoning and no answer: %+v", r[0])
	}
	if !r[1].NoAnswer || r[1].Scores[""] || r[1].FinishReason != "length" || !strings.Contains(r[1].Detail, "16384-token cap inside its reasoning") {
		t.Errorf("cap inside reasoning: %+v", r[1])
	}
	if r[2].NoAnswer || !r[2].Scores[""] || r[2].Extracted != "D" {
		t.Errorf("reasoning then an answer: %+v", r[2])
	}
	if r[3].NoAnswer || !r[3].Scores[""] || !r[3].ReasoningKnown || r[3].ReasoningTokens != 0 {
		t.Errorf("no reasoning: %+v", r[3])
	}
	k := tp.Summary.Eval.Suites[0]
	if k.N != 4 || k.Correct != 2 || k.ParseFail != 0 || k.Errors != 0 {
		t.Errorf("both outcomes are in N and not correct, and are no parse failure: %+v", k)
	}
	if k.Metrics[MetricNoAnswer] != 2 || k.Metrics[MetricCapHits] != 1 {
		t.Errorf("per-suite counts %v", k.Metrics)
	}
	e := tp.Summary.Eval
	// items 1-3 reasoned (the fourth reported 0 reasoning tokens)
	if e.ReasoningItems != 3 || e.ReasoningKnown != 4 || e.ReasoningTokens != 300+16384+119 || e.OutputTokens != 300+16384+120+1 || e.CapHits != 1 || e.NoAnswer != 2 {
		t.Errorf("summary %+v", e)
	}
}

func TestALengthFinishIsACapHitEvenWithALetter(t *testing.T) {
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		return 200, chatReply("B", "", "length", 16384, nil)
	})
	tp, err := Run(context.Background(), defaultOpts(t, s, tinyDir(t)))
	if err != nil {
		t.Fatal(err)
	}
	r := tp.Evals[0] // q1's gold is B: the letter is right, the reply was cut
	if r.Scores[""] || r.ParseFail || r.NoAnswer || !strings.Contains(r.Detail, "ended on the 16384-token cap") {
		t.Errorf("%+v", r)
	}
	if k := tp.Summary.Eval.Suites[0]; k.N != 4 || k.Correct != 0 || k.Metrics[MetricCapHits] != 4 || tp.Summary.Eval.CapHits != 4 {
		t.Errorf("row %+v summary %+v", k, tp.Summary.Eval)
	}
}

func TestUsageWithoutReasoningDetailsLeavesTheShareUnknown(t *testing.T) {
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		return 200, chatReply("B", "hm", "stop", 50, nil)
	})
	tp, err := Run(context.Background(), defaultOpts(t, s, tinyDir(t)))
	if err != nil {
		t.Fatal(err)
	}
	e := tp.Summary.Eval
	if e.ReasoningItems != 4 || e.ReasoningKnown != 0 || e.ReasoningTokens != 0 || e.OutputTokens != 0 {
		t.Errorf("reasoning text with no reported count: %+v", e)
	}
	if tp.Evals[0].ReasoningKnown {
		t.Error("an unreported count is unknown, not 0")
	}
}

func TestAThinkBlockInTheContentIsNotScored(t *testing.T) {
	// the think text holds letters that are not the answer
	s := newStub(t, `{"thinking_off":"both"}`, func(p string, n int) (int, string) {
		return 200, chatReply("<think>A or C? I think A.</think>\n\nB", "", "stop", 30, nil)
	})
	tp, err := Run(context.Background(), defaultOpts(t, s, tinyDir(t)))
	if err != nil {
		t.Fatal(err)
	}
	r := tp.Evals[0]
	if r.Extracted != "B" || !r.Scores[""] || r.ThinkLeak || r.NoAnswer {
		t.Errorf("default mode: %+v", r)
	}
	if tp.Summary.Eval.ReasoningItems != 4 {
		t.Errorf("a think block is reasoning seen: %+v", tp.Summary.Eval)
	}
	// asked off, the same reply is a leak
	s = newStub(t, `{"thinking_off":"both"}`, func(p string, n int) (int, string) {
		return 200, chatReply("<think>A</think>B", "", "stop", 30, nil)
	})
	opts := defaultOpts(t, s, tinyDir(t))
	opts.Thinking = "off"
	tp, err = Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !tp.Evals[0].ThinkLeak || tp.Summary.Eval.Suites[0].ThinkLeak != 4 {
		t.Errorf("off mode: %+v", tp.Summary.Eval.Suites[0])
	}
	// an unclosed think block is reasoning with no answer
	s = newStub(t, `{}`, func(p string, n int) (int, string) { return 200, chatReply("<think>B because", "", "length", 99, nil) })
	tp, err = Run(context.Background(), defaultOpts(t, s, tinyDir(t)))
	if err != nil {
		t.Fatal(err)
	}
	if !tp.Evals[0].NoAnswer || tp.Evals[0].Scores[""] {
		t.Errorf("unclosed think: %+v", tp.Evals[0])
	}
}

func TestExtractAnswerReadsTheAnswerAfterReasoning(t *testing.T) {
	long := strings.Repeat("Considering each option carefully, A is too small and D too large. ", 4)
	for _, c := range []struct {
		name, text string
		n          int
		want       string
	}{
		{"modelbench's one letter", "B", 4, "B"},
		{"a short sentence", "정답은 D입니다.", 4, "D"},
		{"the answer is (B) because", long + "So the answer is (B) because the others fail.", 4, "B"},
		{"Answer: bold", long + "\n\n**Answer: C**", 4, "C"},
		{"the last statement wins", "The answer is A at first. " + long + "On reflection the final answer is D.", 4, "D"},
		{"정답 colon", long + "\n정답: B", 4, "B"},
		{"정답 circled", long + "\n정답: ②", 4, "B"},
		{"정답은 circled", long + "\n따라서 정답은 ④입니다.", 4, "D"},
		{"answer letter at the very end", long + "so the best option is\n\nC", 4, "C"},
		{"letter after a colon at the very end", long + "Thus: C.", 4, "C"},
		{"a final line that is an option", long + "\n\nB. 서울", 4, "B"},
		{"boxed", long + "\\boxed{D}", 4, "D"},
		{"two-digit options", long + "The answer is J.", 10, "J"},
		{"a letter outside the options is no answer", long + "The answer is F.", 4, ""},
		{"no stated answer is none, not the first capital", long + "A reasonable reader would pick one of these.", 4, ""},
		{"I opens words", long + "The answer is I think the second.", 10, ""},
		{"think block removed", "<think>" + long + "The answer is A.</think>\nB", 4, "B"},
		{"think block then a long answer", "<think>A</think>\n" + long + "Answer: C", 4, "C"},
		{"empty", "", 4, ""},
	} {
		if got := ExtractAnswer(c.text, c.n); got != c.want {
			t.Errorf("%s: ExtractAnswer = %q, want %q", c.name, got, c.want)
		}
	}
	// a short reply is ExtractLetter's, byte for byte (the modelbench rule)
	for _, text := range []string{"B", " b. ", "I think the answer is C.", "A good guess is B", "E", "Cat", "잘 모르겠습니다"} {
		if got, want := ExtractAnswer(text, 4), ExtractLetter(text, 4); got != want {
			t.Errorf("%q: %q, ExtractLetter gives %q", text, got, want)
		}
	}
}

func TestTheBudgetNamesTheItemsLeft(t *testing.T) {
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		time.Sleep(50 * time.Millisecond)
		return 200, chatReply("B", "", "stop", 1, nil)
	})
	opts := defaultOpts(t, s, tinyDir(t))
	opts.Suites = []string{SuiteKMMLU, SuiteMMLUPro}
	opts.Budget = 75 * time.Millisecond
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("a budget cut is no error: %v", err)
	}
	if len(tp.Evals) != 2 || len(tp.Summary.Eval.Suites) != 1 {
		t.Fatalf("%d items asked, rows %+v", len(tp.Evals), tp.Summary.Eval.Suites)
	}
	k := tp.Summary.Eval.Suites[0]
	if k.N != 2 || k.Metrics[MetricNotRun] != 2 {
		t.Errorf("a score over fewer items names its N: %+v", k)
	}
	w := strings.Join(tp.Summary.Warnings, "\n")
	for _, want := range []string{"kmmlu: 2 of 4 items not run", "mmlupro: 2 of 2 items not run", "budget 75ms reached"} {
		if !strings.Contains(w, want) {
			t.Errorf("warnings lack %q: %v", want, tp.Summary.Warnings)
		}
	}
}

func TestAnItemPastTheWallLimitIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	var slept []time.Duration
	a := askerFor(srv, &slept)
	a.timeout = 40 * time.Millisecond
	rp, err := a.post(context.Background(), []byte(`{}`))
	// The wall hit is a result, not an item error (2026-12-07): the item stays
	// in N as not correct, and carries the time it ran.
	if err != nil || !rp.timedOut || rp.wallLimit != 40*time.Millisecond || calls.Load() != 1 || len(slept) != 0 {
		t.Errorf("reply %+v err %v, %d calls, waits %v", rp, err, calls.Load(), slept)
	}
	if rp.answered.Sub(rp.sent) < 30*time.Millisecond || rp.content != "" || rp.completionTokens != 0 || rp.finishReason != "" {
		t.Errorf("a timed-out reply holds only its wall: %+v", rp)
	}
}

func TestReadReplyReasoningTokens(t *testing.T) {
	r, err := readReply([]byte(chatReply("x", "", "stop", 9, intp(4))))
	if err != nil || !r.reasoningKnown || r.reasoningTokens != 4 || !r.reasoned {
		t.Errorf("%+v %v", r, err)
	}
	r, _ = readReply([]byte(chatReply("x", "", "stop", 9, intp(0))))
	if !r.reasoningKnown || r.reasoningTokens != 0 || r.reasoned {
		t.Errorf("a reported 0 is known and not reasoning: %+v", r)
	}
	r, _ = readReply([]byte(chatReply("x", "", "stop", 9, nil)))
	if r.reasoningKnown {
		t.Errorf("no details is unknown: %+v", r)
	}
	// reasoning hidden by the server but counted
	r, _ = readReply([]byte(chatReply("", "", "length", 9, intp(9))))
	if !r.reasoned || !r.noAnswer() || !r.capHit() {
		t.Errorf("counted reasoning, no text: %+v", r)
	}
}

func TestPairedRefusesDifferentThinkingModes(t *testing.T) {
	a, b := pairedTapes(t) // both: thinking off, 16-token cap
	if _, err := Paired(a, b); err != nil {
		t.Fatalf("same mode pairs: %v", err)
	}
	b.Summary.Eval.Thinking = tape.ThinkingDefault
	_, err := Paired(a, b)
	var te *PairedThinkingError
	if !errors.As(err, &te) || !strings.Contains(err.Error(), "thinking off in the first tape, thinking default in the second") {
		t.Fatalf("err %v", err)
	}
	b.Summary.Eval.Thinking = "high"
	if _, err := Paired(a, b); !errors.As(err, &te) {
		t.Errorf("a level against off: %v", err)
	}
	// an older tape (off, no cap, no observed record) reads as off (requested) and pairs with an off tape
	a.Summary.Eval.MaxTokens = 0
	if got := ThinkingLabel(a.Summary.Eval); got != "off (requested), reasoning unknown" {
		t.Errorf("older tape reads %q", got)
	}
	b.Summary.Eval.Thinking = "off"
	if _, err := Paired(a, b); err != nil {
		t.Errorf("an older off tape pairs with an off tape: %v", err)
	}
	if got := ThinkingLabel(b.Summary.Eval); got != "off" {
		t.Errorf("a new off tape reads %q", got)
	}
}

// ---- kogen --------------------------------------------------------------

func TestKogenSuiteRunsAgainstAServer(t *testing.T) {
	var cut atomic.Bool
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		if n == 1 && cut.CompareAndSwap(false, true) {
			return 200, chatReply("한국어로 차분하게 설명하겠습니다. 먼저 기본 개념을 살펴봅니다.", "", "length", 16384, nil)
		}
		return 200, chatReply("한국어로 차분하게 설명하겠습니다. 먼저 기본 개념을 살펴봅니다.", "생각 중", "stop", 80, intp(30))
	})
	opts := defaultOpts(t, s, t.TempDir())
	opts.Suites = []string{SuiteKogen}
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	items := kogen.Items()
	if len(tp.Evals) != len(items) || len(s.bodies) != len(items) {
		t.Fatalf("%d records, %d requests, %d items", len(tp.Evals), len(s.bodies), len(items))
	}
	for i, rec := range tp.Evals {
		it := items[i]
		if rec.Suite != SuiteKogen || rec.ItemID != it.ID || rec.Family != it.Family || rec.FinishReason == "" || rec.Metrics == nil || len(rec.Scores) < 3 {
			t.Fatalf("record %d: %+v", i, rec)
		}
		if _, has := rec.Scores[kogen.Health]; !has {
			t.Errorf("record %d has no health verdict", i)
		}
	}
	// the cut reply is wrong for its family and keeps its byte verdict
	r0 := tp.Evals[0]
	if r0.Scores[r0.Family] || !r0.Scores[kogen.Health] || !strings.Contains(r0.Detail, "token cap") {
		t.Errorf("a reply the cap cut: %+v", r0)
	}
	if string(r0.Request) != string(RequestBodyFor("stub-model.gguf", items[0].Prompt, 16384, ThinkingPlan{})) {
		t.Errorf("request %s", r0.Request)
	}
	e := tp.Summary.Eval
	all := e.Suites[0]
	if all.Suite != SuiteKogen || all.Family != "" || all.Variant != "" || all.N != len(items) || all.DataSHA256 != kogen.SHA256 || all.DataRevision != kogen.Revision {
		t.Errorf("all row %+v", all)
	}
	var families, variants int
	for _, row := range e.Suites[1:] {
		if row.DataSHA256 != kogen.SHA256 {
			t.Errorf("row %+v", row)
		}
		if row.Family != "" {
			families++
		} else {
			variants++
		}
	}
	if families != len(kogen.Families) || variants != 3 {
		t.Errorf("%d family rows, %d verdict rows", families, variants)
	}
	if all.Metrics[MetricReplies] != float64(len(items)) || all.Metrics[MetricCapHits] != 1 || all.Metrics[MetricMedianTokens] != 80 {
		t.Errorf("all row metrics %v", all.Metrics)
	}
	if e.ReasoningItems != len(items)-1 || e.CapHits != 1 || e.Thinking != "default" {
		t.Errorf("summary %+v", e)
	}
}

func TestKogenFollowsTheRunsTokenCapAndLimit(t *testing.T) {
	s := newStub(t, `{}`, func(p string, n int) (int, string) { return 200, chatReply("안녕하세요.", "", "stop", 5, nil) })
	opts := defaultOpts(t, s, t.TempDir())
	opts.Suites, opts.MaxTokens, opts.Limit = []string{SuiteKogen}, 700, 3
	if _, err := Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if len(s.bodies) != 3 || s.bodies[0]["max_tokens"] != float64(700) {
		t.Errorf("%d requests, body %v", len(s.bodies), s.bodies[0])
	}
}

func TestPairedCompares2KogenTapesByTheirFamilyScorer(t *testing.T) {
	run := func(think string) *tape.Tape {
		s := newStub(t, `{}`, func(p string, n int) (int, string) { return 200, chatReply("안녕하세요.", "", "stop", 5, nil) })
		opts := defaultOpts(t, s, t.TempDir())
		opts.Suites, opts.Limit, opts.Thinking = []string{SuiteKogen}, 6, think
		tp, err := Run(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		return tp
	}
	a, b := run(""), run("")
	rows, err := Paired(a, b)
	if err != nil || len(rows) != 1 || rows[0].Suite != SuiteKogen || rows[0].N != 6 {
		t.Errorf("rows %+v err %v", rows, err)
	}
}
