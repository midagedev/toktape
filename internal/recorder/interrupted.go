package recorder

import (
	"context"
	"fmt"

	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/tape"
)

// A recording the caller stops keeps its streams (recsig, 2026-12-06).
//
// Before this, a SIGTERM in the middle of a stream cancelled every live
// request, the read loops returned "context canceled" in each record's Error,
// RunConcurrent reported that every stream had failed, and the run ended as
// ErrAllStreamsFailed: exit 3, no tape, and a hint that the server may have
// crashed. The clock's cut had solved the same problem for a budget — a cut
// stream is marked (markCut) and a run whose every stream was cut is a run —
// and a chat turn the user stopped had solved it for a conversation. The
// caller's stop is the third owner of the same mark, and it uses the same
// function: the tokens that arrived are the server's own, so the rate over
// them is a measurement, and only the final chunk is missing.
//
// What differs from the clock is how the run learns which streams the stop
// ended. The clock decides to cut and so can take the live set at that
// instant. A signal arrives from outside, so state asks each stream, as it
// ends, whether the caller's context was already done (state.stopped).

// Interrupted is how a recording the caller stopped is reported.
//
// Record returns it with a tape when at least one stream answered: the tape
// holds the streams so far, marked in its Warnings (Marker), and the error
// says the run is partial. With no stream answered there is nothing to keep
// and the tape is nil. It is not an ErrAllStreamsFailed: nothing failed, the
// caller stopped the run, and a caller that branches on the two must be able
// to tell them apart. It unwraps to the context's cause, so
// errors.Is(err, context.Canceled) holds for a signal (internal/interrupt).
type Interrupted struct {
	// Cause is the cancellation's cause: an *interrupt.Signal for a signal.
	Cause error
	// Reason is Cause as a phrase: "interrupted by SIGTERM", or "interrupted"
	// for any other cancellation (the screen closed by q).
	Reason string
	// Tokens is the tokens the answered streams hold, Kept how many streams
	// answered (finished on their own or kept as cut) and Sent how many were
	// sent. Kept 0 means no tape.
	Tokens, Kept, Sent int
	// Round and Rounds are the rounds sent and the rounds planned, in a run
	// of several; both 0 in a single-round run.
	Round, Rounds int
}

func (e *Interrupted) Error() string {
	if e.Kept == 0 {
		return e.Reason + " before a stream answered"
	}
	return e.Reason + " " + e.Detail()
}

// Unwrap makes the stop a cancellation to every caller that asks.
func (e *Interrupted) Unwrap() error { return e.Cause }

// Detail is what the run holds, as the end of the sentence the one line and
// the marker share: "after 37 tokens on 1 stream", "after 120 tokens on 3 of
// 4 streams in round 2 of 5".
func (e *Interrupted) Detail() string {
	streams := fmt.Sprintf("%d of %d streams", e.Kept, e.Sent)
	switch {
	case e.Kept == e.Sent && e.Sent == 1:
		streams = "1 stream"
	case e.Kept == e.Sent:
		streams = fmt.Sprintf("%d streams", e.Kept)
	}
	out := fmt.Sprintf("after %d tokens on %s", e.Tokens, streams)
	if e.Rounds > 1 {
		out += fmt.Sprintf(" in round %d of %d", e.Round, e.Rounds)
	}
	return out
}

// Marker is the sentence the tape's Warnings carry, in the wording of
// toktape eval's ("stopped after 3 of 12 items: interrupted by SIGTERM"): a
// reader of the file alone cannot take the run for a whole one, and the card
// prints it with the other caveats.
func (e *Interrupted) Marker() string {
	return fmt.Sprintf("stopped %s: %s", e.Detail(), e.Reason)
}

// markStopped keeps what the caller's stop cut off, and returns how many
// streams it ended. A stream that arrived with tokens becomes a cut record
// (markCut); one with none stays failed, because nothing of it exists to keep.
// A stream the stop did not end — it finished earlier, failed on its own, or
// carries the server's finish word — is left alone. The last is kept whole
// even when the cancel reached it between the finish chunk and "[DONE]"
// (keepFinished): the stop cut only its trailer.
//
// "Failed on its own" is read from the Error (recgap2, 2026-12-06): a stream
// whose context was already done when it ended is the stop's only if what it
// carries is the cancel the stop made — the server's own spelling of one
// (server.CancelledPrefix), the rule markCut and keepFinished apply. A stream
// that dropped its connection or got an error event a moment before the signal
// reaches the same OnEnd with the caller's context done, and covering it as a
// cut would clear a real failure ("the server may have crashed") and put a
// tape on it that says the caller stopped the run. It keeps its Error, and the
// run is judged on it: a run of such streams is a failed run, not a stopped
// one.
//
// The rule holds for a stream with no token as much as for one with tokens
// (recgap3, 2026-12-06). It used to count every zero-token stream the stop
// reached as ended, so a stream that was refused or failed a moment before the
// signal made the run "interrupted before a stream answered", and its failure
// was never reported. A zero-token stream is the stop's if its Error is the
// cancel (the POST cut before the server answered writes the same prefix as a
// cut mid-answer); it stays failed, with its Error, because nothing of it
// exists to keep.
func markStopped(recs []tape.RequestRecord, stopped []bool) int {
	ended := 0
	for i := range recs {
		if i >= len(stopped) || !stopped[i] || recs[i].Prompt.Cut {
			continue
		}
		if recs[i].Prompt.FinishReason != "" {
			keepFinished(&recs[i])
			continue
		}
		if !cancelOrClean(&recs[i]) {
			continue
		}
		if len(recs[i].Tokens) > 0 {
			markCut(recs[i:i+1], []bool{true})
		}
		ended++
	}
	return ended
}

// interruptedBy reports the stop over the records so far. rounds and sent are
// the planned and the sent rounds of a multi-round run, 0 for a single one.
func interruptedBy(ctx context.Context, recs []tape.RequestRecord, rounds, sent int) *Interrupted {
	e := &Interrupted{
		Cause:  context.Cause(ctx),
		Reason: interrupt.Reason(ctx),
		Sent:   len(recs),
		Round:  sent, Rounds: rounds,
	}
	for i := range recs {
		if recs[i].Error == "" {
			e.Kept++
			e.Tokens += len(recs[i].Tokens)
		}
	}
	return e
}
