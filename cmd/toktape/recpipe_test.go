//go:build !windows

package main

import (
	"context"
	"errors"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/gpu"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/tape"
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
		if os.Getenv("TOKTAPE_CHAT_ON_PIPES") == "1" {
			// chat refuses a stdout that is not a terminal, and a child with its
			// stdio on pipes the test holds is the only way to break one.
			chatNeedsTerminal = false
			// and bubbletea given no input opens /dev/tty, which a child with
			// no terminal does not have: the keys come on stdin.
			tuiInput = os.Stdin
		}
		if os.Getenv("TOKTAPE_TUI_KEYS_ON_STDIN") == "1" {
			// the recording's live screen reads its keys from stdin, a pipe the
			// test holds and never types into: a child with no terminal has no
			// /dev/tty to open.
			tuiInput = os.Stdin
		}
		if os.Getenv("TOKTAPE_CHAT_NO_KEYS") == "1" {
			// the stdout check is passed the same way, and tuiInput is left
			// nil: the child asks the real question about its keys, which a
			// process in a session of its own with no terminal answers no.
			chatNeedsTerminal = false
		}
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

// A recording on the live screen keeps its streams when the terminal hangs up
// (recgap5, 2026-12-06). --tui was left out of SIGHUP on the reasoning that its
// terminal is the thing that went away; what that cost was the tape: a dropped
// ssh killed the process with the streams unsaved, as it did chat's session
// until recgap4. Now the hangup is a stop like the others: the screen closes,
// the streams are kept as cut, one line names the signal and the tape, exit 6.
//
// The child runs the real main with stdout on the null device — a character
// device, which is all record's screen check asks (isTTY) — and its keys on a
// stdin pipe the test holds and never types into; the test sends SIGHUP once
// the stream has delivered its tokens. The run must be on the screen, not the
// plain fallback (the fallback says so on stderr).
//
// FAIL-first: with record's screen out of sessionStops (Watch without Hangup)
// the child dies of SIGHUP: a signal status, no tape.
func TestRecordTUIHangupKeepsTheStreams(t *testing.T) {
	srv := newStopServer(t, 8, 0, 1)
	out := t.TempDir()
	cmd := childCommand(t, srv, out, "--tui")
	cmd.Env = append(cmd.Env, "TOKTAPE_TUI_KEYS_ON_STDIN=1")
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = null.Close() })
	if !isTTY(null) {
		t.Skip("this platform's null device is not a character device")
	}
	keysR, keysW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = keysW.Close() })
	var stderr syncBuffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = keysR, null, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = keysR.Close() // the child holds its end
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

	if code := exitOf(t, waitErr); code != 6 {
		t.Fatalf("the child ended with %v, want exit 6 (a signal status means SIGHUP killed it)\nstderr:\n%s", waitErr, stderr.String())
	}
	if strings.Contains(stderr.String(), "using progress lines instead") {
		t.Fatalf("the run fell back to plain lines, so the screen was not what stopped:\n%s", stderr.String())
	}
	tp, path := firstTape(t, out)
	if len(tp.Requests) != 1 || len(tp.Requests[0].Tokens) != 8 || !tp.Requests[0].Prompt.Cut {
		t.Fatalf("the tape holds %d streams; want 1 with the 8 tokens, cut", len(tp.Requests))
	}
	if marker := "stopped after 8 tokens on 1 stream: interrupted by SIGHUP"; !hasWarning(tp, marker) {
		t.Errorf("warnings %q lack %q", tp.Summary.Warnings, marker)
	}
	if lines := stopLine(stderr.String()); len(lines) != 1 ||
		!strings.HasPrefix(lines[0], "toktape: interrupted by SIGHUP after 8 tokens on 1 stream; partial tape ") ||
		!strings.HasSuffix(lines[0], filepath.Base(path)) {
		t.Errorf("stop lines %q, want one naming SIGHUP and the tape\nstderr:\n%s", lines, stderr.String())
	}
	if strings.Contains(stderr.String(), "tui:") {
		t.Errorf("the screen's teardown was reported as an error:\n%s", stderr.String())
	}
}

