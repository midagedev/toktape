package recorder

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// cancelled is the Error a stream the client cancelled carries, as
// internal/server writes it: the prefix, then how far the stream had got.
func cancelled(tokens int, cause string) string {
	if tokens == 0 {
		return server.CancelledPrefix + " before a token arrived: " + cause
	}
	return server.CancelledPrefix + " after " + strconv.Itoa(tokens) + " tokens: " + cause
}

// markStopped keeps what the caller's stop cut off, and nothing else.
func TestMarkStopped(t *testing.T) {
	tok := func(n int) []tape.TokenEvent { return make([]tape.TokenEvent, n) }
	recs := []tape.RequestRecord{
		{Index: 0, Tokens: tok(5), Error: cancelled(5, "interrupted by SIGTERM")},                                    // cut by the stop, tokens
		{Index: 1, Error: cancelled(0, "interrupted by SIGTERM")},                                                    // cut by the stop, no tokens
		{Index: 2, Tokens: tok(9), Prompt: tape.PromptRecord{FinishReason: "stop"}},                                  // finished first: the server's word stands
		{Index: 3, Tokens: tok(2), Error: "connection reset"},                                                        // failed on its own, before the stop
		{Index: 4, Tokens: tok(4), Error: "context canceled", Prompt: tape.PromptRecord{Cut: true}},                  // the clock's, already marked
		{Index: 5, Tokens: tok(3), Error: "server: the connection closed mid-answer after 3 tokens: unexpected EOF"}, // failed on its own, ended after the stop
	}
	stopped := []bool{true, true, true, false, true, true}

	ended := markStopped(recs, stopped)

	if ended != 2 {
		t.Errorf("ended = %d, want the 2 streams the stop cut (one with tokens, one without)", ended)
	}
	if !recs[0].Prompt.Cut || recs[0].Error != "" {
		t.Errorf("stream 0: cut %v, error %q; want cut, no error", recs[0].Prompt.Cut, recs[0].Error)
	}
	if recs[1].Prompt.Cut || recs[1].Error == "" {
		t.Errorf("stream 1 had no token: cut %v, error %q; want it left failed", recs[1].Prompt.Cut, recs[1].Error)
	}
	if recs[2].Prompt.Cut || recs[2].Prompt.FinishReason != "stop" {
		t.Errorf("stream 2 finished on its own and was marked: %+v", recs[2].Prompt)
	}
	if recs[3].Prompt.Cut || recs[3].Error != "connection reset" {
		t.Errorf("stream 3 failed on its own and was rewritten: cut %v, error %q", recs[3].Prompt.Cut, recs[3].Error)
	}
	if recs[4].Error != "context canceled" {
		t.Errorf("stream 4 was already the clock's and was touched: %q", recs[4].Error)
	}
	if recs[5].Prompt.Cut || !strings.HasPrefix(recs[5].Error, "server: the connection closed") {
		t.Errorf("stream 5 failed on its own and was covered as cut: cut %v, error %q", recs[5].Prompt.Cut, recs[5].Error)
	}
}

// A stream whose context was already done when it ended is the stop's only if
// its Error is the cancel the stop made (recgap2, 2026-12-06). One that dropped
// its connection or got an error event a moment before the signal reaches the
// same OnEnd with the caller's context done, so stopped[i] is true for it, and
// markStopped used to clear its Error and mark it cut: a real failure ("the
// server may have crashed") became a tape that says the caller stopped the run.
// It keeps its Error, is not cut and is not counted among the streams the stop
// ended, so a run of such streams is judged failed.
//
// FAIL-first: with the prefix check out of markStopped (markCut for every
// stopped stream with tokens) all three come back cut, error cleared, ended 3.
func TestMarkStoppedLeavesAFailureOfItsOwnThatEndedAfterTheStop(t *testing.T) {
	tok := func(n int) []tape.TokenEvent { return make([]tape.TokenEvent, n) }
	recs := []tape.RequestRecord{
		{Index: 0, Tokens: tok(3), Error: "server: the connection closed mid-answer after 3 tokens — the server may have crashed or been killed (out of memory is the usual cause); its log says which: unexpected EOF"},
		{Index: 1, Tokens: tok(2), Error: "stream ended without a finish chunk"},
		{Index: 2, Tokens: tok(4), Error: "connection reset"},
	}
	want := []string{recs[0].Error, recs[1].Error, recs[2].Error}

	ended := markStopped(recs, []bool{true, true, true})

	if ended != 0 {
		t.Errorf("ended = %d, want 0: none of these was ended by the stop", ended)
	}
	for i := range recs {
		if recs[i].Prompt.Cut || recs[i].Error != want[i] {
			t.Errorf("stream %d failed on its own and was rewritten: cut %v, error %q, want it left as %q", i, recs[i].Prompt.Cut, recs[i].Error, want[i])
		}
	}
	if !allFailed(recs) {
		t.Error("a run whose every stream failed on its own is a failed run, and the stop made no stream of it a kept one")
	}
}

