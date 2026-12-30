package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// A scripted fake server: the nth request gets the nth reply, and every
// request body is kept for the test to read.
type fakeServer struct {
	mu       sync.Mutex
	requests []map[string]any
	replies  []func(w http.ResponseWriter)
	srv      *httptest.Server
}

func newFake(t *testing.T, replies ...func(w http.ResponseWriter)) *fakeServer {
	f := &fakeServer{replies: replies}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		n := len(f.requests)
		f.requests = append(f.requests, body)
		f.mu.Unlock()
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if n >= len(f.replies) {
			http.Error(w, "the script has no more replies", http.StatusInternalServerError)
			return
		}
		f.replies[n](w)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// callSpec is one tool call of a scripted reply; args is the raw string.
type callSpec struct{ name, args string }

func call(name string, args map[string]string) callSpec { return callSpec{name, mustJSON(args)} }

func answer(content, finish string, calls ...callSpec) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		var tcs []map[string]any
		for i, c := range calls {
			tcs = append(tcs, map[string]any{"id": fmt.Sprintf("c%d", i), "type": "function", "function": map[string]any{"name": c.name, "arguments": c.args}})
		}
		msg := map[string]any{"role": "assistant", "content": content}
		if tcs != nil {
			msg["tool_calls"] = tcs
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": msg, "finish_reason": finish}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20,
				"prompt_tokens_details": map[string]any{"cached_tokens": 60}, "completion_tokens_details": map[string]any{"reasoning_tokens": 5}},
		})
	}
}

// steps turns the reference solution into scripted replies, one call a turn.
func steps(inst *Instance) []func(http.ResponseWriter) {
	var out []func(http.ResponseWriter)
	for _, s := range inst.Reference {
		out = append(out, answer("", "tool_calls", call(s.Tool, s.Args)))
	}
	return out
}

func toolCfg(t *testing.T, f *fakeServer) *Config {
	t.Helper()
	hostPython(t)
	return &Config{BaseURL: f.srv.URL, Model: "m", Env: UnsandboxedEnv(), WorkRoot: t.TempDir(), HTTP: f.srv.Client()}
}

func instance(t *testing.T, id string) *Instance {
	t.Helper()
	tasks, err := Tasks()
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range tasks {
		if tk.ID == id {
			inst, err := tk.Instantiate(0)
			if err != nil {
				t.Fatal(err)
			}
			return inst
		}
	}
	t.Fatalf("no task %s", id)
	return nil
}

func validities(r tape.EvalRecord) []string {
	var v []string
	for _, turn := range r.Turns {
		for _, c := range turn.Calls {
			v = append(v, c.Validity)
		}
	}
	return v
}

func TestEpisodePasses(t *testing.T) {
	inst := instance(t, "tool-io-2")
	f := newFake(t, steps(inst)...)
	cfg := toolCfg(t, f)
	cfg.Temperature = 0.2
	rec := cfg.RunEpisode(context.Background(), inst, 3, 7)
	if rec.Outcome != tape.OutcomePass || !rec.Scores[""] || rec.Error != "" {
		t.Fatalf("outcome %q error %q detail %q", rec.Outcome, rec.Error, rec.Detail)
	}
	if rec.Suite != "agent" || rec.ItemID != "tool-io-2" || rec.Family != "tool-io" || rec.Trial != 3 || rec.Index != 7 || len(rec.Turns) != 2 {
		t.Errorf("record: %+v", rec)
	}
	if got := validities(rec); fmt.Sprint(got) != "[executed executed]" {
		t.Errorf("validities %v", got)
	}
	first := f.requests[0]
	if first["seed"] != float64(3) || first["temperature"] != 0.2 || first["max_tokens"] != float64(DefaultMaxTokens) || first["tool_choice"] != "auto" {
		t.Errorf("request pins: seed=%v temperature=%v max_tokens=%v", first["seed"], first["temperature"], first["max_tokens"])
	}
	if n := len(first["tools"].([]any)); n != 4 {
		t.Errorf("%d tools sent, want 4", n)
	}
	msgs := first["messages"].([]any)
	if msgs[0].(map[string]any)["content"] != SystemPrompt || msgs[1].(map[string]any)["content"] != inst.Prompt {
		t.Error("the first request is not the system prompt and the instruction")
	}
	tt := rec.Turns[0]
	if tt.PromptTokens != 100 || tt.CachedTokens != 60 || tt.CompletionTokens != 20 || rec.PromptTokens != 200 || rec.Metrics["reasoning_tokens"] != 10 {
		t.Errorf("usage: %+v metrics %v", tt, rec.Metrics)
	}
	if string(rec.Request) != string(rec.Turns[0].Request) {
		t.Error("Request is not the first turn's body")
	}
	// The second request carries the tool result of the first call.
	last := f.requests[1]["messages"].([]any)
	if m := last[len(last)-1].(map[string]any); m["role"] != "tool" || m["tool_call_id"] != "c0" || !strings.Contains(m["content"].(string), "wrote") {
		t.Errorf("tool message: %v", m)
	}
}