// The terminal a hangup closed cannot show the card, and that is the stop's
// news, not a second line (recgap5, 2026-12-06): recordTUI's card goes to the
// scrollback after the screen has left, and a write to a hung-up pty fails with
// EIO, which outputLost would report as "writing the result to stdout" — and,
// reached first, as exit 1 in place of the stop's 6. In process, with a stdout
// that fails with EIO once the screen has left and a stop whose cause is SIGHUP.
//
// FAIL-first: with stopExplains not asked (every failed card write reported)
// the stderr holds the outputLost line as well as the stop's.
func TestRecordTUIHangupWithTheTerminalGoneSaysOneLine(t *testing.T) {
	hermetic(t)
	survivingSignals(t)
	srv := newStopServer(t, 8, 0, 1)
	out := t.TempDir()
	keys, typist := io.Pipe()
	prev := tuiInput
	tuiInput = keys
	t.Cleanup(func() { tuiInput = prev; _ = typist.Close() })

	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	go func() {
		<-srv.delivered
		stop(&interrupt.Signal{Sig: syscall.SIGHUP})
	}()
	stdout, stderr := &brokenAfter{err: syscall.EIO}, &syncBuffer{}
	opts := pinCollectors(recorder.Options{BaseURL: srv.URL, Version: version})
	done := make(chan int, 1)
	go func() {
		done <- recordTUI(ctx, &cli{stdout: stdout, stderr: stderr}, opts, recordConfig{outDir: out, card: true})
	}()
	select {
	case code := <-done:
		if code != 6 {
			t.Fatalf("exit %d, want 6\nstderr:\n%s", code, stderr.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the screen did not close on the hangup")
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(stderr.String()), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	want := "toktape: interrupted by SIGHUP after 8 tokens on 1 stream; partial tape "
	if len(lines) != 1 || !strings.HasPrefix(lines[0], want) {
		t.Errorf("stderr lines %q, want exactly one, starting %q", lines, want)
	}
	tp, _ := firstTape(t, out)
	if len(tp.Requests) != 1 || len(tp.Requests[0].Tokens) != 8 || !tp.Requests[0].Prompt.Cut {
		t.Errorf("the tape holds %d streams; want 1 with the 8 tokens, cut", len(tp.Requests))
	}
}

// brokenStdoutLines are the stderr lines that say the result did not get out.
func brokenStdoutLines(stderr string) []string {
	var lines []string
	for _, l := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(l, "toktape: stdout closed") {
			lines = append(lines, l)
		}
	}
	return lines
}

// exitOf is the child's exit code, -1 when a signal killed it.
func exitOf(t *testing.T, waitErr error) int {
	t.Helper()
	if waitErr == nil {
		return 0
	}
	var ee *osexec.ExitError
	if !errors.As(waitErr, &ee) {
		t.Fatalf("the child did not run to an exit: %v", waitErr)
	}
	return ee.ExitCode()
}

// A run whose stdout pipe is closed while it runs (recgap2, 2026-12-06). stdout
// has no mid-run writes in a record or an eval: the card, the JSON object and
// the table are written once, when the run is over. So the run goes on to its
// end whole, with its tape saved, and the failure is the final write's. Before,
// writeCard dropped the result of that write: with SIGPIPE notified (watchPipes
// does it for the stderr stream) the child ended with exit 0 and a result nobody
// received, where before the handler it died of the signal. Now the one stderr
// line says so and the exit is 6, the code the same pipe breaking mid-run gives.
//
// This is the stdout-alone case TestRecordBrokenPipeKeepsTheStreams cannot make
// red: its stderr meets EPIPE first. FAIL-first: with the write's error dropped
// again (the _, werr := of writeCard read as _, _ :=) the first two cases end
// with exit 0.
func TestRecordStdoutBrokenAtTheEnd(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantExit int
		wantLine bool
	}{
		{"card owed", nil, 6, true},
		{"json owed", []string{"-o", "json"}, 6, true},
		// --no-card with the default format writes nothing to stdout, so a
		// stdout nobody reads costs the run nothing
		{"nothing owed", []string{"--no-card"}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newStopServerFinishing(t, 8, 0, 1, 500*time.Millisecond)
			out := t.TempDir()
			cmd := childCommand(t, srv, out, tc.args...)
			outR, outW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stdout = outW
			var stderr syncBuffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			_ = outW.Close() // the child holds the write end now; the test must not
			kill := time.AfterFunc(60*time.Second, func() { _ = cmd.Process.Kill() })
			defer kill.Stop()

			select {
			case <-srv.delivered:
			case <-time.After(30 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("the stream never delivered its tokens\nstderr:\n%s", stderr.String())
			}
			_ = outR.Close() // stdout alone: the stream is mid-run, stderr is still read
			waitErr := cmd.Wait()

			if got := exitOf(t, waitErr); got != tc.wantExit {
				t.Fatalf("the child ended with exit %d (%v), want %d (-1 is a signal status)\nstderr:\n%s", got, waitErr, tc.wantExit, stderr.String())
			}
			lines := brokenStdoutLines(stderr.String())
			if tc.wantLine {
				want := "toktape: stdout closed (SIGPIPE) before the result was written; the run finished and its tape is saved: "
				if len(lines) != 1 || !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], tape.Ext) {
					t.Errorf("the line(s) %q, want one starting %q and naming the tape", lines, want)
				}
			} else if len(lines) != 0 {
				t.Errorf("a run that owed stdout nothing said %q", lines)
			}
			// the run was whole: stdout broke, the stream did not
			tp, _ := firstTape(t, out)
			if len(tp.Requests) != 1 {
				t.Fatalf("the tape holds %d streams, want 1", len(tp.Requests))
			}
			if r := tp.Requests[0]; len(r.Tokens) != 8 || r.Prompt.Cut || r.Error != "" || r.Prompt.FinishReason != "stop" {
				t.Errorf("stream: %d tokens, cut %v, error %q, finish %q; want the 8 tokens and the server's stop word",
					len(r.Tokens), r.Prompt.Cut, r.Error, r.Prompt.FinishReason)
			}
			if strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), "stopped after") {
				t.Errorf("a whole run carries a stop marker: %q", tp.Summary.Warnings)
			}
			if got := srv.gone.Load(); got != 0 {
				t.Errorf("%d requests saw their client leave, want 0", got)
			}
		})
	}
}

