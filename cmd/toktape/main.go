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

// secondSignalExits are the verbs that write their result only when the run
// ends: a second SIGINT or SIGTERM ends them at once (evalsig, 2026-12-06).
// The terminal UIs are not here: they restore the screen on their own way
// out, and an exit in the middle of that would leave it in the alternate
// screen.
var secondSignalExits = map[string]bool{"eval": true}

// hangupStops says whether SIGHUP — a dropped ssh — is a stop for this
// invocation (recsig, 2026-12-06): the verbs that keep their finished work
// when stopped and never hold the screen. eval and a recording are those; a
// recording under --tui is not, because the screen owns the terminal that just
// went away and its own restore has nothing left to do. chat and play are
// screens always. Every other verb keeps the default, which ends the process.
func hangupStops(verb string, args []string) bool {
	switch verb {
	case "eval":
		return true
	case "record":
		return !tuiAsked(args)
	}
	return false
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

// runMain is main with its streams and arguments given: the one place the
// process's signals become the run's context, so a test can send itself a
// real signal and watch what Run does with it.
func runMain(stdout, stderr io.Writer, args []string) int {
	verb, _ := splitVerb(args)
	ctx, stop := interrupt.Watch(context.Background(), stderr, interrupt.Options{
		SecondExits: secondSignalExits[verb],
		Hangup:      hangupStops(verb, args),
	})
	defer stop()
	return Run(ctx, stdout, stderr, args)
}