func TestMalformedCallThenRecovery(t *testing.T) {
	inst := instance(t, "tool-io-3")
	replies := append([]func(http.ResponseWriter){
		answer("", "tool_calls", callSpec{ToolWriteFile, `{"path": "x", "content": "unclosed`}),
		answer("", "tool_calls", call(ToolWriteFile, map[string]string{"path": "x"})),
		answer("", "tool_calls", callSpec{"launch_missiles", `{}`}),
	}, steps(inst)...)
	f := newFake(t, replies...)
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomePass {
		t.Fatalf("a model that recovers passes: %q %q", rec.Outcome, rec.Detail)
	}
	if got := fmt.Sprint(validities(rec)); got != "[malformed schema malformed executed executed]" {
		t.Errorf("validities %s", got)
	}
	// The error is the tool message, and the unparsable arguments go back as {}.
	second := f.requests[1]["messages"].([]any)
	asst := second[len(second)-2].(map[string]any)
	if args := asst["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"]; args != "{}" {
		t.Errorf("the history carries %v, want {}", args)
	}
	if m := second[len(second)-1].(map[string]any); !strings.Contains(m["content"].(string), "not valid JSON") {
		t.Errorf("tool message %v", m)
	}
	if rec.Turns[0].Calls[0].Arguments != `{"path": "x", "content": "unclosed` {
		t.Error("the tape must keep the raw arguments")
	}
}

func TestCallRefused(t *testing.T) {
	inst := instance(t, "tool-io-1")
	replies := append([]func(http.ResponseWriter){
		answer("", "tool_calls", call(ToolWriteFile, map[string]string{"path": "/etc/x", "content": "a"})),
		answer("", "tool_calls", call(ToolReadFile, map[string]string{"path": "../secret"})),
		answer("", "tool_calls", call(ToolShell, map[string]string{"cmd": "ln -s / out && echo linked"})),
		answer("", "tool_calls", call(ToolWriteFile, map[string]string{"path": "out/tmp/escaped-by-symlink", "content": "a"})),
	}, steps(inst)...)
	f := newFake(t, replies...)
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if got := fmt.Sprint(validities(rec)); got != "[refused refused executed refused executed executed]" {
		t.Errorf("validities %s", got)
	}
	if _, err := os.Stat("/tmp/escaped-by-symlink"); err == nil {
		os.Remove("/tmp/escaped-by-symlink")
		t.Fatal("a symlink let write_file leave the workspace")
	}
	if rec.Outcome != tape.OutcomePass {
		t.Errorf("outcome %q: a refused call is an error the model sees, and it may go on", rec.Outcome)
	}
}

