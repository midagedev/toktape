package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/midagedev/toktape/internal/placement"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/budget"
	"github.com/midagedev/toktape/internal/gpu"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/kogen"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// Defaults of a run, modelbench's.
const (
	DefaultRequestTimeout       = 1800 * time.Second
	DefaultTestTimeout          = 20 * time.Second
	DefaultMaxConsecutiveErrors = 5
)

// thinkingOff is the EvalSummary.Thinking value of a run that asked thinking off.
const thinkingOff = "off"

// Options configures one eval run.
type Options struct {
	BaseURL    string
	Candidates []string
	// Model is the "model" every request names; "" names the model file the
	// server reported, and none when it reported none.
	Model string
	// Suites are asked in the order given; nil is every suite.
	Suites []string
	// Limit keeps the first N items of each suite (a mixed subset); 0 keeps all.
	Limit int
	// DataDir reads prepared <suite>.jsonl files instead of fetching them.
	DataDir string
	// Fetcher gets the items at their pinned revisions when DataDir is "".
	Fetcher *Fetcher
	// AllowNoSwitch runs a server whose chat template cannot turn thinking
	// off (/props thinking_off is "neither" or "low_effort"); every item then
	// records think_leak. It applies to Thinking "off" only.
	AllowNoSwitch bool
	// Thinking is the mode asked for: "" or "default" sends no thinking
	// switch, "off" sends the off switches, "max" the server's highest listed
	// reasoning level, any other value a level the server lists.
	Thinking string
	// MaxTokens is the cap every request carries, reasoning and answer
	// together; 0 is auto (AutoCap): the server's context less the longest
	// prompt, at most CapCeiling.
	MaxTokens int
	// Budget is the run's wall limit: no item starts after it, and the items
	// left are named per suite. An item in flight finishes (RequestTimeout
	// bounds it). 0 is no budget.
	Budget time.Duration

	// RequestTimeout is the per-item wall limit: one request's time, and a
	// request that reaches it is not retried. The item stays in N as not
	// correct and is counted apart (MetricTimedOut).
	RequestTimeout       time.Duration
	TestTimeout          time.Duration
	MaxConsecutiveErrors int
	Sandbox              SandboxConfig
	// OpenSandbox opens the code suite's sandbox; nil is OpenSandbox.
	OpenSandbox func(context.Context, SandboxConfig) (Sandbox, error)

	Tag, Note string
	Version   string
	Clock     recorder.Clock
	FSRoot    string
	GPU       gpu.Collector
	HostLabel recorder.HostLabel
	HTTP      *http.Client
	// Sleep waits between tries of a request; nil sleeps for real.
	Sleep    func(time.Duration)
	Progress func(Progress)
	// Say reports a line of what the run is doing (a fetch, a retry).
	Say func(string)
}

// Progress is one answered item.
type Progress struct {
	Suite string
	// Done is the items of the suite that count in n so far, Total its size.
	Done, Total int
	// Correct is the count so far (the plus tests for HumanEval).
	Correct int
	Elapsed time.Duration
	ETA     time.Duration
	// CapHits and NoAnswer count the suite's items so far that ended on the
	// token cap and that held reasoning and no answer text; TimedOut those
	// that hit the per-item wall limit (they are in Done, and not correct).
	CapHits, NoAnswer, TimedOut int
	// Error is the item's error when it got no answer.
	Error  string
	ItemID string
}

// ThinkingNotOffError is a server whose chat template cannot turn thinking
// off: the run would compare models that think with models that do not.
type ThinkingNotOffError struct{ Word string }

func (e *ThinkingNotOffError) Error() string {
	return fmt.Sprintf("the server's chat template says thinking_off is %q: a request cannot turn thinking off here, so the comparison would not be like for like", e.Word)
}

// ErrNothingAsked is a run that ended before it asked its first item: its
// budget was spent, or its suites hold no item. It is no server that answered
// nothing (recorder.ErrAllStreamsFailed), and there is no result to write.
var ErrNothingAsked = errors.New("no item was asked")

