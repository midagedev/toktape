package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"syscall"

	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// One door out of every unsuccessful invocation (TTP-71, 2026-09-14).
//
// Most people who run toktape drive it from a coding agent, and an agent has
// no source to read: it has the exit code, whatever is on stdout and --help.
// A failure therefore owes three things at once — the exit code a wrapper
// branches on, a sentence a person reads, and, when -o json or -o jsonl was
// asked for, one parseable object on stdout so the caller has a single parse
// path instead of two. Before this, a failed run under JSON left stdout empty.
//
// Three obligations discharged in three places is three places to forget one,
// so they are discharged here and nowhere else: every verb returns through
// cli.fail, and cmd/toktape/agent_test.go's TestFailuresLeaveThroughOneDoor
// fails the build if a `return exitUsage` ever appears outside this file.

// cli is one invocation's output contract: where the two streams go, and
// whether the caller asked to be answered in JSON.
//
// json is set by the verb once its flags are parsed, because that is when the
// answer is known. A flag set that failed to parse never gets that far, so
// there it is recovered from the raw arguments instead (jsonRequested).
type cli struct {
	stdout, stderr io.Writer
	json           bool
}

// failure is one unsuccessful outcome, whole.
type failure struct {
	// code is the process exit code and picks the name in exitCodeNames.
	code int
	// msg is the sentence, already carrying its "toktape: " prefix. It is
	// printed on stderr and copied verbatim into the JSON, so the two can
	// never say different things.
	msg string
	// hint is one sentence naming what to do next, or "". It is what turns
	// "connection refused" into an instruction.
	hint string
	// trailer is stderr-only text appended after a blank line — the usage
	// block, which belongs on a terminal and not in a JSON string.
	trailer string
	// noJSON keeps the failure off stdout under -o json: the one failure that
	// is stdout itself (outputLost).
	noJSON bool
}

// exitCodeNames is the closed set of outcomes, name by exit code. The names
// are the CLI's contract: they appear in --help, in the JSON error object and
// nowhere else, so the three cannot drift.
var exitCodeNames = map[int]string{
	exitOK:          "ok",
	exitUsage:       "usage",
	exitUnreachable: "unreachable",
	exitStreams:     "streams",
	exitUnavailable: "unavailable",
	exitPublish:     "publish",
	exitInterrupted: "interrupted",
}

// errorReport is the JSON object a failed invocation prints under -o json or
// -o jsonl.
//
// It is deliberately not the success payload with a field added: success is
// tape.RunSummary exactly as it always was, and a reader tells the two apart
// by the presence of "error". toktape_version and schema_version are how a
// reader pins the shape it is parsing.
type errorReport struct {
	ToktapeVersion string      `json:"toktape_version"`
	SchemaVersion  int         `json:"schema_version"`
	Error          errorDetail `json:"error"`
}