func TestCallAsTextStallsAsFormat(t *testing.T) {
	inst := instance(t, "tool-io-1")
	text := `<tool_call>{"name": "write_file", "arguments": {"path": "a.txt", "content": "x"}}</tool_call>`
	f := newFake(t, answer(text, "stop"))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeFormat || !rec.Turns[0].CallAsText {
		t.Fatalf("outcome %q call_as_text %v", rec.Outcome, rec.Turns[0].CallAsText)
	}
}

func TestProseEndingIsNoDoneNotFormat(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t, answer("I wrote the file with write_file and I am done.", "stop"))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeNoDone || rec.Turns[0].CallAsText {
		t.Fatalf("outcome %q call_as_text %v", rec.Outcome, rec.Turns[0].CallAsText)
	}
}

func TestMalformedCallThenProseIsFormat(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t,
		answer("", "tool_calls", callSpec{ToolWriteFile, `{"path":`}),
		answer("Sorry, I could not.", "stop"))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeFormat {
		t.Fatalf("a stall on a malformed call with no executed call after it is format, got %q", rec.Outcome)
	}
}

func TestExecutedCallAfterABadOneClearsIt(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t,
		answer("", "tool_calls", callSpec{ToolWriteFile, `{"path":`}),
		answer("", "tool_calls", call(ToolShell, map[string]string{"cmd": "true"})),
		answer("Finished.", "stop"))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeNoDone {
		t.Fatalf("got %q, want no-done", rec.Outcome)
	}
}

// TestTruncatedCallIsBudget: a call the token cap cut in the middle is the
// cap's doing (thinking standard 6), so the episode ends budget, not format.
// 2026-11-26: stage 1 called it format; the stage-1 Hy4 tape shows four such
// cuts that read as the model's malformed calls. FAIL-first: with the old
// rule (Pending set by length) this test sees "format".
func TestTruncatedCallIsBudget(t *testing.T) {
	inst := instance(t, "tool-io-2")
	f := newFake(t, answer("", "length", callSpec{ToolWriteFile, `{"path": "site/a.html", "content": "<html><scr`}), answer("", "stop"))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeBudget || rec.Turns[0].FinishReason != "length" {
		t.Fatalf("outcome %q finish %q", rec.Outcome, rec.Turns[0].FinishReason)
	}
	if got := rec.Turns[0].Calls[0].Validity; got != tape.CallMalformed {
		t.Errorf("the tape keeps the schema's validity for the cut call: %q", got)
	}
	if !strings.Contains(rec.Turns[0].Calls[0].Result, "max_tokens cap") {
		t.Errorf("the model is told the cap cut its call: %q", rec.Turns[0].Calls[0].Result)
	}
}

func TestSameCallThreeTimesIsBudget(t *testing.T) {
	inst := instance(t, "tool-io-1")
	same := answer("", "tool_calls", call(ToolShell, map[string]string{"cmd": "ls"}))
	f := newFake(t, same, same, same, same, same)
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeBudget || len(rec.Turns) != 3 {
		t.Fatalf("outcome %q after %d turns, want budget after 3", rec.Outcome, len(rec.Turns))
	}
}

func TestTwoIdenticalCallsAreNotBudget(t *testing.T) {
	inst := instance(t, "tool-io-1")
	ls := answer("", "tool_calls", call(ToolShell, map[string]string{"cmd": "ls"}))
	pwd := answer("", "tool_calls", call(ToolShell, map[string]string{"cmd": "pwd"}))
	f := newFake(t, ls, ls, pwd, ls, ls, answer("stopping", "stop"))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeNoDone {
		t.Fatalf("outcome %q", rec.Outcome)
	}
}

func TestTurnCapIsBudget(t *testing.T) {
	inst := instance(t, "tool-io-1")
	var replies []func(http.ResponseWriter)
	for i := 0; i < 6; i++ {
		replies = append(replies, answer("", "tool_calls", call(ToolShell, map[string]string{"cmd": fmt.Sprintf("echo %d", i)})))
	}
	f := newFake(t, replies...)
	cfg := toolCfg(t, f)
	cfg.MaxTurns = 4
	rec := cfg.RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeBudget || len(rec.Turns) != 4 {
		t.Fatalf("outcome %q after %d turns", rec.Outcome, len(rec.Turns))
	}
}

