package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/gpu"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// taskServer is a server whose model knows the reference solutions: it finds
// the task by its instruction and answers the turn's step, or, for a task solve
// says no to, calls done at once and leaves the files as they were. before, when
// set, sees every chat request first and may answer it (true).
func taskServer(t *testing.T, seed uint64, props string, solve func(id string, requestSeed int) bool, before func(n int32, w http.ResponseWriter, r *http.Request) bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	all, err := Tasks()
	if err != nil {
		t.Fatal(err)
	}
	byPrompt := map[string]*Instance{}
	for _, tk := range all {
		inst, err := tk.Instantiate(seed)
		if err != nil {
			t.Fatal(err)
		}
		byPrompt[inst.Prompt] = inst
	}
	asked := new(atomic.Int32)
	mux := http.NewServeMux()
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, props) })
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"stub.gguf"}]}`) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		n := asked.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if before != nil && before(n, w, r) {
			return
		}
		var body struct {
			Seed     int `json:"seed"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
		}
		inst, turn := byPrompt[body.Messages[1].Content], 0
		for _, m := range body.Messages {
			if m.Role == "assistant" {
				turn++
			}
		}
		if inst == nil {
			t.Errorf("no task has the instruction %.80q", body.Messages[1].Content)
			http.Error(w, "unknown task", http.StatusBadRequest)
			return
		}
		if !solve(inst.Task.ID, body.Seed) {
			answer("", "tool_calls", call(ToolDone, map[string]string{"summary": "x"}))(w)
			return
		}
		s := inst.Reference[turn]
		answer("", "tool_calls", call(s.Tool, s.Args))(w)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, asked
}

const suiteProps = `{"model_path":"/m/stub-Q4_K_M.gguf","default_generation_settings":{"n_ctx":65536}}`

func solveAll(string, int) bool { return true }

// suiteOptions runs the named tasks with the scripts on the host: only the
// reference solutions this repository wrote go through it.
func suiteOptions(t *testing.T, url, tasks string) SuiteOptions {
	t.Helper()
	hostPython(t)
	all, err := Tasks()
	if err != nil {
		t.Fatal(err)
	}
	sel, err := Select(all, tasks)
	if err != nil {
		t.Fatal(err)
	}
	return SuiteOptions{
		BaseURL: url, Thinking: "default", MaxTokens: 4096, Tasks: sel, Trials: 1,
		OpenEnv: func(context.Context, EnvConfig) (Env, string, error) { return UnsandboxedEnv(), t.TempDir(), nil },
		Wilson:  func(k, n int) (float64, float64) { return float64(k), float64(n) },
		GPU:     gpu.Null{}, FSRoot: t.TempDir(),
	}
}