// errorDetail is the failure itself.
type errorDetail struct {
	Code    string `json:"code"` // one of exitCodeNames
	Exit    int    `json:"exit"` // the process exit code, so a reader needs only one of the two
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

// fail reports one unsuccessful outcome on every channel it is owed and
// returns the exit code, so a verb ends with `return c.fail(...)`.
func (c *cli) fail(f failure) int {
	msg := strings.TrimRight(f.msg, "\n")
	fmt.Fprintln(c.stderr, msg)
	if f.hint != "" {
		// The same arrow the end of a finished run uses for the commands it
		// offers, so "here is what to do next" looks the same either way.
		fmt.Fprintf(c.stderr, "→ %s\n", f.hint)
	}
	if f.trailer != "" {
		fmt.Fprintf(c.stderr, "\n%s", f.trailer)
	}
	if c.json && !f.noJSON {
		name := exitCodeNames[f.code]
		if name == "" {
			// An exit code with no name is a hole in the contract, not a
			// usage error: say so loudly rather than quietly mislabelling it
			// as one of the documented five. TestFailuresLeaveThroughOneDoor
			// fails the build before this can ship.
			name = fmt.Sprintf("exit-%d", f.code)
		}
		b, err := json.Marshal(errorReport{
			ToktapeVersion: version,
			SchemaVersion:  tape.SchemaVersion,
			Error:          errorDetail{Code: name, Exit: f.code, Message: msg, Hint: f.hint},
		})
		if err == nil {
			fmt.Fprintf(c.stdout, "%s\n", b)
		}
	}
	return f.code
}

// failf is the common shape: a code and a sentence.
func (c *cli) failf(code int, format string, a ...any) int {
	return c.fail(failure{code: code, msg: fmt.Sprintf(format, a...)})
}

// usagef is the commonest shape of all: the invocation or its inputs were
// rejected.
func (c *cli) usagef(format string, a ...any) int {
	return c.failf(exitUsage, format, a...)
}

// outputLost reports a write of the run's result to stdout that failed after
// the run finished (recgap2, 2026-12-06), and returns the exit code for it.
// tapePath is the saved tape, or "" for a path that has none.
//
// A broken pipe is exit 6, the code the same pipe breaking mid-run already
// gives (the interrupted run of watchPipes): the reader went away, and a
// wrapper that branches on 6 for one must not see 0 for the other. The tape is
// whole here, not partial, and the line says so. Any other failed write (a
// full disk under a redirect) is exit 1, as a tape that cannot be written is:
// "an output that could not be written". Before this the result of fmt.Fprint
// was dropped, so both ended with exit 0 and a result nobody received.
//
// The line goes to stderr only, never through fail's -o json object: stdout is
// what failed, and an error object appended to a half-written result would
// break the one-object contract worse than the missing one.
func (c *cli) outputLost(err error, tapePath string) int {
	saved := ""
	if tapePath != "" {
		saved = "; the run finished and its tape is saved: " + tildePath(tapePath)
	}
	if interrupt.IsBrokenPipe(err) {
		fmt.Fprintf(c.stderr, "toktape: stdout closed (%s) before the result was written%s\n", interrupt.Name(syscall.SIGPIPE), saved)
		return exitInterrupted
	}
	return c.fail(failure{code: exitUsage, msg: fmt.Sprintf("toktape: writing the result to stdout: %v%s", err, saved), noJSON: true})
}

// usageTextf rejects an invocation and prints the usage block after it, for
// the mistakes where the list of verbs or flags is the answer.
func (c *cli) usageTextf(text, format string, a ...any) int {
	return c.fail(failure{code: exitUsage, msg: fmt.Sprintf(format, a...), trailer: text})
}

// reportRecordError maps a failed run to its exit code and says what to do
// next about it.
//
// The recorder's own error already names the state, the URL and the cause, so
// the hint adds only the sentence it cannot know: which of the three shapes of
// "nothing answered" this was. Discovery found nothing on any candidate port,
// which means no server is running or it is somewhere else; an explicit --url
// that did not answer is a port or a server that has not finished starting;
// and a server that answered "loading" until the wait ran out was there all
// along and needs more patience, not a different URL.
//
// The scan's hint names the ports (TTP-75, 2026-09-14). A run on the rig this
// project develops against saw "no server answered /props" while a server was
// serving one port away, and read it as "there is no server" rather than as
// "pass --url" — so the sentence says what was looked at and what to do, and
// takes the list from server.DefaultCandidates rather than repeating it.
func (c *cli) reportRecordError(err error, urlGiven bool) int {
	var stop *recorder.Interrupted
	switch {
	case errors.As(err, &stop):
		// The caller stopped the run before any stream answered (recsig,
		// 2026-12-06): nothing failed, so no hint about the server. A stop that
		// kept streams comes with its tape and never gets here.
		return c.failf(exitInterrupted, "toktape: %v; no tape written", stop)
	case errors.Is(err, recorder.ErrUnreachable):
		hint := fmt.Sprintf("no server on the ports toktape probes (%s); start a llama-server, or name yours with --url http://host:port",
			server.DefaultPorts())
		switch {
		case errors.Is(err, server.ErrUnauthorized):
			// Lead, 2026-09-21 (matrix row auth-required): a 401 was answered
			// with "--wait 30s", advice for a server that is still starting.
			hint = nextStep("401", nil)
		case errors.Is(err, server.ErrLoading), errors.Is(err, server.ErrBusy):
			hint = "the server is there and was not ready in time; give it longer with --wait 30m"
		case urlGiven:
			hint = "check the host and port, or add --wait 30s to wait for a server that is still starting"
		}
		return c.fail(failure{
			code: exitUnreachable,
			msg:  fmt.Sprintf("toktape: %v", err),
			hint: hint,
		})
	case errors.Is(err, recorder.ErrMoreSessionsThanSlots):
		// The recorder refused before a request went out, so the hint names
		// both ways to make the two numbers agree: ask for fewer streams, or
		// give the server more slots with llama-server's own flag.
		hint := "ask for no more --sessions than the server has slots, or restart llama-server with more (-np N)"
		var se *recorder.SlotsError
		if errors.As(err, &se) {
			hint = fmt.Sprintf("ask for --sessions %d, or restart llama-server with -np %d to offer %d slots",
				se.Slots, se.Sessions, se.Sessions)
		}
		return c.fail(failure{
			code: exitUsage,
			msg:  fmt.Sprintf("toktape: %v", err),
			hint: hint,
		})
	case errors.Is(err, recorder.ErrAllStreamsFailed):
		// The server was reachable and every stream it was sent refused — and
		// the refusals are inside the error itself, in the server's own words.
		// nextStep reads them (the one owner of the what-to-type-next table,
		// shared with the failed-stream block of a finished run), so a context
		// overflow is answered with the context lever for the engine rather
		// than "check its slot count", which names nothing to type. There is
		// no summary at this door — the run died before a tape existed — so
		// the engine is unknown and the lever names all three spellings.
		hint := "the server was reachable but answered no stream; check its log and its slot count"
		if step := nextStep(err.Error(), nil); step != "" {
			hint = step
		}
		return c.fail(failure{
			code: exitStreams,
			msg:  fmt.Sprintf("toktape: %v", err),
			hint: hint,
		})
	default:
		return c.failf(exitUsage, "toktape: %v", err)
	}
}

// badFlags answers a flag set that would not parse.
//
// The flag package writes its own complaint and its own usage block to the
// set's output; both are discarded (newFlagSet) and rewritten here instead, so
// that a rejection looks like every other rejection and its sentence is the
// one the JSON carries. `-help`, which the flag package answers itself, is not
// a rejection at all.
//
// 2026-09-21, TTP-159: the error was scrolling off the screen under 123 lines
// of usage, so a flag-parse error no longer prints the usage block at all —
// it prints the error line, the retired-flag hint when one applies, otherwise
// the closest declared flag of this verb within edit distance 2, and the one
// sentence saying where the flags live. The JSON object's shape is unchanged;
// the suggestion rides in the hint it already carries.
func (c *cli) badFlags(verb, usage string, fs *flag.FlagSet, args []string, err error) int {
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(c.stdout, usage)
		return exitOK
	}
	// The flags did not parse, so the parsed -o is not to be trusted;
	// the raw arguments are all there is.
	c.json = jsonRequested(args)
	hint := retiredFlagHint(verb, err)
	if hint == "" {
		hint = misspelledFlagHint(fs, err)
	}
	return c.fail(failure{
		code:    exitUsage,
		msg:     fmt.Sprintf("toktape %s: %v", verb, err),
		hint:    hint,
		trailer: "Run 'toktape help' for the flags.\n",
	})
}

