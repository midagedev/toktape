package recorder

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// lateCancel is a context whose Err turns Canceled when flag is set while its
// Done channel never closes: the stop arrives after the transport has handed
// the response back, in the instant between a request's end and the loop's
// look at ctx — an instant a real cancel cannot be aimed at, so the test sets
// it by hand.
type lateCancel struct {
	context.Context
	flag *atomic.Bool
}

func (l lateCancel) Err() error {
	if l.flag.Load() {
		return context.Canceled
	}
	return l.Context.Err()
}

// A request that failed by itself and met the stop in the same instant is a
// failure, kept (recgap4, 2026-12-06). The loop dropped any request that ended
// with an Error once ctx was done ("cut by the user"), so a server's 500 that
// the signal overlapped vanished from the run: no record, and a run that
// said "interrupted" or returned the context's error instead of the refusal.
// The drop is now the cancel's own spelling (server.IsCancelled), which a
// refusal does not carry.
//
// The server flags the stop just before it answers 500; the 500 then comes
// back through a transport that never saw the cancel.
//
// FAIL-first: with the drop back to `ctx.Err() != nil && rec.Error != ""` the
// run returns the context's Canceled, not the refusal.
func TestAFailureThatMetTheStopStaysAFailure(t *testing.T) {
	var flag atomic.Bool
	f := &fakeDecision{onRefuse: func() { flag.Store(true) }}
	srv := f.serve(t)
	o := testOpts(srv.URL)
	o.Suite, o.Repeats = []byte(`{"id":"boom","model":"m","state":"FAIL500","questions":{"n":{"type":"noul"}}}`), NoBurst
	_, err := RecordDecision(lateCancel{context.Background(), &flag}, o)
	if !errors.Is(err, ErrAllStreamsFailed) || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v, want the refusal (all streams failed, 500, boom) and not the stop's", err)
	}
}

// A request the stop cut is neither answered nor failed: it leaves no record,
// and a run it cut before anything was answered returns the stop (the context's
// Canceled), not "every request failed". The request is cut for real here, by
// a context that ends while the server is still thinking; PostSystemOne spells
// that cancel, and the loop drops it by the spelling.
//
// FAIL-first: with PostSystemOne's cancel spelling removed the cut request is a
// failed record and the run returns ErrAllStreamsFailed.
func TestARequestTheStopCutLeavesNoRecord(t *testing.T) {
	f := &fakeDecision{delay: 2 * time.Second}
	srv := f.serve(t)
	o := testOpts(srv.URL)
	o.Suite, o.Repeats = []byte(`{"id":"slow","model":"m","state":"fine","questions":{"n":{"type":"noul"}}}`), NoBurst
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	tp, err := RecordDecision(ctx, o)
	if tp != nil || !errors.Is(err, context.Canceled) || errors.Is(err, ErrAllStreamsFailed) {
		t.Errorf("tape %v, err %v; want the stop's Canceled and no tape", tp != nil, err)
	}
}
