//go:build !windows

package main

import (
	"bytes"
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
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/agent"
	"github.com/midagedev/toktape/internal/card"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/tape"
)

// fakeEnv is a sandbox that runs nothing: every script is a failed one. The
// episodes below end on the server's replies, and the checker that follows each
// is a script this environment fails, which is all a stop test needs from it.
type fakeEnv struct{}

func (fakeEnv) Kind() string { return "fake" }

func (fakeEnv) Run(context.Context, agent.RunSpec) (agent.Result, error) {
	return agent.Result{ExitCode: 1}, nil
}

// TestMain lets the test binary stand in for the command: the signal tests
// below run it as a child process and signal that, because the exit path
// (tape, line, code) is main's own. The child opens the fake environment, so
// the test needs no container tool and no namespaces.
func TestMain(m *testing.M) {
	if os.Getenv("AGENTSMOKE_AS_MAIN") == "1" {
		openEnv = func(_ context.Context, cfg agent.EnvConfig) (agent.Env, string, error) {
			return fakeEnv{}, cfg.WorkRoot, nil
		}
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// reply is a final answer with no tool call: the episode ends on it.
func reply(w http.ResponseWriter) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "done"}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
	})
}

// TestSIGTERMKeepsTheFinishedEpisodes (evalsig, 2026-12-06): a run stopped by
// SIGTERM after k episodes wrote nothing before, and every finished episode,
// which can be hours of model time, was lost. Now the tape holds exactly the k
// finished episodes, says it is partial, one line names the signal, the
// episodes and the file, and the exit code is 6.
func TestSIGTERMKeepsTheFinishedEpisodes(t *testing.T) {
	signalKeepsTheFinishedEpisodes(t, syscall.SIGTERM, "SIGTERM")
}

// TestSIGHUPKeepsTheFinishedEpisodes (recsig, 2026-12-06): the smoke runs for
// hours over ssh, and a dropped connection hangs the process up. It is a stop
// like SIGTERM: red with Hangup out of Watch's options, where the child dies by
// the signal and writes nothing.
func TestSIGHUPKeepsTheFinishedEpisodes(t *testing.T) {
	signalKeepsTheFinishedEpisodes(t, syscall.SIGHUP, "SIGHUP")
}

func signalKeepsTheFinishedEpisodes(t *testing.T, sig syscall.Signal, name string) {
	const k = 2
	tasks := []string{"tool-io-1", "tool-io-2", "tool-io-3", "tool-io-4"}
	var proc atomic.Pointer[os.Process]
	var asked atomic.Int32
	var cancelled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // a Go server sees a gone client only after the body is read
		switch i := asked.Add(1); {
		case i <= k:
			reply(w)
		case i == k+1:
			// the episode in flight: signal the child, then hang until it goes away
			if err := proc.Load().Signal(sig); err != nil {
				t.Error(err)
			}
			select {
			case <-r.Context().Done():
				cancelled.Store(true)
			case <-time.After(5 * time.Second):
			}
		default:
			reply(w)
		}
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "a"+tape.Ext)
	// An explicit cap: these servers answer every path as a chat request and
	// count them, and the default cap reads /props first (autocap_test.go).
	cmd := exec.Command(os.Args[0], "--base-url", srv.URL, "--model", "m", "--out", path, "--max-tokens", "4096",
		"--tasks", strings.Join(tasks, ","), "--work-root", t.TempDir())
	cmd.Env = append(os.Environ(), "AGENTSMOKE_AS_MAIN=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	proc.Store(cmd.Process)
	kill := time.AfterFunc(60*time.Second, func() { _ = cmd.Process.Kill() })
	err := cmd.Wait()
	kill.Stop()

	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != interrupt.ExitCode || ee.ExitCode() != 6 {
		t.Fatalf("the child ended with %v, want exit 6\nstderr:\n%s", err, stderr.String())
	}
	tp, err := tape.Read(path)
	if err != nil {
		t.Fatalf("no tape after the signal: %v\nstderr:\n%s", err, stderr.String())
	}
	if len(tp.Evals) != k {
		t.Fatalf("the tape holds %d episodes, want exactly the %d finished\nstdout:\n%s", len(tp.Evals), k, stdout.String())
	}
	for i, r := range tp.Evals {
		if r.ItemID != tasks[i] {
			t.Errorf("episode %d is %q, want %q", i, r.ItemID, tasks[i])
		}
	}
	marker := fmt.Sprintf("stopped after %d of %d episodes: interrupted by %s", k, len(tasks), name)
	if len(tp.Summary.Warnings) != 1 || tp.Summary.Warnings[0] != marker {
		t.Errorf("warnings %q, want [%q]", tp.Summary.Warnings, marker)
	}
	if !card.Interrupted(&tp.Summary) {
		t.Errorf("the card does not read the marker %q as a stop", tp.Summary.Warnings)
	}
	var lines []string
	for _, l := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(l, "agentsmoke:") {
			lines = append(lines, l)
		}
	}
	want := fmt.Sprintf("agentsmoke: interrupted by %s after %d of %d episodes; partial tape %s", name, k, len(tasks), path)
	if len(lines) != 1 || lines[0] != want {
		t.Errorf("the stop line(s) %q, want one: %q", lines, want)
	}
	if got := asked.Load(); got != k+1 {
		t.Errorf("%d requests reached the server, want %d (the finished and the one in flight)", got, k+1)
	}
	if !cancelled.Load() {
		t.Error("the request in flight was not cancelled")
	}
}

