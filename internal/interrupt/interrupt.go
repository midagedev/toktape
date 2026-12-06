// Package interrupt owns how a long run reacts to SIGINT, SIGTERM and, where
// the run opts in, SIGHUP (evalsig, 2026-12-06; recsig, 2026-12-06).
//
// A suite run (toktape eval, the kogen and agent smokes) writes its tape only
// when it ends, so a signal that killed the process threw away every finished
// item; a recording did the same with its streams. Watch turns the first
// signal into a cancelled context whose cause names the signal; the run stops
// asking, keeps what it has, and writes a tape that says it is partial. A
// second signal is the way out of a run that does not stop: it ends the
// process at once.
//
// SIGHUP is a dropped ssh: the terminal is gone and the kernel hangs up on the
// process. It is a stop like the others for a run that only writes lines and
// files (Options.Hangup). A run that owns the screen leaves it alone: its
// terminal is the thing that went away, and the restore it does on a normal
// stop has nothing left to restore.
//
// A broken pipe is the same hangup without a terminal: an ssh session started
// with no pty has pipes for stdout and stderr, and when it drops the kernel
// sends no SIGHUP, the next progress line fails with EPIPE. A Go program dies
// of SIGPIPE on that write, tape unwritten. WatchPipe turns the failed write
// into a stop with the same cause shape (a *Signal naming SIGPIPE), for a run
// that keeps its finished work.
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
	"strings"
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
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGPIPE:
		return "SIGPIPE"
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

// IsReason says whether a stop marker's reason is one Reason wrote: the
// phrase of a run its caller stopped ("interrupted", "interrupted by
// SIGTERM"), as against a run that stopped on its own account ("5 errors in a
// row, the server is unusable"). The card reads a tape's warnings through it,
// so the two spellings have one owner.
func IsReason(s string) bool {
	return s == "interrupted" || strings.HasPrefix(s, "interrupted by ")
}

// Exit ends the process on a second signal. A variable so a test can see it.
var Exit = os.Exit

// Options says which signals Watch takes and what a second one does.
type Options struct {
	// SecondExits: a second signal while the first is still being handled
	// says so on the writer and ends the process at once with ExitCode,
	// writing nothing more. Without it a second signal is absorbed as the
	// first was, which is what a terminal UI wants: it restores the screen on
	// its own way out.
	SecondExits bool
	// Hangup adds SIGHUP to the signals that stop the run. Only for a run that
	// writes lines and files and never holds the screen (see the package
	// comment). A process started with SIGHUP ignored (nohup) keeps ignoring
	// it: Notify would otherwise replace nohup's word with a stop, and a run
	// someone detached on purpose would end when the terminal closed.
	Hangup bool
}

// Watch returns a context cancelled by the first SIGINT or SIGTERM (and SIGHUP
// with Options.Hangup), with a *Signal as its cause, and the func that
// releases the handler (call it when the run is over: after it, a signal kills
// the process again).
func Watch(parent context.Context, w io.Writer, o Options) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	ch := make(chan os.Signal, 2)
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if o.Hangup && !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	signal.Notify(ch, sigs...)
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-ch:
			cancel(&Signal{Sig: sig})
		case <-done:
			return
		}
		if !o.SecondExits {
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

// WatchPipe returns a context cancelled, with a *Signal naming SIGPIPE as its
// cause, the first time a write through a writer made by wrap fails with
// EPIPE; the func that releases the handler (call it when the run is over);
// and wrap itself.
//
// A write is the evidence, not the signal. os/signal documents that once a
// program has called Notify for SIGPIPE the signal arrives for a broken write
// on any file descriptor, so a socket the HTTP client wrote to after its
// server closed it would stop a run that stdout and stderr have no part in.
// Notify is called all the same, for the other half of the contract: without
// it a write to fd 1 or 2 that hits a broken pipe ends the process on the
// spot, and with it the write returns EPIPE for the wrapper to see. The
// signals themselves are dropped: the channel holds one and the package never
// reads it.
//
// A parent that started the process with SIGPIPE ignored gets the same stop
// without a Notify: the runtime leaves such a process alone and the write
// returns EPIPE.
func WatchPipe(parent context.Context) (ctx context.Context, wrap func(io.Writer) io.Writer, release func()) {
	ctx, cancel := context.WithCancelCause(parent)
	ch := make(chan os.Signal, 1)
	if !signal.Ignored(syscall.SIGPIPE) {
		signal.Notify(ch, syscall.SIGPIPE)
	}
	wrap = func(w io.Writer) io.Writer { return &pipeWriter{w: w, cancel: cancel} }
	var once sync.Once
	release = func() {
		once.Do(func() {
			signal.Stop(ch)
			cancel(context.Canceled)
		})
	}
	return ctx, wrap, release
}

// pipeWriter passes writes through and ends the run on the first EPIPE.
type pipeWriter struct {
	w      io.Writer
	cancel context.CancelCauseFunc
}

func (p *pipeWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if errors.Is(err, syscall.EPIPE) {
		p.cancel(&Signal{Sig: syscall.SIGPIPE})
	}
	return n, err
}