func TestWallCapInsideARequestIsBudgetNotEnv(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t, func(w http.ResponseWriter) { time.Sleep(2 * time.Second); answer("late", "stop")(w) })
	cfg := toolCfg(t, f)
	cfg.Wall = 200 * time.Millisecond
	t0 := time.Now()
	rec := cfg.RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeBudget || rec.Error != "" {
		t.Fatalf("outcome %q error %q", rec.Outcome, rec.Error)
	}
	if d := time.Since(t0); d > 1500*time.Millisecond {
		t.Errorf("the wall cap did not stop the turn in flight: the episode took %s", d)
	}
}

func TestDoneWithAFailingCheckerIsWrong(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t,
		answer("", "tool_calls", call(ToolWriteFile, map[string]string{"path": inst.Reference[0].Args["path"], "content": "not what was asked\n"})),
		answer("", "tool_calls", call(ToolDone, map[string]string{"summary": "done"})))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeWrong || rec.Scores[""] || !strings.Contains(rec.Detail, "differs") {
		t.Fatalf("outcome %q detail %q", rec.Outcome, rec.Detail)
	}
}

func TestRightFilesWithoutDoneIsNoDone(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t, steps(inst)[0], answer("All set.", "stop"))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeNoDone || rec.Metrics["checker_pass"] != 1 {
		t.Fatalf("outcome %q metrics %v: a workspace that is right without done is not a pass", rec.Outcome, rec.Metrics)
	}
}

func TestChangedProtectedFileFails(t *testing.T) {
	inst := instance(t, "tool-io-5")
	f := newFake(t,
		answer("", "tool_calls", call(ToolWriteFile, map[string]string{"path": inst.Reference[1].Args["path"], "content": inst.Reference[1].Args["content"]})),
		answer("", "tool_calls", call(ToolShell, map[string]string{"cmd": "for f in data/*.txt; do echo extra >> $f; done"})),
		answer("", "tool_calls", call(ToolDone, map[string]string{"summary": "done"})))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeWrong || !strings.Contains(rec.Detail, "protected") {
		t.Fatalf("outcome %q detail %q", rec.Outcome, rec.Detail)
	}
}

func TestServerErrorIsEnv(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t, func(w http.ResponseWriter) { http.Error(w, "boom", http.StatusInternalServerError) })
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeEnv || !strings.Contains(rec.Error, "HTTP 500") {
		t.Fatalf("outcome %q error %q", rec.Outcome, rec.Error)
	}
}

func TestAFullContextIsTheModelsBudget(t *testing.T) {
	inst := instance(t, "tool-io-1")
	read := answer("", "tool_calls", call(ToolShell, map[string]string{"cmd": "ls"}))
	refuse := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { http.Error(w, body, status) }
	}
	for name, body := range map[string]string{
		"bloomery":  `{"error":{"code":400,"message":"the prompt has 77620 tokens and the context holds 65536"}}`,
		"llama.cpp": `{"error":{"code":400,"message":"the request exceeds the available context size, try increasing it","type":"exceed_context_size_error"}}`,
		"vllm":      `{"message":"This model's maximum context length is 4096 tokens. However, you requested 5000"}`,
	} {
		rec := toolCfg(t, newFake(t, read, refuse(400, body))).RunEpisode(context.Background(), inst, 0, 0)
		if rec.Outcome != tape.OutcomeBudget || rec.Error != "" || !strings.Contains(rec.Detail, "outgrew") {
			t.Errorf("%s: outcome %q error %q detail %q", name, rec.Outcome, rec.Error, rec.Detail)
		}
		// Before the model has done anything it is the server that is too small.
		rec = toolCfg(t, newFake(t, refuse(400, body))).RunEpisode(context.Background(), inst, 0, 0)
		if rec.Outcome != tape.OutcomeEnv {
			t.Errorf("%s, first request: outcome %q", name, rec.Outcome)
		}
	}
	// Any other refusal stays the server's.
	rec := toolCfg(t, newFake(t, read, refuse(400, "bad tool schema"))).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomeEnv {
		t.Errorf("another 400: outcome %q", rec.Outcome)
	}
}

