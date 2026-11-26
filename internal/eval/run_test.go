package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/gpu"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/tape"
)

const (
	tinyKMMLU = `{"id": "kmmlu/a/1", "subject": "a", "question": "q1", "options": ["w", "x", "y", "z"], "answer": "B"}
{"id": "kmmlu/a/2", "subject": "a", "question": "q2", "options": ["w", "x", "y", "z"], "answer": "C"}
{"id": "kmmlu/b/3", "subject": "b", "question": "q3", "options": ["w", "x", "y", "z"], "answer": "D"}
{"id": "kmmlu/b/4", "subject": "b", "question": "q4", "options": ["w", "x", "y", "z"], "answer": "A"}
`
	tinyMMLUPro = `{"id": "mmlupro/m/1", "category": "math", "question": "p1", "options": ["1", "2", "3", "4", "5"], "answer": "E"}
{"id": "mmlupro/m/2", "category": "math", "question": "p2", "options": ["1", "2", "3", "4", "5"], "answer": "A"}
`
)

func jsonl(rows ...HEItem) string {
	var b strings.Builder
	for _, r := range rows {
		line, _ := json.Marshal(r)
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// tinyHE has three tasks; the fake sandbox decides by the marker words in the
// code and in the test it is given.
func tinyHE() string {
	mk := func(id, name string) HEItem {
		return HEItem{ID: id, Prompt: "def " + name + "(x):\n    \"\"\"d\"\"\"\n", EntryPoint: name, Canonical: "pass",
			TestBase: "def check(c):\n    # BASE\n    pass\n", TestPlus: "def check(c):\n    # PLUS\n    pass\n"}
	}
	return jsonl(mk("HumanEval/0", "alpha"), mk("HumanEval/1", "beta"), mk("HumanEval/2", "gamma"))
}

func tinyDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"kmmlu.jsonl": tinyKMMLU, "mmlupro.jsonl": tinyMMLUPro, "humaneval.jsonl": tinyHE()} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// stub is a chat server: answer picks the reply for a prompt.
type stub struct {
	srv     *httptest.Server
	mu      sync.Mutex
	bodies  []map[string]any
	props   string // /props body; "" is 404
	answer  func(prompt string, n int) (status int, body string)
	maxLive int
	live    int
}

func newStub(t *testing.T, props string, answer func(prompt string, n int) (int, string)) *stub {
	t.Helper()
	s := &stub{props: props, answer: answer}
	mux := http.NewServeMux()
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		if s.props == "" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(s.props))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"id":"stub-model.gguf"}]}`))
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		s.mu.Lock()
		s.live++
		s.maxLive = max(s.maxLive, s.live)
		s.bodies = append(s.bodies, body)
		n := len(s.bodies)
		s.mu.Unlock()
		defer func() { s.mu.Lock(); s.live--; s.mu.Unlock() }()
		msgs := body["messages"].([]any)
		prompt := msgs[len(msgs)-1].(map[string]any)["content"].(string)
		st, resp := s.answer(prompt, n)
		w.WriteHeader(st)
		w.Write([]byte(resp))
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func reply1(content string) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 40, "completion_tokens": 1},
	})
	return string(b)
}

// byQuestion answers the item whose question text is in the prompt.
func byQuestion(table map[string]string) func(string, int) (int, string) {
	return func(prompt string, _ int) (int, string) {
		for q, a := range table {
			if strings.Contains(prompt, "\n\n"+q+"\n\n") || strings.Contains(prompt, "Question: "+q+"\n") {
				return 200, reply1(a)
			}
		}
		return 200, reply1("?")
	}
}

type fakeSandbox struct {
	kind string
	mu   sync.Mutex
	runs []string
	run  func(program string) (RunResult, error)
}

func (f *fakeSandbox) Kind() string { return f.kind }
func (f *fakeSandbox) Run(_ context.Context, program string, _ time.Duration) (RunResult, error) {
	f.mu.Lock()
	f.runs = append(f.runs, program)
	f.mu.Unlock()
	return f.run(program)
}

// passesWhen: a program passes when it holds every word, and its marker is
// echoed the way the real run prints it.
func passesWhen(words ...string) func(string) (RunResult, error) {
	return func(p string) (RunResult, error) {
		for _, w := range words {
			if !strings.Contains(p, w) {
				return RunResult{ExitCode: 1, Stderr: "AssertionError: " + w + " missing\n"}, nil
			}
		}
		i := strings.LastIndex(p, "print('")
		marker := strings.TrimSuffix(p[i+len("print('"):], "')\n")
		return RunResult{Stdout: marker + "\n"}, nil
	}
}

func baseOpts(t *testing.T, s *stub, dir string) Options {
	return Options{
		BaseURL: s.srv.URL, DataDir: dir, Suites: []string{SuiteKMMLU},
		// Thinking off with the old 16-token cap: the shape every run had
		// before 2026-11-26 (the default mode has its own tests).
		Thinking: ThinkingOffMode, MaxTokens: 16,
		Version: "test", GPU: gpu.Null{}, FSRoot: t.TempDir(),
		Sleep: func(time.Duration) {},
		OpenSandbox: func(context.Context, SandboxConfig) (Sandbox, error) {
			return nil, errors.New("no sandbox in this test")
		},
	}
}

func TestRunAsksEveryItemAndScoresIt(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, byQuestion(map[string]string{"q1": "B", "q2": "정답은 C입니다", "q3": "A", "q4": "idk"}))
	dir := tinyDir(t)
	opts := baseOpts(t, s, dir)
	opts.Suites = []string{SuiteKMMLU, SuiteMMLUPro}
	opts.Tag = "stub-a"
	var progress []Progress
	opts.Progress = func(p Progress) { progress = append(progress, p) }
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	sum := tp.Summary
	if !sum.IsEval() || sum.Mode != tape.ModeEval || sum.Eval == nil || sum.HasTokenStream() || sum.Tag != "stub-a" {
		t.Fatalf("summary is not an eval run: %+v", sum)
	}
	if sum.Model.FileName != "stub-model.gguf" || !strings.HasSuffix(sum.ID, "-stub-model") {
		t.Errorf("model %q id %q", sum.Model.FileName, sum.ID)
	}
	if sum.Eval.Temperature != 0 || sum.Eval.Seed != 0 || sum.Eval.Thinking != "off" || sum.Eval.Sandbox != "" {
		t.Errorf("eval summary %+v", sum.Eval)
	}
	if len(sum.Eval.Suites) != 2 {
		t.Fatalf("suites %+v", sum.Eval.Suites)
	}
	k, m := sum.Eval.Suites[0], sum.Eval.Suites[1]
	// q1 right, q2 right (a letter inside a Korean sentence), q3 wrong, q4 no letter
	if k.Suite != SuiteKMMLU || k.N != 4 || k.Correct != 2 || k.ParseFail != 1 || k.Errors != 0 || k.ThinkLeak != 0 {
		t.Errorf("kmmlu row %+v", k)
	}
	lo, hi := Wilson(2, 4)
	if k.WilsonLo != lo || k.WilsonHi != hi {
		t.Errorf("wilson %v %v, want %v %v", k.WilsonLo, k.WilsonHi, lo, hi)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "kmmlu.jsonl"))
	if k.DataSHA256 != SumHex(raw) {
		t.Errorf("DataSHA256 %s is not the hash of the file %s", k.DataSHA256, SumHex(raw))
	}
	// q* has no "?" answer in the table: both mmlupro items get "?" and no letter
	if m.Suite != SuiteMMLUPro || m.N != 2 || m.Correct != 0 || m.ParseFail != 2 {
		t.Errorf("mmlupro row %+v", m)
	}

	if len(tp.Evals) != 6 || len(progress) != 6 {
		t.Fatalf("records %d progress %d", len(tp.Evals), len(progress))
	}
	for i, rec := range tp.Evals {
		if rec.Index != i {
			t.Errorf("record %d has index %d", i, rec.Index)
		}
	}
	r0 := tp.Evals[0]
	if r0.ItemID != "kmmlu/a/1" || r0.Suite != SuiteKMMLU || r0.Extracted != "B" || !r0.Scores[""] || r0.PromptTokens != 40 || r0.CompletionTokens != 1 || r0.Content != "B" {
		t.Errorf("record 0 %+v", r0)
	}
	if want := RequestBody("stub-model.gguf", KMMLUPrompt(MCItem{Question: "q1", Options: []string{"w", "x", "y", "z"}}), 16); string(r0.Request) != string(want) {
		t.Errorf("record 0 request\n got %s\nwant %s", r0.Request, want)
	}
	if r := tp.Evals[1]; r.Extracted != "C" || !r.Scores[""] || r.ParseFail {
		t.Errorf("record 1 %+v", r)
	}
	if r := tp.Evals[2]; r.Extracted != "A" || r.Scores[""] || r.Detail != "answered A, expected D" {
		t.Errorf("record 2 %+v", r)
	}
	if r := tp.Evals[3]; r.Extracted != "" || !r.ParseFail || r.Detail != "no letter in the reply; expected A" {
		t.Errorf("record 3 %+v", r)
	}
	if last := progress[3]; last.Suite != SuiteKMMLU || last.Done != 4 || last.Total != 4 || last.Correct != 2 {
		t.Errorf("kmmlu's last progress %+v", last)
	}

	// what every request carried
	if s.maxLive != 1 || len(s.bodies) != 6 {
		t.Errorf("items go one at a time: %d at once over %d requests", s.maxLive, len(s.bodies))
	}
	for i, b := range s.bodies {
		msgs, _ := b["messages"].([]any)
		kw, _ := b["chat_template_kwargs"].(map[string]any)
		if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" || b["temperature"] != float64(0) || b["seed"] != float64(0) ||
			b["stream"] != false || b["reasoning_effort"] != "none" || kw["enable_thinking"] != false || b["model"] != "stub-model.gguf" {
			t.Errorf("request %d: %v", i, b)
		}
		if mt := b["max_tokens"]; mt != float64(16) {
			t.Errorf("request %d max_tokens %v", i, mt)
		}
	}
}

func TestRunNamesTheModelTheCallerGave(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, byQuestion(map[string]string{}))
	opts := baseOpts(t, s, tinyDir(t))
	opts.Model = "my-name"
	opts.Limit = 1
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if b := s.bodies[0]; b["model"] != "my-name" || len(tp.Evals) != 1 {
		t.Errorf("model %v records %d", b["model"], len(tp.Evals))
	}
}

func TestRunLimitKeepsTheFirstItemsOfEachSuite(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, byQuestion(map[string]string{"q1": "B", "q2": "C", "p1": "E"}))
	opts := baseOpts(t, s, tinyDir(t))
	opts.Suites = []string{SuiteKMMLU, SuiteMMLUPro}
	opts.Limit = 2
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range tp.Evals {
		ids = append(ids, r.ItemID)
	}
	if got := strings.Join(ids, ","); got != "kmmlu/a/1,kmmlu/a/2,mmlupro/m/1,mmlupro/m/2" {
		t.Errorf("asked %s", got)
	}
}

func TestRunRefusesATemplateThatCannotTurnThinkingOff(t *testing.T) {
	for _, word := range []string{"neither", "low_effort"} {
		s := newStub(t, fmt.Sprintf(`{"thinking_off":%q}`, word), byQuestion(map[string]string{"q1": "B"}))
		opts := baseOpts(t, s, tinyDir(t))
		tp, err := Run(context.Background(), opts)
		var notOff *ThinkingNotOffError
		if !errors.As(err, &notOff) || notOff.Word != word || tp != nil {
			t.Fatalf("%s: tape %v err %v, want a ThinkingNotOffError", word, tp != nil, err)
		}
		if len(s.bodies) != 0 {
			t.Errorf("%s: %d items were asked before the refusal", word, len(s.bodies))
		}

		opts.AllowNoSwitch = true
		tp, err = Run(context.Background(), opts)
		if err != nil {
			t.Fatalf("%s with the switch: %v", word, err)
		}
		if tp.Summary.Eval.Thinking != word || !strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), "--allow-no-switch") {
			t.Errorf("%s: thinking %q warnings %v", word, tp.Summary.Eval.Thinking, tp.Summary.Warnings)
		}
	}
}

func TestRunSaysWhenTheThinkingSwitchCouldNotBeChecked(t *testing.T) {
	for name, props := range map[string]string{"no /props": "", "no word": `{"model_path":"/m/x.gguf"}`} {
		s := newStub(t, props, byQuestion(map[string]string{}))
		opts := baseOpts(t, s, tinyDir(t))
		opts.Limit = 1
		tp, err := Run(context.Background(), opts)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if tp.Summary.Eval.Thinking != "off" || !strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), "think_leak is the only evidence") {
			t.Errorf("%s: thinking %q warnings %v", name, tp.Summary.Eval.Thinking, tp.Summary.Warnings)
		}
	}
}

func TestRunRecordsThinkLeak(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, func(p string, n int) (int, string) {
		if n == 2 {
			return 200, `{"choices":[{"message":{"content":"B","reasoning_content":"let me think"}}]}`
		}
		return 200, reply1("B")
	})
	opts := baseOpts(t, s, tinyDir(t))
	opts.Limit = 3
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if r := tp.Evals[1]; !r.ThinkLeak || r.Reasoning != "let me think" {
		t.Errorf("record 1 %+v", r)
	}
	if tp.Evals[0].ThinkLeak || tp.Summary.Eval.Suites[0].ThinkLeak != 1 {
		t.Errorf("think_leak count %d", tp.Summary.Eval.Suites[0].ThinkLeak)
	}
}

func TestRunKeepsAnItemWithoutAnAnswerOutOfN(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, func(p string, n int) (int, string) {
		if n == 2 {
			return 400, "prompt too long"
		}
		return 200, reply1("B")
	})
	opts := baseOpts(t, s, tinyDir(t))
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	row := tp.Summary.Eval.Suites[0]
	if row.N != 3 || row.Errors != 1 {
		t.Errorf("row %+v: an errored item is not in n", row)
	}
	r := tp.Evals[1]
	if !strings.Contains(r.Error, "HTTP 400") || r.Scores != nil || len(r.Request) == 0 {
		t.Errorf("error record %+v", r)
	}
	if !strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), "1 of 4 items got no answer") {
		t.Errorf("warnings %v", tp.Summary.Warnings)
	}
}

func TestRunStopsAfterFiveErrorsInARowAndKeepsThePartialTape(t *testing.T) {
	var body strings.Builder
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&body, `{"id": "kmmlu/x/%d", "subject": "x", "question": "q%d", "options": ["w", "x", "y", "z"], "answer": "A"}`+"\n", i, i)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "kmmlu.jsonl"), []byte(body.String()), 0o644)
	s := newStub(t, `{"thinking_off":"both"}`, func(p string, n int) (int, string) {
		if n <= 2 {
			return 200, reply1("A")
		}
		return 400, "nope"
	})
	opts := baseOpts(t, s, dir)
	tp, err := Run(context.Background(), opts)
	var stopped *Stopped
	if !errors.As(err, &stopped) || tp == nil {
		t.Fatalf("tape %v err %v, want a Stopped with a partial tape", tp != nil, err)
	}
	if stopped.Done != 7 || stopped.Total != 12 || !strings.Contains(stopped.Reason, "5 errors in a row") {
		t.Errorf("stopped %+v", stopped)
	}
	if len(tp.Evals) != 7 || tp.Summary.Eval.Suites[0].N != 2 || tp.Summary.Eval.Suites[0].Errors != 5 {
		t.Errorf("records %d row %+v", len(tp.Evals), tp.Summary.Eval.Suites[0])
	}
	if !strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), "stopped after 7 of 12 items") {
		t.Errorf("warnings %v", tp.Summary.Warnings)
	}
}

func TestRunWithNoAnsweredItemIsAllStreamsFailed(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, func(string, int) (int, string) { return 400, "no" })
	tp, err := Run(context.Background(), baseOpts(t, s, tinyDir(t)))
	if !errors.Is(err, recorder.ErrAllStreamsFailed) || tp != nil {
		t.Errorf("tape %v err %v", tp != nil, err)
	}
}

func TestRunUnreachableServer(t *testing.T) {
	s := newStub(t, "", nil)
	opts := baseOpts(t, s, tinyDir(t))
	s.srv.Close()
	if _, err := Run(context.Background(), opts); !errors.Is(err, recorder.ErrUnreachable) {
		t.Errorf("err = %v, want ErrUnreachable", err)
	}
}

func TestRunInterruptedKeepsWhatWasAnswered(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := newStub(t, `{"thinking_off":"both"}`, func(p string, n int) (int, string) {
		if n == 3 {
			cancel() // the third request is in flight when the run is interrupted: it is no answer
		}
		return 200, reply1("B")
	})
	tp, err := Run(ctx, baseOpts(t, s, tinyDir(t)))
	var stopped *Stopped
	if !errors.As(err, &stopped) || !errors.Is(err, context.Canceled) || tp == nil {
		t.Fatalf("tape %v err %v", tp != nil, err)
	}
	if len(tp.Evals) != 2 || stopped.Reason != "interrupted" || stopped.Done != 2 {
		t.Errorf("records %d stopped %+v", len(tp.Evals), stopped)
	}
}

func TestRunInterruptedBeforeAnAnswerIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := newStub(t, `{"thinking_off":"both"}`, func(string, int) (int, string) {
		cancel()
		time.Sleep(50 * time.Millisecond)
		return 200, reply1("B")
	})
	tp, err := Run(ctx, baseOpts(t, s, tinyDir(t)))
	if !errors.Is(err, context.Canceled) || tp != nil {
		t.Errorf("tape %v err %v", tp != nil, err)
	}
}

func TestRunRejectsBadSuites(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, byQuestion(map[string]string{}))
	opts := baseOpts(t, s, tinyDir(t))
	opts.Suites = []string{"gsm8k"}
	if _, err := Run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), `unknown suite "gsm8k"`) {
		t.Errorf("unknown suite: %v", err)
	}
	opts.Suites = []string{SuiteKMMLU, SuiteKMMLU}
	if _, err := Run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "named twice") {
		t.Errorf("duplicate suite: %v", err)
	}
	opts.Suites = []string{SuiteKMMLU}
	opts.Limit = -1
	if _, err := Run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "limit -1") {
		t.Errorf("negative limit: %v", err)
	}
	if len(s.bodies) != 0 {
		t.Errorf("%d items were asked", len(s.bodies))
	}
}

func TestRunNeedsADataSource(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, byQuestion(map[string]string{}))
	opts := baseOpts(t, s, "")
	if _, err := Run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "no data source") {
		t.Errorf("err = %v", err)
	}
	opts.DataDir = filepath.Join(t.TempDir(), "missing")
	if _, err := Run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "--data-dir") {
		t.Errorf("a missing data dir: %v", err)
	}
}

// The code suite: every test of an item runs in the sandbox; a program passes
// only with the marker it was given.
func TestRunScoresCodeByBaseAndPlusTests(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, func(p string, n int) (int, string) {
		switch {
		case strings.Contains(p, "def alpha"):
			return 200, reply1("```python\ndef alpha(x):\n    return 'GOOD'\n```")
		case strings.Contains(p, "def beta"):
			return 200, reply1("def beta(x):\n    return 'BASEONLY'") // no fence
		}
		return 200, reply1("```python\ndef gamma(x):\n    return 'BAD'\n```")
	})
	sb := &fakeSandbox{kind: SandboxContainer}
	sb.run = func(p string) (RunResult, error) {
		switch {
		case strings.Contains(p, "'GOOD'"):
			return passesWhen()(p)
		case strings.Contains(p, "'BASEONLY'"):
			return passesWhen("# BASE")(p)
		}
		return passesWhen("never-in-a-program")(p)
	}
	opts := baseOpts(t, s, tinyDir(t))
	opts.Suites = []string{SuiteHumanEval}
	opts.MaxTokens = 1024
	opts.OpenSandbox = func(context.Context, SandboxConfig) (Sandbox, error) { return sb, nil }
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if tp.Summary.Eval.Sandbox != SandboxContainer {
		t.Errorf("sandbox %q", tp.Summary.Eval.Sandbox)
	}
	if len(sb.runs) != 6 {
		t.Errorf("%d programs ran, want base and plus for each of 3 tasks", len(sb.runs))
	}
	base, plus := tp.Summary.Eval.Suites[0], tp.Summary.Eval.Suites[1]
	if base.Variant != "base" || plus.Variant != "plus" || base.N != 3 || base.Correct != 2 || plus.Correct != 1 || base.ParseFail != 1 || plus.ParseFail != 1 {
		t.Errorf("rows %+v / %+v", base, plus)
	}
	if r := tp.Evals[1]; !r.Scores["base"] || r.Scores["plus"] || !r.ParseFail || r.Detail != "plus: fail: rc=1 AssertionError: # BASE missing" && !strings.HasPrefix(r.Detail, "plus: fail") {
		t.Errorf("record 1 %+v", r)
	}
	if r := tp.Evals[0]; !r.Scores["base"] || !r.Scores["plus"] || r.Detail != "" || r.Extracted != "def alpha(x):\n    return 'GOOD'\n" {
		t.Errorf("record 0 %+v", r)
	}
	if mt := s.bodies[0]["max_tokens"]; mt != float64(1024) {
		t.Errorf("a code request carries max_tokens %v", mt)
	}
	if !strings.Contains(sb.runs[0], "def alpha(x):\n    return 'GOOD'") || !strings.Contains(sb.runs[0], "check(alpha)") {
		t.Errorf("the program that ran:\n%s", sb.runs[0])
	}
}

func TestRunCodeSuiteIsRefusedBeforeAnyItemWithoutASandbox(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, byQuestion(map[string]string{}))
	opts := baseOpts(t, s, tinyDir(t))
	opts.Suites = []string{SuiteKMMLU, SuiteHumanEval}
	opts.OpenSandbox = func(context.Context, SandboxConfig) (Sandbox, error) {
		return nil, fmt.Errorf("%w: macOS needs docker or podman", ErrNoSandbox)
	}
	tp, err := Run(context.Background(), opts)
	if !errors.Is(err, ErrNoSandbox) || tp != nil {
		t.Fatalf("tape %v err %v", tp != nil, err)
	}
	if len(s.bodies) != 0 {
		t.Errorf("%d items were asked before the refusal; the first suite's tokens would be wasted", len(s.bodies))
	}
}

func TestRunASandboxThatCannotRunIsAnItemErrorNotAWrongAnswer(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, func(string, int) (int, string) { return 200, reply1("```python\ndef alpha(x):\n    return 1\n```") })
	sb := &fakeSandbox{kind: SandboxUserNSNoNet, run: func(string) (RunResult, error) { return RunResult{}, errors.New("docker: daemon gone") }}
	opts := baseOpts(t, s, tinyDir(t))
	opts.Suites = []string{SuiteHumanEval}
	opts.OpenSandbox = func(context.Context, SandboxConfig) (Sandbox, error) { return sb, nil }
	_, err := Run(context.Background(), opts)
	if !errors.Is(err, recorder.ErrAllStreamsFailed) || !strings.Contains(err.Error(), "the sandbox could not run the tests: docker: daemon gone") {
		t.Errorf("err = %v", err)
	}
}

func TestRunWithoutTheCodeSuiteOpensNoSandbox(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, byQuestion(map[string]string{}))
	opts := baseOpts(t, s, tinyDir(t))
	opts.Limit = 1
	opened := false
	opts.OpenSandbox = func(context.Context, SandboxConfig) (Sandbox, error) { opened = true; return nil, errors.New("x") }
	if _, err := Run(context.Background(), opts); err != nil || opened {
		t.Errorf("err %v opened %v", err, opened)
	}
}
