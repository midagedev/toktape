package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/card"
	"github.com/midagedev/toktape/internal/card/png"
	"github.com/midagedev/toktape/internal/ledger"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/server/images"
	"github.com/midagedev/toktape/internal/tape"
	"github.com/midagedev/toktape/internal/tui"
)

// How long a run is, is a question about seconds (TTP-76, 2026-09-14).
//
// --n-predict used to default to 256, which is 1.8 s on one box and two
// minutes on another; the unit was wrong, not the number. The default is now a
// wall-clock budget (recorder.DefaultFor) with a generous cap behind it
// (recorder.DefaultMaxTokens), and both flags default to "unset" here so that
// recorder.Options.limit — the one owner of the table — can see what the user
// actually named. Naming --n-predict is still an answer on the "how long" axis
// and still silences the clock.

// -n is tokens, and streams are --sessions (2026-09-14).
//
// llama-bench's `-n, --n-gen` is tokens to generate, and everyone who has
// benchmarked llama.cpp has `-n 128` in their fingers — so does a coding agent,
// in its training data. toktape used to spell concurrency `-n`, which turned
// that muscle memory into 128 concurrent streams against a server with four
// slots. The user overruled a guard in favour of a rename, because a guard
// polices an ambiguity and a rename removes it: `-n` is now the short form of
// --n-predict, the stream count is --sessions with no short form, and
// --concurrency is gone rather than deprecated — two spellings for one concept
// is the shape of the problem.
//
// Not -np / --parallel either: llama-server uses those for the slots a server
// OFFERS, and toktape's number is the streams a client SENDS. Borrowing the
// name would recreate the same near-miss one layer down.
//
// The stream count has a ceiling (defaultMaxSessions) that only a second flag
// carrying the number lifts, so a large count cannot come from a typo or from a
// remembered command line. More streams than the server has slots is refused
// separately, by the recorder, once /props has said how many there are.

// defaultMaxSessions is the most streams one invocation sends without
// --max-sessions. It is a guard against a number nobody meant, not a statement
// about what a server can take: eight is the agent workload the card is built
// around, and every larger run is one somebody should have to say twice.
const defaultMaxSessions = 8

// retiredFlags answers a flag that is not declared any more, or that belongs to
// a neighbouring tool, with the one this tool uses instead, per verb.
// cli.badFlags reads it, so the answer arrives with the rejection rather than
// after a trip to --help. The per-format booleans -o replaced are answered by
// formatHintFor instead, from the matrix, so the hint cannot name a format the
// verb refuses.
var retiredFlags = map[string]map[string]string{
	"record": {
		"concurrency": "streams at once is --sessions N; -n is tokens per stream, as in llama-bench",
		"parallel":    "--parallel is llama-server's slot count; the streams toktape sends at once are --sessions N",
		"np":          "-np is llama-server's slot count; the streams toktape sends at once are --sessions N",
	},
	"log": {
		"n": "at most N rows is --limit N; -n is record's tokens per stream, as in llama-bench",
	},
}

// pinCollectors is the seam the tests use to keep the record verb off this
// machine. In production it is the identity: the recorder then reads the live
// /proc and opens whatever GPU backend is present. A test replaces it so a
// CLI run cannot scan the real process table or exec nvidia-smi, which would
// make the result depend on the box the suite happens to run on.
var pinCollectors = func(o recorder.Options) recorder.Options { return o }

// runLabels are the --tag and --note of one invocation: the user's words for
// the experiment this run belongs to.
type runLabels struct{ tag, note string }

// recordLabels is where runRecord leaves them for saveRun.
//
// saveRun is the one place both the plain run and the --tui run pass through
// on their way to the tape, and it lives here; threading the labels through
// its arguments instead would change a signature that cmd/toktape/tui.go
// calls, which this track does not own. One invocation records one run, and
// runRecord always assigns the pair, so nothing leaks between two Run calls
// in the same process.
var recordLabels runLabels

// recordConfig is what the record verb decided from its flags, apart from the
// recorder's own options. It exists so the plain run and the --tui run take
// the same shape and cannot drift in what they save or print.
type recordConfig struct {
	outDir string
	// card is false under --no-card: no card is rendered, saved or printed.
	card bool
	// format is -o: what is printed instead of the text card.
	format outputFormat
	quiet  bool
}

// recordFlags is every flag the record verb declares.
//
// The declarations live in declareRecordFlags rather than inline in runRecord
// for one reason: cmd/toktape/agent_test.go's TestExamplesInHelpParse parses
// the worked examples printed in --help against the real flag set. A copy of
// the list in the test is exactly the thing that goes stale, and a stale
// example is a command the tool taught the reader and then rejects.
type recordFlags struct {
	url            *string
	sessions       *int
	maxSessions    *int
	forD           *time.Duration
	nPredict       *int
	outDir         *string
	noCard         *bool
	output         *string
	quiet          *bool
	useTUI         *bool
	grid           *string
	wait           *time.Duration
	tag            *string
	note           *string
	prompts        *repeatedFlag
	imageFiles     *repeatedFlag
	promptsFile    *string
	specNMax       *string
	temp           *float64
	noThink        *bool
	thinkBudget    *int
	endpoint       *string
	engineKind     *string
	engine         *string
	model          *string
	params         *repeatedFlag
	ramGBs         *float64
	ramGBsMeasured *float64
	ramSpeed       *string
	ramChannels    *int
	hostLabel      *string
}