// A stream with no token is the stop's only if its Error is the cancel
// (recgap3, 2026-12-06). markStopped counted every zero-token stream the stop
// reached as ended, so a stream that was refused, or whose connection failed, a
// moment before the signal made the run "interrupted before a stream answered":
// the failure was never reported, and the hint said nothing of the server.
// These streams end with the caller's context already done, like any that
// failed within the window before the stop; they keep their Error, are not
// counted among the ones the stop ended, and a run of them is a failed run.
//
// FAIL-first: with the zero-token streams counted ended again (the cancel check
// only in front of the markCut of a stream with tokens) ended is 3, the first
// case reads as a stop and the run is not judged failed.
func TestMarkStoppedLeavesAZeroTokenFailureOfItsOwn(t *testing.T) {
	recs := []tape.RequestRecord{
		{Index: 0, Error: "server: POST /v1/chat/completions: 500 Internal Server Error: no"},
		{Index: 1, Error: `server: POST /v1/chat/completions: Post "http://127.0.0.1:1/v1/chat/completions": dial tcp 127.0.0.1:1: connect: connection refused`},
		{Index: 2, Error: "stream ended without a finish chunk"},
	}
	want := []string{recs[0].Error, recs[1].Error, recs[2].Error}

	ended := markStopped(recs, []bool{true, true, true})

	if ended != 0 {
		t.Errorf("ended = %d, want 0: none of these streams was ended by the stop", ended)
	}
	for i := range recs {
		if recs[i].Prompt.Cut || recs[i].Error != want[i] {
			t.Errorf("stream %d failed on its own and was rewritten: cut %v, error %q, want %q", i, recs[i].Prompt.Cut, recs[i].Error, want[i])
		}
	}
	if !allFailed(recs) {
		t.Error("a run whose every stream failed on its own, with no token, is a failed run")
	}
}

// And the other half: a zero-token stream the stop did cut, whether the POST was
// cut before the server answered or the body read after its headers, is
// counted ended, and is left failed — nothing of it exists to keep. Beside a
// zero-token failure of its own it is the only one counted, so the run is a
// stop with nothing kept and says so ("before a stream answered").
//
// FAIL-first: with the stop's zero-token streams not counted (a `continue` for
// a stream with no tokens) ended is 0 and a Ctrl-C before the first token is
// reported as every stream failing, with the exit and the hint of a crashed
// server.
func TestMarkStoppedCountsAZeroTokenCancel(t *testing.T) {
	recs := []tape.RequestRecord{
		{Index: 0, Error: cancelled(0, `Post "http://127.0.0.1:1/v1/chat/completions": interrupted by SIGTERM`)},
		{Index: 1, Error: cancelled(0, "interrupted by SIGTERM")},
		{Index: 2, Error: "server: POST /v1/chat/completions: 500 Internal Server Error: no"},
	}
	want := []string{recs[0].Error, recs[1].Error, recs[2].Error}

	ended := markStopped(recs, []bool{true, true, true})

	if ended != 2 {
		t.Errorf("ended = %d, want the 2 streams the stop cut", ended)
	}
	for i := range recs {
		if recs[i].Prompt.Cut || recs[i].Error != want[i] {
			t.Errorf("stream %d had no token and was rewritten: cut %v, error %q, want %q", i, recs[i].Prompt.Cut, recs[i].Error, want[i])
		}
	}
	if !allFailed(recs) {
		t.Error("no stream has a token, so none is kept")
	}
}

