//go:build !windows

package main

import (
	"errors"
	"io"
	"os"
	osexec "os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/gpu"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/recorder"
)

// TestMain lets the test binary stand in for the command: the broken pipe test
// below runs it as a child process, because a dead stdout is a fact about the
// process's own file descriptors and the in-process tests share the test
// binary's.
//
// The child is as hermetic as hermetic(t) makes a test: the collectors read an
// empty root and no GPU, so the record verb touches nothing of this machine.
func TestMain(m *testing.M) {
	if os.Getenv("TOKTAPE_AS_MAIN") == "1" {
		root := os.Getenv("TOKTAPE_FSROOT")
		pinCollectors = func(o recorder.Options) recorder.Options {
			o.FSRoot = root
			o.GPU = gpu.Null{}
			return o
		}
		main()
		os.Exit(0) // main exits with Run's code; this line is only for the compiler
	}
	os.Exit(m.Run())
}

// childCommand is the real main as a child process, recording from srv into
// out: the test binary re-run through TestMain, with the collectors pinned to
// an empty root and a home of its own.
func childCommand(t *testing.T, srv *stopServer, out string, args ...string) *osexec.Cmd {
	t.Helper()
	// A test run under nohup has SIGHUP ignored, and an ignored signal is
	// inherited across exec: the child would start ignoring it, and Watch
	// rightly leaves a hangup alone then (nohup's contract), so the stop test
	// would read as a missing handler. A caught signal is reset to its default
	// by exec, so holding a handler here gives the child the default.
	survivingSignals(t)
	cmd := osexec.Command(os.Args[0], append([]string{"--url", srv.URL, "--out", out}, args...)...)
	cmd.Env = append(os.Environ(), "TOKTAPE_AS_MAIN=1", "TOKTAPE_FSROOT="+t.TempDir(), "HOME="+t.TempDir())
	return cmd
}

// A recording whose stdout or stderr pipe breaks keeps its streams (recgap,
// 2026-12-06). An ssh session started with no pty has pipes where a terminal
// would be; when it drops, the next progress line fails with EPIPE, and a Go
// program that has not asked for SIGPIPE dies of it on a write to fd 1 or 2:
// no tape, no exit code, a signal status. The run is now stopped like any other
// stop: the tape holds the tokens that arrived, marked cut, with the warning
// naming SIGPIPE, and the exit code is 6.
//
// The child runs the real main with its stdio on pipes the test holds the read
// ends of, and the server (no signal; it tells the test when every stream has
// delivered its tokens) lets the test close those ends in the middle of the
// stream. The progress line is once a second, so the first write after the
// close is within a second of it.
func TestRecordBrokenPipeKeepsTheStreams(t *testing.T) {
	for _, tc := range []struct {
		name     string
		breakOut bool // stdout's read end goes too (an ssh drop takes both)
	}{
		{"stderr", false},
		{"stdout and stderr", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newStopServer(t, 8, 0, 1)
			out := t.TempDir()

			cmd := childCommand(t, srv, out)
			errR, errW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = errW
			var outR, outW *os.File
			if tc.breakOut {
				if outR, outW, err = os.Pipe(); err != nil {
					t.Fatal(err)
				}
				cmd.Stdout = outW
			} else {
				cmd.Stdout = io.Discard // exec gives the child a pipe of its own and drains it
			}
			var seen syncBuffer
			go func() { _, _ = io.Copy(&seen, errR) }() // what the child said before the pipe went

			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// The child holds the write ends now; the test must not, or the
			// pipe would have a writer and no reader error would ever come
			// from a closed read end alone.
			_ = errW.Close()
			if outW != nil {
				_ = outW.Close()
			}
			kill := time.AfterFunc(60*time.Second, func() { _ = cmd.Process.Kill() })
			defer kill.Stop()

			select {
			case <-srv.delivered:
			case <-time.After(30 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("the streams never delivered their tokens\nstderr:\n%s", seen.String())
			}
			// The session drops.
			_ = errR.Close()
			if outR != nil {
				_ = outR.Close()
			}
			waitErr := cmd.Wait()

			var ee *osexec.ExitError
			if !errors.As(waitErr, &ee) || ee.ExitCode() != interrupt.ExitCode || ee.ExitCode() != 6 {
				t.Fatalf("the child ended with %v, want exit 6 (a signal status means the broken pipe killed it)\nstderr before the drop:\n%s", waitErr, seen.String())
			}
			tp, _ := firstTape(t, out)
			if len(tp.Requests) != 1 {
				t.Fatalf("the tape holds %d streams, want 1", len(tp.Requests))
			}
			if r := tp.Requests[0]; len(r.Tokens) != 8 || !r.Prompt.Cut || r.Error != "" || r.Prompt.FinishReason != "" {
				t.Errorf("stream: %d tokens, cut %v, error %q, finish %q; want the 8 that arrived, marked cut, no error, no finish word",
					len(r.Tokens), r.Prompt.Cut, r.Error, r.Prompt.FinishReason)
			}
			marker := "stopped after 8 tokens on 1 stream: interrupted by SIGPIPE"
			if !hasWarning(tp, marker) {
				t.Errorf("the tape's warnings %q lack %q", tp.Summary.Warnings, marker)
			}
			if got := srv.gone.Load(); got != 1 {
				t.Errorf("%d of 1 requests saw their client leave", got)
			}
		})
	}
}

// --tui with stdout on a pipe is a plain run (record.go falls back to progress
// lines), and a dropped ssh must stop it with its partial tape (recgap,
// 2026-12-06). The stop was decided from the arguments, so a run that asked for
// the screen and got lines was taken for a screen: SIGHUP killed the child with
// no tape. The child runs the real main with stdout and stderr on pipes
// (neither is a terminal) and the test sends it SIGHUP once its stream has
// delivered the tokens.
func TestRecordTUIOnAPipeStopsOnSIGHUP(t *testing.T) {
	srv := newStopServer(t, 8, 0, 1)
	out := t.TempDir()
	cmd := childCommand(t, srv, out, "--tui")
	var stdout, stderr syncBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr // not *os.File: exec gives the child pipes
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill := time.AfterFunc(60*time.Second, func() { _ = cmd.Process.Kill() })
	defer kill.Stop()
	select {
	case <-srv.delivered:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("the stream never delivered its tokens\nstderr:\n%s", stderr.String())
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitErr := cmd.Wait()

	var ee *osexec.ExitError
	if !errors.As(waitErr, &ee) || ee.ExitCode() != 6 {
		t.Fatalf("the child ended with %v, want exit 6 (a signal status means SIGHUP killed it)\nstderr:\n%s", waitErr, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--tui needs a terminal on stdout; using progress lines instead") {
		t.Errorf("the run did not fall back to plain lines:\n%s", stderr.String())
	}
	tp, _ := firstTape(t, out)
	if len(tp.Requests) != 1 || len(tp.Requests[0].Tokens) != 8 || !tp.Requests[0].Prompt.Cut {
		t.Fatalf("the tape holds %d streams; want 1 with the 8 tokens, cut", len(tp.Requests))
	}
	if marker := "stopped after 8 tokens on 1 stream: interrupted by SIGHUP"; !hasWarning(tp, marker) {
		t.Errorf("warnings %q lack %q", tp.Summary.Warnings, marker)
	}
}