// The same for eval: its table goes to stdout once, after the last item. The
// reader is gone before the child starts asking, which is the earliest a
// session can drop; the run still asks every item.
func TestEvalStdoutBrokenAtTheEnd(t *testing.T) {
	survivingSignals(t)
	srv, asked, _ := signalServer(t, 1000)
	out := t.TempDir()
	cmd := osexec.Command(os.Args[0], "eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", evalData12(t), "--out", out)
	cmd.Env = append(os.Environ(), "TOKTAPE_AS_MAIN=1", "TOKTAPE_FSROOT="+t.TempDir(), "HOME="+t.TempDir())
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = outW
	var stderr syncBuffer
	cmd.Stderr = &stderr
	_ = outR.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = outW.Close()
	kill := time.AfterFunc(60*time.Second, func() { _ = cmd.Process.Kill() })
	defer kill.Stop()
	waitErr := cmd.Wait()

	if got := exitOf(t, waitErr); got != 6 {
		t.Fatalf("the child ended with exit %d (%v), want 6 (-1 is a signal status)\nstderr:\n%s", got, waitErr, stderr.String())
	}
	lines := brokenStdoutLines(stderr.String())
	want := "toktape: stdout closed (SIGPIPE) before the result was written; the run finished and its tape is saved: "
	if len(lines) != 1 || !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], tape.Ext) {
		t.Errorf("the line(s) %q, want one starting %q and naming the tape", lines, want)
	}
	tp, _ := firstTape(t, out)
	if len(tp.Evals) != 12 || strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), "stopped after") {
		t.Errorf("the tape holds %d items and warnings %q, want all 12 and no stop marker", len(tp.Evals), tp.Summary.Warnings)
	}
	if got := asked.Load(); got != 12 {
		t.Errorf("%d chat requests reached the server, want 12", got)
	}
}