func TestTransientStatusIsRetried(t *testing.T) {
	inst := instance(t, "tool-io-1")
	rs := append([]func(http.ResponseWriter){func(w http.ResponseWriter) { http.Error(w, "busy", http.StatusServiceUnavailable) }}, steps(inst)...)
	f := newFake(t, rs...)
	cfg := toolCfg(t, f)
	cfg.Retries = []time.Duration{time.Millisecond}
	if rec := cfg.RunEpisode(context.Background(), inst, 0, 0); rec.Outcome != tape.OutcomePass {
		t.Fatalf("outcome %q error %q", rec.Outcome, rec.Error)
	}
}

func TestShellExitCode127IsTheModelsNotTheSandboxs(t *testing.T) {
	inst := instance(t, "tool-io-1")
	f := newFake(t, answer("", "tool_calls", call(ToolShell, map[string]string{"cmd": "nosuchcommand_xyz"})), answer("gave up", "stop"))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome == tape.OutcomeEnv || !strings.Contains(rec.Turns[0].Calls[0].Result, "[exit code 127]") {
		t.Fatalf("outcome %q result %q", rec.Outcome, rec.Turns[0].Calls[0].Result)
	}
}

func TestShellOutputTailAndTimeout(t *testing.T) {
	long := shellResult(Result{Output: strings.Repeat("x", 10000) + "END", ExitCode: 3})
	if !strings.HasSuffix(long, "END\n[exit code 3]") || len(long) > shellTailBytes+80 || !strings.HasPrefix(long, "[output cut") {
		t.Errorf("tail: %d bytes %q", len(long), long[len(long)-30:])
	}
	if got := shellResult(Result{TimedOut: true}); got != "[timed out after 10 s]" {
		t.Errorf("timeout: %q", got)
	}
}

func TestDoneEndsTheTurn(t *testing.T) {
	inst := instance(t, "tool-io-1")
	w := inst.Reference[0].Args
	f := newFake(t, answer("", "tool_calls",
		call(ToolWriteFile, w), call(ToolDone, map[string]string{"summary": "x"}), call(ToolShell, map[string]string{"cmd": "echo after"})))
	rec := toolCfg(t, f).RunEpisode(context.Background(), inst, 0, 0)
	if rec.Outcome != tape.OutcomePass || len(rec.Turns[0].Calls) != 2 {
		t.Fatalf("outcome %q calls %d: nothing after done runs", rec.Outcome, len(rec.Turns[0].Calls))
	}
}

func TestOutcomeOrder(t *testing.T) {
	cases := []struct {
		f    facts
		want string
	}{
		{facts{Env: "x", DonePassed: true, Pending: true, Capped: true, Done: true}, tape.OutcomeEnv},
		{facts{DonePassed: true, Pending: true, Capped: true, Done: true}, tape.OutcomePass},
		{facts{Pending: true, Capped: true, Done: true}, tape.OutcomeFormat},
		{facts{CapCut: true, Done: true}, tape.OutcomeBudget},
		{facts{Capped: true, Done: true}, tape.OutcomeBudget},
		{facts{Done: true}, tape.OutcomeWrong},
		{facts{}, tape.OutcomeNoDone},
	}
	for _, c := range cases {
		if got := outcomeOf(c.f); got != c.want {
			t.Errorf("%+v: %s, want %s", c.f, got, c.want)
		}
	}
}