// declareRecordFlags registers the record verb's flags on fs.
func declareRecordFlags(fs *flag.FlagSet) *recordFlags {
	f := &recordFlags{prompts: new(repeatedFlag), imageFiles: new(repeatedFlag), params: new(repeatedFlag)}
	f.url = fs.String("url", "", "server base URL (default: discover)")
	// The stream count has one name and no short form; see the note above
	// defaultMaxSessions for why.
	f.sessions = fs.Int("sessions", 0, "streams sent at once")
	f.maxSessions = fs.Int("max-sessions", 0, "raise the stream ceiling; name the same number as --sessions")
	// The "how long" axis, clock first (TTP-76). Both default to 0, which is
	// "the user named none": recorder.Options.limit turns that into the
	// default budget and the runaway cap, and reads a named --n-predict as the
	// choice that silences the clock.
	f.forD = fs.Duration("for", 0, "stop the run after this much wall clock (0 = no clock)")
	f.nPredict = fs.Int("n-predict", 0, "max tokens per stream; naming it turns the clock off")
	// -n is llama-bench's -n: tokens to generate. Both names fill one int, and
	// nothing reads flagSet(fs, "n-predict"): the recorder learns the cap was
	// named from the value alone (Options.limit).
	fs.IntVar(f.nPredict, "n", 0, "max tokens per stream (short for --n-predict)")
	f.outDir = fs.String("out", defaultRunsDir(), "directory for run files")
	f.noCard = fs.Bool("no-card", false, "do not render or save the card")
	f.output = declareOutputFlag(fs)
	f.quiet = fs.Bool("quiet", false, "no progress lines on stderr")
	f.useTUI = fs.Bool("tui", false, "watch the run on the live two-pane screen")
	f.grid = fs.String("grid", tui.DefaultGrid.String(), "tile grid per page as COLSxROWS (0 = fit to the terminal)")
	f.wait = fs.Duration("wait", recorder.DefaultWaitForModel,
		"how long to wait for a server that is still loading its model (0 = fail fast)")
	// tag and note label the experiment this run belongs to. They are
	// recorded in the tape, not only in the ledger, so `toktape log
	// --rebuild` can never lose them.
	f.tag = fs.String("tag", "", "label this run for the experiment log (e.g. ngl=40)")
	f.note = fs.String("note", "", "a free-text note recorded with the run")
	fs.Var(f.prompts, "prompt", "prompt to send; repeatable")
	// The image input mode (TTP-208): a picture sent with the prompt, so a
	// multimodal server's prefill can be measured. "builtin" is the embedded
	// test image, which makes `toktape --image builtin` the zero-config check.
	fs.Var(f.imageFiles, "image", "image to send with the prompt (png, jpeg, webp, or builtin); repeatable")
	// promptsFile is the multi-prompt run (TTP-31): each JSONL line is its
	// own round of streams, all in one tape.
	f.promptsFile = fs.String("prompts", "", "JSONL file, one prompt per line, each sent as its own round")
	// specNMax is the speculative block-size sweep (TTP-35): the prompt set
	// runs once per speculative.n_max value, all in one tape.
	f.specNMax = fs.String("spec-n-max", "", "run the prompt set once per speculative.n_max (e.g. 3,5)")
	// Sampling and the raw path (TTP-55). Without these the card could not
	// show the engine's real number: measured 2026-09-14, the chat path with
	// thinking on ran 11.6 % slower than greedy /completion on the same
	// prompts and the same server.
	f.temp = fs.Float64("temp", 0, "sampling temperature (0 = greedy); unset = the server's default")
	f.noThink = fs.Bool("no-think", false, "ask a reasoning model not to think (chat only)")
	// thinkBudget is the cap on a reasoning model's thinking (TTP-73,
	// 2026-09-14). The wire spelling is the trap: llama.cpp reads
	// `reasoning_budget_tokens` (alias `thinking_budget_tokens`) and silently
	// ignores `reasoning_budget` (tools/server/server-common.cpp:1388).
	// Measured on a real server at max_tokens 300 with the same prompt:
	// reasoning_budget=64 gave 387 characters of reasoning — the server's own
	// unbounded default — and reasoning_budget_tokens=64 gave 294, then the
	// answer.
	f.thinkBudget = fs.Int("think-budget", 0, "cap a reasoning model's thinking at N tokens (chat only)")
	f.endpoint = fs.String("endpoint", tape.EndpointChat, "chat (templated) or completion (the prompt sent verbatim)")
	// The generic OpenAI-compatible mode (TTP-99): which protocol to attach
	// with, and what the user says the engine is on a server that does not
	// say. The claim never fills kind, build or commit — every surface
	// prints it with that word.
	f.engineKind = fs.String("engine-kind", "auto", "server protocol: auto, llama or openai")
	f.engine = fs.String("engine", "", "name the engine on an OpenAI-compatible server, e.g. \"vLLM 0.11\" (a claim)")
	// The model to request, when the server hosts more than one (TTP-157):
	// Ollama and LM Studio list several and the run otherwise takes the
	// first. `--param model=ID` spells the same thing; the flag wins.
	f.model = fs.String("model", "", "model id to request, when the server hosts more than one")
	fs.Var(f.params, "param", "extra request parameter as key=value; repeatable")
	// The host's memory bandwidth (TTP-45). On Linux the machine cannot be
	// asked — see hostRAMOverride — so the operator may state it.
	f.ramGBs = fs.Float64("ram-gbs", 0, "host memory bandwidth in GB/s, as stated by the operator")
	f.ramGBsMeasured = fs.Float64("ram-gbs-measured", 0, "host memory bandwidth in GB/s, as a benchmark measured it")
	f.ramSpeed = fs.String("ram-speed", "", "memory type, e.g. DDR5-5200")
	f.ramChannels = fs.Int("ram-channels", 0, "populated memory channels, e.g. 8")
	// The name the tape carries instead of the machine's (TTP-93). Whether it
	// was given is what matters, not the text: --host-label "" is a deliberate
	// "store no name", so the flag is read through flagSet below and not by
	// testing the string for empty.
	f.hostLabel = fs.String("host-label", "", "store this instead of the machine's hostname; empty stores none")
	return f
}

