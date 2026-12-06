package recorder_test

import (
	"context"
	"errors"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// A recording the caller stops keeps its streams (recsig, 2026-12-06). The
// stop here is the caller's context ending with a signal's cause, from inside
// the run's own token callback, so it lands at an exact token and the server
// — which paces its tokens — has sent nothing past it.

// stopAtToken is a Progress callback that ends the run's context with a
// SIGTERM cause once `n` tokens of round `round` (0-based) have arrived, and
// the cause it uses.
func stopAtToken(cancel context.CancelCauseFunc, round, n int) (func(recorder.Event), *interrupt.Signal) {
	cause := &interrupt.Signal{Sig: syscall.SIGTERM}
	var seen atomic.Int32
	return func(ev recorder.Event) {
		if ev.Kind == recorder.EventToken && ev.Round == round && int(seen.Add(1)) == n {
			cancel(cause)
		}
	}, cause
}

func stoppedOptions(t *testing.T, srv *paced) recorder.Options {
	t.Helper()
	opts := clockOptions(t, srv)
	opts.For = -1 // no clock: the stop is the only thing that ends this run
	return opts
}

func TestStoppedRunKeepsItsStreams(t *testing.T) {
	for _, streams := range []int{1, 2} {
		t.Run(map[int]string{1: "one stream", 2: "two streams"}[streams], func(t *testing.T) {
			srv := pacedServer(t, 20*time.Millisecond, 100000)
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			opts := stoppedOptions(t, srv)
			opts.Concurrency = streams
			// the 5th token of the run: with two streams that is 3 + 2 or 2 + 3
			// at the instant of the cut, and the marker counts what the tape holds
			opts.Progress, _ = stopAtToken(cancel, 0, 5)

			tp, err := recorder.Record(ctx, opts)

			var stop *recorder.Interrupted
			if !errors.As(err, &stop) {
				t.Fatalf("err = %v, want *Interrupted", err)
			}
			if errors.Is(err, recorder.ErrAllStreamsFailed) {
				t.Error("a stopped run is reported as every stream failed")
			}
			if !errors.Is(err, context.Canceled) {
				t.Error("the stop does not unwrap to context.Canceled")
			}
			if tp == nil {
				t.Fatal("no tape came back with the stop")
			}
			held := 0
			for i, r := range tp.Requests {
				held += len(r.Tokens)
				if !r.Prompt.Cut || r.Error != "" || r.Prompt.FinishReason != "" {
					t.Errorf("stream %d: cut %v, error %q, finish %q; want a cut stream with no error and no word of the server's", i, r.Prompt.Cut, r.Error, r.Prompt.FinishReason)
				}
			}
			if held < 5 || stop.Tokens != held || stop.Kept != streams || stop.Sent != streams {
				t.Errorf("tape holds %d tokens; stop says %d tokens, %d of %d streams", held, stop.Tokens, stop.Kept, stop.Sent)
			}
			if tp.Summary.Aggregate.StreamsFailed != 0 {
				t.Errorf("%d streams counted failed", tp.Summary.Aggregate.StreamsFailed)
			}
			if tp.Summary.Limit.CutAt != 0 {
				t.Errorf("the clock's cut time is %s on a run the clock never cut", tp.Summary.Limit.CutAt)
			}
			if !carriesWarning(tp, stop.Marker()) {
				t.Errorf("warnings %q lack the marker %q", tp.Summary.Warnings, stop.Marker())
			}
			if stop.Reason != "interrupted by SIGTERM" {
				t.Errorf("reason %q", stop.Reason)
			}
		})
	}
}

// carriesWarning is whether the tape says it, word for word.
func carriesWarning(tp *tape.Tape, want string) bool {
	for _, w := range tp.Summary.Warnings {
		if w == want {
			return true
		}
	}
	return false
}

// A stop before any stream answered has nothing to keep: no tape, and an
// error that is a stop and not a failure.
func TestStoppedRunBeforeAnyTokenHasNoTape(t *testing.T) {
	srv := pacedServer(t, 20*time.Millisecond, 100000)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	opts := stoppedOptions(t, srv)
	cause := &interrupt.Signal{Sig: syscall.SIGTERM}
	opts.Progress = func(ev recorder.Event) {
		if ev.Kind == recorder.EventStreamStarted {
			cancel(cause)
		}
	}

	tp, err := recorder.Record(ctx, opts)

	var stop *recorder.Interrupted
	if !errors.As(err, &stop) || tp != nil {
		t.Fatalf("tape %v, err %v; want no tape and *Interrupted", tp != nil, err)
	}
	if errors.Is(err, recorder.ErrAllStreamsFailed) || stop.Kept != 0 {
		t.Errorf("a stop with nothing kept reads as a failure: kept %d, %v", stop.Kept, err)
	}
	if got, want := err.Error(), "interrupted by SIGTERM before a stream answered"; got != want {
		t.Errorf("message %q, want %q", got, want)
	}
}

// A stop that arrives once the tape is built (the Progress hook's EventDone
// fires after stream() has returned and the summary is reduced) changes
// nothing: the run is whole and carries no stop marker. This covers only the
// stop after the tape; the window between a stream's end and the stop
// judgement has no hook a real run can hit on purpose, so it is held where it
// is decided: state.OnEnd (TestOnEndRecordsWhetherTheCallerHadStopped) and the
// real-path test of a stream that died before a later stop (stopedges_test.go).
func TestAStopAfterTheTapeIsBuiltChangesNothing(t *testing.T) {
	srv := pacedServer(t, time.Millisecond, 8)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	opts := stoppedOptions(t, srv)
	opts.MaxTokens = 8
	opts.Progress = func(ev recorder.Event) {
		if ev.Kind == recorder.EventDone {
			cancel(&interrupt.Signal{Sig: syscall.SIGTERM})
		}
	}
	tp, err := recorder.Record(ctx, opts)
	if err != nil || tp == nil {
		t.Fatalf("a finished run was reported as stopped: %v", err)
	}
	for _, w := range tp.Summary.Warnings {
		if len(w) >= 7 && w[:7] == "stopped" {
			t.Errorf("a whole run carries the stop marker %q", w)
		}
	}
}

func roundsOptions(t *testing.T, srv *paced, names ...string) recorder.Options {
	t.Helper()
	opts := stoppedOptions(t, srv)
	opts.Concurrency = 1
	for _, n := range names {
		opts.Rounds = append(opts.Rounds, recorder.Round{Name: n, Prompts: []server.StreamRequest{userPrompt(n, 6)}})
	}
	return opts
}

// A stop in the middle of round 2 keeps round 1 whole and the tokens round 2
// had, and the rounds not yet sent are never sent.
func TestStoppedRoundsKeepTheRoundsSoFar(t *testing.T) {
	srv := pacedServer(t, 20*time.Millisecond, 100000)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	opts := roundsOptions(t, srv, "a", "b", "c")
	opts.MaxTokens = 6
	// round 1 ends on its cap of 6 tokens; round 2 is stopped at its 3rd
	opts.Progress, _ = stopAtToken(cancel, 1, 3)

	tp, err := recorder.Record(ctx, opts)

	var stop *recorder.Interrupted
	if !errors.As(err, &stop) || tp == nil {
		t.Fatalf("tape %v, err %v; want a tape and *Interrupted", tp != nil, err)
	}
	if len(tp.Requests) != 2 {
		t.Fatalf("the tape holds %d streams, want the 2 of the rounds that ran", len(tp.Requests))
	}
	if first := tp.Requests[0]; first.Prompt.Cut || first.Prompt.FinishReason != "length" || len(first.Tokens) != 6 {
		t.Errorf("round 1: cut %v, finish %q, %d tokens; want whole, length, 6", first.Prompt.Cut, first.Prompt.FinishReason, len(first.Tokens))
	}
	if second := tp.Requests[1]; !second.Prompt.Cut || second.Error != "" || len(second.Tokens) != 3 {
		t.Errorf("round 2: cut %v, error %q, %d tokens; want cut, no error, 3", second.Prompt.Cut, second.Error, len(second.Tokens))
	}
	if want := "stopped after 9 tokens on 2 streams in round 2 of 3: interrupted by SIGTERM"; !carriesWarning(tp, want) {
		t.Errorf("warnings %q lack %q", tp.Summary.Warnings, want)
	}
}

// A stop in round 1 used to be ErrAllStreamsFailed, because the one round's
// every stream carried "context canceled". It is a tape of what round 1 had,
// or a stop with no tape when it had nothing.
func TestStoppedFirstRoundIsNotEveryRoundFailed(t *testing.T) {
	t.Run("with tokens", func(t *testing.T) {
		srv := pacedServer(t, 20*time.Millisecond, 100000)
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		opts := roundsOptions(t, srv, "a", "b")
		opts.MaxTokens = 50
		opts.Progress, _ = stopAtToken(cancel, 0, 4)
		tp, err := recorder.Record(ctx, opts)
		var stop *recorder.Interrupted
		if !errors.As(err, &stop) || tp == nil || len(tp.Requests) != 1 || len(tp.Requests[0].Tokens) != 4 {
			t.Fatalf("tape %v, err %v; want one stream of 4 tokens and *Interrupted", tp != nil, err)
		}
		if want := "stopped after 4 tokens on 1 stream in round 1 of 2: interrupted by SIGTERM"; !carriesWarning(tp, want) {
			t.Errorf("warnings %q lack %q", tp.Summary.Warnings, want)
		}
	})
	t.Run("without", func(t *testing.T) {
		srv := pacedServer(t, 20*time.Millisecond, 100000)
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		opts := roundsOptions(t, srv, "a", "b")
		cause := &interrupt.Signal{Sig: syscall.SIGTERM}
		opts.Progress = func(ev recorder.Event) {
			if ev.Kind == recorder.EventStreamStarted {
				cancel(cause)
			}
		}
		tp, err := recorder.Record(ctx, opts)
		var stop *recorder.Interrupted
		if !errors.As(err, &stop) || tp != nil || errors.Is(err, recorder.ErrAllStreamsFailed) {
			t.Fatalf("tape %v, err %v; want no tape and *Interrupted", tp != nil, err)
		}
	})
}

// A stop that lands as round 1 ends — its last token is the cap — keeps round
// 1 and sends no round 2. Whether the cancel beats round 1's finish chunk
// (the stream is then cut with all its tokens) or loses to it (the stream
// finished, and the stop is found at the top of the next round) is the
// scheduler's; the tape says the same either way, and that is what is held.
func TestStoppedBetweenRoundsSendsNoMoreRounds(t *testing.T) {
	srv := pacedServer(t, 20*time.Millisecond, 100000)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	opts := roundsOptions(t, srv, "a", "b")
	opts.MaxTokens = 6
	opts.Progress, _ = stopAtToken(cancel, 0, 6)

	tp, err := recorder.Record(ctx, opts)

	var stop *recorder.Interrupted
	if !errors.As(err, &stop) || tp == nil {
		t.Fatalf("tape %v, err %v; want a tape and *Interrupted", tp != nil, err)
	}
	if len(tp.Requests) != 1 || len(tp.Requests[0].Tokens) != 6 || tp.Requests[0].Error != "" {
		t.Fatalf("the tape holds %d streams; want round 1's one stream of 6 tokens, no error", len(tp.Requests))
	}
	if want := "stopped after 6 tokens on 1 stream in round 1 of 2: interrupted by SIGTERM"; !carriesWarning(tp, want) {
		t.Errorf("warnings %q lack %q", tp.Summary.Warnings, want)
	}
}