func TestRunSuiteWritesTheTape(t *testing.T) {
	srv, _ := taskServer(t, 5, suiteProps, func(id string, seed int) bool { return id != "fix-1" || seed == 6 }, nil)
	o := suiteOptions(t, srv.URL, "tool-io-2,fix-1")
	o.Trials, o.Seed, o.Tag = 2, 5, "q4"
	var dones []int
	o.Progress = func(_ tape.EvalRecord, done, total int) { dones = append(dones, 100*done+total) }
	tp, err := RunSuite(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	s := tp.Summary
	if !s.IsEval() || s.Tag != "q4" || s.Model.FileName != "stub-Q4_K_M.gguf" || s.Model.Quant != "Q4_K_M" || s.Eval.Seed != 5 || s.Eval.Thinking != "default" || s.Eval.MaxTokens != 4096 {
		t.Errorf("summary: %+v eval %+v", s, s.Eval)
	}
	all := s.Eval.Suites[0]
	if all.N != 4 || all.Correct != 3 || all.Errors != 0 || all.Agent.Outcomes[tape.OutcomeWrong] != 1 || all.WilsonLo != 1 || all.WilsonHi != 2 {
		t.Errorf("suite row: %+v agent %+v", all, all.Agent)
	}
	sel, _ := SelectionSHA256(o.Tasks)
	if all.DataSHA256 != sel || all.Metrics[MetricPlanned] != 4 || all.Metrics[MetricTurns] == 0 || all.Metrics[MetricMedianTurns] == 0 || all.Metrics[MetricMedianCalls] == 0 {
		t.Errorf("row pins %q metrics %v", all.DataSHA256, all.Metrics)
	}
	if fmt.Sprint(dones) != "[104 204 304 404]" {
		t.Errorf("progress %v", dones)
	}
	var seeds []int
	for _, r := range tp.Evals {
		var b struct {
			Seed int `json:"seed"`
		}
		_ = json.Unmarshal(r.Request, &b)
		seeds = append(seeds, b.Seed)
	}
	if fmt.Sprint(seeds) != "[5 5 6 6]" {
		t.Errorf("request seeds %v, want the seed plus the trial", seeds)
	}
	if len(s.Warnings) != 1 || !strings.Contains(s.Warnings[0], "/proc") {
		t.Errorf("warnings %q", s.Warnings) // the empty FSRoot has no /proc
	}
}

func TestRunSuiteFitsTheCapWithTheConversationsGrowth(t *testing.T) {
	srv, _ := taskServer(t, 0, suiteProps, solveAll, nil)
	o := suiteOptions(t, srv.URL, "tool-io-2")
	o.MaxTokens = 0
	o.AutoCap = func(_ context.Context, _ *server.Client, model string, prompts []string, growth int) (int, string, string, error) {
		if model != "stub-Q4_K_M.gguf" || len(prompts) != 1 || !strings.HasPrefix(prompts[0], SystemPrompt) || growth != ConversationGrowth {
			t.Errorf("model %q, %d prompts, growth %d", model, len(prompts), growth)
		}
		return 777, "said", "lowered", nil
	}
	var said []string
	o.Say = func(s string) { said = append(said, s) }
	tp, err := RunSuite(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if tp.Summary.Eval.MaxTokens != 777 || tp.Summary.Warnings[0] != "lowered" || said[0] != "said" {
		t.Errorf("cap %d warnings %q said %q", tp.Summary.Eval.MaxTokens, tp.Summary.Warnings, said)
	}
}

func TestRunSuiteBudget(t *testing.T) {
	srv, asked := taskServer(t, 0, suiteProps, solveAll, func(int32, http.ResponseWriter, *http.Request) bool {
		time.Sleep(60 * time.Millisecond)
		return false
	})
	o := suiteOptions(t, srv.URL, "tool-io-2,fix-1")
	o.Trials, o.Budget = 2, 50*time.Millisecond
	tp, err := RunSuite(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(tp.Summary.Warnings, "\n")
	for _, want := range []string{"budget 50ms reached: tool-io: 1 of 2 episodes not run", "budget 50ms reached: fix: 2 of 2 episodes not run"} {
		if !strings.Contains(text, want) {
			t.Errorf("warnings lack %q:\n%s", want, text)
		}
	}
	asked.Store(0)
	o.Budget = time.Nanosecond
	if tp, err := RunSuite(context.Background(), o); tp != nil || !errors.Is(err, ErrNothingRun) || asked.Load() != 0 {
		t.Errorf("a budget spent before the first episode: tape %v err %v, %d requests", tp != nil, err, asked.Load())
	}
}

// refuse answers every request after the first k with a status no retry waits
// on.
func refuse(k int32) func(int32, http.ResponseWriter, *http.Request) bool {
	return func(n int32, w http.ResponseWriter, _ *http.Request) bool {
		if n <= k {
			return false
		}
		http.Error(w, "out of memory", http.StatusInternalServerError)
		return true
	}
}

func TestRunSuiteGivesUpOnADeadServer(t *testing.T) {
	inst := instance(t, "tool-io-2")
	srv, asked := taskServer(t, 0, suiteProps, solveAll, refuse(int32(len(inst.Reference))))
	o := suiteOptions(t, srv.URL, "tool-io-2,tool-io")
	o.Trials, o.MaxConsecutiveEnv = 4, 3
	tp, err := RunSuite(context.Background(), o)
	var st *Stopped
	if !errors.As(err, &st) || tp == nil || !errors.Is(err, recorder.ErrAllStreamsFailed) {
		t.Fatalf("tape %v, err %v", tp != nil, err)
	}
	if st.Done != 4 || st.Total != 20 || len(tp.Evals) != 4 || tp.Summary.Eval.Suites[0].N != 1 || tp.Summary.Eval.Suites[0].Errors != 3 {
		t.Errorf("stopped %+v, %d episodes, row %+v", st, len(tp.Evals), tp.Summary.Eval.Suites[0])
	}
	if text := strings.Join(tp.Summary.Warnings, "\n"); !strings.Contains(text, "3 of 4 episodes ended because the server or the sandbox failed") || !strings.Contains(text, "stopped after 4 of 20 episodes: 3 env failures in a row") {
		t.Errorf("warnings:\n%s", text)
	}
	if n := asked.Load(); n != int32(len(inst.Reference))+3 {
		t.Errorf("%d requests", n)
	}

	dead, _ := taskServer(t, 0, suiteProps, solveAll, refuse(0))
	o.BaseURL = dead.URL
	if tp, err := RunSuite(context.Background(), o); tp != nil || !errors.Is(err, recorder.ErrAllStreamsFailed) || !strings.Contains(err.Error(), "out of memory") {
		t.Errorf("a server that answered nothing: tape %v err %v", tp != nil, err)
	}
}

// brokenEnv is a sandbox that opens and then runs nothing.
type brokenEnv struct{ run func(context.Context) error }

func (brokenEnv) Kind() string { return "broken" }
func (b brokenEnv) Run(ctx context.Context, _ RunSpec) (Result, error) {
	return Result{}, b.run(ctx)
}

func TestRunSuiteTellsABrokenSandboxFromADeadServer(t *testing.T) {
	srv, _ := taskServer(t, 0, suiteProps, func(string, int) bool { return false }, nil)
	o := suiteOptions(t, srv.URL, "tool-io-2")
	o.OpenEnv = func(context.Context, EnvConfig) (Env, string, error) {
		return brokenEnv{func(context.Context) error { return errors.New("no space left") }}, t.TempDir(), nil
	}
	if tp, err := RunSuite(context.Background(), o); tp != nil || !errors.Is(err, ErrSandboxFailed) || errors.Is(err, recorder.ErrAllStreamsFailed) || !strings.Contains(err.Error(), "no space left") {
		t.Errorf("tape %v err %v", tp != nil, err)
	}
}

func TestAStopKeepsTheFinishedEpisodes(t *testing.T) {
	inst := instance(t, "tool-io-2")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, _ := taskServer(t, 0, suiteProps, solveAll, func(n int32, _ http.ResponseWriter, r *http.Request) bool {
		if n <= int32(len(inst.Reference)) {
			return false
		}
		cancel()
		<-r.Context().Done()
		return true
	})
	o := suiteOptions(t, srv.URL, "tool-io-2")
	o.Trials = 3
	tp, err := RunSuite(ctx, o)
	var st *Stopped
	if !errors.As(err, &st) || !errors.Is(err, context.Canceled) || tp == nil || len(tp.Evals) != 1 || st.Done != 1 || st.Total != 3 {
		t.Fatalf("tape %v err %v", tp, err)
	}
	if !strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), "stopped after 1 of 3 episodes: interrupted") {
		t.Errorf("warnings %q", tp.Summary.Warnings)
	}
}

// A stop that arrives while the checker runs leaves an episode with no verdict.
// It is dropped, as one cut in a request is, and not kept as an env failure of
// a sandbox that did not fail.
func TestAStopDuringTheCheckerDropsTheEpisode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, _ := taskServer(t, 0, suiteProps, func(string, int) bool { return false }, nil)
	o := suiteOptions(t, srv.URL, "tool-io-2")
	cfg := &Config{BaseURL: srv.URL, Model: "m", WorkRoot: t.TempDir(), Env: brokenEnv{func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}}}
	res, err := cfg.RunBudgeted(ctx, RunOptions{Tasks: o.Tasks, Trials: 2})
	if !errors.Is(err, context.Canceled) || len(res.Records) != 0 || len(res.Skipped) != 2 {
		t.Errorf("records %+v skipped %d err %v", res.Records, len(res.Skipped), err)
	}
}

