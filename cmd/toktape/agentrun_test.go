package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/midagedev/toktape/internal/agent"
	"github.com/midagedev/toktape/internal/tape"
)

// agentProps is a server with room for the suite's prompts and a template that
// lists its levels.
const agentProps = `{"model_path":"/m/stub-Q4_K_M.gguf","reasoning_effort_levels":["low","high"],"default_generation_settings":{"n_ctx":65536}}`

// agentServer is a server whose model solves the tasks solve says yes to, by
// their reference solutions, and calls done at once on the others. before may
// answer a chat request first (true).
func agentServer(t *testing.T, props string, solve func(id string) bool, before func(n int32, w http.ResponseWriter, r *http.Request) bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	all, err := agent.Tasks()
	if err != nil {
		t.Fatal(err)
	}
	byPrompt := map[string]*agent.Instance{}
	for _, tk := range all {
		inst, err := tk.Instantiate(0)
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
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		turn := 0
		for _, m := range body.Messages {
			if m.Role == "assistant" {
				turn++
			}
		}
		inst := byPrompt[body.Messages[1].Content]
		if inst == nil {
			http.Error(w, "unknown task", http.StatusBadRequest)
			return
		}
		tool, args := agent.ToolDone, map[string]string{"summary": "x"}
		if solve(inst.Task.ID) {
			tool, args = inst.Reference[turn].Tool, inst.Reference[turn].Args
		}
		arg, _ := json.Marshal(args)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "content": "",
				"tool_calls": []any{map[string]any{"id": "c", "type": "function", "function": map[string]any{"name": tool, "arguments": string(arg)}}}}}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, asked
}

func solvesAll(string) bool { return true }

// agentOnHost runs the suite's scripts on the host: the only commands that go
// through it are the reference solutions this repository wrote.
func agentOnHost(t *testing.T) {
	t.Helper()
	hermetic(t)
	if _, err := osexec.LookPath("python3"); err != nil {
		t.Skip("no python3 on the PATH: the checkers did not run")
	}
	prev := agentOpenEnv
	agentOpenEnv = func(context.Context, agent.EnvConfig) (agent.Env, string, error) {
		return agent.UnsandboxedEnv(), t.TempDir(), nil
	}
	t.Cleanup(func() { agentOpenEnv = prev })
}

// callAgent runs the verb's own function.
func callAgent(ctx context.Context, args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = runAgent(ctx, &cli{stdout: &out, stderr: &errOut}, args)
	return code, out.String(), errOut.String()
}