// Stopped is a run that ended before it asked every item. The tape Run
// returns with it holds the items answered so far.
type Stopped struct {
	Reason      string
	Done, Total int
	Cause       error
}

func (s *Stopped) Error() string {
	return fmt.Sprintf("stopped after %d of %d items: %s", s.Done, s.Total, s.Reason)
}

func (s *Stopped) Unwrap() error { return s.Cause }

// Run asks every item of the suites and returns the eval tape. A run that
// stops early returns its partial tape with a *Stopped error.
func Run(ctx context.Context, opts Options) (*tape.Tape, error) {
	if opts.Clock == nil {
		opts.Clock = systemClock{}
	}
	if opts.HTTP == nil {
		opts.HTTP = &http.Client{}
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = DefaultRequestTimeout
	}
	if opts.TestTimeout <= 0 {
		opts.TestTimeout = DefaultTestTimeout
	}
	if opts.MaxConsecutiveErrors <= 0 {
		opts.MaxConsecutiveErrors = DefaultMaxConsecutiveErrors
	}
	if opts.Limit < 0 {
		return nil, fmt.Errorf("limit %d: use 0 for every item", opts.Limit)
	}
	if opts.MaxTokens < 0 || opts.Budget < 0 {
		return nil, fmt.Errorf("max tokens %d and budget %s: use 0 for the default, or a positive value", opts.MaxTokens, opts.Budget)
	}
	suites := opts.Suites
	if len(suites) == 0 {
		suites = Suites
	}
	seen := map[string]bool{}
	for _, s := range suites {
		if !KnownSuite(s) {
			return nil, fmt.Errorf("unknown suite %q (suites: %s)", s, strings.Join(AllSuites, ", "))
		}
		if seen[s] {
			return nil, fmt.Errorf("suite %q is named twice", s)
		}
		seen[s] = true
	}
	say := func(s string) {
		if opts.Say != nil {
			opts.Say(s)
		}
	}

	client := server.New(opts.BaseURL)
	base := client.BaseURL()
	var err error
	if base == "" {
		if base, err = client.Discover(ctx, opts.Candidates); err != nil {
			return nil, fmt.Errorf("%w: %w", recorder.ErrUnreachable, err)
		}
	}
	id, err := client.WithBaseURL(base).ProbeEngine(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", recorder.ErrUnreachable, err)
	}
	plan, thinking, warnings, err := resolveThinking(ctx, opts, base)
	if err != nil {
		return nil, err
	}

	var sb Sandbox
	if seen[SuiteHumanEval] {
		open := opts.OpenSandbox
		if open == nil {
			open = OpenSandbox
		}
		if sb, err = open(ctx, opts.Sandbox); err != nil {
			return nil, err
		}
		say("code runs in a " + sb.Kind() + " sandbox")
	}

	data := make([]*Dataset, len(suites))
	for i, s := range suites {
		if data[i], err = loadDataset(ctx, opts, s, say); err != nil {
			return nil, err
		}
		data[i].Limit(opts.Limit)
	}

	var gpus gpu.Collector = opts.GPU
	if gpus == nil {
		c, ws := gpu.Open(ctx)
		defer c.Close()
		gpus = c
		warnings = append(warnings, ws...)
	}
	host, hostWarns := collectHost(ctx, base, opts.FSRoot, opts.HostLabel, gpus)
	warnings = append(warnings, hostWarns...)

	model := opts.Model
	if model == "" {
		model = id.ModelFile
	}
	// 0 is auto: the cap fits the server's context (autocap.go). A cap the
	// user named is used as it is, whatever the server holds.
	maxTokens := opts.MaxTokens
	if maxTokens == 0 {
		cp, err := AutoCap(ctx, client.WithBaseURL(base), model, data)
		if err != nil {
			return nil, err
		}
		maxTokens = cp.Cap
		say(cp.Say())
		if w := cp.Warning(); w != "" {
			warnings = append(warnings, w)
		}
	}
	a := &asker{
		http: opts.HTTP, url: strings.TrimRight(base, "/") + "/v1/chat/completions",
		timeout: opts.RequestTimeout, sleep: opts.Sleep, say: say,
	}
	r := &runner{opts: opts, asker: a, model: model, sandbox: sb, plan: plan, maxTokens: maxTokens}
	startedAt := opts.Clock.Now()
	r.t0 = time.Now()
	total := 0
	for _, d := range data {
		total += d.Len()
	}
	var stopped *Stopped
	for _, d := range data {
		if stopped = r.runSuite(ctx, d, total); stopped != nil || r.budgetCut {
			break
		}
	}
	finishedAt := opts.Clock.Now()
	if r.counted == 0 {
		// No item is in n: there is no result to write. An item that timed out is
		// a result (0 of N, counted apart), so it counts; only a run whose every
		// asked item errored, or that asked none, ends here.
		switch {
		case stopped != nil && errors.Is(stopped.Cause, context.Canceled):
			return nil, context.Canceled
		case len(r.recs) == 0 && stopped != nil:
			return nil, fmt.Errorf("%w: the run was stopped (%s) before its first item", ErrNothingAsked, stopped.Reason)
		case len(r.recs) == 0 && r.budgetCut:
			return nil, fmt.Errorf("%w: the budget of %s ended the run before its first item", ErrNothingAsked, opts.Budget)
		case len(r.recs) == 0:
			return nil, fmt.Errorf("%w: the suites hold no item", ErrNothingAsked)
		}
		return nil, fmt.Errorf("%w: %s", recorder.ErrAllStreamsFailed, r.firstError)
	}

	sum := &tape.EvalSummary{Temperature: 0, Seed: 0, Thinking: thinking, MaxTokens: maxTokens}
	if sb != nil {
		sum.Sandbox = sb.Kind()
	}
	for _, d := range data {
		sum.Suites = append(sum.Suites, summarise(d, r.recs, maxTokens)...)
	}
	observe(sum, r.recs)
	if r.budgetCut {
		for _, d := range data {
			if left := d.Len() - countSuite(r.recs, d.Suite); left > 0 {
				warnings = append(warnings, fmt.Sprintf("budget %s reached: %s: %d of %d items not run, the score is over the %d asked", opts.Budget, d.Suite, left, d.Len(), d.Len()-left))
			}
		}
	}
	for _, s := range sum.Suites {
		if s.Errors > 0 {
			warnings = append(warnings, fmt.Sprintf("%s: %d of %d items got no answer and are not in n", s.Suite, s.Errors, s.N+s.Errors))
			break
		}
	}
	if stopped != nil {
		warnings = append(warnings, stopped.Error())
	}

	mi := modelInfo(id)
	slug := mi.FileName
	if slug == "" {
		slug = opts.Model
	}
	if slug == "" {
		slug = "eval"
	}
	summary := tape.RunSummary{
		ID:             runID(startedAt, slug),
		ToktapeVersion: opts.Version,
		StartedAt:      startedAt,
		FinishedAt:     finishedAt,
		Server:         tape.ServerInfo{Kind: id.Kind, URL: base, Host: host.Hostname, Build: id.Build, Commit: id.Commit},
		Model:          mi,
		Host:           host,
		Concurrency:    1,
		Warnings:       warnings,
		Mode:           tape.ModeEval,
		Eval:           sum,
		Tag:            opts.Tag,
		Note:           opts.Note,
	}
	tp := &tape.Tape{Schema: tape.SchemaVersion, Summary: summary, Evals: r.recs}
	if stopped != nil {
		return tp, stopped
	}
	return tp, nil
}

