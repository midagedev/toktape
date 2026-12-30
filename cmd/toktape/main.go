// Command toktape is the black-box tape for local LLM serving.
//
// Run with no arguments it discovers a llama-server, records one run into a
// .tape file and prints the shareable card. Every other verb is a thin
// operation over a tape file that already exists.
//
// The command tree is built around Run, which takes its streams and its
// arguments and returns the process exit code, so every verb is testable
// without spawning a process. Dependencies are deliberately stdlib-only: the
// flag package is enough for five verbs and it keeps the release a single
// static binary with nothing to resolve.
package main

import (
	"context"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/midagedev/toktape/internal/interrupt"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(runMain(os.Stdout, os.Stderr, os.Args[1:]))
}

// secondSignalExits says whether a second SIGINT or SIGTERM ends this
// invocation at once (evalsig, 2026-12-06; plain record added by recgap,
// 2026-12-06): the verbs that write their result only when the run ends, and
// whose write is safe to cut — a tape is written to a temporary file and
// renamed (tape.Write), so an exit in the middle leaves no half tape. eval,
// agent and a recording that runs plain are those. The terminal UIs are not: they
// restore the screen on their own way out, and an exit in the middle of that
// would leave it in the alternate screen. The mode is the one that will run
// (recordRunsPlain), not the one the arguments ask for.
func secondSignalExits(verb string, args []string, stdout io.Writer) bool {
	switch verb {
	case "eval", "agent":
		return true
	case "record":
		return recordRunsPlain(args, stdout)
	}
	return false
}

// sessionStops says whether a dropped session is a stop for this verb: SIGHUP —
// a dropped ssh with a pty — and a broken stdout or stderr pipe — a dropped ssh
// without one (recsig, 2026-12-06; recgap, 2026-12-06; renamed from
// hangupStops by recgap2, 2026-12-06, when the name stopped covering the
// second). The verbs it says yes for keep their finished work when stopped:
// eval, agent, every recording, and chat (recgap4, 2026-12-06). Every recording, the
// one on the live screen too (recgap5, 2026-12-06): the screen owns the terminal
// that just went away, which once read as a reason to leave the hangup alone
// (its restore has nothing left to restore), and what it cost was the streams
// the run had, killed with the process and no tape. The restore is a
// write to a dead terminal that fails and is ignored; the tape is a file, and
// saving it needs no terminal. The card that cannot be shown is the stop's news
// already (see recordTUI and chatTUI). A screen with nothing to keep, play, is
// the one that still ends the process, as does every other verb, so
// `toktape ls | head` still ends the way a pipeline expects.
//
// The pipe half rests on the same fact as the SIGHUP half: a verb that keeps
// its work for one keeps it for the other. An ssh session with no pty drops as
// EPIPE on the next write, not as SIGHUP.
func sessionStops(verb string) bool {
	switch verb {
	case "eval", "agent", "chat", "record":
		return true
	}
	return false
}

// recordRunsPlain says whether a record invocation runs without the live
// screen, from what record.go will do and not from what the arguments ask:
// the screen runs when --tui is on and stdout is a terminal, and --tui with
// stdout on a pipe, or on /dev/null, falls back to progress lines (recgap,
// 2026-12-06). Decided from the arguments alone, that fallback run was a screen
// as far as SIGHUP was concerned, and a dropped ssh killed it with no partial
// tape. The terminal is isTerminalFile's (isatty), the same question record.go
// asks: a character device is not enough, /dev/null is one (recgap6).
func recordRunsPlain(args []string, stdout io.Writer) bool {
	return !(tuiAsked(args) && isTerminalFile(stdout))
}

// tuiAsked reads --tui off the raw arguments the way the flag package would:
// the last spelling wins, "--tui=false" is off, and "--" ends the flags.
func tuiAsked(args []string) bool {
	on := false
	for _, a := range args {
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if name != "tui" {
			continue
		}
		on = true
		if hasVal {
			if b, err := strconv.ParseBool(val); err == nil {
				on = b
			}
		}
	}
	return on
}

// pipeWatch says which of the invocation's streams a broken pipe stops it
// through (recgap3, 2026-12-06): stderr for every verb that keeps its work when
// stopped (sessionStops) — it is the stream those write to while they run — and,
// for a verb whose screen is its stdout, stdout as well. chat is that verb: its
// screen writes stdout all session, so a stdout that breaks mid-session has a
// session to stop (it ends like a signal does: the turn in flight is cut, the
// session saved, exit 6), and its card is written to stdout when the session is
// over, where SIGPIPE would otherwise end the process with the tape saved and
// nothing said.
func pipeWatch(verb string) (pipes, screen bool) {
	return sessionStops(verb), verb == "chat"
}

// runMain is main with its streams and arguments given: the one place the
// process's signals become the run's context, so a test can send itself a
// real signal and watch what Run does with it.
func runMain(stdout, stderr io.Writer, args []string) int {
	verb, _ := splitVerb(args)
	stops := sessionStops(verb)
	ctx, stop := interrupt.Watch(context.Background(), stderr, interrupt.Options{
		SecondExits: secondSignalExits(verb, args, stdout),
		Hangup:      stops,
	})
	defer stop()
	if pipes, screen := pipeWatch(verb); pipes {
		var release func()
		ctx, stdout, stderr, release = watchPipes(ctx, stdout, stderr, screen)
		defer release()
	}
	return Run(ctx, stdout, stderr, args)
}

// watchPipes makes a failed write to stderr a stop of the run (recgap,
// 2026-12-06): the run's context ends with SIGPIPE as its cause, and the
// recorder, eval and the card path keep what they have and exit 6 as for any
// other stop. Only a stream that is a pipe, a socket or a file is watched. A
// terminal cannot fail this way (its hangup is SIGHUP), and it stays the
// *os.File that isTTY reads; a writer that is not a file (a test's buffer) has
// no pipe to break.
//
// Only stderr is wrapped (recgap2, 2026-12-06). It is the stream a run writes
// to while it runs — the progress lines — so a break there has a run to stop.
// stdout is written once, when the run is over: the card, the one JSON object,
// the eval table, the agent card. A wrapper on it would cancel a context nothing reads any
// more, and the failed write is already an error in the hands of the code that
// made it (cli.outputLost reports it, exit 6). The handler is installed for
// either stream all the same: with SIGPIPE notified a write to fd 1 returns
// EPIPE, and without it the process dies of the signal on that last write, tape
// saved and nothing said.
//
// screen says the verb writes stdout while it runs, which is what the paragraph
// above leaves out (recgap3, 2026-12-06): chat's screen is stdout. Then stdout
// is wrapped too, and a break on it stops the session. TestChatStdoutBroken* in
// recpipe_test.go breaks stdout alone, red with the wrapping off.
func watchPipes(ctx context.Context, stdout, stderr io.Writer, screen bool) (context.Context, io.Writer, io.Writer, func()) {
	watched := func(w io.Writer) bool {
		f, ok := w.(*os.File)
		return ok && !isTTY(f)
	}
	if !watched(stdout) && !watched(stderr) {
		return ctx, stdout, stderr, func() {}
	}
	ctx, wrap, release := interrupt.WatchPipe(ctx)
	if watched(stderr) {
		stderr = wrap(stderr)
	}
	if screen && watched(stdout) {
		stdout = wrap(stdout)
	}
	return ctx, stdout, stderr, release
}