// The per-request limit ends an episode the way the wall cap does, long before
// the task's own wall.
func TestRequestTimeoutEndsTheEpisodeAsBudget(t *testing.T) {
	srv, asked := taskServer(t, 0, suiteProps, solveAll, func(_ int32, _ http.ResponseWriter, r *http.Request) bool {
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
		return true
	})
	o := suiteOptions(t, srv.URL, "tool-io-2")
	o.RequestTimeout = 80 * time.Millisecond
	tp, err := RunSuite(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	r := tp.Evals[0]
	if tp.Summary.Eval.Suites[0].Metrics[MetricRequestCap] != 0.08 {
		t.Errorf("the tape does not hold the limit: %v", tp.Summary.Eval.Suites[0].Metrics)
	}
	if r.Outcome != tape.OutcomeBudget || r.Error != "" || r.Elapsed > 10*time.Second || asked.Load() != 1 || tp.Summary.Eval.Suites[0].N != 1 {
		t.Errorf("outcome %q error %q after %s, %d requests", r.Outcome, r.Error, r.Elapsed, asked.Load())
	}
}

func TestSuiteThinkingWords(t *testing.T) {
	for _, tc := range []struct{ props, word, mode, warn, refuse string }{
		{`{"model_path":"/m/a.gguf","thinking_off":"neither"}`, "off", "", "", `thinking_off is "neither"`},
		{`{"model_path":"/m/a.gguf","thinking_off":"low_effort"}`, "off", "", "", `thinking_off is "low_effort"`},
		{`{"model_path":"/m/a.gguf","thinking_off":"both"}`, "off", "off", "", ""},
		{`{"model_path":"/m/a.gguf"}`, "off", "off", "does not say whether", ""},
		{`{"model_path":"/m/a.gguf","reasoning_effort_levels":["low","high"]}`, "max", "high", "highest listed level, high", ""},
		{`{"model_path":"/m/a.gguf","reasoning_effort_levels":["low","high"]}`, "medium", "", "", "low, high"},
	} {
		srv, _ := taskServer(t, 0, tc.props, solveAll, nil)
		o := suiteOptions(t, srv.URL, "tool-io-2")
		o.Thinking = tc.word
		tp, err := RunSuite(context.Background(), o)
		var word *ThinkingWordError
		if tc.refuse != "" {
			if tp != nil || !errors.As(err, &word) || !strings.Contains(err.Error(), tc.refuse) {
				t.Errorf("%s on %s: err %v, want a refusal naming %q", tc.word, tc.props, err, tc.refuse)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s on %s: %v", tc.word, tc.props, err)
			continue
		}
		if tp.Summary.Eval.Thinking != tc.mode || (tc.warn != "" && !strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), tc.warn)) {
			t.Errorf("%s on %s: mode %q warnings %q", tc.word, tc.props, tp.Summary.Eval.Thinking, tp.Summary.Warnings)
		}
	}
}