func runID(t time.Time, fileName string) string {
	return t.Format("20060102-150405") + "-" + tape.SlugFromModel(fileName)
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// loadDataset reads one suite from --data-dir or fetches it.
func loadDataset(ctx context.Context, opts Options, suite string, say func(string)) (*Dataset, error) {
	if suite == SuiteKogen {
		return &Dataset{Suite: suite, KG: kogen.Items(), Revision: kogen.Revision, SHA256: kogen.SHA256, Origin: "built in"}, nil
	}
	if opts.DataDir != "" {
		return LoadDir(opts.DataDir, suite)
	}
	f := opts.Fetcher
	if f == nil {
		return nil, errors.New("no data source: pass --data-dir or a fetcher")
	}
	cp := *f
	if cp.Progress == nil {
		cp.Progress = say
	}
	return cp.Dataset(ctx, suite)
}

// checkThinking reads /props for the template's thinking_off word and refuses
// a template that cannot turn thinking off, unless allowed. It returns the
// EvalSummary.Thinking value and the notes the tape keeps.
func checkThinking(ctx context.Context, opts Options, base string) (string, []string, error) {
	props, err := getJSON(ctx, opts.HTTP, strings.TrimRight(base, "/")+"/props")
	if err != nil {
		return thinkingOff, []string{fmt.Sprintf("/props unreadable (%v): the thinking switch could not be checked; each item's think_leak is the only evidence", err)}, nil
	}
	word, _ := props["thinking_off"].(string)
	switch word {
	case "":
		return thinkingOff, []string{"the server's /props does not say whether its chat template can turn thinking off; each item's think_leak is the only evidence"}, nil
	case "neither", "low_effort":
		if !opts.AllowNoSwitch {
			return "", nil, &ThinkingNotOffError{Word: word}
		}
		return word, []string{fmt.Sprintf("thinking could not be turned off (the template's thinking_off is %q, run with --allow-no-switch): read think_leak", word)}, nil
	}
	return thinkingOff, nil, nil
}

func getJSON(ctx context.Context, c *http.Client, url string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// runner holds the state of one run.
type runner struct {
	opts    Options
	asker   *asker
	model   string
	sandbox Sandbox
	t0      time.Time
	recs    []tape.EvalRecord
	// counted is the records that are in n: the items that got a reply and
	// those that timed out (an item that errored is in no n).
	counted    int
	firstError string
	plan       ThinkingPlan
	maxTokens  int
	// budgetCut is true once the run's budget ended the asking.
	budgetCut bool
}

// runSuite asks every item of a suite in file order. It returns non-nil when
// the run must stop: ctx ended, or too many errors in a row.
func (r *runner) runSuite(ctx context.Context, d *Dataset, total int) *Stopped {
	n := d.Len()
	suiteStart := time.Now()
	done, correct, consecutive, capHits, noAnswer, timedOut := 0, 0, 0, 0, 0, 0
	for k := 0; k < n; k++ {
		if ctx.Err() != nil {
			return &Stopped{Reason: interrupt.Reason(ctx), Done: len(r.recs), Total: total, Cause: ctx.Err()}
		}
		if r.opts.Budget > 0 && time.Since(r.t0) >= r.opts.Budget {
			r.budgetCut = true
			return nil
		}
		var rec tape.EvalRecord
		var err error
		switch d.Suite {
		case SuiteHumanEval:
			rec, err = r.askCode(ctx, d.HE[k])
		case SuiteKogen:
			rec, err = r.askKogen(ctx, d.KG[k])
		default:
			rec, err = r.askMC(ctx, d, d.MC[k])
		}
		if err != nil && !isItemError(err) {
			// ctx ended in the middle of the item: it is not an answer.
			return &Stopped{Reason: interrupt.Reason(ctx), Done: len(r.recs), Total: total, Cause: err}
		}
		rec.Index = len(r.recs)
		rec.Suite = d.Suite
		if err != nil {
			rec.Error = err.Error()
			rec.Scores = nil
			consecutive++
			if r.firstError == "" {
				r.firstError = rec.Error
			}
		} else if TimedOut(rec) {
			// In N, not correct, counted apart. It is no answer from the server
			// either, so a run of them is as unusable a server as a run of
			// errors, and the run stops after the same count; the tape it leaves
			// holds them.
			consecutive++
			done++
			timedOut++
			r.counted++
		} else {
			consecutive = 0
			done++
			r.counted++
			if rec.Scores[primaryKey(d.Suite, rec)] {
				correct++
			}
			if rec.FinishReason == "length" {
				capHits++
			}
			if rec.NoAnswer {
				noAnswer++
			}
		}
		r.recs = append(r.recs, rec)
		if r.opts.Progress != nil {
			el := time.Since(suiteStart)
			var eta time.Duration
			if k+1 > 0 {
				eta = time.Duration(float64(el) / float64(k+1) * float64(n-k-1))
			}
			r.opts.Progress(Progress{Suite: d.Suite, Done: done, Total: n, Correct: correct, Elapsed: el, ETA: eta, CapHits: capHits, NoAnswer: noAnswer, TimedOut: timedOut, Error: rec.Error, ItemID: rec.ItemID})
		}
		if consecutive >= r.opts.MaxConsecutiveErrors {
			// An item that timed out has no Error: its note says what it was.
			last := rec.Error
			if last == "" {
				last = rec.Detail
			}
			return &Stopped{
				Reason: fmt.Sprintf("%d errors in a row, the server is unusable (last: %s)", consecutive, clipText(last, 200)),
				Done:   len(r.recs), Total: total, Cause: errors.New(last),
			}
		}
	}
	return nil
}

// primaryVariant is the Scores key that decides an item: the plus tests for
// HumanEval, the one rule of the others.
func primaryVariant(suite string) string {
	if suite == SuiteHumanEval {
		return "plus"
	}
	return ""
}

// primaryKey is the Scores key that decides an item of a suite: a kogen item
// is judged by its own family's scorer.
func primaryKey(suite string, rec tape.EvalRecord) string {
	if suite == SuiteKogen {
		return rec.Family
	}
	return primaryVariant(suite)
}

func (r *runner) record(it string, prompt json.RawMessage, rp reply) tape.EvalRecord {
	rec := tape.EvalRecord{
		ItemID: it, Request: prompt,
		Content: rp.content, Reasoning: rp.reasoning,
		// Reasoning is expected unless thinking was asked off.
		ThinkLeak:    rp.thinkLeak && r.plan == ThinkingOffPlan,
		PromptTokens: rp.promptTokens, CompletionTokens: rp.completionTokens,
		FinishReason:    rp.finishReason,
		ReasoningTokens: rp.reasoningTokens, ReasoningKnown: rp.reasoningKnown,
		NoAnswer: rp.noAnswer(),
		SentAt:   rp.sent.Sub(r.t0), Elapsed: rp.answered.Sub(rp.sent),
	}
	if rp.timedOut {
		// FinishReason stays "": it is the server's word, and the server sent
		// none. The flag is the record's own count, the same name the row sums.
		rec.Metrics = map[string]float64{MetricTimedOut: 1}
	}
	return rec
}

// TimedOut reports whether a record is an item that hit the per-item wall
// limit and got no reply: in N, scored not correct, counted apart.
func TimedOut(r tape.EvalRecord) bool { return r.Metrics[MetricTimedOut] > 0 }

// stopNote says why a reply that cannot be scored is wrong: no reply came
// within the per-item wall limit, it ended on the token cap, or it held
// reasoning and no answer text. "" for any other reply.
func stopNote(rp reply, max int) string {
	switch {
	case rp.timedOut:
		return fmt.Sprintf("no answer within the per-item wall limit of %s; counted wrong", rp.wallLimit)
	case rp.capHit() && rp.noAnswer():
		return fmt.Sprintf("ended on the %d-token cap inside its reasoning, no answer text; counted wrong", max)
	case rp.capHit():
		return fmt.Sprintf("ended on the %d-token cap; counted wrong", max)
	case rp.noAnswer():
		return "reasoning and no answer text; counted wrong"
	}
	return ""
}

func (r *runner) askMC(ctx context.Context, d *Dataset, it MCItem) (tape.EvalRecord, error) {
	prompt := KMMLUPrompt(it)
	if d.Suite == SuiteMMLUPro {
		prompt = MMLUProPrompt(it)
	}
	body := RequestBodyFor(r.model, prompt, r.maxTokens, r.plan)
	rp, err := r.asker.post(ctx, body)
	if err != nil {
		return tape.EvalRecord{ItemID: it.ID, Request: body, SentAt: time.Since(r.t0)}, err
	}
	rec := r.record(it.ID, body, rp)
	note := stopNote(rp, r.maxTokens)
	letter := ""
	if note == "" {
		letter = ExtractAnswer(rp.answer, len(it.Options))
	}
	// A cap hit or an empty answer is its own count, not a parse failure.
	rec.Extracted, rec.ParseFail = letter, letter == "" && note == ""
	ok := letter == it.Answer
	rec.Scores = map[string]bool{"": ok}
	switch {
	case ok:
	case note != "":
		rec.Detail = note + "; expected " + it.Answer
	case letter == "":
		rec.Detail = fmt.Sprintf("no letter in the reply; expected %s", it.Answer)
	default:
		rec.Detail = fmt.Sprintf("answered %s, expected %s", letter, it.Answer)
	}
	return rec, nil
}

func (r *runner) askCode(ctx context.Context, it HEItem) (tape.EvalRecord, error) {
	body := RequestBodyFor(r.model, CodePrompt(it), r.maxTokens, r.plan)
	rp, err := r.asker.post(ctx, body)
	if err != nil {
		return tape.EvalRecord{ItemID: it.ID, Request: body, SentAt: time.Since(r.t0)}, err
	}
	rec := r.record(it.ID, body, rp)
	if note := stopNote(rp, r.maxTokens); note != "" {
		// Code cut by the cap or never written is not run: it is wrong, and
		// counted apart.
		rec.Scores = map[string]bool{"base": false, "plus": false}
		rec.Detail = note
		return rec, nil
	}
	code, source := ExtractCode(rp.answer, it.EntryPoint)
	rec.Extracted, rec.ParseFail = code, source == CodeWholeText
	rec.Scores = map[string]bool{}
	var notes []string
	for _, which := range []struct{ name, test string }{{"base", it.TestBase}, {"plus", it.TestPlus}} {
		marker := NewMarker()
		res, err := r.sandbox.Run(ctx, BuildProgram(it, code, which.test, marker), r.opts.TestTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return rec, ctx.Err()
			}
			// A sandbox that cannot run the program says nothing about the
			// model: the item gets no answer instead of a failed test.
			return tape.EvalRecord{ItemID: it.ID, Request: body, SentAt: rec.SentAt}, &itemError{"the sandbox could not run the tests: " + err.Error()}
		}
		out := OutcomeOf(res, marker)
		rec.Scores[which.name] = out.Pass
		if !out.Pass {
			notes = append(notes, which.name+": "+out.Status)
		}
	}
	rec.Detail = strings.Join(notes, "; ")
	return rec, nil
}

// summarise is the per-suite rows of the summary: one row for a suite with one
// rule, base and plus for HumanEval, the kogen rows for kogen. Every row also
// carries the suite's cost and outcome counts in Metrics (see suiteCost) and
// its budget curve up to cap (see withBudget).
func summarise(d *Dataset, recs []tape.EvalRecord, cap int) []tape.EvalSuiteSummary {
	if countSuite(recs, d.Suite) == 0 {
		return nil // a run that stopped before this suite has no row for it
	}
	if d.Suite == SuiteKogen {
		rows := summariseKogen(d, recs)
		for i := range rows {
			withBudget(&rows[i], recs, cap)
		}
		return rows
	}
	variants := []string{""}
	if d.Suite == SuiteHumanEval {
		variants = []string{"base", "plus"}
	}
	var mine []tape.EvalRecord
	for _, rec := range recs {
		if rec.Suite == d.Suite {
			mine = append(mine, rec)
		}
	}
	cost := suiteCost(mine, d.Len())
	var out []tape.EvalSuiteSummary
	for _, v := range variants {
		s := tape.EvalSuiteSummary{Suite: d.Suite, Variant: v, DataRevision: d.Revision, DataSHA256: d.SHA256}
		for _, rec := range mine {
			if rec.Error != "" {
				s.Errors++
				continue
			}
			s.N++
			if rec.Scores[v] {
				s.Correct++
			}
			if rec.ParseFail {
				s.ParseFail++
			}
			if rec.ThinkLeak {
				s.ThinkLeak++
			}
		}
		s.WilsonLo, s.WilsonHi = Wilson(s.Correct, s.N)
		s.Metrics = copyMetrics(cost)
		withBudget(&s, mine, cap)
		out = append(out, s)
	}
	return out
}

// Metric names a row carries beside the kogen scorers' own: counts and
// medians over the suite's answered items.
const (
	MetricCapHits      = "cap_hits"             // items that ended on the token cap
	MetricNoAnswer     = "no_answer"            // items with reasoning and no answer text
	MetricTimedOut     = budget.MetricTimedOut  // items that hit the per-item wall limit and got no reply
	MetricMedianTokens = "median_output_tokens" // median completion tokens per item that reported usage
	MetricMedianWall   = "median_wall_s"        // median seconds per item
	MetricNotRun       = "not_run"              // items of the suite the run did not ask
)

func copyMetrics(m map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// suiteCost is the outcome counts and the cost per item of the answered
// records of one suite: cap hits, no-answer items, median output tokens and
// median wall. planned is the suite's size; the items short of the records
// are not_run (0 when the run asked them all).
func suiteCost(recs []tape.EvalRecord, planned int) map[string]float64 {
	var tokens, walls []float64
	m := map[string]float64{}
	asked := 0
	for _, r := range recs {
		asked++
		if r.Error != "" {
			continue
		}
		if r.FinishReason == "length" {
			m[MetricCapHits]++
		}
		if r.NoAnswer {
			m[MetricNoAnswer]++
		}
		if TimedOut(r) {
			// Its wall is the limit it ran into: a lower bound, kept in the
			// median wall so the cost is not read as lower than it was. It has
			// no token count.
			m[MetricTimedOut]++
		}
		if r.CompletionTokens > 0 {
			tokens = append(tokens, float64(r.CompletionTokens))
		}
		walls = append(walls, r.Elapsed.Seconds())
	}
	m[MetricCapHits] += 0
	m[MetricNoAnswer] += 0
	m[MetricTimedOut] += 0
	if len(tokens) > 0 {
		m[MetricMedianTokens] = median(tokens)
	}
	if len(walls) > 0 {
		m[MetricMedianWall] = median(walls)
	}
	if planned > asked {
		m[MetricNotRun] = float64(planned - asked)
	}
	return m
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if n := len(s); n%2 == 1 {
		return s[n/2]
	} else {
		return (s[n/2-1] + s[n/2]) / 2
	}
}

func countSuite(recs []tape.EvalRecord, suite string) int {
	n := 0
	for _, r := range recs {
		if r.Suite == suite {
			n++
		}
	}
	return n
}

// reasoned is true when a record's reply carried reasoning: a reasoning field,
// a reported reasoning token count above 0, a think block in the content, or
// no answer text after reasoning.
func reasoned(r tape.EvalRecord) bool {
	return r.Reasoning != "" || r.ReasoningTokens > 0 || r.NoAnswer || StripThink(r.Content) != r.Content
}

// observe fills the run-wide observed side of the summary from the records:
// what came back, whatever the run asked for.
func observe(sum *tape.EvalSummary, recs []tape.EvalRecord) {
	for _, r := range recs {
		if r.Error != "" {
			continue
		}
		if reasoned(r) {
			sum.ReasoningItems++
		}
		if r.ReasoningKnown {
			sum.ReasoningKnown++
			sum.ReasoningTokens += r.ReasoningTokens
			sum.OutputTokens += r.CompletionTokens
		}
		if r.FinishReason == "length" {
			sum.CapHits++
		}
		if r.NoAnswer {
			sum.NoAnswer++
		}
	}
}

// TapePath is where a run's tape goes in dir.
func TapePath(dir string, tp *tape.Tape) string {
	return filepath.Join(dir, tp.Summary.ID+tape.Ext)
}

// modelInfo is the tape's model block from the engine's identity. A server
// that names its file but not the quant gets the quant read from the name, as
// check does.
func modelInfo(id server.EngineIdentity) tape.ModelInfo {
	mi := tape.ModelInfo{Path: id.ModelPath, FileName: id.ModelFile, Quant: id.Quant}
	if mi.Quant == "" {
		mi.Quant = placement.QuantFromFileName(id.ModelPath)
	}
	return mi
}
