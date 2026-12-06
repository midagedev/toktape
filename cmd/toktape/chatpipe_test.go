//go:build !windows

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/tape"
)

// chat under a broken pipe or a signal keeps its session (recgap3, 2026-12-06).
// chat was outside the SIGPIPE watch: a write to a stdout whose reader had gone
// ended the process of the signal (a status of 141, the session unsaved), and a
// stdout that broke in the middle of the session had no stop to make. Now the
// pipe is watched like record's, and chat's stdout, which is its screen, is
// watched for the whole session: a break stops it the way a signal does — the
// turn in flight is cut, the session saved, one stderr line, exit 6.

// chatChild is the real main as a child process running `toktape chat` against
// srv, with its stdout and stderr on pipes the test holds the read ends of and
// its keys on a pipe the test types into. chat refuses a stdout that is not a
// terminal, so the child is told (TOKTAPE_CHAT_ON_PIPES) to take pipes.
type chatChild struct {
	cmd    *osexec.Cmd
	keys   *os.File // the child's stdin
	outR   *os.File // the child's stdout
	stdout *syncBuffer
	stderr *syncBuffer
	out    string // the tape directory
	srv    *stopServer
}

func startChatChild(t *testing.T, srv *stopServer) *chatChild {
	t.Helper()
	survivingSignals(t)
	c := &chatChild{srv: srv, out: t.TempDir(), stdout: &syncBuffer{}, stderr: &syncBuffer{}}
	c.cmd = osexec.Command(os.Args[0], "chat", "--url", srv.URL, "--out", c.out)
	c.cmd.Env = append(os.Environ(), "TOKTAPE_AS_MAIN=1", "TOKTAPE_CHAT_ON_PIPES=1", "TOKTAPE_FSROOT="+t.TempDir(), "HOME="+t.TempDir())
	keysR, keysW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	c.cmd.Stdin, c.cmd.Stdout, c.cmd.Stderr = keysR, outW, errW
	c.keys, c.outR = keysW, outR
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The child holds its ends now; the test must not, or a closed read end
	// would still have a writer and no error would come.
	_ = keysR.Close()
	_ = outW.Close()
	_ = errW.Close()
	go func() { _, _ = io.Copy(c.stderr, errR) }()
	t.Cleanup(func() { _ = c.keys.Close(); _ = c.outR.Close(); _ = errR.Close() })
	return c
}

// drain copies the screen into stdout until the read end is closed, and calls
// onChunk with everything seen so far after each read.
func (c *chatChild) drain(onChunk func(seen string)) {
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := c.outR.Read(buf)
			if n > 0 {
				_, _ = c.stdout.Write(buf[:n])
				if onChunk != nil {
					onChunk(c.stdout.String())
				}
			}
			if err != nil {
				return
			}
		}
	}()
}

