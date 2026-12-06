//go:build !windows

package interrupt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// survive keeps the test process alive when the handler under test is missing:
// without it the signal this test sends itself would end the whole test
// binary, and a broken handler would read as a crash, not as a failed
// assertion.
func survive(t *testing.T) {
	t.Helper()
	guard := make(chan os.Signal, 4)
	signal.Notify(guard, os.Interrupt, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(guard) })
}

func send(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatal(err)
	}
}

func waitDone(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the context did not end within 5 s of the signal")
	}
}

func TestWatchCancelsWithTheSignalAsCause(t *testing.T) {
	for _, tc := range []struct {
		sig  syscall.Signal
		name string
	}{{syscall.SIGTERM, "SIGTERM"}, {syscall.SIGINT, "SIGINT"}} {
		t.Run(tc.name, func(t *testing.T) {
			survive(t)
			ctx, stop := Watch(context.Background(), &bytes.Buffer{}, Options{})
			defer stop()
			if Cause(ctx) != nil || Reason(ctx) != "interrupted" {
				t.Fatalf("a live context: cause %v, reason %q", Cause(ctx), Reason(ctx))
			}
			send(t, tc.sig)
			waitDone(t, ctx)
			if c := Cause(ctx); c == nil || c.Sig != tc.sig {
				t.Errorf("cause %v, want %s", c, tc.name)
			}
			if got, want := Reason(ctx), "interrupted by "+tc.name; got != want {
				t.Errorf("reason %q, want %q", got, want)
			}
		})
	}
}

func TestStopWithoutASignalIsNotASignal(t *testing.T) {
	ctx, stop := Watch(context.Background(), &bytes.Buffer{}, Options{SecondExits: true})
	stop()
	stop() // twice is fine
	if ctx.Err() == nil || Cause(ctx) != nil || Reason(ctx) != "interrupted" {
		t.Errorf("after stop: err %v, cause %v, reason %q", ctx.Err(), Cause(ctx), Reason(ctx))
	}
}

// exitSpy replaces Exit for one test and records its codes.
type exitSpy struct {
	mu    sync.Mutex
	codes []int
	hit   chan struct{}
}

func spyOnExit(t *testing.T) *exitSpy {
	t.Helper()
	spy := &exitSpy{hit: make(chan struct{}, 4)}
	prev := Exit
	Exit = func(code int) {
		spy.mu.Lock()
		spy.codes = append(spy.codes, code)
		spy.mu.Unlock()
		spy.hit <- struct{}{}
	}
	t.Cleanup(func() { Exit = prev })
	return spy
}

func TestSecondSignalExitsAtOnce(t *testing.T) {
	survive(t)
	spy := spyOnExit(t)
	var out bytes.Buffer
	ctx, stop := Watch(context.Background(), &out, Options{SecondExits: true})
	defer stop()

	send(t, syscall.SIGTERM)
	waitDone(t, ctx)
	select {
	case <-spy.hit:
		t.Fatal("the first signal ended the process")
	case <-time.After(100 * time.Millisecond):
	}

	send(t, syscall.SIGINT)
	select {
	case <-spy.hit:
	case <-time.After(5 * time.Second):
		t.Fatal("the second signal did not end the process")
	}
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.codes) != 1 || spy.codes[0] != ExitCode {
		t.Errorf("exit codes %v, want [%d]", spy.codes, ExitCode)
	}
	if !strings.Contains(out.String(), "second signal (SIGINT): exiting at once") {
		t.Errorf("the line on the stream: %q", out.String())
	}
}

func TestSecondSignalIsAbsorbedWithoutTheOptIn(t *testing.T) {
	survive(t)
	spy := spyOnExit(t)
	ctx, stop := Watch(context.Background(), &bytes.Buffer{}, Options{})
	defer stop()
	send(t, syscall.SIGTERM)
	waitDone(t, ctx)
	send(t, syscall.SIGTERM)
	select {
	case <-spy.hit:
		t.Fatal("a second signal ended a run that did not opt in")
	case <-time.After(300 * time.Millisecond):
	}
}