// The clock's cut applies the same rule as the stop's (recgap3, 2026-12-06): a
// stream in the clock's live snapshot whose Error is not the cancel failed
// before the cancel reached it — its connection dropped, an error event came —
// and markCut cleared that Error, putting a failure that may be the server
// crashing into a tape that says the budget ended the run. It keeps its Error
// and is not marked, with tokens or without; a stream with the cancel's own
// Error, or none, is marked as before.
//
// FAIL-first: with the cancelOrClean check out of markCut, streams 1, 2 and 4
// come back cut with the Error cleared, and 5 streams are marked.
func TestMarkCutLeavesAFailureOfItsOwn(t *testing.T) {
	tok := func(n int) []tape.TokenEvent { return make([]tape.TokenEvent, n) }
	recs := []tape.RequestRecord{
		{Index: 0, Tokens: tok(5), Error: cancelled(5, "context canceled")},                               // cut by the clock
		{Index: 1, Tokens: tok(3), Error: "server: the connection closed mid-answer after 3 tokens: EOF"}, // dropped just before the cut
		{Index: 2, Tokens: tok(2), Error: "stream ended without a finish chunk"},                          // ended badly before the cut
		{Index: 3, Error: cancelled(0, "context canceled")},                                               // cut by the clock, no token yet
		{Index: 4, Error: "server: POST /v1/chat/completions: 500 Internal Server Error: no"},             // refused just before the cut
		{Index: 5, Tokens: tok(4)}, // no Error at all
	}
	live := []bool{true, true, true, true, true, true}
	want := []string{"", recs[1].Error, recs[2].Error, "", recs[4].Error, ""}

	n := markCut(recs, live)

	if n != 3 {
		t.Errorf("markCut marked %d streams, want the 3 the clock cut (0, 3 and 5)", n)
	}
	for i := range recs {
		if recs[i].Error != want[i] {
			t.Errorf("stream %d: error %q, want %q", i, recs[i].Error, want[i])
		}
		if wantCut := want[i] == ""; recs[i].Prompt.Cut != wantCut {
			t.Errorf("stream %d: cut %v, want %v", i, recs[i].Prompt.Cut, wantCut)
		}
	}
}

func TestInterruptedWords(t *testing.T) {
	for _, tc := range []struct {
		e              Interrupted
		detail, errmsg string
	}{
		{Interrupted{Reason: "interrupted by SIGTERM", Tokens: 37, Kept: 1, Sent: 1},
			"after 37 tokens on 1 stream", "interrupted by SIGTERM after 37 tokens on 1 stream"},
		{Interrupted{Reason: "interrupted by SIGHUP", Tokens: 120, Kept: 4, Sent: 4},
			"after 120 tokens on 4 streams", "interrupted by SIGHUP after 120 tokens on 4 streams"},
		{Interrupted{Reason: "interrupted", Tokens: 90, Kept: 3, Sent: 4},
			"after 90 tokens on 3 of 4 streams", "interrupted after 90 tokens on 3 of 4 streams"},
		{Interrupted{Reason: "interrupted by SIGINT", Tokens: 12, Kept: 2, Sent: 2, Round: 2, Rounds: 5},
			"after 12 tokens on 2 streams in round 2 of 5", "interrupted by SIGINT after 12 tokens on 2 streams in round 2 of 5"},
		{Interrupted{Reason: "interrupted by SIGTERM"},
			"", "interrupted by SIGTERM before a stream answered"}, // nothing kept: no detail is read
	} {
		if got := tc.e.Detail(); tc.detail != "" && got != tc.detail {
			t.Errorf("Detail() = %q, want %q", got, tc.detail)
		}
		if got := tc.e.Error(); got != tc.errmsg {
			t.Errorf("Error() = %q, want %q", got, tc.errmsg)
		}
	}
	e := Interrupted{Reason: "interrupted by SIGTERM", Tokens: 3, Kept: 1, Sent: 1}
	if got, want := e.Marker(), "stopped after 3 tokens on 1 stream: interrupted by SIGTERM"; got != want {
		t.Errorf("Marker() = %q, want %q", got, want)
	}
}

