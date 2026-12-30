//go:build !windows

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/tape"
)

// A signal stops an eval run and keeps what it finished (evalsig,
// 2026-12-06). Before it, the owner of the exit code said "usage" and the
// kogen and agent smokes had no handler at all. These tests send the process a
// real SIGTERM through runMain, the function main is, so they cover the
// handler, the verb and the exit code together.

// survivingSignals keeps the test binary alive when the handler under test is
// missing, so a broken handler fails an assertion instead of ending the run.
func survivingSignals(t *testing.T) {
	t.Helper()
	guard := make(chan os.Signal, 4)
	signal.Notify(guard, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(guard) })
}

// signalServer answers the first k chat requests with the right letter. The
// k+1st (once: a run that went on past it is answered at once) sends this process SIGTERM and then hangs until its client goes away,
// which is the item in flight when the run is stopped. The returned
// inFlightRequest says whether that client went away; asked counts every chat
// request that arrived.
func signalServer(t *testing.T, k int32) (srv *httptest.Server, asked *atomic.Int32, held *inFlightRequest) {
	t.Helper()
	return signalServerWith(t, k, syscall.SIGTERM)
}

// signalServerWith is signalServer with the signal it sends named (recsig,
// 2026-12-06: SIGHUP stops an eval run too).
func signalServerWith(t *testing.T, k int32, sig syscall.Signal) (srv *httptest.Server, asked *atomic.Int32, held *inFlightRequest) {
	t.Helper()
	return signalServerLagging(t, k, sig, 0)
}

// inFlightRequest is the request a signalServer holds open for the run to
// cancel.
//
// ttfix, 2026-12-07: the tests read "was it cancelled" right after the run
// returned, and the run returns as soon as ITS side has cancelled. The server
// notices a client that went away some time later, on its own goroutine, so
// under load the flag was still unset (TestEvalSignalKeepsTheFinishedItems
// failed once in a full run and passed 5 of 5 alone). Cancelled waits for the
// handler to return, which it always does (its fallback answers at 5 s), so
// the answer no longer depends on the race.
type inFlightRequest struct {
	gone atomic.Bool   // the server saw the client go away before its fallback
	over chan struct{} // closed when the handler for this request returns
}

// Cancelled reports whether the run cancelled the request: it waits until the
// server has finished with it, then reads what the server saw.
func (f *inFlightRequest) Cancelled(t *testing.T) bool {
	t.Helper()
	select {
	case <-f.over:
	case <-time.After(15 * time.Second):
		t.Fatal("the server never finished with the request it held open")
	}
	return f.gone.Load()
}

