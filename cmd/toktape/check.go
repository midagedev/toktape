package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/midagedev/toktape/internal/card"
	"github.com/midagedev/toktape/internal/check"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// `toktape check` (2026-11-24): does the serving path keep the chat
// template's promises? A fixed set of small cases goes to
// /v1/chat/completions one at a time; every answer is held to rules its case
// states, and the verdicts go on a check tape (internal/check). Nothing here
// is a token stream: the card, the ledger and the clips refuse a check tape.

// checkUsage is built from the case set it describes, so its counts and its
// feature list cannot drift from the cases.
var checkUsage = buildCheckUsage()

func buildCheckUsage() string {
	set, err := check.Default()
	if err != nil {
		// A set that does not load is a build defect internal/check's tests
		// catch; the help text says so instead of describing nothing.
		return "toktape check — the built-in case set does not load: " + err.Error() + "\n"
	}
	titles := make([]string, len(set.Pairs))
	for i, p := range set.Pairs {
		titles[i] = p.Title
	}
	return fmt.Sprintf(`toktape check — does the serving path keep the chat template's promises?

Usage:
  toktape check [flags]

  Sends %d small cases, one at a time, to POST %s, at
  temperature 0, and holds every answer to the rules its case states. The
  cases are %d pairs: the same task asked plainly (one user turn) and through
  one template feature:
    %s.
  A pair whose plain case passes and whose templated case fails is a template
  suspect: the model can give the answer, so look at the chat template or at
  the server's parser. A pair whose plain case fails says nothing about the
  template.

  A case the server errors on is counted apart and is never a failure. The
  case set is %s. Its version and sha256 are on the tape, so two tapes
  that carry the same ones ran the same cases. Nothing here measures speed:
  the run reads no host figures.

Flags:
  --url URL             server to attach to (default: discover)
  --api-key-env NAME    the environment variable that holds the server's key,
                        sent as a bearer token to the --url server and to no
                        other. It takes the variable's name, never the key
  --model NAME          the "model" every request names (default: none on a
                        server that answers /props; else the first model the
                        server lists, with a note)
  --out DIR             where the tape is written (default ~/.toktape/runs)
  --tag TEXT, --note TEXT  label the run
`, len(set.Cases), check.ChatPath, len(set.Pairs), strings.Join(titles, ",\n    "), set.Version)
}

// checkRun is the seam the tests use to replace the run.
var checkRun = check.Run

func runCheck(ctx context.Context, c *cli, args []string) int {
	fs := newFlagSet("check")
	url := fs.String("url", "", "server base URL (default: discover)")
	model := fs.String("model", "", "the model every request names")
	outDir := fs.String("out", defaultRunsDir(), "where the tape is written")
	tag := fs.String("tag", "", "label the run")
	note := fs.String("note", "", "label the run")
	apiKeyEnv := declareAPIKeyEnv(fs)
	extra, err := parseArgs(fs, args)
	if err != nil {
		return c.badFlags("check", checkUsage, fs, args, err)
	}
	if len(extra) > 0 {
		return c.usagef("toktape check: unexpected argument %q", extra[0])
	}

	hc := server.NewHTTPClient(1)
	hc.Timeout = check.DefaultTimeout
	hc, refused := keyedClient(fs, "check", *url, *apiKeyEnv, hc)
	if refused != nil {
		return c.fail(*refused)
	}

	opts := check.Options{BaseURL: *url, Model: *model, Tag: *tag, Note: *note, Version: version, HTTP: hc}
	opts.Progress = func(r tape.CheckRecord) {
		fmt.Fprintf(c.stderr, "  %-24s %s\n", r.CaseID, checkVerdict(r))
	}
	tp, err := checkRun(ctx, opts)
	if err != nil {
		return checkFailure(c, err, *url != "", flagSet(fs, "api-key-env"))
	}
	path := filepath.Join(*outDir, tp.Summary.ID+tape.Ext)
	// Only the tape is written: the run ledger and the token card refuse a
	// check tape (tape.RunSummary.HasTokenStream).
	if err := tape.Write(path, tp); err != nil {
		return c.usagef("toktape check: saving the run file: %v", err)
	}
	fmt.Fprint(c.stdout, checkSummary(tp, path))
	return exitOK
}

