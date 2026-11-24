package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/midagedev/toktape/internal/card"
	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/tape"
)

// `toktape eval` (2026-11-24): what a model answers, not how fast it streams.
// modelbench's suites (KMMLU, MMLU-Pro, HumanEval and HumanEval+) asked of any
// OpenAI-compatible server at temperature 0 with thinking off, scored by
// deterministic rules, and recorded on an eval tape. Two tapes of the same
// suites from two engines compare item by item with `--paired`.

const evalUsage = `toktape eval — ask a model fixed task suites, score the answers, keep the tape

Usage:
  toktape eval [flags]
  toktape eval --paired A.toktape B.toktape

  Sends each item of the suites, one at a time, to /v1/chat/completions at
  temperature 0 and seed 0 with thinking off (reasoning_effort "none" and
  chat_template_kwargs.enable_thinking false), and scores the reply by a fixed
  rule: the answer letter for KMMLU and MMLU-Pro, the model's code run against
  HumanEval's base tests and HumanEval+'s plus tests. The card prints each
  suite's accuracy with its Wilson 95 % interval. The items are fetched from
  Hugging Face at pinned revisions on first use, cached under ~/.toktape/cache/
  eval, and are the same items for everyone: the tape records their hash.

  --paired runs McNemar's exact test per suite on the items both tapes
  answered. The two tapes must have asked the same items, or it refuses.

  The code suite runs model-written code. It runs in a container (docker or
  podman; the image needs python3 and numpy, see --sandbox-image) with no
  network, or on Linux in a network namespace; macOS needs a container. The
  suite is refused, never run bare.

Flags:
  --url URL             server to attach to (default: discover)
  --model NAME          "model" to send (default: the model the server reports)
  --suite LIST          kmmlu,mmlupro,humaneval (default: all three)
  --limit N             the first N items of each suite, a mixed subset
                        (default 0 = every item)
  --data-dir DIR        read prepared kmmlu.jsonl, mmlupro.jsonl and
                        humaneval.jsonl (and MANIFEST.json) instead of fetching
  --allow-no-switch     run a server whose chat template cannot turn thinking
                        off (/props thinking_off is neither or low_effort);
                        every item records think_leak
  --request-timeout D   per request (default 30m); a connection error, 429 and
                        5xx are retried four times, other errors end the item
  --test-timeout D      per HumanEval test run (default 20s)
  --sandbox MODE        auto (default: a container, else Linux namespaces),
                        container or userns
  --sandbox-image IMG   container image with python3 and numpy (default
                        toktape-eval)
  --python PATH         interpreter for the namespace sandboxes (default
                        python3; it needs numpy)
  --paired              compare two eval tapes given as arguments
  --out DIR             where the tape is written (default ~/.toktape/runs)
  --tag TEXT, --note TEXT  label the run
  --host-label TEXT     store TEXT as the hostname
`

// evalRun and evalOpenSandbox are the seams the tests use.
var (
	evalRun         = eval.Run
	evalOpenSandbox = eval.OpenSandbox
)

// evalCacheDir is where the fetched datasets are kept.
func evalCacheDir() string {
	return filepath.Join(filepath.Dir(defaultRunsDir()), "cache", "eval")
}