// TestARequestCutByASignalIsStillCanceled: net/http returns the context's
// cause for a request a cancelled context cut off, so the cause must answer
// errors.Is(err, context.Canceled) or every "the caller stopped this" check in
// the repo reads a signal as a server failure.
func TestARequestCutByASignalIsStillCanceled(t *testing.T) {
	survive(t)
	hung := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(hung)
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, stop := Watch(context.Background(), &bytes.Buffer{}, Options{})
	defer stop()
	errc := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		errc <- err
	}()
	<-hung
	send(t, syscall.SIGTERM)
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the request's error %v does not match context.Canceled", err)
		}
		if !strings.Contains(err.Error(), "interrupted by SIGTERM") {
			t.Errorf("the request's error %q does not name the signal", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request was not cut off")
	}
}

// SIGHUP is a dropped ssh (recsig, 2026-12-06). With Options.Hangup it stops
// the run like the other two and the cause names it; without it the run does
// not take the signal at all.

func TestHangupStopsARunThatOptedIn(t *testing.T) {
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("SIGHUP is ignored in this test process (nohup), so Watch rightly leaves it alone")
	}
	guard := make(chan os.Signal, 4)
	signal.Notify(guard, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(guard) })

	ctx, stop := Watch(context.Background(), &bytes.Buffer{}, Options{Hangup: true})
	defer stop()
	send(t, syscall.SIGHUP)
	waitDone(t, ctx)
	if c := Cause(ctx); c == nil || c.Sig != syscall.SIGHUP {
		t.Errorf("cause %v, want SIGHUP", c)
	}
	if got, want := Reason(ctx), "interrupted by SIGHUP"; got != want {
		t.Errorf("reason %q, want %q", got, want)
	}
	if !errors.Is(context.Cause(ctx), context.Canceled) {
		t.Error("a hangup does not unwrap to context.Canceled")
	}
}

func TestHangupIsLeftAloneWithoutTheOptIn(t *testing.T) {
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("SIGHUP is ignored in this test process (nohup)")
	}
	// The guard keeps the test binary alive when nobody else takes the signal
	// (the default would end it); it is not Watch.
	guard := make(chan os.Signal, 4)
	signal.Notify(guard, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(guard) })

	ctx, stop := Watch(context.Background(), &bytes.Buffer{}, Options{})
	defer stop()
	send(t, syscall.SIGHUP)
	select {
	case <-guard:
	case <-time.After(5 * time.Second):
		t.Fatal("the guard never saw the signal")
	}
	select {
	case <-ctx.Done():
		t.Errorf("a run that did not opt in was stopped by SIGHUP: %v", Cause(ctx))
	case <-time.After(300 * time.Millisecond):
	}
}

// TestHangupStaysIgnoredUnderNohup: a process started with SIGHUP ignored
// (nohup) keeps ignoring it. signal.Notify would replace the ignore with a
// handler, and a run someone detached on purpose would stop when the terminal
// closed.
func TestHangupStaysIgnoredUnderNohup(t *testing.T) {
	signal.Ignore(syscall.SIGHUP)
	t.Cleanup(func() { signal.Reset(syscall.SIGHUP) })
	if !signal.Ignored(syscall.SIGHUP) {
		t.Skip("this platform does not report an ignored SIGHUP")
	}
	ctx, stop := Watch(context.Background(), &bytes.Buffer{}, Options{Hangup: true})
	defer stop()
	if !signal.Ignored(syscall.SIGHUP) {
		t.Fatal("Watch took over a SIGHUP the process was started ignoring")
	}
	send(t, syscall.SIGHUP)
	select {
	case <-ctx.Done():
		t.Errorf("an ignored SIGHUP stopped the run: %v", Cause(ctx))
	case <-time.After(300 * time.Millisecond):
	}
}