func TestAgentRunSavesATape(t *testing.T) {
	agentOnHost(t)
	srv, _ := agentServer(t, agentProps, func(id string) bool { return id == "tool-io-2" }, nil)
	out := t.TempDir()
	code, stdout, stderr := callAgent(context.Background(), "--url", srv.URL, "--tasks", "tool-io-2,fix-1", "--trials", "2", "--thinking", "max",
		"--out", out, "--tag", "q4", "--note", "first", "--host-label", "bench")
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	tp, path := firstTape(t, out)
	s := tp.Summary
	if len(tp.Evals) != 4 || s.Eval.Suites[0].Correct != 2 || s.Eval.Suites[0].N != 4 || s.Eval.Suites[0].Agent.Trials != 2 {
		t.Errorf("%d episodes, row %+v", len(tp.Evals), s.Eval.Suites[0])
	}
	if s.Tag != "q4" || s.Note != "first" || s.Host.Hostname != "bench" || s.Eval.Thinking != "high" || s.Eval.MaxTokens >= 65536 || s.Eval.MaxTokens < 30000 {
		t.Errorf("summary %+v eval %+v", s, s.Eval)
	}
	if !strings.Contains(stdout, filepath.Base(path)) {
		t.Errorf("stdout does not name the tape:\n%s", stdout)
	}
	for _, want := range []string{"max_tokens auto", "agent 1/4 solved=1 env=0  tool-io-2 trial=0 pass turns=2 calls=2", "agent 4/4 solved=2"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
}

// Every outcome has the exit code of `toktape --help`'s table, and none of
// these leaves a tape.
func TestAgentFailuresKeepTheExitTable(t *testing.T) {
	agentOnHost(t)
	up, asked := agentServer(t, agentProps, solvesAll, nil)
	fails, _ := agentServer(t, agentProps, solvesAll, func(_ int32, w http.ResponseWriter, _ *http.Request) bool {
		http.Error(w, "out of memory", http.StatusInternalServerError)
		return true
	})
	small, _ := agentServer(t, `{"model_path":"/m/a.gguf","default_generation_settings":{"n_ctx":8192}}`, solvesAll, nil)
	noOff, _ := agentServer(t, `{"model_path":"/m/a.gguf","thinking_off":"neither"}`, solvesAll, nil)
	dead := httptest.NewServer(nil)
	dead.Close()
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	bare := func(context.Context, agent.EnvConfig) (agent.Env, string, error) {
		return nil, "", fmt.Errorf("%w: no docker", agent.ErrNoSandbox)
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		open func(context.Context, agent.EnvConfig) (agent.Env, string, error)
		code int
		want string
		args []string
	}{
		{name: "unreachable", code: 2, want: "check the host and port of --url", args: []string{"--url", dead.URL}},
		{name: "answers nothing", code: 3, want: "out of memory", args: []string{"--url", fails.URL}},
		{name: "no sandbox", code: 4, want: "never run without a sandbox", open: bare, args: []string{"--url", up.URL}},
		{name: "stopped", code: 6, want: "no tape written", ctx: stopped, args: []string{"--url", up.URL}},
		{name: "budget", code: 1, want: "raise it, or leave it out", args: []string{"--url", up.URL, "--budget", "1ns"}},
		{name: "level", code: 1, want: "low, high", args: []string{"--url", up.URL, "--thinking", "medium"}},
		{name: "off", code: 1, want: `thinking_off is "neither"`, args: []string{"--url", noOff.URL, "--thinking", "off"}},
		{name: "context", code: 1, want: "context of 8192 tokens is too small", args: []string{"--url", small.URL}},
		{name: "tasks", code: 1, want: "toktape agent --list prints the ids", args: []string{"--tasks", "nosuch"}},
		{name: "no tasks", code: 1, want: "names no task", args: []string{"--tasks", " "}},
		{name: "trials", code: 1, want: "--trials 0", args: []string{"--trials", "0"}},
		{name: "seed", code: 1, want: "--seed -1", args: []string{"--seed", "-1"}},
		{name: "max tokens", code: 1, want: "--max-tokens", args: []string{"--max-tokens", "none"}},
		{name: "budget sign", code: 1, want: "--budget -1s", args: []string{"--budget", "-1s"}},
		{name: "request timeout", code: 1, want: "--request-timeout", args: []string{"--request-timeout", "0"}},
		{name: "sandbox", code: 1, want: "--sandbox", args: []string{"--sandbox", "none"}},
		{name: "thinking word", code: 1, want: "--thinking", args: []string{"--thinking", "a b"}},
		{name: "stray argument", code: 1, want: "compared with --table", args: []string{"a.toktape"}},
		{name: "list with a run flag", code: 1, want: "--trials has no meaning with --list", args: []string{"--list", "--trials", "2"}},
		{name: "table with a run flag", code: 1, want: "--url has no meaning with --table", args: []string{"--table", "--url", "x", "a", "b"}},
		{name: "unknown flag", code: 1, want: "nosuch", args: []string{"--nosuch"}},
	} {
		if tc.ctx == nil {
			tc.ctx = context.Background()
		}
		prev := agentOpenEnv
		if tc.open != nil {
			agentOpenEnv = tc.open
		}
		out := t.TempDir()
		args := append([]string{}, tc.args...)
		if tc.name != "list with a run flag" && tc.name != "table with a run flag" {
			args = append(args, "--out", out)
			if tc.name != "tasks" && tc.name != "no tasks" {
				args = append(args, "--tasks", "tool-io-2")
			}
		}
		before := asked.Load()
		code, _, stderr := callAgent(tc.ctx, args...)
		agentOpenEnv = prev
		if code != tc.code || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s: exit %d, want %d naming %q\n%s", tc.name, code, tc.code, tc.want, stderr)
		}
		if left, _ := os.ReadDir(out); len(left) != 0 {
			t.Errorf("%s left %v", tc.name, left)
		}
		if asked.Load() != before {
			t.Errorf("%s: %d chat requests went out", tc.name, asked.Load()-before)
		}
	}
}

// A server that dies in the middle ends the run with the streams code, and the
// episodes before it are kept.
func TestAgentKeepsTheEpisodesBeforeAServerDied(t *testing.T) {
	agentOnHost(t)
	srv, _ := agentServer(t, agentProps, func(string) bool { return false }, func(n int32, w http.ResponseWriter, _ *http.Request) bool {
		if n <= 1 {
			return false
		}
		http.Error(w, "gone", http.StatusInternalServerError)
		return true
	})
	out := t.TempDir()
	code, _, stderr := callAgent(context.Background(), "--url", srv.URL, "--tasks", "tool-io,fix", "--out", out)
	if code != exitStreams || !strings.Contains(stderr, "stopped after 6 of 10 episodes: 5 env failures in a row") || !strings.Contains(stderr, "partial tape") {
		t.Errorf("exit %d\n%s", code, stderr)
	}
	if tp, _ := firstTape(t, out); len(tp.Evals) != 6 || tp.Summary.Eval.Suites[0].N != 1 {
		t.Errorf("%d episodes", len(tp.Evals))
	}
}

