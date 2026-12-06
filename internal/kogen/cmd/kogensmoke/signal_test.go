//go:build !windows

package main

import (
	"bytes"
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

	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/kogen"
	"github.com/midagedev/toktape/internal/tape"
)

// TestMain lets the test binary stand in for the command: the signal test
// below runs it as a child process and signals that, because the exit path
// (tape, line, code) is main's own.
func TestMain(m *testing.M) {
	if os.Getenv("KOGENSMOKE_AS_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestSIGTERMKeepsTheFinishedItems (evalsig, 2026-12-06): a run stopped by
// SIGTERM after k items wrote nothing before, and every graded item was lost.
// Now the tape holds exactly the k finished items, says it is partial, one
// line names the signal, the items and the file, and the exit code is 6.
func TestSIGTERMKeepsTheFinishedItems(t *testing.T) {
	signalKeepsTheFinishedItems(t, syscall.SIGTERM, "SIGTERM")
}

// TestSIGHUPKeepsTheFinishedItems (recsig, 2026-12-06): the smoke runs for
// hours over ssh, and a dropped connection hangs the process up. It is a stop
// like SIGTERM: red with SIGHUP out of Watch's set, where the child dies by
// the signal and writes nothing.
func TestSIGHUPKeepsTheFinishedItems(t *testing.T) {
	signalKeepsTheFinishedItems(t, syscall.SIGHUP, "SIGHUP")
}

func signalKeepsTheFinishedItems(t *testing.T, sig syscall.Signal, name string) {
	const k = 4
	n := len(kogen.Items())
	var proc atomic.Pointer[os.Process]
	var asked atomic.Int32
	var cancelled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // a Go server sees a gone client only after the body is read
		switch i := asked.Add(1); {
		case i <= k:
			_, _ = w.Write(chat("봄이 왔습니다. 꽃이 핍니다. 새가 웁니다.", "stop"))
		case i == k+1:
			// the item in flight: signal the child, then hang until it goes away
			if err := proc.Load().Signal(sig); err != nil {
				t.Error(err)
			}
			select {
			case <-r.Context().Done():
				cancelled.Store(true)
			case <-time.After(5 * time.Second):
			}
		default:
			_, _ = w.Write(chat("봄이 왔습니다.", "stop"))
		}
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "k"+tape.Ext)
	cmd := exec.Command(os.Args[0], "--base-url", srv.URL, "--model", "m", "--out", path)
	cmd.Env = append(os.Environ(), "KOGENSMOKE_AS_MAIN=1")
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
		t.Fatalf("the tape holds %d items, want exactly the %d finished", len(tp.Evals), k)
	}
	for i, r := range tp.Evals {
		if r.Index != i || r.Error != "" {
			t.Errorf("item %d: index %d, error %q", i, r.Index, r.Error)
		}
	}
	marker := fmt.Sprintf("stopped after %d of %d items: interrupted by %s", k, n, name)
	if len(tp.Summary.Warnings) != 1 || tp.Summary.Warnings[0] != marker {
		t.Errorf("warnings %q, want [%q]", tp.Summary.Warnings, marker)
	}
	var lines []string
	for _, l := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(l, "kogensmoke:") {
			lines = append(lines, l)
		}
	}
	want := fmt.Sprintf("kogensmoke: interrupted by %s after %d of %d items; partial tape %s", name, k, n, path)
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

// TestBrokenStdoutKeepsTheFinishedItems (recgap2, 2026-12-06): the smoke prints
// a line per item to stdout while it runs, and a dropped ssh with no pty is not
// a SIGHUP, it is a stdout that lost its reader. The first line written after
// it killed the process with the signal, the graded items unwritten (nothing
// had been through a handler: main wrote to os.Stdout directly). Now a failed
// write is the same stop as a signal: the tape holds the items finished, says
// it is partial, one line names SIGPIPE, the items and the file, and the exit
// code is 6.
//
// The reader goes away while item k+1 is in flight, and that item is answered,
// so its line is the first write that fails; the tape then holds k+1 items.
// FAIL-first: with the child's stdout the raw os.Stdout again (no WatchPipe),
// the child ends by SIGPIPE and the tape is missing.
func TestBrokenStdoutKeepsTheFinishedItems(t *testing.T) {
	const k = 4
	n := len(kogen.Items())
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if asked.Add(1) == k+1 {
			_ = outR.Close() // the session drops with item k+1 in flight
		}
		_, _ = w.Write(chat("봄이 왔습니다. 꽃이 핍니다. 새가 웁니다.", "stop"))
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "k"+tape.Ext)
	cmd := exec.Command(os.Args[0], "--base-url", srv.URL, "--model", "m", "--out", path)
	cmd.Env = append(os.Environ(), "KOGENSMOKE_AS_MAIN=1")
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
		t.Fatalf("the tape holds %d items, want the %d finished (the one in flight was answered)", len(tp.Evals), k+1)
	}
	for i, r := range tp.Evals {
		if r.Index != i || r.Error != "" {
			t.Errorf("item %d: index %d, error %q", i, r.Index, r.Error)
		}
	}
	marker := fmt.Sprintf("stopped after %d of %d items: interrupted by SIGPIPE", k+1, n)
	if len(tp.Summary.Warnings) != 1 || tp.Summary.Warnings[0] != marker {
		t.Errorf("warnings %q, want [%q]", tp.Summary.Warnings, marker)
	}
	var lines []string
	for _, l := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(l, "kogensmoke:") {
			lines = append(lines, l)
		}
	}
	want := fmt.Sprintf("kogensmoke: interrupted by SIGPIPE after %d of %d items; partial tape %s", k+1, n, path)
	if len(lines) != 1 || lines[0] != want {
		t.Errorf("the stop line(s) %q, want one: %q", lines, want)
	}
	if got := asked.Load(); got != k+1 {
		t.Errorf("%d requests reached the server, want %d (no item is asked after the stop)", got, k+1)
	}
}
