package recorder

import (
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
