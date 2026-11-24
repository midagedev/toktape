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
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/gpu"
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

// Thinking values of EvalSummary.Thinking.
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
	// records think_leak.
	AllowNoSwitch bool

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
	// Done is the items of the suite answered so far, Total its size.
	Done, Total int
	// Correct is the count so far (the plus tests for HumanEval).
	Correct int
	Elapsed time.Duration
	ETA     time.Duration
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
	suites := opts.Suites
	if len(suites) == 0 {
		suites = Suites
	}
	seen := map[string]bool{}
	for _, s := range suites {
		if !KnownSuite(s) {
			return nil, fmt.Errorf("unknown suite %q (suites: %s)", s, strings.Join(Suites, ", "))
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
	thinking, warnings, err := checkThinking(ctx, opts, base)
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
	a := &asker{
		http: opts.HTTP, url: strings.TrimRight(base, "/") + "/v1/chat/completions",
		timeout: opts.RequestTimeout, sleep: opts.Sleep, say: say,
	}
	r := &runner{opts: opts, asker: a, model: model, sandbox: sb}
	startedAt := opts.Clock.Now()
	r.t0 = time.Now()
	total := 0
	for _, d := range data {
		total += d.Len()
	}
	var stopped *Stopped
	for _, d := range data {
		if stopped = r.runSuite(ctx, d, total); stopped != nil {
			break
		}
	}
	finishedAt := opts.Clock.Now()
	if len(r.recs) == 0 || r.answered == 0 {
		if stopped != nil && errors.Is(stopped.Cause, context.Canceled) {
			return nil, context.Canceled
		}
		first := r.firstError
		if first == "" {
			first = "no item was asked"
		}
		return nil, fmt.Errorf("%w: %s", recorder.ErrAllStreamsFailed, first)
	}

	sum := &tape.EvalSummary{Temperature: 0, Seed: 0, Thinking: thinking}
	if sb != nil {
		sum.Sandbox = sb.Kind()
	}
	for _, d := range data {
		sum.Suites = append(sum.Suites, summarise(d, r.recs)...)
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
	opts       Options
	asker      *asker
	model      string
	sandbox    Sandbox
	t0         time.Time
	recs       []tape.EvalRecord
	answered   int
	firstError string
}

// runSuite asks every item of a suite in file order. It returns non-nil when
// the run must stop: ctx ended, or too many errors in a row.
func (r *runner) runSuite(ctx context.Context, d *Dataset, total int) *Stopped {
	n := d.Len()
	suiteStart := time.Now()
	done, correct, consecutive := 0, 0, 0
	for k := 0; k < n; k++ {
		if ctx.Err() != nil {
			return &Stopped{Reason: "interrupted", Done: len(r.recs), Total: total, Cause: ctx.Err()}
		}
		var rec tape.EvalRecord
		var err error
		if d.Suite == SuiteHumanEval {
			rec, err = r.askCode(ctx, d.HE[k])
		} else {
			rec, err = r.askMC(ctx, d, d.MC[k])
		}
		if err != nil && !isItemError(err) {
			// ctx ended in the middle of the item: it is not an answer.
			return &Stopped{Reason: "interrupted", Done: len(r.recs), Total: total, Cause: err}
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
		} else {
			consecutive = 0
			done++
			r.answered++
			if rec.Scores[primaryVariant(d.Suite)] {
				correct++
			}
		}
		r.recs = append(r.recs, rec)
		if r.opts.Progress != nil {
			el := time.Since(suiteStart)
			var eta time.Duration
			if k+1 > 0 {
				eta = time.Duration(float64(el) / float64(k+1) * float64(n-k-1))
			}
			r.opts.Progress(Progress{Suite: d.Suite, Done: done, Total: n, Correct: correct, Elapsed: el, ETA: eta, Error: rec.Error, ItemID: rec.ItemID})
		}
		if consecutive >= r.opts.MaxConsecutiveErrors {
			return &Stopped{
				Reason: fmt.Sprintf("%d errors in a row, the server is unusable (last: %s)", consecutive, clipText(rec.Error, 200)),
				Done:   len(r.recs), Total: total, Cause: errors.New(rec.Error),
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

func (r *runner) record(it string, prompt json.RawMessage, rp reply) tape.EvalRecord {
	return tape.EvalRecord{
		ItemID: it, Request: prompt,
		Content: rp.content, Reasoning: rp.reasoning, ThinkLeak: rp.thinkLeak,
		PromptTokens: rp.promptTokens, CompletionTokens: rp.completionTokens,
		SentAt: rp.sent.Sub(r.t0), Elapsed: rp.answered.Sub(rp.sent),
	}
}

func (r *runner) askMC(ctx context.Context, d *Dataset, it MCItem) (tape.EvalRecord, error) {
	prompt := KMMLUPrompt(it)
	if d.Suite == SuiteMMLUPro {
		prompt = MMLUProPrompt(it)
	}
	body := RequestBody(r.model, prompt, MCMaxTokens)
	rp, err := r.asker.post(ctx, body)
	if err != nil {
		return tape.EvalRecord{ItemID: it.ID, Request: body, SentAt: time.Since(r.t0)}, err
	}
	rec := r.record(it.ID, body, rp)
	letter := ExtractLetter(rp.content, len(it.Options))
	rec.Extracted, rec.ParseFail = letter, letter == ""
	ok := letter == it.Answer
	rec.Scores = map[string]bool{"": ok}
	switch {
	case ok:
	case letter == "":
		rec.Detail = fmt.Sprintf("no letter in the reply; expected %s", it.Answer)
	default:
		rec.Detail = fmt.Sprintf("answered %s, expected %s", letter, it.Answer)
	}
	return rec, nil
}

func (r *runner) askCode(ctx context.Context, it HEItem) (tape.EvalRecord, error) {
	body := RequestBody(r.model, CodePrompt(it), CodeMaxTokens)
	rp, err := r.asker.post(ctx, body)
	if err != nil {
		return tape.EvalRecord{ItemID: it.ID, Request: body, SentAt: time.Since(r.t0)}, err
	}
	rec := r.record(it.ID, body, rp)
	code, source := ExtractCode(rp.content, it.EntryPoint)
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
// rule, base and plus for HumanEval.
func summarise(d *Dataset, recs []tape.EvalRecord) []tape.EvalSuiteSummary {
	variants := []string{""}
	if d.Suite == SuiteHumanEval {
		variants = []string{"base", "plus"}
	}
	asked := false
	for _, rec := range recs {
		asked = asked || rec.Suite == d.Suite
	}
	if !asked {
		return nil // a run that stopped before this suite has no row for it
	}
	var out []tape.EvalSuiteSummary
	for _, v := range variants {
		s := tape.EvalSuiteSummary{Suite: d.Suite, Variant: v, DataRevision: d.Revision, DataSHA256: d.SHA256}
		for _, rec := range recs {
			if rec.Suite != d.Suite {
				continue
			}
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
		out = append(out, s)
	}
	return out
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