func (c *chatChild) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			_ = c.cmd.Process.Kill()
			t.Fatalf("timed out waiting for %s\nstdout tail:\n%q\nstderr:\n%s", what, tail(c.stdout.String(), 800), c.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func tail(s string, n int) string { return s[max(0, len(s)-n):] }

// ask opens the session, types one message and waits until the server has
// delivered the answer's tokens: the turn is then in flight, held by the
// server until its client goes away.
func (c *chatChild) ask(t *testing.T) {
	t.Helper()
	c.waitFor(t, "the session to open", func() bool { return strings.Contains(c.stdout.String(), "type a message") })
	if _, err := c.keys.Write([]byte("hello\r")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.srv.delivered:
	case <-time.After(30 * time.Second):
		_ = c.cmd.Process.Kill()
		t.Fatalf("the answer never delivered its tokens\nstdout tail:\n%q\nstderr:\n%s", tail(c.stdout.String(), 800), c.stderr.String())
	}
}

// wait ends the child, killing it after 20 s so that a hang is a failed
// assertion, and returns the exit code (-1 for a signal status).
func (c *chatChild) wait(t *testing.T) int {
	t.Helper()
	kill := time.AfterFunc(20*time.Second, func() { _ = c.cmd.Process.Kill() })
	defer kill.Stop()
	return exitOf(t, c.cmd.Wait())
}

// endLines are the stderr lines that begin "toktape" and name the signal that
// ended the chat, whatever the wording after it: the stop's line, or
// outputLost's. A line that merely mentions a signal (a warning, a wrapper's
// words) is not one, and does not count (recgap4, 2026-12-06).
func (c *chatChild) endLines() []string { return endLines(c.stderr.String()) }

func endLines(stderr string) []string {
	var out []string
	for _, l := range strings.Split(stderr, "\n") {
		if !strings.HasPrefix(l, "toktape") {
			continue
		}
		for _, sig := range []string{"SIGPIPE", "SIGTERM", "SIGINT", "SIGHUP"} {
			if strings.Contains(l, sig) {
				out = append(out, l)
				break
			}
		}
	}
	return out
}

// endLines counts the stop's line and nothing else: an unrelated stderr line
// that names a signal, or opens "toktape" without naming one, is not it.
//
// FAIL-first: with the prefix test removed (the old Contains-only match) the
// first two lines count as well and the want is three lines long.
func TestEndLinesAreToktapesAndNameTheSignal(t *testing.T) {
	stderr := strings.Join([]string{
		"go runtime: received SIGTERM from the supervisor",
		"  wrapper: forwarded SIGHUP to pid 4242",
		"toktape: warning: the server's context is smaller than asked",
		"toktape chat: interrupted by SIGHUP after 1 turn; session saved ~/x.toktape",
		"toktape: stdout closed (SIGPIPE) before the result was written",
		"",
	}, "\n")
	got := endLines(stderr)
	want := []string{
		"toktape chat: interrupted by SIGHUP after 1 turn; session saved ~/x.toktape",
		"toktape: stdout closed (SIGPIPE) before the result was written",
	}
	if !slices.Equal(got, want) {
		t.Errorf("endLines = %q, want %q", got, want)
	}
}

// checkKeptSession is what every stopped chat leaves: one tape, one turn, the 8
// tokens that arrived, marked cut by the stop and carrying no error, and the
// server's request seeing its client leave.
func (c *chatChild) checkKeptSession(t *testing.T) *tape.Tape {
	t.Helper()
	tp, _ := firstTape(t, c.out)
	if tp.Summary.Mode != tape.ModeChat || len(tp.Requests) != 1 {
		t.Fatalf("the tape is mode %q with %d turns, want a chat of 1", tp.Summary.Mode, len(tp.Requests))
	}
	if r := tp.Requests[0]; len(r.Tokens) != 8 || !r.Prompt.Cut || r.Error != "" || r.Prompt.FinishReason != "" {
		t.Errorf("turn: %d tokens, cut %v, error %q, finish %q; want the 8 that arrived, cut, no error, no finish word",
			len(r.Tokens), r.Prompt.Cut, r.Error, r.Prompt.FinishReason)
	}
	deadline := time.Now().Add(2 * time.Second)
	for c.srv.gone.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := c.srv.gone.Load(); got != 1 {
		t.Errorf("%d of 1 requests saw their client leave", got)
	}
	return tp
}

// A stdout that breaks while the session is open stops it (recgap3,
// 2026-12-06). The screen writes stdout all session, so the reader going away
// is the first thing the next frame says: the child ends with exit 6, not of
// SIGPIPE, with the answer that was streaming kept as a cut turn and one line
// on stderr naming the tape.
//
// FAIL-first: with chat out of pipeWatch (the old state) the child dies of
// SIGPIPE on the first frame after the close — exit -1, no tape; with the
// stdout wrapper off (pipes watched, screen false) the write fails, bubbletea
// drops the error, and the session goes on until the 20 s guard kills it.
func TestChatStdoutBrokenMidSessionStopsIt(t *testing.T) {
	srv := newStopServer(t, 8, 0, 1)
	c := startChatChild(t, srv)
	c.drain(nil)
	c.ask(t)

	_ = c.outR.Close() // the session drops with the answer in flight

	if code := c.wait(t); code != 6 {
		t.Fatalf("the child ended with exit %d, want 6 (-1 is a signal status: the broken pipe killed it)\nstderr:\n%s", code, c.stderr.String())
	}
	lines := c.endLines()
	want := "toktape chat: interrupted by SIGPIPE after 1 turn; session saved "
	if len(lines) != 1 || !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], tape.Ext) {
		t.Errorf("the line(s) %q, want one starting %q and naming the tape", lines, want)
	}
	c.checkKeptSession(t)
}

