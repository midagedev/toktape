package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/midagedev/toktape/internal/card"
	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// `toktape eval` (2026-11-24): what a model answers, not how fast it streams.
// modelbench's suites (KMMLU, MMLU-Pro, HumanEval and HumanEval+) asked of any
// OpenAI-compatible server at temperature 0 in the model's default mode (the
// run says which thinking mode it asked), scored by deterministic rules, and
// recorded on an eval tape. Two tapes of the same
// suites from two engines compare item by item with `--paired`, and several
// against one baseline with `--table`.

const evalUsage = `toktape eval — ask a model fixed task suites, score the answers, keep the tape

Usage:
  toktape eval [flags]
  toktape eval --paired A.toktape B.toktape
  toktape eval --table BASE.toktape B.toktape [C.toktape ...]

  Sends each item of the suites, one at a time (--parallel sends several at
  once), to /v1/chat/completions at temperature 0 and seed 0, and scores the
  reply by a fixed rule: the answer letter for KMMLU and MMLU-Pro, the model's
  code run against HumanEval's base tests and HumanEval+'s plus tests, the
  four Korean rule scorers for kogen, and for tools the calls the model made.
  By default no thinking switch is sent, so the run measures the model as the
  server serves it; only the answer is scored, and the reasoning is counted
  (what came back is on the card, never what was only asked). The card prints
  each suite's accuracy with its Wilson 95 % interval, and beside it the cost
  per item and the items that ended on the token cap or had no answer text.
  The items are fetched from Hugging Face at pinned revisions on first use,
  cached under ~/.toktape/cache/eval, and are the same items for everyone: the
  tape records their hash.

  A score is how well a model answers within a cap, and a reasoning model
  may think past a cap it was given. The card prints the budget curve of
  every suite, read from the one run: the score the run would have had under
  a cap of 1k, 2k, 4k ... tokens up to its own (the items that finished within
  the budget and were correct, over n), with the median and 90th percentile
  of output tokens. A row whose cut items are 5 % of n or more, or whose cap
  is under 4096 tokens, is cap-bound: its score is marked with * and read as
  a reading of the cap.

  --paired runs McNemar's exact test per suite on the items both tapes
  answered. The two tapes must have asked the same items, and the same
  thinking mode, or it refuses; it refuses a pair that has a cap-bound row
  too, unless --allow-cap-bound, which pairs every suite at the common budget
  instead of by the headline.

  --table compares two tapes or more with the first of them, the baseline: a
  row per suite and tape with its n, score and Wilson 95 % interval, the
  difference to the baseline in points, the items only the baseline got right
  and only this tape got right, McNemar's exact p, and the median output
  tokens per item. It refuses what --paired refuses. Its use is several files
  of one model: run each with the same flags, then put the tapes side by side.

  -o json leaves one JSON object on stdout and nothing else. For a run it is the
  run summary, the object "toktape card <tape> -o json" prints for the tape; the
  progress and the line "tape  PATH" are on stderr. For --paired it is the two
  labels (a, b), the budget when the pair is read at one, the rows and the notes;
  for --table the baseline, the rows and the notes. A refusal or a failure is
  {"error":{...}} instead, and a run that was stopped still prints the summary of
  what it kept, with its own exit code.

  SIGINT or SIGTERM stops the run: no new request goes out, the requests in
  flight are cancelled, and the tape is written with the items finished, its
  warnings reading "stopped after N of M items: interrupted by SIGTERM". One
  line names the signal, the items and the file, and the exit code is 6
  (interrupted). A second signal exits at once and writes nothing.

  The tools suite offers tools and scores the calls that come back. Its 60
  items are made by toktape itself, 20 of them in Korean, ten a family:
    args    one tool, one call with typed arguments
    pick    several similar tools, one of which fits
    two     two independent calls in one turn
    none    a request to answer in text, with no call
    escape  argument text that is hard to escape
    result  a tool result is given, and the next call uses it
  An item is right when the calls are the expected ones: the tool, how many,
  and every argument equal (numbers by value, so 5.0 is 5; no other
  tolerance). In none the text itself is not judged. No tool runs. The request
  leaves tool_choice and parallel_tool_calls out, so a server that allows one
  call a turn by default fails the family two. A wrong item has one code, and
  the card counts them by family: no_call (a needed call is missing),
  wrong_tool, bad_json, wrong_args, extra_call, called_when_not_needed,
  empty_reply (in none, no text either) and cut (the token cap or the wall
  limit ended the reply).

  The code suite runs model-written code. It runs in a container (docker or
  podman; the image needs python3 and numpy, see --sandbox-image) with no
  network, or on Linux in a network namespace; macOS needs a container. The
  suite is refused, never run bare.

Flags:
  --url URL             server to attach to (default: discover)
  --api-key-env NAME    the environment variable that holds the server's key,
                        sent as a bearer token to the --url server and to no
                        other. It takes the variable's name, never the key
  --model NAME          "model" to send (default: the model the server reports)
  --suites LIST         kmmlu,mmlupro,humaneval (default: those three), and by
                        name only kogen, the Korean generation suite, and
                        tools, the tool-call suite; --suite is the same flag
  --thinking MODE       default (the default): send no thinking switch.
                        off: send reasoning_effort "none" and
                        chat_template_kwargs.enable_thinking false.
                        LEVEL: send reasoning_effort LEVEL, a level the
                        server's /props lists (reasoning_effort_levels).
                        max: the highest listed level. The mode is part of
                        the row's name, and two tapes pair only in the same
                        mode
  --max-tokens N|auto   the cap of every request, reasoning and answer
                        together. auto (the default) is the server's context
                        (/props n_ctx, or the listing's max_model_len) less
                        the longest prompt and the template's margin, at most
                        65536 (the highest default a reasoning model's
                        publisher gives); a server that reports no context
                        gets 65536. Time is the bound that matters, and it is
                        set apart: --budget ends the run's asking and
                        --request-timeout bounds one item
  --budget D            the run's wall limit (default none): no item starts
                        after it, and the items left are named per suite; an
                        item in flight finishes, within --request-timeout
  --parallel N          up to N items of a suite in flight at once (default 1).
                        The tape keeps the item order, and N is on the card
                        when it is above 1: a server that batches streams may
                        answer differently than one stream at a time, so
                        compare tapes made with the same N. Five items in a
                        row without an answer stop the run, counted in the
                        order they finish. The code suite still runs its
                        programs one at a time
  --limit N             the first N items of each suite, a mixed subset
                        (default 0 = every item)
  --data-dir DIR        read prepared kmmlu.jsonl, mmlupro.jsonl and
                        humaneval.jsonl (and MANIFEST.json) instead of fetching
  --allow-no-switch     with --thinking off, run a server whose chat template
                        cannot turn thinking off (/props thinking_off is
                        neither or low_effort); every item records think_leak
  --request-timeout D   per item, the wall limit of one request (default 30m);
                        a request that reaches it is not retried, and the
                        item stays in n as wrong, counted apart as timed_out
                        (it is in no point of the budget curve). A
                        connection error, 429 and 5xx are retried four
                        times, other errors end the item and leave n
  --test-timeout D      per HumanEval test run (default 20s)
  --sandbox MODE        auto (default: a container, else Linux namespaces),
                        container or userns
  --sandbox-image IMG   container image with python3 and numpy (default
                        toktape-eval)
  --python PATH         interpreter for the namespace sandboxes (default
                        python3; it needs numpy)
  --paired              compare two eval tapes given as arguments
  --table               compare two or more eval tapes given as arguments
                        with the first, the baseline
  --allow-cap-bound     with --paired or --table, compare tapes that have a
                        cap-bound row at the common budget (the smallest of
                        the caps) instead of refusing them
  -o, --output FORMAT   json, or md for text to paste: the run, the --paired
                        pair (whose own text is Markdown already) or the --table
  --markdown            the same as -o md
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
	suitesList := fs.String("suites", "", "suites to run (same as --suite)")
	thinking := fs.String("thinking", eval.ThinkingDefaultMode, "default, off, max or a level the server lists")
	maxTokens := fs.String("max-tokens", eval.MaxTokensAuto, "cap of every request, reasoning and answer together: a number, or auto")
	budget := fs.Duration("budget", 0, "wall limit of the run (0 is none)")
	limit := fs.Int("limit", 0, "first N items of each suite")
	dataDir := fs.String("data-dir", "", "prepared data directory")
	allowNoSwitch := fs.Bool("allow-no-switch", false, "run a template that cannot turn thinking off")
	requestTimeout := fs.Duration("request-timeout", eval.DefaultRequestTimeout, "per request")
	testTimeout := fs.Duration("test-timeout", eval.DefaultTestTimeout, "per HumanEval test run")
	sandboxMode := fs.String("sandbox", "auto", "auto, container or userns")
	sandboxImage := fs.String("sandbox-image", eval.DefaultSandboxImage, "container image with python3 and numpy")
	python := fs.String("python", "python3", "interpreter for the namespace sandboxes")
	paired := fs.Bool("paired", false, "compare two eval tapes")
	tabled := fs.Bool("table", false, "compare eval tapes with the first of them")
	markdown := fs.Bool("markdown", false, "the same as -o md")
	output := declareOutputFlag(fs)
	allowCapBound := fs.Bool("allow-cap-bound", false, "with --paired or --table, compare cap-bound rows at the common budget")
	parallel := fs.Int("parallel", 1, "items of a suite in flight at once")
	outDir := fs.String("out", defaultRunsDir(), "where the tape is written")
	tag := fs.String("tag", "", "label the run")
	note := fs.String("note", "", "label the run")
	hostLabel := fs.String("host-label", "", "store this instead of the machine's hostname")
	apiKeyEnv := declareAPIKeyEnv(fs)
	extra, err := parseArgs(fs, args)
	if err != nil {
		return c.badFlags("eval", evalUsage, fs, args, err)
	}
	format, refused := outputFor("eval", *output)
	c.json = format.isJSON()
	if refused != nil {
		return c.fail(*refused)
	}
	if *markdown {
		if format == outputJSON {
			return c.usagef("toktape eval: --markdown and -o json are two formats; pass one")
		}
		format = outputMD
	}
	compared := eval.PairedOptions{AllowCapBound: *allowCapBound}
	switch {
	case *tabled && *paired:
		return c.usagef("toktape eval: --paired and --table are two comparisons; pass one")
	case *tabled:
		return runEvalTable(c, extra, compared, format)
	case *paired:
		return runEvalPaired(c, extra, compared, format)
	case *allowCapBound:
		return c.usagef("toktape eval: --allow-cap-bound is for --paired and --table: it compares tapes at their common budget")
	}
	if len(extra) > 0 {
		return c.usagef("toktape eval: unexpected argument %q (two tapes are compared with --paired, more with --table)", extra[0])
	}
	list := *suiteList
	if flagSet(fs, "suites") {
		if flagSet(fs, "suite") {
			return c.usagef("toktape eval: --suite and --suites are the same flag; pass one")
		}
		list = *suitesList
	}
	*thinking = strings.TrimSpace(*thinking)
	if !eval.ValidThinkingMode(*thinking) {
		return c.usagef("toktape eval: --thinking %q: use default, off, max or a reasoning level the server lists", *thinking)
	}
	var suites []string
	for _, s := range strings.Split(list, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !eval.KnownSuite(s) {
			return c.usagef("toktape eval: --suite %q: use %s, separated by commas", s, strings.Join(eval.AllSuites, ", "))
		}
		suites = append(suites, s)
	}
	capTokens, capErr := parseMaxTokens(*maxTokens)
	switch {
	case capErr != nil:
		return c.usagef("toktape eval: --max-tokens %q: use a positive number of tokens, or %s", *maxTokens, eval.MaxTokensAuto)
	case len(suites) == 0:
		return c.usagef("toktape eval: --suite names no suite")
	case *limit < 0:
		return c.usagef("toktape eval: --limit %d: use 0 for every item, or a number of items", *limit)
	case *parallel < 1:
		return c.usagef("toktape eval: --parallel %d: use 1 for one item at a time, or the number of items in flight", *parallel)
	case *budget < 0:
		return c.usagef("toktape eval: --budget %s: use a positive duration, or 0 for none", *budget)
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
	hc, refused := keyedClient(fs, "eval", *url, *apiKeyEnv, server.NewHTTPClient(*parallel))
	if refused != nil {
		return c.fail(*refused)
	}
	keyed := flagSet(fs, "api-key-env")

	pinned := pinCollectors(recorder.Options{})
	opts := eval.Options{
		BaseURL:       *url,
		Model:         *model,
		Suites:        suites,
		Limit:         *limit,
		DataDir:       *dataDir,
		Fetcher:       &eval.Fetcher{CacheDir: evalCacheDir()},
		AllowNoSwitch: *allowNoSwitch,
		Thinking:      *thinking,
		MaxTokens:     capTokens,
		Budget:        *budget,
		Parallel:      *parallel,

		RequestTimeout: *requestTimeout,
		TestTimeout:    *testTimeout,
		Sandbox:        eval.SandboxConfig{Mode: *sandboxMode, Image: *sandboxImage, Python: *python},
		OpenSandbox:    evalOpenSandbox,

		Tag: *tag, Note: *note, Version: version,
		FSRoot:    pinned.FSRoot,
		GPU:       pinned.GPU,
		HTTP:      hc,
		HostLabel: recorder.HostLabel{Set: flagSet(fs, "host-label"), Text: *hostLabel},
	}
	opts.Say = func(s string) { fmt.Fprintf(c.stderr, "  %s\n", s) }
	opts.Progress = func(p eval.Progress) {
		if p.Error != "" {
			fmt.Fprintf(c.stderr, "  %s %s: ERROR %s\n", p.Suite, p.ItemID, clipLine(p.Error, 100))
			return
		}
		fmt.Fprintf(c.stderr, "%s %d/%d correct=%d capped=%d no_answer=%d timed_out=%d elapsed_s=%.0f eta_s=%.0f\n", p.Suite, p.Done, p.Total, p.Correct, p.CapHits, p.NoAnswer, p.TimedOut, p.Elapsed.Seconds(), p.ETA.Seconds())
	}

	tp, err := evalRun(ctx, opts)
	var stopped *eval.Stopped
	if err != nil && !(errors.As(err, &stopped) && tp != nil) {
		return evalFailure(ctx, c, err, *url != "", keyed)
	}
	// Only the tape is written: the ledger and the token card refuse an eval
	// tape (tape.RunSummary.HasTokenStream).
	path, code := c.saveAndPrint("eval", *outDir, tp, format)
	if path == "" || stopped == nil {
		return code
	}
	// The stop's own code stands, its line comes last, and it stays off stdout,
	// which holds the run already.
	if errors.Is(stopped.Cause, context.Canceled) {
		// One line: the signal, the items finished, the file. The tape's
		// warnings carry the same Stopped, so a reader of the file alone
		// cannot take it for a full run.
		return c.fail(failure{code: exitInterrupted, noJSON: true,
			msg: fmt.Sprintf("toktape eval: %s after %d of %d items; partial tape %s", stopped.Reason, stopped.Done, stopped.Total, tildePath(path))})
	}
	return c.fail(failure{code: exitStreams, noJSON: true, msg: "toktape eval: " + stopped.Error(),
		hint: "the tape holds the items answered so far; " + keyHint(stopped, keyed, "rerun to ask them all")})
}

// evalFailure is the one place an eval error becomes an exit code. keyed says
// the run sent a key.
func evalFailure(ctx context.Context, c *cli, err error, urlGiven, keyed bool) int {
	var notOff *eval.ThinkingNotOffError
	var mismatch *eval.DataMismatchError
	var level *eval.ThinkingLevelError
	switch {
	case errors.As(err, &level):
		return c.fail(failure{code: exitUsage, msg: "toktape eval: " + err.Error(),
			hint: keyHint(err, keyed, "--thinking default sends no switch and needs no listing; --thinking off sends the off switches")})
	case errors.Is(err, context.Canceled):
		return c.failf(exitInterrupted, "toktape eval: %s before an item was answered; no tape written", interrupt.Reason(ctx))
	case errors.Is(err, recorder.ErrUnreachable):
		hint := "name the server with --url http://host:port"
		if urlGiven {
			hint = "check the host and port of --url, and that the server is up"
		}
		return c.fail(failure{code: exitUnreachable, msg: fmt.Sprintf("toktape: %v", err), hint: keyHint(err, keyed, hint)})
	case errors.Is(err, eval.ErrNothingAsked):
		// Not a server that answered nothing: the run never asked.
		return c.fail(failure{code: exitUsage, msg: "toktape eval: " + err.Error(),
			hint: "--budget is the run's wall limit and no item starts after it: raise it, or leave it out"})
	case errors.Is(err, recorder.ErrAllStreamsFailed):
		return c.fail(failure{code: exitStreams, msg: fmt.Sprintf("toktape: %v", err),
			hint: keyHint(err, keyed, "the server was reachable but answered no item; it has to serve POST /v1/chat/completions")})
	case errors.As(err, &notOff):
		return c.fail(failure{code: exitUsage, msg: "toktape eval: " + err.Error(),
			hint: "fix the template, or pass --allow-no-switch to run it anyway and read think_leak per item"})
	case errors.Is(err, eval.ErrNoSandbox):
		return c.fail(failure{code: exitUnavailable, msg: "toktape eval: " + err.Error(),
			hint: "model-written code is never run without a sandbox; --suites kmmlu,mmlupro skips the code suite"})
	case errors.As(err, &mismatch):
		return c.fail(failure{code: exitUsage, msg: "toktape eval: " + err.Error(),
			hint: "remove " + tildePath(evalCacheDir()) + " and rerun, or read a prepared directory with --data-dir"})
	default:
		return c.usagef("toktape eval: %v", err)
	}
}

// readEvalTapes reads the eval tapes a comparison was given. ok is false when
// one could not be used, and code is the exit code of the refusal printed.
func readEvalTapes(c *cli, flag string, files []string) (tapes []*tape.Tape, code int, ok bool) {
	for _, f := range files {
		tp, err := tape.Read(f)
		if err != nil {
			return nil, c.usagef("toktape: %v", err), false
		}
		if !tp.Summary.IsEval() {
			return nil, c.usagef("toktape eval %s: %s is not an eval tape", flag, f), false
		}
		tapes = append(tapes, tp)
	}
	return tapes, exitOK, true
}

// evalCompareFailure is the exit of a comparison that was refused.
func evalCompareFailure(c *cli, flag string, err error) int {
	var bound *eval.CapBoundError
	if errors.As(err, &bound) {
		what := "pairs the two tapes"
		if flag == "--table" {
			what = "compares the tapes"
		}
		return c.fail(failure{code: exitUsage, msg: "toktape eval " + flag + ": " + err.Error(),
			hint: "--allow-cap-bound " + what + " at their common budget; a rerun with a larger --max-tokens compares the scores themselves"})
	}
	return c.usagef("toktape eval %s: %v", flag, err)
}

// runEvalPaired prints McNemar's exact test per suite for two eval tapes. Its
// text for a terminal is the Markdown table itself.
func runEvalPaired(c *cli, files []string, opts eval.PairedOptions, format outputFormat) int {
	if len(files) != 2 {
		return c.usagef("toktape eval --paired: expected two eval tape files, got %d", len(files))
	}
	tapes, code, ok := readEvalTapes(c, "--paired", files)
	if !ok {
		return code
	}
	labels := make([]string, len(tapes))
	for i, tp := range tapes {
		if labels[i] = tp.Summary.Tag; labels[i] == "" {
			labels[i] = tp.Summary.ID
		}
	}
	r, err := eval.ReportPaired(tapes[0], tapes[1], labels[0], labels[1], opts)
	switch {
	case err != nil:
		return evalCompareFailure(c, "--paired", err)
	case format == outputJSON:
		return c.writeObject(format, r)
	}
	return c.writeText(r.Markdown())
}

// runEvalTable prints several eval tapes against the first of them.
func runEvalTable(c *cli, files []string, opts eval.PairedOptions, format outputFormat) int {
	if len(files) < 2 {
		return c.usagef("toktape eval --table: expected the baseline's tape and one or more to compare with it, got %d", len(files))
	}
	tapes, code, ok := readEvalTapes(c, "--table", files)
	if !ok {
		return code
	}
	t, err := eval.Table(tapes, evalTableLabels(tapes), opts)
	switch {
	case err != nil:
		return evalCompareFailure(c, "--table", err)
	case format == outputJSON:
		return c.writeObject(format, t)
	case format == outputMD:
		return c.writeText(t.Markdown())
	}
	return c.writeText(evalTableText(t))
}

// evalTableLabels names each tape by the model file and quant its card names.
// Tapes that would share a name carry their tag too, or their run id when they
// have no tag or share that as well.
func evalTableLabels(tapes []*tape.Tape) []string {
	labels := make([]string, len(tapes))
	for i, tp := range tapes {
		labels[i] = orUnknown(card.ModelNameQuant(tp.Summary.Model))
	}
	for _, more := range []func(*tape.Tape) string{
		func(tp *tape.Tape) string { return tp.Summary.Tag },
		func(tp *tape.Tape) string { return tp.Summary.ID },
	} {
		count := map[string]int{}
		for _, l := range labels {
			count[l]++
		}
		for i, tp := range tapes {
			if m := more(tp); count[labels[i]] > 1 && m != "" {
				labels[i] += " (" + m + ")"
			}
		}
	}
	return labels
}

// evalTableText is the table for the terminal: a suite's name on its first row,
// the notes under the rows.
func evalTableText(t *eval.EvalTable) string {
	header := make([]string, len(eval.TableHeader))
	for i, h := range eval.TableHeader {
		header[i] = strings.ToUpper(h)
	}
	right := map[int]bool{}
	for i := 2; i < len(header); i++ {
		right[i] = true
	}
	var rows [][]string
	last := ""
	for _, r := range t.Rows {
		cells := r.Cells()
		if cells[0] == last {
			cells[0] = ""
		} else {
			last = cells[0]
		}
		if r.Baseline {
			cells[1] += " (baseline)"
		}
		rows = append(rows, cells)
	}
	out := t.Head() + "\n\n" + table(header, rows, right)
	for i, n := range t.Notes {
		if i == 0 {
			out += "\n"
		}
		out += n + "\n"
	}
	return out
}

// parseMaxTokens reads --max-tokens: "auto" is 0 (the run fits the cap to the
// server), a positive number is the cap.
func parseMaxTokens(v string) (int, error) {
	v = strings.TrimSpace(v)
	if v == eval.MaxTokensAuto {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("not a positive number")
	}
	return n, nil
}