// misspelledFlagHint is "did you mean --sessions?" for a flag name this verb
// declares within edit distance 2 of the one that failed to parse (TTP-159,
// 2026-09-21). The flag package's own sentence names the unknown flag and
// nothing else, and the usage block it used to sit above lists every flag
// without saying which one this was. Ties go to the lexicographically
// smallest name, so the suggestion is a function of the flag set alone; ""
// when the error is not an unknown flag or nothing is close enough.
func misspelledFlagHint(fs *flag.FlagSet, err error) string {
	if fs == nil {
		return ""
	}
	name, ok := strings.CutPrefix(err.Error(), "flag provided but not defined: ")
	if !ok {
		return ""
	}
	name = strings.TrimLeft(name, "-")
	best, bestD := "", 3
	fs.VisitAll(func(f *flag.Flag) {
		if d := editDistance(name, f.Name); d < bestD || (d == bestD && f.Name < best) {
			best, bestD = f.Name, d
		}
	})
	if best == "" {
		return ""
	}
	spell := "--"
	if len(best) == 1 {
		spell = "-" // a short form: -n, not --n
	}
	return fmt.Sprintf("did you mean %s%s?", spell, best)
}

// editDistance is the Levenshtein distance between a and b: the smallest
// number of single-character insertions, deletions and substitutions that
// turns one into the other. Case-sensitive, because flags are.
func editDistance(a, b string) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// retiredFlagHint names the flag to use instead of one the verb no longer
// declares, or one borrowed from a neighbouring tool (retiredFlags), or one
// spelled like an output format (formatHintFor), or "".
//
// The flag package says only "flag provided but not defined: -concurrency",
// and the reader who typed that is exactly the one who needs the new spelling;
// the usage block below it lists every flag but does not say which one this
// was.
func retiredFlagHint(verb string, err error) string {
	name, ok := strings.CutPrefix(err.Error(), "flag provided but not defined: ")
	if !ok {
		return ""
	}
	name = strings.TrimLeft(name, "-")
	if hint := retiredFlags[verb][name]; hint != "" {
		return hint
	}
	return formatHintFor(verb, name)
}

// jsonRequested reads -o json or -o jsonl out of the raw arguments.
//
// It is the fallback for the one moment the parsed flag is not available: a
// flag set that failed to parse. Everywhere else the parsed format is used, so
// the only way to reach this is an invocation that was already being rejected,
// and the worst a false positive can do is add a JSON object to a failure that
// was going to fail anyway. Scanning stops at "--", which ends the flags.
//
// It reads every spelling the flag package accepts — -o json, -o=json,
// --output json, --output=json — and, as the flag package does, the last one
// given wins. Two spellings that never parse also count as asking: the
// retired --json (TTP-81, 2026-09-14) and -ojson, which the flag package reads
// as a flag named "ojson". The caller who types either one parses stdout, so
// the hint naming the right spelling reaches it inside the object it parses.
func jsonRequested(args []string) bool {
	want := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		switch name {
		case "o", "output":
			if !hasValue {
				if i+1 == len(args) {
					continue
				}
				i++
				value = args[i]
			}
			want = outputFormat(value).isJSON()
		case "o" + string(outputJSON), "o" + string(outputJSONL):
			want = true
		case "json":
			if !hasValue {
				want = true
				continue
			}
			v, err := strconv.ParseBool(value)
			want = err == nil && v
		}
	}
	return want
}