func runEval(ctx context.Context, c *cli, args []string) int {
	fs := newFlagSet("eval")
	url := fs.String("url", "", "server base URL (default: discover)")
	model := fs.String("model", "", "model to send")
	suiteList := fs.String("suite", strings.Join(eval.Suites, ","), "suites to run")
	limit := fs.Int("limit", 0, "first N items of each suite")
	dataDir := fs.String("data-dir", "", "prepared data directory")
	allowNoSwitch := fs.Bool("allow-no-switch", false, "run a template that cannot turn thinking off")
	requestTimeout := fs.Duration("request-timeout", eval.DefaultRequestTimeout, "per request")
	testTimeout := fs.Duration("test-timeout", eval.DefaultTestTimeout, "per HumanEval test run")
	sandboxMode := fs.String("sandbox", "auto", "auto, container or userns")
	sandboxImage := fs.String("sandbox-image", eval.DefaultSandboxImage, "container image with python3 and numpy")
	python := fs.String("python", "python3", "interpreter for the namespace sandboxes")
	paired := fs.Bool("paired", false, "compare two eval tapes")
	outDir := fs.String("out", defaultRunsDir(), "where the tape is written")
	tag := fs.String("tag", "", "label the run")
	note := fs.String("note", "", "label the run")
	hostLabel := fs.String("host-label", "", "store this instead of the machine's hostname")
	extra, err := parseArgs(fs, args)
	if err != nil {
		return c.badFlags("eval", evalUsage, fs, args, err)
	}
	if *paired {
		return runEvalPaired(c, extra)
	}
	if len(extra) > 0 {
		return c.usagef("toktape eval: unexpected argument %q (two tapes are compared with --paired)", extra[0])
	}
	var suites []string
	for _, s := range strings.Split(*suiteList, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !eval.KnownSuite(s) {
			return c.usagef("toktape eval: --suite %q: use kmmlu, mmlupro or humaneval, separated by commas", s)
		}
		suites = append(suites, s)
	}
	switch {
	case len(suites) == 0:
		return c.usagef("toktape eval: --suite names no suite")
	case *limit < 0:
		return c.usagef("toktape eval: --limit %d: use 0 for every item, or a number of items", *limit)
	case *requestTimeout <= 0 || *testTimeout <= 0:
		return c.usagef("toktape eval: --request-timeout and --test-timeout take a positive duration")
	}
	okMode := false
	for _, m := range eval.SandboxModes {
		okMode = okMode || m == *sandboxMode
	}
	if !okMode {
		return c.usagef("toktape eval: --sandbox %q: use auto, container or userns", *sandboxMode)
	}

	pinned := pinCollectors(recorder.Options{})
	opts := eval.Options{
		BaseURL:       *url,
		Model:         *model,
		Suites:        suites,
		Limit:         *limit,
		DataDir:       *dataDir,
		Fetcher:       &eval.Fetcher{CacheDir: evalCacheDir()},
		AllowNoSwitch: *allowNoSwitch,

		RequestTimeout: *requestTimeout,
		TestTimeout:    *testTimeout,
		Sandbox:        eval.SandboxConfig{Mode: *sandboxMode, Image: *sandboxImage, Python: *python},
		OpenSandbox:    evalOpenSandbox,

		Tag: *tag, Note: *note, Version: version,
		FSRoot:    pinned.FSRoot,
		GPU:       pinned.GPU,
		HostLabel: recorder.HostLabel{Set: flagSet(fs, "host-label"), Text: *hostLabel},
	}
	opts.Say = func(s string) { fmt.Fprintf(c.stderr, "  %s\n", s) }
	opts.Progress = func(p eval.Progress) {
		if p.Error != "" {
			fmt.Fprintf(c.stderr, "  %s %s: ERROR %s\n", p.Suite, p.ItemID, clipLine(p.Error, 100))
			return
		}
		fmt.Fprintf(c.stderr, "%s %d/%d correct=%d elapsed_s=%.0f eta_s=%.0f\n", p.Suite, p.Done, p.Total, p.Correct, p.Elapsed.Seconds(), p.ETA.Seconds())
	}

	tp, err := evalRun(ctx, opts)
	var stopped *eval.Stopped
	if err != nil && !(errors.As(err, &stopped) && tp != nil) {
		return evalFailure(c, err, *url != "")
	}
	path := filepath.Join(*outDir, tp.Summary.ID+tape.Ext)
	// Only the tape is written: the ledger and the token card refuse an eval
	// tape (tape.RunSummary.HasTokenStream).
	if werr := tape.Write(path, tp); werr != nil {
		return c.usagef("toktape eval: saving the run file: %v", werr)
	}
	fmt.Fprintf(c.stdout, "\n%s\n  tape  %s\n", card.Text(&tp.Summary), tildePath(path))
	if stopped != nil {
		code := exitStreams
		if errors.Is(stopped.Cause, context.Canceled) {
			code = exitUsage
		}
		return c.fail(failure{code: code, msg: "toktape eval: " + stopped.Error(), hint: "the tape holds the items answered so far; rerun to ask them all"})
	}
	return exitOK
}

// evalFailure is the one place an eval error becomes an exit code.
func evalFailure(c *cli, err error, urlGiven bool) int {
	var notOff *eval.ThinkingNotOffError
	var mismatch *eval.DataMismatchError
	switch {
	case errors.Is(err, context.Canceled):
		return c.failf(exitUsage, "toktape eval: interrupted before an item was answered")
	case errors.Is(err, recorder.ErrUnreachable):
		hint := "name the server with --url http://host:port"
		if urlGiven {
			hint = "check the host and port of --url, and that the server is up"
		}
		return c.fail(failure{code: exitUnreachable, msg: fmt.Sprintf("toktape: %v", err), hint: hint})
	case errors.Is(err, recorder.ErrAllStreamsFailed):
		return c.fail(failure{code: exitStreams, msg: fmt.Sprintf("toktape: %v", err),
			hint: "the server was reachable but answered no item; it has to serve POST /v1/chat/completions"})
	case errors.As(err, &notOff):
		return c.fail(failure{code: exitUsage, msg: "toktape eval: " + err.Error(),
			hint: "fix the template, or pass --allow-no-switch to run it anyway and read think_leak per item"})
	case errors.Is(err, eval.ErrNoSandbox):
		return c.fail(failure{code: exitUnavailable, msg: "toktape eval: " + err.Error(),
			hint: "model-written code is never run without a sandbox; --suite kmmlu,mmlupro skips the code suite"})
	case errors.As(err, &mismatch):
		return c.fail(failure{code: exitUsage, msg: "toktape eval: " + err.Error(),
			hint: "remove " + tildePath(evalCacheDir()) + " and rerun, or read a prepared directory with --data-dir"})
	default:
		return c.usagef("toktape eval: %v", err)
	}
}

// runEvalPaired prints McNemar's exact test per suite for two eval tapes.
func runEvalPaired(c *cli, files []string) int {
	if len(files) != 2 {
		return c.usagef("toktape eval --paired: expected two eval tape files, got %d", len(files))
	}
	var tapes [2]*tape.Tape
	for i, f := range files {
		tp, err := tape.Read(f)
		if err != nil {
			return c.usagef("toktape: %v", err)
		}
		if !tp.Summary.IsEval() {
			return c.usagef("toktape eval --paired: %s is not an eval tape", f)
		}
		tapes[i] = tp
	}
	rows, err := eval.Paired(tapes[0], tapes[1])
	if err != nil {
		return c.usagef("toktape eval --paired: %v", err)
	}
	label := func(tp *tape.Tape) string {
		if tp.Summary.Tag != "" {
			return tp.Summary.Tag
		}
		return tp.Summary.ID
	}
	fmt.Fprintln(c.stdout, eval.PairedTable(label(tapes[0]), label(tapes[1]), rows))
	return exitOK
}