func TestSelectTakesATaskOnceAndTheSelectionHasAName(t *testing.T) {
	all, _ := Tasks()
	twice, err := Select(all, "fix-1,fix,fix-1")
	if err != nil {
		t.Fatal(err)
	}
	fix, _ := Select(all, "fix")
	if len(twice) != len(fix) || twice[0].ID != "fix-1" {
		t.Errorf("%d tasks, want the %d of the family, fix-1 first", len(twice), len(fix))
	}
	set, _ := SetSHA256()
	whole, _ := SelectionSHA256(all)
	a, _ := SelectionSHA256(twice)
	b, _ := SelectionSHA256(fix)
	one, _ := SelectionSHA256(fix[:1])
	if whole != set || a != b || a == set || one == a {
		t.Errorf("hashes: set %.8s whole %.8s twice %.8s fix %.8s one %.8s", set, whole, a, b, one)
	}
}

// --python names the interpreter the namespace sandboxes run as python3.
func TestPythonShimRunsTheNamedInterpreter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the namespace sandboxes are Linux's")
	}
	dir := filepath.Join(t.TempDir(), "it's here")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	py := filepath.Join(dir, "py")
	if err := os.WriteFile(py, []byte("#!/bin/sh\necho \"mine:$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := machine{goos: "linux", euid: 1000, lookPath: func(name string) (string, error) {
		if name == py {
			return py, nil
		}
		return "/bin/" + name, nil
	}, probe: func(context.Context, string, ...string) error { return nil }}
	env, err := openNamespace(context.Background(), m, py, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	shim := env.(*namespaceEnv).pythonDir
	out, err := exec.Command(filepath.Join(shim, "python3"), "-c", "a b").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "mine:-c a b" {
		t.Errorf("the shim printed %q, %v", out, err)
	}
	if left, _ := filepath.Glob(filepath.Join(shim, "new-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	plain, err := openNamespace(context.Background(), m, "python3", t.TempDir())
	if err != nil || plain.(*namespaceEnv).pythonDir != "" {
		t.Errorf("python3 is the PATH's own: %+v %v", plain, err)
	}
	if _, err := openNamespace(context.Background(), machine{goos: "linux", lookPath: func(n string) (string, error) {
		if n == "nopy" {
			return "", errors.New("absent")
		}
		return "/bin/" + n, nil
	}}, "nopy", t.TempDir()); err == nil || !strings.Contains(err.Error(), "no nopy on the PATH") {
		t.Errorf("an interpreter that is not there: %v", err)
	}
}