// TestBrokenStdoutKeepsTheFinishedEpisodes (recgap2, 2026-12-06): the smoke
// prints a line per episode to stdout while it runs, and a dropped ssh with no
// pty is not a SIGHUP, it is a stdout that lost its reader. The first line
// written after it killed the process with the signal, the finished episodes
// unwritten (main printed with fmt.Printf, through no handler). Now a failed
// write is the same stop as a signal: the tape holds the episodes finished,
// says it is partial, one line names SIGPIPE, the episodes and the file, and
// the exit code is 6.
//
// The reader goes away while episode k+1 is in flight, and that episode is
// answered, so its line is the first write that fails; the tape then holds k+1
// episodes. FAIL-first: with the child printing to the raw os.Stdout again (no
// WatchPipe), the child ends by SIGPIPE and the tape is missing.
func TestBrokenStdoutKeepsTheFinishedEpisodes(t *testing.T) {
	const k = 2
	tasks := []string{"tool-io-1", "tool-io-2", "tool-io-3", "tool-io-4"}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // a Go server sees a gone client only after the body is read
		if asked.Add(1) == k+1 {
			_ = outR.Close() // the session drops with episode k+1 in flight
		}
		reply(w)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "a"+tape.Ext)
	// An explicit cap: these servers answer every path as a chat request and
	// count them, and the default cap reads /props first (autocap_test.go).
	cmd := exec.Command(os.Args[0], "--base-url", srv.URL, "--model", "m", "--out", path, "--max-tokens", "4096",
		"--tasks", strings.Join(tasks, ","), "--work-root", t.TempDir())
	cmd.Env = append(os.Environ(), "AGENTSMOKE_AS_MAIN=1")
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = outW, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = outW.Close() // the child holds the write end now; the test must not
	kill := time.AfterFunc(60*time.Second, func() { _ = cmd.Process.Kill() })
	err = cmd.Wait()
	kill.Stop()

	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != interrupt.ExitCode || ee.ExitCode() != 6 {
		t.Fatalf("the child ended with %v, want exit 6 (a signal status means the broken pipe killed it)\nstderr:\n%s", err, stderr.String())
	}
	tp, err := tape.Read(path)
	if err != nil {
		t.Fatalf("no tape after the broken pipe: %v\nstderr:\n%s", err, stderr.String())
	}
	if len(tp.Evals) != k+1 {
		t.Fatalf("the tape holds %d episodes, want the %d finished (the one in flight was answered)", len(tp.Evals), k+1)
	}
	for i, r := range tp.Evals {
		if r.ItemID != tasks[i] {
			t.Errorf("episode %d is %q, want %q", i, r.ItemID, tasks[i])
		}
	}
	marker := fmt.Sprintf("stopped after %d of %d episodes: interrupted by SIGPIPE", k+1, len(tasks))
	if len(tp.Summary.Warnings) != 1 || tp.Summary.Warnings[0] != marker {
		t.Errorf("warnings %q, want [%q]", tp.Summary.Warnings, marker)
	}
	if !card.Interrupted(&tp.Summary) {
		t.Errorf("the card does not read the marker %q as a stop", tp.Summary.Warnings)
	}
	var lines []string
	for _, l := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(l, "agentsmoke:") {
			lines = append(lines, l)
		}
	}
	want := fmt.Sprintf("agentsmoke: interrupted by SIGPIPE after %d of %d episodes; partial tape %s", k+1, len(tasks), path)
	if len(lines) != 1 || lines[0] != want {
		t.Errorf("the stop line(s) %q, want one: %q", lines, want)
	}
	if got := asked.Load(); got != k+1 {
		t.Errorf("%d requests reached the server, want %d (no episode is started after the stop)", got, k+1)
	}
}