// runRecord is the root verb: attach, record, save, print the card.
func runRecord(ctx context.Context, c *cli, args []string) int {
	fs := newFlagSet("record")
	f := declareRecordFlags(fs)
	extra, err := parseArgs(fs, args)
	if err != nil {
		return c.badFlags("record", usageText, fs, args, err)
	}
	format, refused := outputFor("record", *f.output)
	c.json = format.isJSON()
	if refused != nil {
		return c.fail(*refused)
	}
	if len(extra) > 0 {
		return c.usagef("toktape record: unexpected argument %q", extra[0])
	}

	if *f.forD < 0 {
		return c.fail(failure{
			code: exitUsage,
			msg:  fmt.Sprintf("toktape record: --for %s: a budget cannot be negative", *f.forD),
			hint: "--for 30s aims the run at thirty seconds; --for 0 turns the clock off",
		})
	}

	// The images are read and checked here, before anything contacts a server:
	// a file the run cannot send is refused by name while the user is looking.
	imgs, err := loadImages(*f.imageFiles)
	if err != nil {
		return c.usagef("toktape record: %v", err)
	}
	if len(imgs) > 0 && flagSet(fs, "prompts") {
		return c.usagef(`toktape record: --image and --prompts are alternatives; name a line's images in the file: {"prompt":"...","images":["builtin"]}`)
	}
	if len(imgs) > 0 && *f.endpoint == tape.EndpointCompletion {
		return c.usagef("toktape record: --image needs --endpoint chat; the completion endpoint sends one raw text prompt")
	}

	var rounds []recorder.Round
	if flagSet(fs, "prompts") {
		if len(*f.prompts) > 0 {
			return c.usagef("toktape record: --prompts and --prompt are alternatives, not a pair")
		}
		if *f.promptsFile == "" {
			return c.usagef("toktape record: --prompts needs a file")
		}
		rounds, err = readPromptsFile(*f.promptsFile)
		if err != nil {
			return c.fail(failure{
				code: exitUsage,
				msg:  fmt.Sprintf("toktape record: --prompts %s: %v", *f.promptsFile, err),
				hint: `one line is one round, e.g. {"name":"sql","prompt":"Write a query that ..."}`,
			})
		}
	}

	var sweep []int
	if flagSet(fs, "spec-n-max") {
		sweep, err = recorder.ParseSpecNMax(*f.specNMax)
		if err != nil {
			return c.usagef("toktape record: --spec-n-max %s: %v", *f.specNMax, err)
		}
	}

	sampling, err := samplingOptions(samplingFlags{
		endpoint:    *f.endpoint,
		tempSet:     flagSet(fs, "temp"),
		temp:        *f.temp,
		noThink:     *f.noThink,
		budgetSet:   flagSet(fs, "think-budget"),
		thinkBudget: *f.thinkBudget,
		params:      *f.params,
	})
	if err != nil {
		return c.usagef("toktape record: %v", err)
	}
	for _, w := range sampling.warnings {
		fmt.Fprintf(c.stderr, "toktape record: %s\n", w)
	}
	if err := checkRawPrompts(sampling.endpoint, rounds); err != nil {
		return c.usagef("toktape record: %v", err)
	}

	// The generic OpenAI-compatible mode (TTP-99): which protocol to speak,
	// and what the user says the engine is on a server that does not say.
	switch *f.engineKind {
	case "auto", "llama", "openai":
	default:
		return c.usagef("toktape record: --engine-kind %s: use auto, llama or openai", *f.engineKind)
	}
	if *f.engine != "" && *f.engineKind == "llama" {
		return c.usagef("toktape record: --engine names the engine, but a llama-server names itself; use it with --engine-kind openai (or auto)")
	}
	if sampling.endpoint == tape.EndpointCompletion && *f.engineKind == "openai" {
		return c.usagef("toktape record: --endpoint completion is llama-server's raw endpoint; an OpenAI-compatible server has /v1/chat/completions only")
	}

	hostRAM, err := hostRAMOverride(fs, ramFlags{
		gbs:         *f.ramGBs,
		gbsMeasured: *f.ramGBsMeasured,
		speed:       *f.ramSpeed,
		channels:    *f.ramChannels,
	})
	if err != nil {
		return c.usagef("toktape record: %v", err)
	}

	opts := recorder.Options{
		BaseURL:      *f.url,
		Prompts:      imagePrompts(promptRequests(*f.prompts), imgs),
		Rounds:       rounds,
		SpecNMax:     sweep,
		Concurrency:  *f.sessions,
		For:          clockBudget(fs, *f.forD),
		MaxTokens:    *f.nPredict,
		Params:       sampling.params,
		Endpoint:     sampling.endpoint,
		EngineKind:   *f.engineKind,
		EngineClaim:  *f.engine,
		Model:        *f.model,
		Version:      version,
		WaitForModel: waitBudget(fs, *f.wait),
		// Waiting for a server that is not listening yet is only done when
		// the user asked for it by naming a --wait: it is the "I started
		// both at once" case, and without the flag a mistyped --url must
		// still fail in a second rather than in ten minutes.
		WaitForStart: flagSet(fs, "wait") && *f.wait > 0,
		HostRAM:      hostRAM,
		HostLabel:    recorder.HostLabel{Set: flagSet(fs, "host-label"), Text: *f.hostLabel},
	}
	if code := checkSessions(c, fs, f, opts); code != exitOK {
		return code
	}
	opts = pinCollectors(opts)
	parsedGrid, err := tui.ParseGrid(*f.grid)
	if err != nil {
		return c.usagef("toktape record: --%v", err)
	}
	recordGrid = parsedGrid
	recordLabels = runLabels{tag: *f.tag, note: *f.note}
	cfg := recordConfig{outDir: *f.outDir, card: !*f.noCard, format: format, quiet: *f.quiet}

	if *f.useTUI {
		if isTTY(c.stdout) {
			return recordTUI(ctx, c, opts, cfg)
		}
		fmt.Fprintln(c.stderr, "toktape: --tui needs a terminal on stdout; using progress lines instead")
	}
	return recordPlain(ctx, c, opts, cfg)
}

