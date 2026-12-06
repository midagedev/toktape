package check

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/midagedev/toktape/internal/check/checktest"
)

// roundTripFunc is a transport written as a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// cancelOnRead is a response body that ends the run's context as the first
// read takes it: the stop lands after the transport has answered and before
// Run looks at ctx.
type cancelOnRead struct {
	r      io.Reader
	cancel context.CancelFunc
}

func (b *cancelOnRead) Read(p []byte) (int, error) {
	b.cancel()
	return b.r.Read(p)
}

func (b *cancelOnRead) Close() error { return nil }

// A case that failed by itself and met the stop in the same instant is a
// failure, kept (recgap4, 2026-12-06). Run broke off at any case that ended
// with an Error once ctx was done ("cut by the user"), so a 500 that the signal
// overlapped vanished: no record, and the run returned the context's Canceled
// in place of the refusal. The break is now the cancel's own spelling
// (server.IsCancelled), which an "HTTP 500" does not carry.
//
// FAIL-first: with the break back to `ctx.Err() != nil && rec.Error != ""` the
// run returns context.Canceled and no ErrNoAnswer.
func TestAFailureThatMetTheStopStaysAFailure(t *testing.T) {
	srv := checktest.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != ChatPath { // the probes go through the same client
			return http.DefaultTransport.RoundTrip(r)
		}
		return &http.Response{
			StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error",
			Header: http.Header{}, Request: r,
			Body: &cancelOnRead{r: strings.NewReader(`{"error":"boom"}`), cancel: cancel},
		}, nil
	})}
	tp, err := Run(ctx, Options{BaseURL: srv.URL, HTTP: hc})
	if tp != nil || !errors.Is(err, ErrNoAnswer) || !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("tape %v, err %v; want ErrNoAnswer naming the HTTP 500 and not the stop's", tp != nil, err)
	}
}

// A case the stop cut is neither answered nor failed: the first case is
// answered, the second is cut by a cancel (the transport ends the context and
// fails with words that name no cancel, as a closed connection does), and the
// tape holds the one answer and says it is partial; no record carries the cut.
//
// FAIL-first: with failure()'s cancel spelling removed the cut case is kept as
// a failed record and the tape holds two.
func TestACaseTheStopCutLeavesNoRecord(t *testing.T) {
	srv := checktest.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var n atomic.Int32
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != ChatPath || n.Add(1) == 1 { // the probes, and the first case
			return http.DefaultTransport.RoundTrip(r)
		}
		cancel()
		return nil, errors.New("read tcp 127.0.0.1:50000->127.0.0.1:8080: use of closed network connection")
	})}
	tp, err := Run(ctx, Options{BaseURL: srv.URL, HTTP: hc})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(tp.Checks) != 1 || tp.Checks[0].Error != "" {
		t.Fatalf("%d records (first error %q), want the 1 that was answered", len(tp.Checks), tp.Checks[0].Error)
	}
	if w := strings.Join(tp.Summary.Warnings, "\n"); !strings.Contains(w, "the run was cut after 1 of ") {
		t.Errorf("no warning says the run was cut:\n%s", w)
	}
}