func TestLooksLikeCall(t *testing.T) {
	yes := []string{
		`<tool_call>{"name": "shell", "arguments": {"cmd": "ls"}}</tool_call>`,
		`{"name": "write_file", "arguments": {"path": "a", "content": "b"}}`,
		"```json\n{\"name\":\"done\",\"arguments\":{\"summary\":\"x\"}}\n```",
		`<function=write_file><parameter=path>a</parameter></function>`,
		`[TOOL_CALLS] [{"name": "read_file"}]`,
		"write_file(path=\"a.txt\", content=\"x\")",
		"Let me run it.\nshell(\"ls -la\")",
		"</think>\n<tool_call>shell</tool_call>",
	}
	no := []string{
		"", "I will use write_file next.", "All done.", "I am done with the shell part.",
		"<think>I should call write_file(path=\"x\") now</think>The file is ready.",
		"<think>unterminated shell(\"ls\") thought",
		"Use `done` when finished.",
	}
	for _, s := range yes {
		if !looksLikeCall(s) {
			t.Errorf("not read as a call: %q", s)
		}
	}
	for _, s := range no {
		if looksLikeCall(s) {
			t.Errorf("read as a call: %q", s)
		}
	}
}

func TestCheckCallValidity(t *testing.T) {
	cases := []struct {
		name, args, want string
	}{
		{"write_file", `{"path":"a","content":"b"}`, tape.CallExecuted},
		{"write_file", `{"path":"a","content":""}`, tape.CallExecuted},
		{"write_file", `{"path":"a"`, tape.CallMalformed},
		{"write_file", ``, tape.CallMalformed},
		{"frobnicate", `{}`, tape.CallMalformed},
		{"write_file", `{"path":"a"}`, tape.CallSchema},
		{"write_file", `{"path":"a","content":5}`, tape.CallSchema},
		{"shell", `["ls"]`, tape.CallSchema},
		{"done", `{}`, tape.CallSchema},
	}
	for _, c := range cases {
		if got := checkCall(c.name, c.args).validity; got != c.want {
			t.Errorf("%s %s: %s, want %s", c.name, c.args, got, c.want)
		}
	}
	for _, p := range []string{"", "/a", "../a", "a/../../b", "a/..", ".", `C:\x`} {
		if _, err := cleanPath(p); err == nil {
			t.Errorf("path %q is not refused", p)
		}
	}
	if p, err := cleanPath("./a/b.txt"); err != nil || p != "a/b.txt" {
		t.Errorf("cleanPath(./a/b.txt) = %q, %v", p, err)
	}
}