func TestAgentListNeedsNoServer(t *testing.T) {
	code, stdout, _ := callAgent(context.Background(), "--list")
	all, _ := agent.Tasks()
	for _, tk := range all {
		if !strings.Contains(stdout, tk.ID+" ") {
			t.Errorf("the list lacks %s", tk.ID)
		}
	}
	if code != exitOK || !strings.Contains(stdout, fmt.Sprintf("%d tasks, task set revision %s", len(all), agent.TaskRevision)) {
		t.Errorf("exit %d\n%s", code, stdout)
	}
	if _, one, _ := callAgent(context.Background(), "--list", "--tasks", "fix-1"); strings.Contains(one, "fix-2") || !strings.Contains(one, "fix-1 ") {
		t.Errorf("--tasks does not narrow the list:\n%s", one)
	}
}

// agentTape writes an agent tape by running the suite against a stub.
func agentTape(t *testing.T, solve func(string) bool, args ...string) string {
	t.Helper()
	srv, _ := agentServer(t, agentProps, solve, nil)
	out := t.TempDir()
	if code, _, stderr := callAgent(context.Background(), append([]string{"--url", srv.URL, "--out", out, "--tasks", "tool-io-1,tool-io-2,fix-1"}, args...)...); code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	_, path := firstTape(t, out)
	return path
}

func TestAgentTableComparesTapes(t *testing.T) {
	agentOnHost(t)
	base := agentTape(t, solvesAll, "--tag", "q8")
	other := agentTape(t, func(id string) bool { return id == "fix-1" }, "--tag", "q4")
	code, stdout, stderr := callAgent(context.Background(), "--table", base, other)
	for _, want := range []string{
		"q8 is the baseline", "majority of its trials",
		"| q8 | 3/3 | 100.0 % | [43.9, 100.0] | baseline | | | |",
		"| q4 | 1/3 | 33.3 % | [6.1, 79.2] | -66.7 | 2 | 0 | 0.500 |",
		"only q8 solved, against q4: tool-io-1, tool-io-2",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the table lacks %q:\n%s%s", want, stdout, stderr)
		}
	}
	if code != exitOK {
		t.Errorf("exit %d", code)
	}

	if code, stdout, _ := callAgent(context.Background(), "--table", base, base); code != exitOK || strings.Count(stdout, "| q8 ("+filepath.Base(base)+") |") != 2 {
		t.Errorf("two tapes of one tag are told apart by file: exit %d\n%s", code, stdout)
	}
	high := agentTape(t, solvesAll, "--thinking", "high", "--tag", "high")
	narrow := agentTape(t, solvesAll, "--tasks", "fix-1", "--tag", "narrow")
	evalTape := filepath.Join(t.TempDir(), "e"+tape.Ext)
	if err := tape.Write(evalTape, &tape.Tape{Schema: tape.SchemaVersion, Summary: tape.RunSummary{ID: "e", Mode: tape.ModeEval, Eval: &tape.EvalSummary{}}}); err != nil {
		t.Fatal(err)
	}
	for want, files := range map[string][]string{
		"high does not compare with the baseline q8: the thinking modes differ (high, baseline default)": {base, high},
		"narrow does not compare with the baseline q8: the task sets differ":                             {base, narrow},
		"holds no agent episodes": {base, evalTape},
		"got 1":                   {base},
	} {
		if code, stdout, stderr := callAgent(context.Background(), append([]string{"--table"}, files...)...); code != exitUsage || stdout != "" || !strings.Contains(stderr, want) {
			t.Errorf("want exit 1 with %q, got %d\n%s%s", want, code, stdout, stderr)
		}
	}
}

// The verb keeps its finished episodes, so a dropped session and a broken
// stderr stop it as they stop eval, and a second signal ends it at once.
func TestAgentStopsLikeEval(t *testing.T) {
	pipes, screen := pipeWatch("agent")
	if !sessionStops("agent") || !pipes || screen || !secondSignalExits("agent", nil, io.Discard) {
		t.Errorf("sessionStops %v, pipes %v, screen %v, second signal %v", sessionStops("agent"), pipes, screen, secondSignalExits("agent", nil, io.Discard))
	}
}
