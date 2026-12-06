package recorder

import (
	"context"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// markStopped keeps what the caller's stop cut off, and nothing else.
func TestMarkStopped(t *testing.T) {
	tok := func(n int) []tape.TokenEvent { return make([]tape.TokenEvent, n) }
	recs := []tape.RequestRecord{
		{Index: 0, Tokens: tok(5), Error: "context canceled"},                                       // cut by the stop, tokens
		{Index: 1, Error: "context canceled"},                                                       // cut by the stop, no tokens
		{Index: 2, Tokens: tok(9), Prompt: tape.PromptRecord{FinishReason: "stop"}},                 // finished first: the server's word stands
		{Index: 3, Tokens: tok(2), Error: "connection reset"},                                       // failed on its own, before the stop
		{Index: 4, Tokens: tok(4), Error: "context canceled", Prompt: tape.PromptRecord{Cut: true}}, // the clock's, already marked
	}
	stopped := []bool{true, true, true, false, true}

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