// finishedRecords is the shapes a stream can have after its finish chunk when
// the run is stopped or the clock cuts it: the cancel reached it before
// "[DONE]" (the Error internal/server writes for a cancel), the connection
// dropped after the word, an error that is neither, and a stream that closed
// cleanly. Only the first is the stop's doing, and only it is whole.
func finishedRecords() []tape.RequestRecord {
	tok := func(n int) []tape.TokenEvent { return make([]tape.TokenEvent, n) }
	word := tape.PromptRecord{FinishReason: "stop"}
	return []tape.RequestRecord{
		{Index: 0, Tokens: tok(3), Prompt: word, Error: "server: the stream was cancelled after 3 tokens: interrupted by SIGTERM"},
		{Index: 1, Tokens: tok(3), Prompt: word, Error: "server: the stream was cancelled after 3 tokens: context canceled"},
		{Index: 2, Tokens: tok(3), Prompt: word, Error: "server: the connection closed mid-answer after 3 tokens — the server may have crashed or been killed (out of memory is the usual cause); its log says which: unexpected EOF"},
		{Index: 3, Tokens: tok(3), Prompt: word, Error: "connection reset"},
		{Index: 4, Tokens: tok(3), Prompt: word},
	}
}

func checkFinishedRecords(t *testing.T, recs []tape.RequestRecord, ended int) {
	t.Helper()
	if ended != 0 {
		t.Errorf("ended = %d, want 0: every stream here had the server's finish word, so the stop cut none of them", ended)
	}
	for i := 0; i < 2; i++ {
		if recs[i].Error != "" || recs[i].Prompt.Cut || recs[i].Prompt.FinishReason != "stop" || len(recs[i].Tokens) != 3 {
			t.Errorf("stream %d had its finish word and only a cancel after it: error %q, cut %v, finish %q, %d tokens; want it whole",
				i, recs[i].Error, recs[i].Prompt.Cut, recs[i].Prompt.FinishReason, len(recs[i].Tokens))
		}
	}
	if recs[2].Error == "" || recs[3].Error != "connection reset" {
		t.Errorf("a stream that failed after its finish word in another way was cleared: %q, %q", recs[2].Error, recs[3].Error)
	}
	for i := 2; i < 5; i++ {
		if recs[i].Prompt.Cut {
			t.Errorf("stream %d was marked cut", i)
		}
	}
}

// A stream with the server's finish word and a cancel after it is whole, and
// the run it was in is not "before a stream answered" (recgap, 2026-12-06,
// the review of cfc6e8b). FAIL-first: with markStopped skipping every stream
// that has a finish word, stream 0 and 1 keep their Error.
func TestMarkStoppedKeepsAFinishedAnswerTheCancelCaught(t *testing.T) {
	recs := finishedRecords()
	ended := markStopped(recs, []bool{true, true, true, true, true})
	checkFinishedRecords(t, recs, ended)
}

// The clock's cut has the same shape: the finish chunk arrived, the budget
// ran out before "[DONE]". FAIL-first the same way, in markCut.
func TestMarkCutKeepsAFinishedAnswerTheCancelCaught(t *testing.T) {
	recs := finishedRecords()
	cut := markCut(recs, []bool{true, true, true, true, true})
	checkFinishedRecords(t, recs, cut)
}

// A stream is a stop's only if the caller's context was already done when it
// ended: OnEnd reads that at the instant the stream stops. One that ended
// first, on its own, stays its own, whatever happens to the context after
// (the window between a stream ending and the stop being judged).
// FAIL-first: with `st.stopped[i] = st.caller != nil` the first stream reads
// as stopped.
func TestOnEndRecordsWhetherTheCallerHadStopped(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	st := newState(2, nil, nil)
	st.caller = ctx

	st.hooks(0).OnEnd() // ended on its own, before the stop
	cancel(context.Canceled)
	st.hooks(1).OnEnd() // ended with the context already done

	got := st.stoppedSnapshot()
	if got[0] || !got[1] {
		t.Errorf("stopped = %v, want [false true]: only the stream that ended after the stop is the stop's", got)
	}
}