// checkVerdict is one case's progress word: pass, FAIL with its first failed
// rule, or the server's own words when it gave no answer.
func checkVerdict(r tape.CheckRecord) string {
	switch {
	case r.Error != "":
		return "no answer: " + clipRunes(r.Error, 70)
	case r.Pass:
		return "pass"
	}
	for _, a := range r.Assertions {
		if !a.Pass {
			return "FAIL " + a.Kind + ": " + clipRunes(a.Detail, 70)
		}
	}
	return "FAIL"
}

// checkFailure is the one place a check error becomes an exit code: the two
// ways a run fails (check.ErrUnreachable, check.ErrNoAnswer) and the user's
// interrupt; anything else is the invocation's (a --model the server does not
// list). keyed says the run sent a key.
func checkFailure(c *cli, err error, urlGiven, keyed bool) int {
	switch {
	case errors.Is(err, context.Canceled):
		return c.failf(exitUsage, "toktape check: interrupted before a case was answered")
	case errors.Is(err, check.ErrUnreachable):
		hint := fmt.Sprintf("no server on the ports toktape probes (%s); name yours with --url http://host:port", server.DefaultPorts())
		if urlGiven {
			hint = "check the host and port of --url, and that the server is up"
		}
		return c.fail(failure{code: exitUnreachable, msg: fmt.Sprintf("toktape: %v", err), hint: keyHint(err, keyed, hint)})
	case errors.Is(err, check.ErrNoAnswer):
		return c.fail(failure{
			code: exitStreams,
			msg:  fmt.Sprintf("toktape: %v", err),
			hint: keyHint(err, keyed, "the server was reachable but answered no case; it has to serve POST "+check.ChatPath),
		})
	default:
		return c.usagef("toktape check: %v", err)
	}
}

// checkSummary is the closing output: the card, then every rule that failed
// with the line its case wrote, the recorder's notes and the tape's path. The
// card has the figures; the failures are what a reader acts on, and they live
// on the tape's records, which the card (a summary) does not read.
func checkSummary(tp *tape.Tape, path string) string {
	var b strings.Builder
	b.WriteString("\n" + card.Text(&tp.Summary))
	var lines []string
	for _, r := range tp.Checks {
		if r.Error != "" || r.Pass {
			continue
		}
		for _, a := range r.Assertions {
			if !a.Pass {
				lines = append(lines, fmt.Sprintf("  %-24s %s: %s", r.CaseID, a.Kind, clipRunes(a.Detail, 160)))
			}
		}
	}
	if len(lines) > 0 {
		b.WriteString("\nfailed rules\n" + strings.Join(lines, "\n") + "\n")
	}
	var errs []string
	for _, r := range tp.Checks {
		if r.Error != "" {
			errs = append(errs, fmt.Sprintf("  %-24s %s", r.CaseID, clipRunes(r.Error, 160)))
		}
	}
	if len(errs) > 0 {
		b.WriteString("\nno answer\n" + strings.Join(errs, "\n") + "\n")
	}
	if len(tp.Summary.Warnings) > 0 {
		b.WriteString("\n")
		for _, w := range tp.Summary.Warnings {
			fmt.Fprintf(&b, "  note  %s\n", w)
		}
	}
	fmt.Fprintf(&b, "\n  tape  %s\n", tildePath(path))
	return b.String()
}

// clipRunes is s on one line, cut at n characters with "..." when it is
// longer. It counts runes, so a Korean or Japanese reply is never cut inside
// a character.
func clipRunes(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}