// A stdout that breaks as the session ends loses the card and nothing else: the
// user leaves (ctrl+c stops the answer, ctrl+c again leaves) and the reader is
// gone when the screen has closed, before the card is written. The break lands
// either on the screen's last frame or on the card; whichever it is, the child
// ends with exit 6 and one line, and the session is saved.
//
// FAIL-first: with chat out of pipeWatch the card's write kills the process of
// SIGPIPE (exit -1) after the tape is saved and nothing is said; with the
// card's failure dropped (the _, _ := of writeCard) the exit is 0.
func TestChatStdoutBrokenAsTheSessionEnds(t *testing.T) {
	srv := newStopServer(t, 8, 0, 1)
	c := startChatChild(t, srv)
	var once sync.Once
	c.drain(func(seen string) {
		// bubbletea leaves the alternate screen as the last thing the screen
		// writes; the card is written after it, once the session is saved.
		if strings.Contains(seen, "\x1b[?1049l") {
			once.Do(func() { _ = c.outR.Close() })
		}
	})
	c.ask(t)
	if _, err := c.keys.Write([]byte("\x03")); err != nil { // stop the answer
		t.Fatal(err)
	}
	c.waitFor(t, "the turn to be stopped", func() bool { return strings.Contains(c.stdout.String(), "stopped") })
	if _, err := c.keys.Write([]byte("\x03")); err != nil { // leave
		t.Fatal(err)
	}

	if code := c.wait(t); code != 6 {
		t.Fatalf("the child ended with exit %d, want 6 (-1 is a signal status; 0 means the lost card was not said)\nstderr:\n%s", code, c.stderr.String())
	}
	lines := c.endLines()
	stop := "toktape chat: interrupted by SIGPIPE after 1 turn; session saved "
	lost := "toktape: stdout closed (SIGPIPE) before the result was written; the run finished and its tape is saved: "
	if len(lines) != 1 || !(strings.HasPrefix(lines[0], stop) || strings.HasPrefix(lines[0], lost)) || !strings.HasSuffix(lines[0], tape.Ext) {
		t.Errorf("the line(s) %q, want one starting %q or %q and naming the tape", lines, stop, lost)
	}
	tp, _ := firstTape(t, c.out)
	if tp.Summary.Mode != tape.ModeChat || len(tp.Requests) != 1 || len(tp.Requests[0].Tokens) != 8 {
		t.Errorf("the tape is mode %q with %d turns; want a chat of 1 turn holding the 8 tokens", tp.Summary.Mode, len(tp.Requests))
	}
}

// A signal stops a chat the same way: the screen closes, the turn in flight is
// cut and kept, the session saved and its card printed, one line names the
// signal and the file, and the exit is 6. Before, the process came out of the
// screen as if the user had left and exited 0 on a session a signal ended.
//
// FAIL-first: with the stop read off the context removed (stop = nil) the exit
// is 0 and no line is said.
func TestChatSignalStopsTheSession(t *testing.T) {
	srv := newStopServer(t, 8, 0, 1)
	c := startChatChild(t, srv)
	c.drain(nil)
	c.ask(t)

	if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	if code := c.wait(t); code != 6 {
		t.Fatalf("the child ended with exit %d, want 6\nstderr:\n%s", code, c.stderr.String())
	}
	lines := c.endLines()
	want := "toktape chat: interrupted by SIGTERM after 1 turn; session saved "
	if len(lines) != 1 || !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], tape.Ext) {
		t.Errorf("the line(s) %q, want one starting %q and naming the tape", lines, want)
	}
	c.checkKeptSession(t)
	if !strings.Contains(c.stdout.String(), "tok/s") {
		t.Errorf("a stopped session's card was not printed (stdout has no figures):\n%q", tail(c.stdout.String(), 400))
	}
}