// A failed write to a watched writer is a stop (recgap, 2026-12-06): the
// context ends with SIGPIPE as its cause, the same shape as the other stops. A
// write on a live pipe, and a failure that is not a broken pipe, are not.
func TestWatchPipeStopsOnABrokenWrite(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, wrap, release := WatchPipe(context.Background())
	defer release()
	pw := wrap(w)

	if _, err := pw.Write([]byte("x")); err != nil {
		t.Fatalf("a write on a live pipe failed: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("a write on a live pipe stopped the run: %v", Cause(ctx))
	}
	_ = r.Close()
	if _, err := pw.Write([]byte("y")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("the write on a closed pipe returned %v, want EPIPE (the caller still sees the error)", err)
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("a broken pipe did not end the run")
	}
	if c := Cause(ctx); c == nil || c.Sig != syscall.SIGPIPE {
		t.Errorf("cause %v, want SIGPIPE", c)
	}
	if got, want := Reason(ctx), "interrupted by SIGPIPE"; got != want {
		t.Errorf("reason %q, want %q", got, want)
	}
	if !errors.Is(context.Cause(ctx), context.Canceled) {
		t.Error("a broken pipe does not unwrap to context.Canceled")
	}
}

type failingWriter struct{ err error }

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

func TestWatchPipeLeavesOtherWriteErrorsAlone(t *testing.T) {
	ctx, wrap, release := WatchPipe(context.Background())
	defer release()
	for _, err := range []error{io.ErrShortWrite, syscall.ENOSPC, syscall.EBADF} {
		if _, got := wrap(failingWriter{err}).Write([]byte("x")); !errors.Is(got, err) {
			t.Errorf("the write returned %v, want %v unchanged", got, err)
		}
	}
	if ctx.Err() != nil {
		t.Errorf("a write error that is not a broken pipe stopped the run: %v", Cause(ctx))
	}
}

// The signal alone is not the evidence: os/signal documents that a notified
// SIGPIPE arrives for a broken write on any descriptor, and a socket the HTTP
// client wrote to after its server went away is no reason to stop a run.
func TestWatchPipeIgnoresTheSignalItself(t *testing.T) {
	ctx, _, release := WatchPipe(context.Background())
	defer release()
	send(t, syscall.SIGPIPE)
	select {
	case <-ctx.Done():
		t.Errorf("a SIGPIPE with no failed write on a watched writer stopped the run: %v", Cause(ctx))
	case <-time.After(300 * time.Millisecond):
	}
}

func TestWatchPipeReleaseIsIdempotent(t *testing.T) {
	ctx, _, release := WatchPipe(context.Background())
	release()
	release()
	if !errors.Is(context.Cause(ctx), context.Canceled) || Cause(ctx) != nil {
		t.Errorf("a released run's cause is %v, want a plain cancellation", context.Cause(ctx))
	}
}

func TestNameSpellsSIGPIPE(t *testing.T) {
	if got := Name(syscall.SIGPIPE); got != "SIGPIPE" {
		t.Errorf("Name(SIGPIPE) = %q", got)
	}
}

// IsReason is the reading of what Reason writes, so the card's test of a stop
// marker and the writers of the marker cannot drift apart.
func TestIsReasonReadsWhatReasonWrites(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	signalled, cancelSig := context.WithCancelCause(context.Background())
	cancelSig(&Signal{Sig: syscall.SIGHUP})
	piped, cancelPipe := context.WithCancelCause(context.Background())
	cancelPipe(&Signal{Sig: syscall.SIGPIPE})
	for name, ctx := range map[string]context.Context{"cancelled": cancelled, "SIGHUP": signalled, "SIGPIPE": piped} {
		if got := Reason(ctx); !IsReason(got) {
			t.Errorf("%s: IsReason(%q) = false, want true", name, got)
		}
	}
	for _, not := range []string{"", "5 errors in a row, the server is unusable", "the interrupted run", "interrupted by", "Interrupted"} {
		if IsReason(not) {
			t.Errorf("IsReason(%q) = true, want false", not)
		}
	}
}

// brokenWrite makes the stop a broken pipe does: a write through the writer
// WatchPipe wrapped fails with EPIPE.
func brokenWrite(t *testing.T, wrap func(io.Writer) io.Writer) {
	t.Helper()
	if _, err := wrap(failingWriter{syscall.EPIPE}).Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("the write returned %v, want EPIPE", err)
	}
}