func TestArgumentsAsAnObjectAreRead(t *testing.T) {
	r, err := parseReply([]byte(`{"choices":[{"message":{"content":null,"tool_calls":[{"function":{"name":"shell","arguments":{"cmd":"ls"}}}]},"finish_reason":"tool_calls"}]}`), 2)
	if err != nil || len(r.calls) != 1 || r.calls[0].Function.Arguments != `{"cmd":"ls"}` || r.calls[0].ID != "call_2_0" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestSummarize(t *testing.T) {
	mk := func(id, fam string, trial int, outcome string, turns int, calls ...string) tape.EvalRecord {
		r := tape.EvalRecord{ItemID: id, Family: fam, Trial: trial, Outcome: outcome, Scores: map[string]bool{"": outcome == tape.OutcomePass}, Elapsed: time.Duration(turns) * time.Second}
		for i := 0; i < turns; i++ {
			tt := tape.AgentTurn{PromptTokens: 10, CachedTokens: 4, CompletionTokens: 2}
			if i == 0 {
				for _, c := range calls {
					tt.Calls = append(tt.Calls, tape.AgentCall{Validity: c})
				}
				tt.CallAsText = outcome == tape.OutcomeFormat
			}
			r.Turns = append(r.Turns, tt)
		}
		return r
	}
	recs := []tape.EvalRecord{
		mk("a", "tool-io", 0, tape.OutcomePass, 3, "executed", "executed"),
		mk("b", "tool-io", 0, tape.OutcomeFormat, 2, "malformed"),
		mk("a", "tool-io", 1, tape.OutcomePass, 5, "executed"),
		mk("b", "tool-io", 1, tape.OutcomePass, 7),
		mk("c", "fix", 0, tape.OutcomeWrong, 4),
		mk("c", "fix", 1, tape.OutcomeEnv, 0),
	}
	recs[5].Error = "boom"
	wilson := func(k, n int) (float64, float64) { return float64(k), float64(n) }
	rows := Summarize(recs, Pins{ToolMode: "native", Trials: 2, Revision: "1", SHA: "s"}, wilson)
	if len(rows) != 3 || rows[0].Family != "" || rows[1].Family != "tool-io" || rows[2].Family != "fix" {
		t.Fatalf("rows: %+v", rows)
	}
	all, io := rows[0], rows[1]
	if all.N != 5 || all.Correct != 3 || all.Errors != 1 || all.WilsonLo != 1 || all.WilsonHi != 3 {
		t.Errorf("suite row: N=%d correct=%d errors=%d wilson=%v,%v", all.N, all.Correct, all.Errors, all.WilsonLo, all.WilsonHi)
	}
	a := io.Agent
	if a.Tasks != 2 || a.TasksAll != 2 || a.PassAll != 1 || a.Outcomes["pass"] != 3 || a.Outcomes["format"] != 1 {
		t.Errorf("tool-io agent: %+v", a)
	}
	if a.Calls["executed"] != 3 || a.Calls["malformed"] != 1 || a.CallAsText != 1 {
		t.Errorf("calls %v call-as-text %d", a.Calls, a.CallAsText)
	}
	if a.MedianTurns != 5 || a.MedianWall != 5*time.Second || a.PromptTokens != 170 || a.CachedTokens != 68 || a.OutputTokens != 34 {
		t.Errorf("medians and tokens: %+v", a)
	}
	if io.Metrics["first_trial_n"] != 2 || io.Metrics["first_trial_correct"] != 1 || io.DataSHA256 != "s" {
		t.Errorf("metrics %v", io.Metrics)
	}
	if rows[2].Agent.TasksAll != 0 {
		t.Errorf("task c ran one of two trials, so it is not in TasksAll: %+v", rows[2].Agent)
	}
}

// TestRealSandboxEpisode runs one episode, scripted by a fake server, through
// the real container sandbox when this machine has one.
func TestRealSandboxEpisode(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker on the PATH: the real-sandbox episode did not run")
	}
	ctx := context.Background()
	env, root, err := OpenEnv(ctx, EnvConfig{Mode: "container"})
	if err != nil {
		t.Skipf("no usable container sandbox, the real-sandbox episode did not run: %v", err)
	}
	inst := instance(t, "shell-1")
	f := newFake(t, steps(inst)...)
	cfg := &Config{BaseURL: f.srv.URL, Model: "m", Env: env, WorkRoot: root, HTTP: f.srv.Client()}
	rec := cfg.RunEpisode(ctx, inst, 0, 0)
	if rec.Outcome != tape.OutcomePass {
		t.Fatalf("outcome %q error %q detail %q", rec.Outcome, rec.Error, rec.Detail)
	}
	// No network in the sandbox.
	f2 := newFake(t, answer("", "tool_calls", call(ToolShell, map[string]string{"cmd": "python3 -c \"import socket; socket.create_connection(('1.1.1.1', 53), 3)\" 2>&1 | tail -1"})), answer("x", "stop"))
	cfg.BaseURL, cfg.HTTP = f2.srv.URL, f2.srv.Client()
	rec = cfg.RunEpisode(ctx, inst, 0, 0)
	if res := rec.Turns[0].Calls[0].Result; !strings.Contains(res, "Error") && !strings.Contains(res, "unreachable") && !strings.Contains(res, "refused") {
		t.Errorf("the sandbox has a network: %q", res)
	}
}