// outputLost, in-process: a broken pipe is exit 6 with the one line and nothing
// on stdout, under -o json too; a failed write that is not a broken pipe is
// exit 1 (an output that could not be written); neither writes the failure
// object onto the stream that just failed.
func TestOutputLostCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
		line string
	}{
		{"broken pipe", &os.PathError{Op: "write", Path: "|1", Err: syscall.EPIPE}, 6, "toktape: stdout closed (SIGPIPE) before the result was written; the run finished and its tape is saved: /x/a.tape"},
		{"disk full", &os.PathError{Op: "write", Path: "/dev/stdout", Err: syscall.ENOSPC}, 1, "toktape: writing the result to stdout: write /dev/stdout: no space left on device; the run finished and its tape is saved: /x/a.tape"},
	} {
		for _, asJSON := range []bool{false, true} {
			var stdout, stderr strings.Builder
			c := &cli{stdout: &stdout, stderr: &stderr, json: asJSON}
			if got := c.outputLost(tc.err, "/x/a.tape"); got != tc.code {
				t.Errorf("%s json=%v: exit %d, want %d", tc.name, asJSON, got, tc.code)
			}
			if got := strings.TrimSpace(stderr.String()); got != tc.line {
				t.Errorf("%s json=%v: stderr %q, want %q", tc.name, asJSON, got, tc.line)
			}
			if stdout.Len() != 0 {
				t.Errorf("%s json=%v: wrote %q onto the stream that failed", tc.name, asJSON, stdout.String())
			}
		}
	}
	// a path with no tape (chat, the screen) names none
	var stderr strings.Builder
	c := &cli{stdout: io.Discard, stderr: &stderr}
	c.outputLost(syscall.EPIPE, "")
	if got, want := strings.TrimSpace(stderr.String()), "toktape: stdout closed (SIGPIPE) before the result was written"; got != want {
		t.Errorf("no tape: stderr %q, want %q", got, want)
	}
}

// watchPipes wraps stderr, the stream a run writes while it runs, and leaves
// stdout alone: a break on stdout has no run to stop (the card is written once,
// when it is over) and its error belongs to the writer (outputLost).
func TestWatchPipesWrapsOnlyStderr(t *testing.T) {
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outW.Close(); _ = errW.Close() })

	ctx, so, se, release := watchPipes(context.Background(), outW, errW, false)
	defer release()
	if so != io.Writer(outW) {
		t.Errorf("stdout was wrapped: %T", so)
	}
	if se == io.Writer(errW) {
		t.Error("stderr was not wrapped")
	}

	_ = outR.Close()
	if _, err := so.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("the write on a closed stdout returned %v, want EPIPE for the writer to report", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("a broken stdout stopped the run: %v", context.Cause(ctx))
	}
	_ = errR.Close()
	if _, err := se.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("the write on a closed stderr returned %v, want EPIPE", err)
	}
	if ctx.Err() == nil {
		t.Fatal("a broken stderr did not stop the run")
	}
}

// A verb whose screen is stdout has the run to stop on a break there (recgap3,
// 2026-12-06): watchPipes wraps stdout as well when it is told so, and the
// first failed write ends the context with SIGPIPE as its cause. The other
// stream's wrapper is the one the verbs without a screen have.
func TestWatchPipesWrapsStdoutForAScreen(t *testing.T) {
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outW.Close(); _ = errW.Close(); _ = errR.Close() })

	ctx, so, se, release := watchPipes(context.Background(), outW, errW, true)
	defer release()
	if so == io.Writer(outW) || se == io.Writer(errW) {
		t.Fatalf("a screen's stdout and stderr are both wrapped; got %T and %T", so, se)
	}
	_ = outR.Close()
	if _, err := so.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("the write on a closed stdout returned %v, want EPIPE", err)
	}
	if ctx.Err() == nil {
		t.Fatal("a broken stdout did not stop the session")
	}
	if sig := interrupt.Cause(ctx); sig == nil || sig.Sig != syscall.SIGPIPE {
		t.Errorf("the cause is %v, want a SIGPIPE signal", context.Cause(ctx))
	}
}

// pipeWatch: chat watches both streams, its screen being stdout; a record (the
// live screen's too, recgap5, 2026-12-06: its row was false) and eval watch
// stderr; the other screens and the verbs that write one result watch nothing,
// so `toktape ls | head` ends the way a pipeline expects.
func TestPipeWatchPerVerb(t *testing.T) {
	for _, tc := range []struct {
		verb          string
		pipes, screen bool
	}{
		{"chat", true, true},
		{"record", true, false},
		{"eval", true, false},
		{"play", false, false},
		{"ls", false, false},
	} {
		pipes, screen := pipeWatch(tc.verb)
		if pipes != tc.pipes || screen != tc.screen {
			t.Errorf("pipeWatch(%q) = %v, %v; want %v, %v", tc.verb, pipes, screen, tc.pipes, tc.screen)
		}
	}
}