// A pipe stop is a first stop (recgap2, 2026-12-06): the SIGTERM that comes
// after it is the second signal and ends the process at once. Before, Watch's
// goroutine still waited for a first signal, absorbed this one as that, and a
// run that was already stopping on a dead pipe and did not finish had no way
// out but SIGKILL. FAIL-first: with the latch not fired by pipeWriter the exit
// never comes.
func TestSignalAfterAPipeStopIsTheSecond(t *testing.T) {
	survive(t)
	spy := spyOnExit(t)
	var out bytes.Buffer
	ctx, stop := Watch(context.Background(), &out, Options{SecondExits: true})
	defer stop()
	ctx, wrap, release := WatchPipe(ctx)
	defer release()

	brokenWrite(t, wrap)
	waitDone(t, ctx)
	if c := Cause(ctx); c == nil || c.Sig != syscall.SIGPIPE {
		t.Fatalf("cause %v, want SIGPIPE", c)
	}
	select {
	case <-spy.hit:
		t.Fatal("the pipe stop ended the process")
	case <-time.After(100 * time.Millisecond):
	}

	send(t, syscall.SIGTERM)
	select {
	case <-spy.hit:
	case <-time.After(5 * time.Second):
		t.Fatal("a SIGTERM after a pipe stop was absorbed as the first signal")
	}
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.codes) != 1 || spy.codes[0] != ExitCode {
		t.Errorf("exit codes %v, want [%d]", spy.codes, ExitCode)
	}
	if !strings.Contains(out.String(), "second signal (SIGTERM): exiting at once") {
		t.Errorf("the line on the stream: %q", out.String())
	}
}

// The other order is not a second stop: a signal first, then the pipe breaks
// (the ssh dropped while the run was winding down) is one stop and one more
// event, and only a signal can end the process.
func TestPipeStopAfterASignalIsNotASecondSignal(t *testing.T) {
	survive(t)
	spy := spyOnExit(t)
	ctx, stop := Watch(context.Background(), &bytes.Buffer{}, Options{SecondExits: true})
	defer stop()
	ctx, wrap, release := WatchPipe(ctx)
	defer release()

	send(t, syscall.SIGTERM)
	waitDone(t, ctx)
	brokenWrite(t, wrap)
	select {
	case <-spy.hit:
		t.Fatal("a broken pipe after a signal ended the process")
	case <-time.After(300 * time.Millisecond):
	}
	if c := Cause(ctx); c == nil || c.Sig != syscall.SIGTERM {
		t.Errorf("cause %v, want the first stop (SIGTERM)", c)
	}
	send(t, syscall.SIGTERM)
	select {
	case <-spy.hit:
	case <-time.After(5 * time.Second):
		t.Fatal("the second signal did not end the process")
	}
}

// Without the opt-in the pipe stop changes nothing about signals: a screen
// restores itself on its own way out, and a second signal does not cut that.
func TestSignalAfterAPipeStopIsAbsorbedWithoutTheOptIn(t *testing.T) {
	survive(t)
	spy := spyOnExit(t)
	ctx, stop := Watch(context.Background(), &bytes.Buffer{}, Options{})
	defer stop()
	ctx, wrap, release := WatchPipe(ctx)
	defer release()

	brokenWrite(t, wrap)
	waitDone(t, ctx)
	send(t, syscall.SIGTERM)
	select {
	case <-spy.hit:
		t.Fatal("a signal ended a run that did not opt in")
	case <-time.After(300 * time.Millisecond):
	}
}
