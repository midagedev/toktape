// Package interrupt owns how a long run reacts to SIGINT and SIGTERM
// (evalsig, 2026-12-06).
//
// A suite run (toktape eval, the kogen and agent smokes) writes its tape only
// when it ends, so a signal that killed the process threw away every finished
// item. Watch turns the first signal into a cancelled context whose cause
// names the signal; the run stops asking, keeps what it has, and writes a
// tape that says it is partial. A second signal is the way out of a run that
// does not stop: it ends the process at once.
//
// The exit code is part of the CLI contract: toktape --help names it
// "interrupted", and the smokes use the same number.
package interrupt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// ExitCode is how a run stopped by a signal exits: the run is cut short, not
// failed. A run that wrote a partial tape and a run that stopped before it had
// anything to write exit the same, so a wrapper branches on one number.
const ExitCode = 6

// Signal is the cause of a context Watch cancelled.
type Signal struct{ Sig os.Signal }

func (s *Signal) Error() string { return "interrupted by " + Name(s.Sig) }

// Unwrap makes a signal a cancellation to every caller that asks
// errors.Is(err, context.Canceled). It has to: net/http hands back the
// context's cause, not context.Canceled, for a request cut off by a context
// that has one, and the code that tells "the caller stopped this" from "the
// server failed" reads that answer.
func (s *Signal) Unwrap() error { return context.Canceled }

// Name spells a signal the way a shell and kill(1) do.
func Name(sig os.Signal) string {
	switch sig {
	case os.Interrupt:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	}
	return sig.String()
}

// Cause returns the signal that cancelled ctx, or nil when ctx is live or was
// cancelled for another reason.
func Cause(ctx context.Context) *Signal {
	var s *Signal
	if errors.As(context.Cause(ctx), &s) {
		return s
	}
	return nil
}

// Reason says why a run's context ended, for a stop marker: "interrupted by
// SIGTERM" when a signal did it, "interrupted" for any other cancellation.
func Reason(ctx context.Context) string {
	if s := Cause(ctx); s != nil {
		return s.Error()
	}
	return "interrupted"
}

// Exit ends the process on a second signal. A variable so a test can see it.
var Exit = os.Exit

// Watch returns a context cancelled by the first SIGINT or SIGTERM, with a
// *Signal as its cause, and the func that releases the handler (call it when
// the run is over: after it, a signal kills the process again).
//
// With secondExits, a second signal while the first is still being handled
// says so on w and ends the process at once with ExitCode, writing nothing
// more. Without it a second signal is absorbed as the first was, which is what
// a terminal UI wants: it restores the screen on its own way out.
func Watch(parent context.Context, w io.Writer, secondExits bool) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-ch:
			cancel(&Signal{Sig: sig})
		case <-done:
			return
		}
		if !secondExits {
			return
		}
		select {
		case sig := <-ch:
			fmt.Fprintf(w, "toktape: second signal (%s): exiting at once, nothing more is written\n", Name(sig))
			Exit(ExitCode)
		case <-done:
		}
	}()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			signal.Stop(ch)
			close(done)
			cancel(context.Canceled)
		})
	}
}