// checkSessions refuses a stream count nobody should get by accident, before
// anything contacts a server.
//
// The count checked is the one the recorder will actually send
// (Options.Sessions), not the flag: nine --prompt flags open nine streams with
// no --sessions at all, and a ceiling the prompt list walks around is not one.
// The slot check is not here — it needs the server's answer and lives in the
// recorder (recorder.ErrMoreSessionsThanSlots).
func checkSessions(c *cli, fs *flag.FlagSet, f *recordFlags, opts recorder.Options) int {
	if flagSet(fs, "sessions") && *f.sessions < 1 {
		return c.fail(failure{
			code: exitUsage,
			msg:  fmt.Sprintf("toktape record: --sessions %d: a run sends at least one stream", *f.sessions),
			hint: "leave --sessions off for one stream, or give a count such as --sessions 4",
		})
	}
	ceiling := defaultMaxSessions
	named := flagSet(fs, "max-sessions")
	if named && *f.maxSessions < 1 {
		return c.fail(failure{
			code: exitUsage,
			msg:  fmt.Sprintf("toktape record: --max-sessions %d: a ceiling must allow at least one stream", *f.maxSessions),
			hint: "--max-sessions only raises the ceiling; give it the same number as --sessions",
		})
	}
	if named {
		ceiling = *f.maxSessions
	}
	n := opts.Sessions()
	if n <= ceiling {
		return exitOK
	}
	if named {
		return c.fail(failure{
			code: exitUsage,
			msg: fmt.Sprintf("toktape record: --max-sessions %d is below the %d streams this run sends; it is a ceiling, not a second count",
				*f.maxSessions, n),
			hint: fmt.Sprintf("give the ceiling the same number: --sessions %d --max-sessions %d", n, n),
		})
	}
	if flagSet(fs, "sessions") {
		hint := fmt.Sprintf("if %d streams is what you mean, say it twice: --sessions %d --max-sessions %d", n, n, n)
		if n >= 32 {
			// A count this large is far likelier a generation length than a
			// stream count, and the reader who typed it learned -n from
			// llama-bench. Under 32 tokens is not a decode rate at all, so the
			// clause would only confuse a small number.
			hint += fmt.Sprintf(". If %d was a token count, as llama-bench's -n is, that is -n %d here", n, n)
		}
		return c.fail(failure{
			code: exitUsage,
			msg: fmt.Sprintf("toktape record: --sessions %d is over the ceiling of %d streams at once",
				n, defaultMaxSessions),
			hint: hint,
		})
	}
	// No --sessions: the count came from the prompts, one stream each.
	return c.fail(failure{
		code: exitUsage,
		msg: fmt.Sprintf("toktape record: the prompts given would be sent as %d streams at once, over the ceiling of %d",
			n, defaultMaxSessions),
		hint: fmt.Sprintf("to send them all at once, say so: --max-sessions %d; or name fewer with --sessions N", n),
	})
}

// recordPlain is the non-interactive run: progress lines on stderr, the card
// on stdout.
func recordPlain(ctx context.Context, c *cli, opts recorder.Options, cfg recordConfig) int {
	pr := newProgress(c.stderr, cfg.quiet)
	opts.Progress = pr.handle

	pr.start()
	tp, err := recorder.Record(ctx, opts)
	pr.stop()
	stop, err := keptStop(tp, err)
	if err != nil {
		return c.reportRecordError(foldSignal(ctx, err), opts.BaseURL != "")
	}

	// A stopped run's tape is saved as the run's record, but its card is not
	// made: a partial run is not one to post (recsig, 2026-12-06).
	arts, err := saveRun(cfg.outDir, tp, cfg.card && stop == nil)
	if err != nil {
		if arts.tape == "" {
			return c.usagef("toktape: %v", err)
		}
		fmt.Fprintf(c.stderr, "toktape: %v\n", err)
	}
	code, werr := writeCard(c, tp, cfg)
	if code != exitOK {
		return code
	}
	if stop != nil {
		// The stop is exit 6 whether or not the card got out; the line for a
		// card that did not comes first, so the stop's line stays the last.
		if werr != nil {
			c.outputLost(werr, arts.tape)
		}
		return c.reportStopped(stop, arts)
	}
	if werr != nil {
		return c.outputLost(werr, arts.tape)
	}
	if !cfg.quiet {
		fmt.Fprint(c.stderr, shareHint(cfg.outDir, tp, arts))
	}
	return exitOK
}

// printCard writes the run's product to stdout: the -o format when one was
// named, else the card, or nothing under --no-card. --no-card is about the
// card, so a named format is printed either way. A write that fails is
// reported (outputLost): the callers here have no tape path to name.
func printCard(c *cli, tp *tape.Tape, cfg recordConfig) int {
	code, werr := writeCard(c, tp, cfg)
	if code == exitOK && werr != nil {
		return c.outputLost(werr, "")
	}
	return code
}

// writeCard is printCard's two outcomes kept apart: the exit code of a card
// that could not be rendered, and the error of the write to stdout. A caller
// that has a stop to report keeps both.
func writeCard(c *cli, tp *tape.Tape, cfg recordConfig) (code int, writeErr error) {
	if cfg.format == outputDefault && !cfg.card {
		return exitOK, nil
	}
	out, err := renderRun(tp, cfg.format)
	if err != nil {
		return c.usagef("toktape: %v", err), nil
	}
	_, werr := fmt.Fprint(c.stdout, out)
	return exitOK, werr
}

// artifacts are the files one run left on disk.
type artifacts struct {
	tape     string
	cardText string
	cardPNG  string
}