// SIGHUP stops a chat the same way (recgap4, 2026-12-06): a dropped ssh with a
// pty hangs up on the process, and the session is saved with the turn in flight
// cut, one line names the signal and the file, and the exit is 6. Before, the
// signal killed the process (exit -1), the conversation unsaved.
//
// FAIL-first: with chat out of sessionStops (Watch without Hangup) the child
// dies of SIGHUP — exit -1, no tape, no line.
func TestChatHangupStopsTheSession(t *testing.T) {
	srv := newStopServer(t, 8, 0, 1)
	c := startChatChild(t, srv)
	c.drain(nil)
	c.ask(t)

	if err := c.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}

	if code := c.wait(t); code != 6 {
		t.Fatalf("the child ended with exit %d, want 6 (-1 is a signal status: the hangup killed it)\nstderr:\n%s", code, c.stderr.String())
	}
	lines := c.endLines()
	want := "toktape chat: interrupted by SIGHUP after 1 turn; session saved "
	if len(lines) != 1 || !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], tape.Ext) {
		t.Errorf("the line(s) %q, want one starting %q and naming the tape", lines, want)
	}
	c.checkKeptSession(t)
}

// The terminal a hangup closed cannot show the card, and that is the stop's
// news, not a second line (recgap4, 2026-12-06): a write to a hung-up pty fails
// with EIO, which outputLost would report as "writing the result to stdout".
// In process, with a stdout that fails with EIO once the screen has left and a
// stop whose cause is SIGHUP.
//
// FAIL-first: with stopExplains saying no for SIGHUP the stderr holds the
// outputLost line as well as the stop's.
func TestChatHangupWithTheTerminalGoneSaysOneLine(t *testing.T) {
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	h := startChatCtx(t, ctx, []fakeTurn{{tokens: []string{"Hello", ",", " there"}}}, &brokenAfter{err: syscall.EIO})
	h.typeKeys("hi\r")
	h.waitTurns(0)
	stop(&interrupt.Signal{Sig: syscall.SIGHUP})

	if code := h.exit(); code != 6 {
		t.Fatalf("exit %d, want 6\nstderr:\n%s", code, h.stderr.String())
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(h.stderr.String()), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	// the fake session's tape holds the example's turns, so the count is not
	// the number of turns typed; the sentence is what is asserted
	want := "toktape chat: interrupted by SIGHUP after "
	if len(lines) != 1 || !strings.HasPrefix(lines[0], want) || !strings.Contains(lines[0], "; session saved ") || !strings.HasSuffix(lines[0], tape.Ext) {
		t.Errorf("stderr lines %q, want exactly one, starting %q and naming the tape", lines, want)
	}
	if tapes, _ := filepath.Glob(filepath.Join(h.dir, "*"+tape.Ext)); len(tapes) != 1 {
		t.Errorf("tapes written: %v, want one", tapes)
	}
}

// A chat with no keyboard to read says so by name before it opens anything
// (recgap4, 2026-12-06). bubbletea, given a stdin that is not a terminal, opens
// /dev/tty, and a process with no controlling terminal — a script, cron, an ssh
// without a pty, an agent's shell, which holds /dev/null for stdin — got its
// raw "could not open a new TTY: open /dev/tty: no such device or address" after
// the session had probed the server. The child runs in a session of its own, so
// it has no controlling terminal, with stdin on /dev/null (a character device
// that is not a terminal): exit 1, a sentence that says what chat needs and the
// script alternative, and not one request at the server.
//
// FAIL-first: with the keys check removed the child contacts the server and the
// screen's own error comes out in place of the sentence.
func TestChatWithNoKeyboardRefusesBeforeOpening(t *testing.T) {
	survivingSignals(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	out := t.TempDir()
	cmd := osexec.Command(os.Args[0], "chat", "--url", srv.URL, "--out", out)
	cmd.Env = append(os.Environ(), "TOKTAPE_AS_MAIN=1", "TOKTAPE_CHAT_NO_KEYS=1", "TOKTAPE_FSROOT="+t.TempDir(), "HOME="+t.TempDir())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	var code int
	select {
	case err := <-done:
		code = exitOf(t, err)
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("the child did not end\nstderr:\n%s", stderr.String())
	}
	if code != exitUsage {
		t.Errorf("exit %d, want %d (usage)\nstderr:\n%s", code, exitUsage, stderr.String())
	}
	if !strings.Contains(stderr.String(), "toktape chat: needs a terminal to read keys from") ||
		!strings.Contains(stderr.String(), "toktape record --prompt") {
		t.Errorf("stderr does not name what chat needs and the script way:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "could not open a new TTY") {
		t.Errorf("the screen's raw error came out:\n%s", stderr.String())
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the server saw %d requests before the refusal, want 0", n)
	}
	if tapes, _ := filepath.Glob(filepath.Join(out, "*"+tape.Ext)); len(tapes) != 0 {
		t.Errorf("a refused chat wrote %v", tapes)
	}
}

// chatKeysAvailable: stdin that is a terminal is enough, and so is a
// controlling terminal when it is not; neither is a refusal. The controlling
// terminal is not even asked when stdin is one.
func TestChatKeysAvailableRule(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stdinTerm  bool
		controlled bool
		want       bool
		asked      bool
	}{
		{"stdin is a terminal", true, false, true, false},
		{"stdin is a pipe, a controlling terminal opens", false, true, true, true},
		{"stdin is a pipe, none opens", false, false, false, true},
	} {
		asked := false
		got := chatKeysAvailable(tc.stdinTerm, func() bool { asked = true; return tc.controlled })
		if got != tc.want || asked != tc.asked {
			t.Errorf("%s: available %v (asked %v), want %v (asked %v)", tc.name, got, asked, tc.want, tc.asked)
		}
	}
}

// brokenAfter is a stdout that takes writes until the chat screen has left the
// alternate screen and then fails them all: with EPIPE by default, the reader of
// a card that is written when the session is over, or with err when one is set
// (EIO, the terminal a hangup closed).
type brokenAfter struct {
	mu     sync.Mutex
	b      bytes.Buffer
	broken bool
	err    error
}

func (w *brokenAfter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

func (w *brokenAfter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.broken {
		if w.err != nil {
			return 0, &os.PathError{Op: "write", Path: "/dev/tty", Err: w.err}
		}
		return 0, &os.PathError{Op: "write", Path: "|1", Err: syscall.EPIPE}
	}
	w.b.Write(p)
	if bytes.Contains(p, []byte("\x1b[?1049l")) {
		w.broken = true
	}
	return len(p), nil
}

// The card that cannot be written is outputLost's — exit 6, one line, the
// session's tape named — with the process alive to say so (recgap3,
// 2026-12-06). This is the final-write half on its own, in process: the screen
// is whole and the break lands on the card alone, which a child cannot arrange
// (its screen and its card share one stdout).
//
// FAIL-first: with chat's printCard (outputLost with no tape path) back in
// place of writeCard the line does not name the tape; with the failed write
// dropped the exit is 0.
func TestChatCardLostToABrokenStdout(t *testing.T) {
	h := startChatOn(t, []fakeTurn{{tokens: []string{"Hello", ",", " there"}}}, &brokenAfter{})
	h.typeKeys("hi\r")
	h.waitTurns(0)
	h.typeKeys("/exit\r")

	if code := h.exit(); code != 6 {
		t.Fatalf("exit %d, want 6\nstderr:\n%s", code, h.stderr.String())
	}
	lines := brokenStdoutLines(h.stderr.String())
	want := "toktape: stdout closed (SIGPIPE) before the result was written; the run finished and its tape is saved: "
	if len(lines) != 1 || !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], tape.Ext) {
		t.Errorf("the line(s) %q, want one starting %q and naming the tape", lines, want)
	}
	if tapes, _ := filepath.Glob(filepath.Join(h.dir, "*"+tape.Ext)); len(tapes) != 1 {
		t.Errorf("tapes written: %v, want one", tapes)
	}
}