// signalServerLagging is signalServerWith whose handler notices the client
// going away only after lag, as a server under load does.
func signalServerLagging(t *testing.T, k int32, sig syscall.Signal, lag time.Duration) (srv *httptest.Server, asked *atomic.Int32, held *inFlightRequest) {
	t.Helper()
	asked, held = new(atomic.Int32), &inFlightRequest{over: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, bothProps) })
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"stub.gguf"}]}`) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if n := asked.Add(1); n <= k || n > k+1 {
			st, body := letter("A")
			w.WriteHeader(st)
			fmt.Fprint(w, body)
			return
		}
		defer close(held.over)
		// The request body is read to its end first: a Go server notices a
		// client that went away only after it has read the whole body.
		_, _ = io.Copy(io.Discard, r.Body)
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Error(err)
		}
		select {
		case <-r.Context().Done():
			time.Sleep(lag)
			held.gone.Store(true)
		case <-time.After(5 * time.Second):
			// the run did not cancel its request: answer it, so a missing
			// handler shows as a run that went on, not as a hang
			st, body := letter("A")
			w.WriteHeader(st)
			fmt.Fprint(w, body)
		}
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, asked, held
}

func TestEvalSignalKeepsTheFinishedItems(t *testing.T) {
	hermetic(t)
	survivingSignals(t)
	const k = 3
	srv, asked, held := signalServer(t, k)
	out := t.TempDir()

	var stdout, stderr bytes.Buffer
	code := runMain(&stdout, &stderr, []string{"eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", evalData12(t), "--out", out})

	if code != 6 { // the number is the contract (wantExitCodes), not the constant
		t.Fatalf("exit %d, want 6 (interrupted)\nstderr:\n%s", code, stderr.String())
	}
	tp, path := firstTape(t, out)
	if len(tp.Evals) != k {
		t.Fatalf("the tape holds %d items, want exactly the %d finished", len(tp.Evals), k)
	}
	for i, r := range tp.Evals {
		if r.Index != i || r.Error != "" || !r.Scores[""] {
			t.Errorf("item %d: index %d, error %q, scores %v", i, r.Index, r.Error, r.Scores)
		}
	}
	if row := tp.Summary.Eval.Suites[0]; row.N != k || row.Correct != k || row.Errors != 0 {
		t.Errorf("row %+v", row)
	}
	// the marker, in the file itself: a reader of the tape alone sees a partial run
	marker := "stopped after 3 of 12 items: interrupted by SIGTERM"
	if !hasWarning(tp, marker) {
		t.Errorf("the tape's warnings %q lack %q", tp.Summary.Warnings, marker)
	}
	if !strings.Contains(stdout.String(), marker) {
		t.Errorf("the card lacks the marker:\n%s", stdout.String())
	}
	// the one line: signal, items, file
	var lines []string
	for _, l := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(l, "toktape eval:") {
			lines = append(lines, l)
		}
	}
	want := "toktape eval: interrupted by SIGTERM after 3 of 12 items; partial tape "
	if len(lines) != 1 || !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], filepath.Base(path)) {
		t.Errorf("the stop line(s) %q, want one starting %q and ending in the tape's name", lines, want)
	}
	// no new request after the signal, and the one in flight was cancelled
	if got := asked.Load(); got != k+1 {
		t.Errorf("%d chat requests reached the server, want %d (the finished items and the one in flight)", got, k+1)
	}
	if !held.Cancelled(t) {
		t.Error("the request in flight was not cancelled")
	}
}

// The assertion above does not depend on how soon the server notices: here the
// server notices 300 ms after the run has returned (ttfix, 2026-12-07; FAIL-first:
// reading the flag at once, as the test did, reports "not cancelled" on every
// run of this server).
func TestEvalSignalSeesACancelThatTheServerNoticesLate(t *testing.T) {
	hermetic(t)
	survivingSignals(t)
	srv, asked, held := signalServerLagging(t, 2, syscall.SIGTERM, 300*time.Millisecond)
	out := t.TempDir()

	var stdout, stderr bytes.Buffer
	code := runMain(&stdout, &stderr, []string{"eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", evalData12(t), "--out", out})

	if code != exitInterrupted || asked.Load() != 3 {
		t.Fatalf("exit %d after %d requests, want %d after 3\nstderr:\n%s", code, asked.Load(), exitInterrupted, stderr.String())
	}
	if !held.Cancelled(t) {
		t.Error("the request in flight was cancelled, and the server noticed it late: it must still be reported cancelled")
	}
}

// Under -o json the stopped run is the one object on stdout; the stop's line
// stays on stderr (eval090, 2026-12-30).
func TestEvalSignalUnderJSONLeavesOneObject(t *testing.T) {
	hermetic(t)
	survivingSignals(t)
	srv, _, _ := signalServer(t, 3)
	out := t.TempDir()

	var stdout, stderr bytes.Buffer
	code := runMain(&stdout, &stderr, []string{"eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", evalData12(t), "--out", out, "-o", "json"})

	if code != 6 || !strings.Contains(stderr.String(), "toktape eval: interrupted by SIGTERM after 3 of 12 items; partial tape ") {
		t.Errorf("exit %d, want 6\n%s", code, stderr.String())
	}
	if doc := oneObject(t, stdout.String()); doc["error"] != nil || !strings.Contains(stdout.String(), "stopped after 3 of 12 items: interrupted by SIGTERM") {
		t.Errorf("the object:\n%s", stdout.String())
	}
	printsItsCard(t, out, "json", stdout.String(), stderr.String())
}

func TestEvalSignalBeforeAnyAnswerWritesNoTape(t *testing.T) {
	hermetic(t)
	survivingSignals(t)
	srv, asked, _ := signalServer(t, 0)
	out := t.TempDir()

	var stdout, stderr bytes.Buffer
	code := runMain(&stdout, &stderr, []string{"eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", evalData12(t), "--out", out})

	if code != exitInterrupted {
		t.Fatalf("exit %d, want %d\nstderr:\n%s", code, exitInterrupted, stderr.String())
	}
	if paths, _ := filepath.Glob(filepath.Join(out, "*"+tape.Ext)); len(paths) != 0 {
		t.Errorf("a run with no finished item wrote %v", paths)
	}
	if want := "toktape eval: interrupted by SIGTERM before an item was answered; no tape written"; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr lacks %q:\n%s", want, stderr.String())
	}
	if asked.Load() != 1 {
		t.Errorf("%d chat requests, want the one in flight", asked.Load())
	}
}

// TestEvalSecondSignalExitsAtOnce: a run that does not stop on the first signal
// is ended by the second, with the interrupted code and without a word more.
// evalRun is a fake that holds on after the first signal, as a stuck run would.
func TestEvalSecondSignalExitsAtOnce(t *testing.T) {
	survivingSignals(t)
	entered, release := make(chan struct{}), make(chan struct{})
	firstSeen := make(chan struct{})
	prevRun := evalRun
	evalRun = func(ctx context.Context, opts eval.Options) (*tape.Tape, error) {
		close(entered)
		<-ctx.Done()
		close(firstSeen)
		<-release
		return nil, ctx.Err()
	}
	t.Cleanup(func() { evalRun = prevRun })
	exited := make(chan int, 2)
	prevExit := interrupt.Exit
	interrupt.Exit = func(code int) { exited <- code }
	t.Cleanup(func() { interrupt.Exit = prevExit })

	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runMain(&stdout, &stderr, []string{"eval", "--url", "http://127.0.0.1:1", "--suite", "kmmlu", "--data-dir", evalData(t), "--out", t.TempDir()})
	}()
	waitFor(t, entered, "the run to start")
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor(t, firstSeen, "the first signal to reach the run")
	select {
	case code := <-exited:
		t.Fatalf("the first signal ended the process with %d", code)
	case <-time.After(100 * time.Millisecond):
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exited:
		if code != exitInterrupted {
			t.Errorf("the second signal exits %d, want %d", code, exitInterrupted)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second signal did not end the process")
	}
	close(release)
	<-done
	if !strings.Contains(stderr.String(), "second signal (SIGTERM): exiting at once") {
		t.Errorf("stderr:\n%s", stderr.String())
	}
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func hasWarning(tp *tape.Tape, want string) bool {
	for _, w := range tp.Summary.Warnings {
		if w == want {
			return true
		}
	}
	return false
}

// TestOnlyAVerbWithoutAScreenExitsOnASecondSignal: the terminal UIs restore the
// screen on their own way out, so an exit in the middle of it is for the verbs
// that run without one.
//
// Re-pinned 2026-12-06 (recgap, the review of cfc6e8b): the test said eval
// alone, with record and every screen false. A recording that runs plain joins
// eval. Derivation: both write their result once, at the end, and tape.Write
// writes a temporary file and renames it (internal/tape/io.go), so an exit at
// an arbitrary instant leaves no half tape. "Runs plain" is the mode that will
// run (recordRunsPlain): --tui with stdout on a terminal is a screen, --tui
// with stdout on a pipe or /dev/null falls back to plain. FAIL-first: with record out of
// secondSignalExits the plain rows below report false.
func TestOnlyAVerbWithoutAScreenExitsOnASecondSignal(t *testing.T) {
	tty, pipe, null := terminalStandIn(t), pipeStandIn(t), nullStandIn(t)
	for _, tc := range []struct {
		verb   string
		args   []string
		stdout *os.File
		want   bool
	}{
		{"eval", []string{"eval"}, pipe, true},
		{"eval", []string{"eval"}, tty, true},
		{"record", []string{"--url", "x"}, pipe, true},
		{"record", []string{"--url", "x"}, tty, true},
		{"record", []string{"--tui"}, tty, false},
		{"record", []string{"--tui"}, pipe, true},
		// recgap6, 2026-12-06: --tui on /dev/null is a plain run too, as record.go
		// asks isTerminalFile; a character device is not a terminal
		{"record", []string{"--tui"}, null, true},
		{"chat", []string{"chat"}, tty, false},
		{"chat", []string{"chat"}, pipe, false},
		{"play", []string{"play", "x.tape"}, tty, false},
		{"check", []string{"check"}, pipe, false},
	} {
		if got := secondSignalExits(tc.verb, tc.args, tc.stdout); got != tc.want {
			t.Errorf("secondSignalExits(%q, %q, tty=%v) = %v, want %v", tc.verb, tc.args, isTerminalFile(tc.stdout), got, tc.want)
		}
	}
}
