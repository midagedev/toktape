package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/tape"
)

// A recording the caller stops keeps its streams (recsig, 2026-12-06): the
// recorder returns the tape with an *Interrupted (internal/recorder), and the
// two recording paths — the plain one and the live screen — owe the same four
// things: the tape saved, the card printed as for any run (or the one JSON
// object, under -o json), one line on stderr naming the signal, the tokens and
// the file, and exit 6. They live here once so the paths cannot say two things.

// keptStop separates what Record returned into the stop that came with a tape
// and the failure to report. A stop with no tape (nothing had answered) is a
// failure of its own, and reportRecordError says it.
func keptStop(tp *tape.Tape, err error) (stop *recorder.Interrupted, failure error) {
	if tp != nil && errors.As(err, &stop) {
		return stop, nil
	}
	return nil, err
}

// stopSignal is the signal that stopped a recording, nil when the stop was not
// one: the screen closed by q.
func stopSignal(stop *recorder.Interrupted) *interrupt.Signal {
	var sig *interrupt.Signal
	if errors.As(stop, &sig) {
		return sig
	}
	return nil
}

// foldSignal says that a signal which ended the run's context is the reason
// the run failed, when it failed before it had a stream to cut. A --wait on a
// server that is still starting, the attach, the probes: each ends with the
// error of the step the signal cut short ("unreachable"), and the hint for it
// sends the reader to the server. The signal is the cause, and the stop owns
// the report. Only a signal is folded: the screen closed by q is not one, and
// a run's own failures keep their codes.
func foldSignal(ctx context.Context, err error) error {
	var stop *recorder.Interrupted
	if err == nil || errors.As(err, &stop) {
		return err
	}
	if sig := interrupt.Cause(ctx); sig != nil {
		return &recorder.Interrupted{Cause: sig, Reason: sig.Error()}
	}
	return err
}

// reportStopped is the one line a stopped recording ends with, after its tape
// is saved and its card printed. It is on stderr whatever -o says: stdout
// already holds the run's one JSON object, and a second one would break the
// contract that stdout carries exactly one.
func (c *cli) reportStopped(stop *recorder.Interrupted, arts artifacts) int {
	fmt.Fprintf(c.stderr, "toktape: %s %s; partial tape %s\n", stop.Reason, stop.Detail(), tildePath(arts.tape))
	return exitInterrupted
}
