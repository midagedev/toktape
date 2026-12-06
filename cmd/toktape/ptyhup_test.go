//go:build !windows

package main

import (
	"io"
	"os"
	osexec "os/exec"
	"strings"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// ptyRun is the real main as a child process on a real pty (recgap6,
// 2026-12-06): its stdin and stdout are the pty's slave and it is the session
// leader with that slave for its controlling terminal, as under ssh. The test
// holds the master: what the child draws comes out of it (and is read all the
// time, or the child would block on a full pty), what the test writes to it is
// typed, and closing it is the terminal hanging up. stderr is a pipe of its
// own, so the lines the child says after the hangup can be read; on the pty
// they would fail to be written. The child's run is the real one, screen
// included: no tuiInput, no chatNeedsTerminal, nothing stood in for the
// terminal.
type ptyRun struct {
	cmd    *osexec.Cmd
	master *os.File
	screen *syncBuffer // what the child drew
	stderr *syncBuffer
	out    string // the tape directory
	srv    *stopServer
}

// startOnPTY starts `toktape [verb] --url srv --out DIR args...` on a pty. A
// recording has no verb (""); chat is "chat".
func startOnPTY(t *testing.T, srv *stopServer, verb string, args ...string) *ptyRun {
	t.Helper()
	survivingSignals(t)
	master, slave := openPTY(t)
	r := &ptyRun{master: master, screen: &syncBuffer{}, stderr: &syncBuffer{}, out: t.TempDir(), srv: srv}
	argv := []string{"--url", srv.URL, "--out", r.out}
	if verb != "" {
		argv = append([]string{verb}, argv...)
	}
	r.cmd = osexec.Command(os.Args[0], append(argv, args...)...)
	r.cmd.Env = append(os.Environ(), "TOKTAPE_AS_MAIN=1", "TOKTAPE_FSROOT="+t.TempDir(), "HOME="+t.TempDir())
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.cmd.Stdin, r.cmd.Stdout, r.cmd.Stderr = slave, slave, errW
	ptyChild(r.cmd)
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// the child holds its ends now; a write end the test kept would hold the
	// stderr pipe open after the child is gone
	_ = errW.Close()
	_ = slave.Close()
	go r.terminal()
	go func() { _, _ = io.Copy(r.stderr, errR) }()
	t.Cleanup(func() { _ = r.cmd.Process.Kill(); _ = errR.Close() })
	return r
}

// terminal is the user's end of the pty: it keeps what the child draws and
// answers the two questions the screen's colour library asks a terminal at
// start (the background colour, OSC 11, then the cursor position, DSR 6, which
// every terminal answers). Left unanswered, termenv waits its five seconds for
// each run, and the test measures that wait.
func (r *ptyRun) terminal() {
	buf := make([]byte, 4096)
	for {
		n, err := r.master.Read(buf)
		if n > 0 {
			_, _ = r.screen.Write(buf[:n])
			if strings.Contains(string(buf[:n]), "\x1b]11;?") {
				_, _ = r.master.Write([]byte("\x1b]11;rgb:0000/0000/0000\x1b\\"))
			}
			if strings.Contains(string(buf[:n]), "\x1b[6n") {
				_, _ = r.master.Write([]byte("\x1b[1;1R"))
			}
		}
		if err != nil {
			return
		}
	}
}

func (r *ptyRun) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			_ = r.cmd.Process.Kill()
			t.Fatalf("timed out waiting for %s\nscreen tail:\n%q\nstderr:\n%s", what, tail(r.screen.String(), 800), r.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// delivered waits until the server has sent every token of the stream: the run
// is then in flight, held by the server until its client goes away.
func (r *ptyRun) delivered(t *testing.T) {
	t.Helper()
	select {
	case <-r.srv.delivered:
	case <-time.After(30 * time.Second):
		_ = r.cmd.Process.Kill()
		t.Fatalf("the stream never delivered its tokens\nscreen tail:\n%q\nstderr:\n%s", tail(r.screen.String(), 800), r.stderr.String())
	}
}

// hangUp is the terminal going away: the master closes, and the kernel sends
// SIGHUP to the child, which leads the session. It waits for the child's exit
// (killed after 20 s, so a hang is a failed assertion) and returns the code
// (-1 for a signal status).
func (r *ptyRun) hangUp(t *testing.T) int {
	t.Helper()
	if err := r.master.Close(); err != nil {
		t.Fatal(err)
	}
	kill := time.AfterFunc(20*time.Second, func() { _ = r.cmd.Process.Kill() })
	defer kill.Stop()
	return exitOf(t, r.cmd.Wait())
}

// The hangup of a real terminal under a recording on the live screen is the
// stop's whole news (recgap6, 2026-12-06). recgap5 pinned it through stand-ins
// (a stdout of /dev/null, a stdout failing with EIO on cue); a real pty is the
// thing itself: the child draws its screen, the master closes in the middle of
// the stream, and the child is hung up on. It must exit 6 with the streams kept
// as cut and say exactly one line, the stop's: not the screen's own error on the
// dead terminal (a "toktape: tui: ..." line), and not a failed card write. The
// assertions are recgap5's, which ran on /dev/null (no longer a terminal to the
// screen check, TestRecordTUIOnTheNullDeviceIsAPlainRun), plus the screen
// having been entered and the one line being the only one.
//
// FAIL-first: with record's screen out of sessionStops (Watch without Hangup)
// the child dies of SIGHUP: a signal status, no tape.
func TestRecordTUIOnARealPTYHangupKeepsTheStreams(t *testing.T) {
	srv := newStopServer(t, 8, 0, 1)
	r := startOnPTY(t, srv, "", "--tui")
	r.delivered(t)

	if code := r.hangUp(t); code != 6 {
		t.Fatalf("the child ended with exit %d, want 6 (-1 is a signal status: the hangup killed it)\nscreen tail:\n%q\nstderr:\n%s", code, tail(r.screen.String(), 400), r.stderr.String())
	}
	if !strings.Contains(r.screen.String(), "\x1b[?1049h") {
		t.Fatalf("the child never entered the alternate screen, so the screen was not what was hung up on; stderr:\n%s", r.stderr.String())
	}
	if strings.Contains(r.stderr.String(), "using progress lines instead") {
		t.Fatalf("the run fell back to plain lines, so the screen was not what stopped:\n%s", r.stderr.String())
	}
	tp, path := firstTape(t, r.out)
	if len(tp.Requests) != 1 || len(tp.Requests[0].Tokens) != 8 || !tp.Requests[0].Prompt.Cut {
		t.Fatalf("the tape holds %d streams; want 1 with the 8 tokens, cut", len(tp.Requests))
	}
	if marker := "stopped after 8 tokens on 1 stream: interrupted by SIGHUP"; !hasWarning(tp, marker) {
		t.Errorf("warnings %q lack %q", tp.Summary.Warnings, marker)
	}
	if lines := stopLine(r.stderr.String()); len(lines) != 1 ||
		!strings.HasPrefix(lines[0], "toktape: interrupted by SIGHUP after 8 tokens on 1 stream; partial tape ") ||
		!strings.HasSuffix(lines[0], tape.Ext) || !strings.Contains(lines[0], tildeFree(path)) {
		t.Errorf("stop lines %q, want one naming SIGHUP and the tape\nstderr:\n%s", lines, r.stderr.String())
	}
	if strings.Contains(r.stderr.String(), "tui:") {
		t.Errorf("the screen's teardown was reported as an error:\n%s", r.stderr.String())
	}
	if got := nonEmptyLines(r.stderr.String()); len(got) != 1 {
		t.Errorf("stderr holds %d lines, want the one stop line:\n%s", len(got), r.stderr.String())
	}
}

// chat on a real pty, hung up on mid-turn (recgap6, 2026-12-06): the session is
// saved with the turn in flight cut, one stderr line names the signal and the
// file, exit 6 — and nothing else: the screen's own error on the dead terminal
// is the hangup's news, which the stop line already says (stopExplains), as it
// is for a recording.
//
// FAIL-first: with chat out of sessionStops (Watch without Hangup) the child
// dies of SIGHUP: a signal status, no tape. The screen-error half is pinned in
// process (TestChatScreenErrorAfterAStopTheTerminalExplainsIsNotSaidTwice): a
// darwin pty never gives the screen an error to fold, a Linux one can.
func TestChatOnARealPTYHangupSavesTheSessionWithOneLine(t *testing.T) {
	srv := newStopServer(t, 8, 0, 1)
	r := startOnPTY(t, srv, "chat")
	r.waitFor(t, "the session to open", func() bool { return strings.Contains(r.screen.String(), "type a message") })
	if _, err := r.master.Write([]byte("hello\r")); err != nil {
		t.Fatal(err)
	}
	r.delivered(t)

	if code := r.hangUp(t); code != 6 {
		t.Fatalf("the child ended with exit %d, want 6 (-1 is a signal status: the hangup killed it)\nscreen tail:\n%q\nstderr:\n%s", code, tail(r.screen.String(), 400), r.stderr.String())
	}
	tp, path := firstTape(t, r.out)
	if tp.Summary.Mode != tape.ModeChat || len(tp.Requests) != 1 {
		t.Fatalf("the tape is mode %q with %d turns, want a chat of 1", tp.Summary.Mode, len(tp.Requests))
	}
	if q := tp.Requests[0]; len(q.Tokens) != 8 || !q.Prompt.Cut || q.Error != "" {
		t.Errorf("turn: %d tokens, cut %v, error %q; want the 8 that arrived, cut, no error", len(q.Tokens), q.Prompt.Cut, q.Error)
	}
	want := "toktape chat: interrupted by SIGHUP after 1 turn; session saved "
	if lines := endLines(r.stderr.String()); len(lines) != 1 || !strings.HasPrefix(lines[0], want) ||
		!strings.HasSuffix(lines[0], tape.Ext) || !strings.Contains(lines[0], tildeFree(path)) {
		t.Errorf("end lines %q, want one starting %q and naming the tape\nstderr:\n%s", lines, want, r.stderr.String())
	}
	if strings.Contains(r.stderr.String(), "tui:") {
		t.Errorf("the screen's own error was reported:\n%s", r.stderr.String())
	}
	if got := nonEmptyLines(r.stderr.String()); len(got) != 1 {
		t.Errorf("stderr holds %d lines, want the one stop line:\n%s", len(got), r.stderr.String())
	}
}

// tildeFree is a tape's file name: the stop line names the path with the home
// directory shortened to ~, which the test's home is not, so the name is what
// is compared.
func tildeFree(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[i+1:]
	}
	return path
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}