// saveRun writes the tape and, unless the run was asked not to, both cards.
//
// The PNG is written on every run rather than on request because it is the
// thing that actually gets posted: a card that has to be asked for is a card
// that does not exist when the user is about to close the terminal. A failure
// to render it is reported and does not fail the run — the tape is the record,
// and it is already on disk by then.
func saveRun(outDir string, tp *tape.Tape, wantCard bool) (artifacts, error) {
	var a artifacts
	// The labels go into the tape, not only into the ledger, so
	// `toktape log --rebuild` regenerates the table with them intact.
	tp.Summary.Tag, tp.Summary.Note = recordLabels.tag, recordLabels.note
	a.tape = filepath.Join(outDir, tp.Summary.ID+tape.Ext)
	if err := tape.Write(a.tape, tp); err != nil {
		a.tape = ""
		return a, fmt.Errorf("saving the run file: %w", err)
	}
	// The experiment ledger is a cache of the tapes, and the tape is already
	// safe by now, so a ledger that could not be appended to is a warning the
	// callers print, never a failed run.
	ledgerErr := ledger.Append(outDir, tp)
	if ledgerErr != nil {
		ledgerErr = fmt.Errorf("updating the experiment log: %w", ledgerErr)
	}
	if !wantCard {
		return a, ledgerErr
	}

	textPath := filepath.Join(outDir, tp.Summary.ID+".card.txt")
	if err := os.WriteFile(textPath, []byte(card.Text(&tp.Summary)), 0o644); err != nil {
		return a, errors.Join(ledgerErr, fmt.Errorf("saving the card: %w", err))
	}
	a.cardText = textPath

	pngPath := filepath.Join(outDir, tp.Summary.ID+".card.png")
	if err := png.Write(pngPath, &tp.Summary); err != nil {
		return a, errors.Join(ledgerErr, fmt.Errorf("saving the image card: %w", err))
	}
	a.cardPNG = pngPath
	return a, ledgerErr
}

// shareHint is the block a finished run ends with.
//
// It is the last thing a first-time user reads, so it names what exists and
// the two commands that do something with it, and nothing else. The compare
// line appears only when there is an earlier run of the same model to compare
// against: an instruction that cannot be followed is worse than no line.
//
// A run with failed streams is not a run to post, so it opens with the
// server's own words instead (streamFailureBlock) and the Markdown line is
// held back; the tape and card lines stay, because the run did happen and its
// files are on disk. A run that lost no stream but is not a usable
// measurement — every stream too short for a rate, or no token count to
// derive one from — gets the same treatment (unusableMeasurementBlock,
// 2026-09-21): an 8-token answer saved, exited 0 and was invited to be
// posted, and the tape was a sample wearing a card.
func shareHint(outDir string, tp *tape.Tape, a artifacts) string {
	var b strings.Builder
	b.WriteString(streamFailureBlock(tp))
	unusable := unusableMeasurementBlock(tp)
	b.WriteString(unusable)
	// What the run decided before its first request, in one line (TTP-150):
	// two cards with different prompt lengths are two plans, and the line is
	// where a reader sees which limit chose this one. Not on the card — the
	// card's Prefill row already carries the length; this is the why.
	if line := recorder.PlanLine(&tp.Summary, tp.Summary.Concurrency); line != "" {
		fmt.Fprintf(&b, "· %s\n", line)
	}
	if a.tape != "" {
		fmt.Fprintf(&b, "✓ Tape   %s\n", tildePath(a.tape))
	}
	switch {
	case a.cardText != "" && a.cardPNG != "":
		fmt.Fprintf(&b, "✓ Card   %s · %s\n", tildePath(a.cardText), filepath.Base(a.cardPNG))
	case a.cardText != "":
		fmt.Fprintf(&b, "✓ Card   %s\n", tildePath(a.cardText))
	}
	if a.tape == "" {
		return b.String()
	}
	// A run with failed streams is not a run to post: the card reports the
	// streams that finished, and a Reddit post of it would quote figures the
	// tape itself says are partial. The failure block above says what happened
	// instead, and the tape/card lines stay because the files do exist. The
	// unusable block holds the line back for the same reason: a sample is not
	// a figure to post, whatever the exit code said.
	if tp.Summary.Aggregate.StreamsFailed == 0 && unusable == "" {
		// 2026-09-21: this read "Post it: … (Reddit-ready, copied to clipboard)".
		// The user called that over the top, and it was: a tool does not
		// advertise its own output. The line names the command and what it
		// does, like the two beside it.
		fmt.Fprintf(&b, "→ Markdown: toktape card %s -o md --copy\n",
			tildePath(a.tape))
	}
	// The tape is what separates a card from a screenshot: whoever has the file
	// can replay the run instead of taking the numbers on trust.
	fmt.Fprintf(&b, "→ Replay:   toktape play %s\n",
		tildePath(a.tape))
	if prev := previousTape(outDir, tp); prev != "" {
		fmt.Fprintf(&b, "→ Compare:  toktape compare %s %s\n", tildePath(prev), tildePath(a.tape))
	}
	return b.String()
}

// previousTape is the newest earlier run of the same model in outDir, or "".
//
// Run IDs are <date>-<time>-<model slug>, so the same model sorts together and
// lexical order is chronological order. The names choose the candidates; a
// candidate is opened only to rule out a chat tape (compare refuses a chat
// against a benchmark, so naming one would print a command that exits 1),
// newest first, so the usual case opens one file.
func previousTape(outDir string, tp *tape.Tape) string {
	slug := tape.SlugFromModel(tp.Summary.Model.FileName)
	if slug == "" {
		return ""
	}
	// Both extensions: the previous run may predate the .toktape name.
	matches, err := filepath.Glob(filepath.Join(outDir, "*-"+slug+tape.Ext))
	if err != nil {
		return ""
	}
	if legacy, err := filepath.Glob(filepath.Join(outDir, "*-"+slug+tape.LegacyExt)); err == nil {
		matches = append(matches, legacy...)
	}
	current := filepath.Join(outDir, tp.Summary.ID+tape.Ext)
	var earlier []string
	for _, m := range matches {
		if m == current {
			continue
		}
		if filepath.Base(m) > filepath.Base(current) {
			continue // a run from the future is not a previous run
		}
		earlier = append(earlier, m)
	}
	sort.Slice(earlier, func(i, j int) bool {
		return filepath.Base(earlier[i]) > filepath.Base(earlier[j])
	})
	for _, m := range earlier {
		prev, err := tape.Read(m)
		if err != nil || prev.Summary.IsChat() || !prev.Summary.HasTokenStream() {
			continue
		}
		return m
	}
	return ""
}

// waitBudget turns the --wait flag into Options.WaitForModel. An explicit
// `--wait 0` is fail fast, which the recorder spells NoWait because zero is
// the zero value and the zero value has to stay the sane default.
func waitBudget(fs *flag.FlagSet, wait time.Duration) time.Duration {
	if flagSet(fs, "wait") && wait <= 0 {
		return recorder.NoWait
	}
	return wait
}

// clockBudget is what the recorder is told about --for (TTP-76).
//
// The flag has three states and a duration has two, so a sentinel carries the
// third, exactly as waitBudget does: not named at all is 0 and gets
// recorder.DefaultFor, `--for 0` is recorder.NoClock and gets no clock at all,
// and a named duration is itself. The CLI decides nothing else about it —
// which of the two limits applies is recorder.Options.limit's table.
func clockBudget(fs *flag.FlagSet, d time.Duration) time.Duration {
	if !flagSet(fs, "for") {
		return 0
	}
	if d == 0 {
		return recorder.NoClock
	}
	return d
}

// flagSet reports whether the named flag was given on the command line, as
// opposed to left at its default.
func flagSet(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

// promptRequests turns the repeated --prompt values into stream requests. No
// prompt at all means the recorder picks its deterministic default set, which
// is what makes the zero-argument run comparable between two machines.
func promptRequests(prompts []string) []server.StreamRequest {
	if len(prompts) == 0 {
		return nil
	}
	out := make([]server.StreamRequest, 0, len(prompts))
	for _, p := range prompts {
		out = append(out, server.StreamRequest{
			Messages: []tape.Message{{Role: "user", Content: p}},
		})
	}
	return out
}

// loadImages reads every --image value, in the order given.
func loadImages(specs []string) ([]server.Image, error) {
	out := make([]server.Image, 0, len(specs))
	for _, spec := range specs {
		img, err := server.LoadImage(spec)
		if err != nil {
			return nil, err
		}
		out = append(out, img)
	}
	return out, nil
}

// imagePrompts attaches the run's images to every prompt it sends. With images
// and no --prompt the one prompt is the fixed question, so `--image builtin`
// alone is a complete run.
func imagePrompts(reqs []server.StreamRequest, imgs []server.Image) []server.StreamRequest {
	if len(imgs) == 0 {
		return reqs
	}
	if len(reqs) == 0 {
		reqs = []server.StreamRequest{{Messages: []tape.Message{{Role: "user", Content: images.Question}}}}
	}
	for i := range reqs {
		reqs[i].AttachImages(imgs...)
	}
	return reqs
}

// sampling is what the sampling flags decided: the parameters every request
// carries, the path it is sent to, and anything the user should be told about
// what they asked for.
type sampling struct {
	params   map[string]any
	endpoint string
	warnings []string
}

// samplingFlags is the record verb's sampling half, as typed.
type samplingFlags struct {
	endpoint string
	// tempSet, not temp, decides whether a temperature is sent at all.
	tempSet bool
	temp    float64
	noThink bool
	// budgetSet, not thinkBudget, decides whether a budget is sent: 0 is a
	// meaningful budget ("do not think") and the zero value must stay "the
	// server decides".
	budgetSet   bool
	thinkBudget int
	params      []string
}

// ignoredThinkKeys are request keys that look like the reasoning budget and
// are not. llama.cpp reads `reasoning_budget_tokens` and its alias
// `thinking_budget_tokens`; anything else named budget is dropped without a
// word, so a --param that spells it wrong would record a run whose card says
// a budget was asked for when nothing was capped (measured 2026-09-14: 387
// characters of reasoning with `reasoning_budget`, 294 with
// `reasoning_budget_tokens`, same prompt and cap).
var ignoredThinkKeys = []string{"reasoning_budget", "thinking_budget"}

// reservedParams are the keys --param may not set, because each one is the
// request itself rather than a parameter of it: overriding one would send
// something other than the prompt the tape says it sent.
var reservedParams = []string{"messages", "prompt", "stream"}

// samplingOptions turns --endpoint, --temp, --no-think and --param into the
// request parameters and the path.
//
// tempSet, not the value, decides whether a temperature is sent: `--temp 0` is
// greedy and must reach the server, while an unnamed flag must leave the
// server's own default alone. A number we did not send must never appear on
// the card (the repo's unknown rule), and the only way to keep that true is to
// send nothing when nothing was asked for.
func samplingOptions(f samplingFlags) (sampling, error) {
	out := sampling{endpoint: f.endpoint}
	switch f.endpoint {
	case tape.EndpointChat, tape.EndpointCompletion:
	default:
		return out, fmt.Errorf("--endpoint %s: use %s or %s", f.endpoint, tape.EndpointChat, tape.EndpointCompletion)
	}
	if f.noThink && f.endpoint == tape.EndpointCompletion {
		return out, fmt.Errorf("--no-think has nothing to turn off on --endpoint %s: thinking is the template's, and a raw prompt has none", tape.EndpointCompletion)
	}
	if f.budgetSet && f.endpoint == tape.EndpointCompletion {
		return out, fmt.Errorf("--think-budget has nothing to cap on --endpoint %s: thinking is the template's, and a raw prompt has none", tape.EndpointCompletion)
	}
	if f.budgetSet && f.noThink {
		return out, errors.New("--no-think turns thinking off and --think-budget caps it; give one")
	}
	if f.budgetSet && f.thinkBudget < 0 {
		return out, fmt.Errorf("--think-budget %d: give a token count, or leave the flag off for the server's own budget", f.thinkBudget)
	}

	merged := map[string]any{}
	for _, kv := range f.params {
		k, v, err := parseParam(kv)
		if err != nil {
			return out, err
		}
		merged[k] = v
		for _, ignored := range ignoredThinkKeys {
			if k == ignored {
				out.warnings = append(out.warnings, fmt.Sprintf(
					"--param %s is not read by llama-server and is silently dropped; --think-budget N sends reasoning_budget_tokens", k))
			}
		}
	}
	if f.tempSet {
		merged["temperature"] = f.temp
	}
	if f.budgetSet {
		// The engine's own key. `reasoning_budget` (no _tokens) parses and is
		// then ignored, so the spelling is not a detail.
		merged["reasoning_budget_tokens"] = f.thinkBudget
	}
	if f.noThink {
		// The engine's own switch (llama.cpp tools/server/README.md:
		// chat_template_kwargs "allows sending additional parameters to the
		// json templating system. For example: {"enable_thinking": false}").
		// A kwargs object the user supplied is kept and this key added to it,
		// so the two flags cannot silently cancel each other.
		kw, _ := merged["chat_template_kwargs"].(map[string]any)
		if kw == nil {
			kw = map[string]any{}
		}
		kw["enable_thinking"] = false
		merged["chat_template_kwargs"] = kw
	}
	if len(merged) > 0 {
		out.params = merged
	}
	return out, nil
}

// checkRawPrompts refuses a multi-turn prompt on the raw path.
//
// A prompts file may carry a whole conversation ("messages": [...]), and
// /completion takes one string. Flattening it to the last turn would record a
// tape whose prompt is not the prompt the user wrote, which is the one thing
// the prompt record exists to prevent — so the run stops here instead, while
// the user can still choose between the two endpoints. Every other prompt
// source builds a single turn and passes.
func checkRawPrompts(endpoint string, rounds []recorder.Round) error {
	if endpoint != tape.EndpointCompletion {
		return nil
	}
	for k, rd := range rounds {
		for _, p := range rd.Prompts {
			if len(p.Messages) > 1 {
				// Rounds are numbered, not line-numbered: the parser skips
				// blank lines, so the k-th round is rarely the k-th line of
				// the file. The number here is the one the card prints for an
				// unnamed round, which is what the user will look for.
				name := rd.Name
				if name == "" {
					name = fmt.Sprintf("round %d", k+1)
				}
				return fmt.Errorf("--endpoint %s sends one prompt verbatim, but %s of the prompts file is a %d-message conversation; use --endpoint %s for it",
					tape.EndpointCompletion, name, len(p.Messages), tape.EndpointChat)
			}
		}
	}
	return nil
}

// parseParam splits one --param into its key and its value.
//
// The value is decoded as JSON when it is valid JSON, so a number stays a
// number, a bool a bool and an object an object — llama-server rejects
// "0.7" where it wants 0.7. Anything that is not valid JSON is the string it
// was typed as, which is what makes --param reasoning_effort=high work
// without quoting.
func parseParam(kv string) (string, any, error) {
	key, raw, found := strings.Cut(kv, "=")
	key = strings.TrimSpace(key)
	if !found || key == "" {
		return "", nil, fmt.Errorf("--param %q: expected key=value", kv)
	}
	for _, reserved := range reservedParams {
		if key == reserved {
			return "", nil, fmt.Errorf("--param %s: %s is the request, not a parameter of it; use --prompt or --endpoint", key, key)
		}
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return key, raw, nil
	}
	return key, v, nil
}

// headerLine is the one line printed the moment the run is attached:
// what server, what build, what model, which process.
func headerLine(s *tape.RunSummary) string {
	// An engine that did not identify itself is "?", the card's word for an
	// unknown, never "unknown" (TTP-37).
	kind := string(s.Server.Kind)
	if kind == "" || s.Server.Kind == tape.ServerUnknown {
		kind = "?"
	}
	parts := []string{fmt.Sprintf("→ %s at %s", kind, s.Server.URL)}
	if s.Server.Build != "" {
		parts[0] += " (" + s.Server.Build + ")"
	} else if s.Server.Kind == tape.ServerOpenAI {
		// A generic OpenAI-compatible server reports no build (TTP-99):
		// the line says "?" rather than leaving the version out.
		parts[0] += " (?)"
	}

	// The model is card.ModelNameQuant — the model that ran, with the quant
	// appended only when the name does not already carry it (2026-09-15, user:
	// "모델이 다 실제값으로 찍혀야해"): the variant directory for a shard set, the
	// file's stem for one file, never the GGUF header's general.name, which a
	// re-quantised variant keeps from the base model. This was the sixth private
	// copy of the fallback; the other five went to card that day and this one
	// with them, because render's openAttachLine replicates this line and a
	// disagreement between the two is a clip that opens naming another model
	// than the run it opens on.
	model := card.ModelNameQuant(s.Model)
	if model == "" {
		model = "?"
	}
	parts = append(parts, model)

	if s.Server.PID > 0 {
		parts = append(parts, fmt.Sprintf("pid %d", s.Server.PID))
	} else {
		parts = append(parts, "no /proc view")
	}
	return strings.Join(parts, " · ")
}

// The host's memory bandwidth, stated by the operator (TTP-45, 2026-09-14).
//
// On Linux the machine cannot be asked: the memory speed and the channel count
// live in the DMI tables, and /sys/firmware/dmi/tables/DMI is mode 0400
// root-only (internal/procmon/host.go leaves both empty there). So a partially
// offloaded run — the very case the card's "of peak" ratio exists for — has no
// host ceiling and prints no ratio at all.
//
// The way out is to let the operator say the number, and then never present
// what they said as something the tool observed. That is the whole reason
// tape.RAMSource exists, and why "stated" and "measured" are two flags rather
// than one flag and a mode: a figure derived from a memory type cannot be a
// benchmark result, so there must be no way to label it as one.
//
// None of this is a default. Without these flags the fields stay 0 and "" and
// the card prints "?", as it did before.

// ramFlags is the record verb's bandwidth half, as typed.
type ramFlags struct {
	gbs         float64
	gbsMeasured float64
	speed       string
	channels    int
}

// bytesPerGB is the decimal GB the bandwidth world counts in — the same unit
// internal/bandwidth derives a DDR peak in (MT/s × bytes × channels × 1e6).
const bytesPerGB = 1_000_000_000

// hostRAMOverride turns the four flags into the recorder's override.
func hostRAMOverride(fs *flag.FlagSet, f ramFlags) (recorder.HostRAM, error) {
	var out recorder.HostRAM
	stated, measured := flagSet(fs, "ram-gbs"), flagSet(fs, "ram-gbs-measured")
	switch {
	case stated && measured:
		return out, errors.New("--ram-gbs and --ram-gbs-measured are alternatives: one figure has one source")
	case stated && f.gbs <= 0:
		return out, fmt.Errorf("--ram-gbs %v: give a positive GB/s", f.gbs)
	case measured && f.gbsMeasured <= 0:
		return out, fmt.Errorf("--ram-gbs-measured %v: give a positive GB/s", f.gbsMeasured)
	}
	if flagSet(fs, "ram-channels") && f.channels <= 0 {
		return out, fmt.Errorf("--ram-channels %d: give a positive channel count", f.channels)
	}
	// Two ways to reach one ceiling is one ceiling too many: --ram-gbs is the
	// figure itself, and --ram-speed with --ram-channels is the derivation of
	// it. --ram-speed alone is only the label the card prints beside the RAM
	// size, so it may accompany either.
	if (stated || measured) && f.channels > 0 {
		return out, errors.New("--ram-channels derives a bandwidth and --ram-gbs states one; give one of the two")
	}

	switch {
	case stated:
		// Rounded, not truncated: 204.8 * 1e9 is 204799999999.99997 in
		// binary floating point, and a ceiling one byte short of the one the
		// operator typed is a figure nobody stated.
		out.BytesPerSec = int64(math.Round(f.gbs * bytesPerGB))
		out.Source = tape.RAMSourceStated
	case measured:
		out.BytesPerSec = int64(math.Round(f.gbsMeasured * bytesPerGB))
		out.Source = tape.RAMSourceMeasured
	}
	out.Speed, out.Channels = f.speed, f.channels
	if out.Source == "" && (out.Speed != "" || out.Channels > 0) {
		// A memory type and a channel count are what the DMI tables would
		// have said, but they did not: the operator did. The card must be
		// able to tell those apart.
		out.Source = tape.RAMSourceStated
	}
	return out, nil
}

// streamFailureBlock is what a run with dead streams opens the share block
// with, or "" for a run without any.
//
// A run where streams died used to end with the card, the ✓ lines and an
// invitation to post it, with "2 of 4 failed" buried inside the card — a
// first-time user got a broken tape and a nudge to share it (measured
// 2026-09-20: a context_length_exceeded run exited 0 looking like a success).
// The server's own error words are the thing to show, because they are more
// specific than anything that could be written here, so they are quoted (each
// distinct sentence once, first 160 runes, with ×N when more than one stream
// said it) under the count, followed by the one lever that fits them.
func streamFailureBlock(tp *tape.Tape) string {
	n := tp.Summary.Aggregate.StreamsFailed
	if n == 0 {
		return ""
	}
	sent := tp.Summary.Aggregate.Streams
	if sent == 0 {
		sent = tp.Summary.Concurrency
	}
	var errs []string
	for _, r := range tp.Requests {
		if r.Error != "" {
			errs = append(errs, r.Error)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "✗ %d of %d streams failed", n, sent)
	if texts, counts := dedupeErrors(errs); len(texts) > 0 {
		for i, text := range texts {
			if i == 0 {
				b.WriteString(": ")
			} else {
				b.WriteString("; ")
			}
			b.WriteString(truncateError(text))
			if counts[i] > 1 {
				fmt.Fprintf(&b, " ×%d", counts[i])
			}
		}
	} else {
		// The summary counted failures the requests no longer name — a tape
		// from an older build, or a stream that produced nothing without
		// erroring. The count is still the fact; an invented sentence is not.
		b.WriteString(" (no error text on the tape)")
	}
	fmt.Fprintf(&b, "\n→ %s\n", failureLever(strings.Join(errs, "; "), &tp.Summary))
	return b.String()
}

// truncateError keeps a server's error to its first 160 runes. The whole
// sentence is on the server's own log; the share block needs enough of it to
// be recognised, not all of it.
func truncateError(s string) string {
	runes := []rune(s)
	if len(runes) <= 160 {
		return s
	}
	return string(runes[:160]) + "…"
}

// dedupeErrors folds identical error sentences into one text each, in first
// appearance order, and returns the per-text counts beside them.
func dedupeErrors(errs []string) (texts []string, counts []int) {
	for _, e := range errs {
		for i, t := range texts {
			if t == e {
				counts[i]++
				goto next
			}
		}
		texts = append(texts, e)
		counts = append(counts, 1)
	next:
	}
	return texts, counts
}

// failureLever is the one line of advice under a failed-streams block,
// matched from the server's own words and the engine the summary names —
// both by nextStep, the one owner of that table. An error the table does not
// recognise gets no invented advice — the server's sentence is printed above
// it, and a guess dressed as a fix is how a first-time user learns to
// distrust the tool.
func failureLever(errText string, s *tape.RunSummary) string {
	if step := nextStep(errText, s); step != "" {
		return step
	}
	return "the server's words are above; the streams that finished are what the card reports"
}
