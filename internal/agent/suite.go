package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/gpu"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/placement"
	"github.com/midagedev/toktape/internal/procmon"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// SuiteName is EvalRecord.Suite and EvalSuiteSummary.Suite of an episode.
const SuiteName = "agent"

// DefaultMaxConsecutiveEnv is how many env episodes in a row end a `toktape
// agent` run: eval's limit for errors in a row.
const DefaultMaxConsecutiveEnv = 5

// CapFunc fits max_tokens to the server for the prompts a run sends, growth
// tokens held back (eval.AutoCapFor). say is the line a run prints for the cap
// and warning the note its tape keeps, "" for none. It is a parameter because
// this package does not import eval.
type CapFunc func(ctx context.Context, c *server.Client, model string, prompts []string, growth int) (maxTokens int, say, warning string, err error)

// SuiteOptions is one `toktape agent` run.
type SuiteOptions struct {
	BaseURL    string   // "" discovers a server
	Candidates []string // where discovery looks; nil is the server package's list
	Model      string   // "" sends the model the server reports
	Thinking   string   // default, off, max or a level the server lists
	MaxTokens  int      // per turn, reasoning and answer; 0 fits it with AutoCap

	Tasks  []*Task
	Trials int
	// Seed generates the tasks' files, and trial t of a task sends the request
	// seed Seed+t.
	Seed           int
	Budget         time.Duration // no episode starts after it; 0 is none
	RequestTimeout time.Duration // per turn; 0 leaves the episode's wall cap
	// MaxConsecutiveEnv ends the run (RunOptions.MaxConsecutiveEnv).
	MaxConsecutiveEnv int

	Sandbox EnvConfig
	OpenEnv func(context.Context, EnvConfig) (Env, string, error) // nil is OpenEnv
	AutoCap CapFunc                                               // needed when MaxTokens is 0
	Wilson  WilsonFunc

	Tag, Note, Version string
	Clock              recorder.Clock // nil is the wall clock
	FSRoot             string
	GPU                gpu.Collector // nil opens the machine's
	HostLabel          recorder.HostLabel
	HTTP               *http.Client // sends every request to the server; nil is the default client

	// Say reports a line of what the run is doing, Progress every episode with
	// how many of the planned ones are done.
	Say      func(string)
	Progress func(r tape.EvalRecord, done, total int)
}

// Stopped is a run that ended before its last episode for a reason other than
// its budget: a signal, or a server or sandbox that failed every episode. The
// tape RunSuite returns with it holds the episodes that finished.
type Stopped struct {
	Reason      string
	Done, Total int
	Cause       error // context.Canceled for a signal
}

func (s *Stopped) Error() string {
	return fmt.Sprintf("stopped after %d of %d episodes: %s", s.Done, s.Total, s.Reason)
}

func (s *Stopped) Unwrap() error { return s.Cause }

// ErrNothingRun is a run whose budget was spent before its first episode.
var ErrNothingRun = errors.New("no episode was run")

// ErrSandboxFailed is a run in which the server answered and no episode has a
// verdict: the sandbox opened and then failed every one.
var ErrSandboxFailed = errors.New("no episode has a verdict: the sandbox failed")

// ThinkingWordError is a thinking mode this server cannot be asked.
type ThinkingWordError struct{ Err error }

func (e *ThinkingWordError) Error() string { return e.Err.Error() }
func (e *ThinkingWordError) Unwrap() error { return e.Err }

// RunSuite runs the tasks against a server and returns the tape. A run that
// stopped early returns its partial tape with a *Stopped error; a run with no
// episode in n returns no tape.
func RunSuite(ctx context.Context, o SuiteOptions) (*tape.Tape, error) {
	if len(o.Tasks) == 0 {
		return nil, errors.New("no task is selected")
	}
	if o.Trials < 1 || o.Seed < 0 || o.MaxTokens < 0 || o.Budget < 0 {
		return nil, fmt.Errorf("trials %d, seed %d, max tokens %d, budget %s: trials start at 1 and the others at 0", o.Trials, o.Seed, o.MaxTokens, o.Budget)
	}
	now := time.Now
	if o.Clock != nil {
		now = o.Clock.Now
	}
	say := func(s string) {
		if o.Say != nil && s != "" {
			o.Say(s)
		}
	}

	client := server.New(o.BaseURL, server.WithHTTPClient(o.HTTP))
	base := client.BaseURL()
	var err error
	if base == "" {
		if base, err = client.Discover(ctx, o.Candidates); err != nil {
			return nil, unreachable(ctx, err)
		}
	}
	client = client.WithBaseURL(base)
	id, err := client.ProbeEngine(ctx)
	if err != nil {
		return nil, unreachable(ctx, err)
	}
	model := o.Model
	if model == "" {
		model = id.ModelFile
	}

	// The mode and the cap are settled before the sandbox opens: a level the
	// server does not list and a context with no room are refused by name here.
	th, warnings, err := suiteThinking(ctx, o.HTTP, base, o.Thinking)
	if err != nil {
		return nil, err
	}
	maxTokens := o.MaxTokens
	if maxTokens == 0 {
		prompts, err := firstPrompts(o.Tasks, uint64(o.Seed))
		if err != nil {
			return nil, err
		}
		n, line, warning, err := o.AutoCap(ctx, client, model, prompts, ConversationGrowth)
		if err != nil {
			return nil, err
		}
		maxTokens = n
		say(line)
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}

	open := o.OpenEnv
	if open == nil {
		open = OpenEnv
	}
	env, root, err := open(ctx, o.Sandbox)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err() // the probe was cut off, which says nothing about the sandbox
		}
		return nil, err
	}
	say("commands run in a " + env.Kind() + " sandbox")

	host, hostWarnings := suiteHost(ctx, base, o)
	warnings = append(warnings, hostWarnings...)

	sha, err := SelectionSHA256(o.Tasks)
	if err != nil {
		return nil, err
	}
	pins := Pins{ToolMode: "native", Trials: o.Trials, PromptSHA: PromptSHA(), Revision: TaskRevision, SHA: sha}
	for _, t := range o.Tasks {
		pins.MaxTurns = max(pins.MaxTurns, t.MaxTurns)
	}

	planned := len(o.Tasks) * o.Trials
	startedAt := now()
	cfg := &Config{
		BaseURL: base, Model: model, HTTP: o.HTTP, SeedBase: o.Seed, MaxTokens: maxTokens, Thinking: th,
		RequestTimeout: o.RequestTimeout, Env: env, WorkRoot: root,
		Retries: []time.Duration{2 * time.Second, 10 * time.Second}, Start: time.Now(),
	}
	done := 0
	res, runErr := cfg.RunBudgeted(ctx, RunOptions{
		Tasks: o.Tasks, Trials: o.Trials, FixtureSeed: uint64(o.Seed), Budget: o.Budget, MaxConsecutiveEnv: o.MaxConsecutiveEnv,
		Progress: func(r tape.EvalRecord) {
			done++
			if o.Progress != nil {
				o.Progress(r, done, planned)
			}
		},
	})
	finishedAt := now()

	var stopped *Stopped
	switch {
	case runErr != nil && ctx.Err() != nil:
		stopped = &Stopped{Reason: interrupt.Reason(ctx), Done: len(res.Records), Total: planned, Cause: context.Canceled}
	case runErr != nil:
		return nil, runErr
	case res.Unusable != "":
		stopped = &Stopped{Reason: res.Unusable, Done: len(res.Records), Total: planned, Cause: recorder.ErrAllStreamsFailed}
	}

	rows := Summarize(res.Records, pins, o.Wilson)
	all := &rows[0]
	if all.N == 0 {
		return nil, nothingCounted(ctx, res, o.Budget, stopped)
	}
	all.Metrics[MetricPlanned] = float64(planned)
	obs := Observe(res.Records)
	all.Metrics[MetricTurns] = float64(obs.Turns)
	if o.RequestTimeout > 0 {
		all.Metrics[MetricRequestCap] = o.RequestTimeout.Seconds()
	}

	if res.BudgetHit {
		warnings = append(warnings, budgetWarnings(o, res)...)
	}
	if all.Errors > 0 {
		warnings = append(warnings, fmt.Sprintf("%d of %d episodes ended because the server or the sandbox failed and are not in n (first: %s)",
			all.Errors, len(res.Records), firstEnvError(res.Records)))
	}
	if stopped != nil {
		warnings = append(warnings, stopped.Error())
	}

	mi := tape.ModelInfo{Path: id.ModelPath, FileName: id.ModelFile, Quant: id.Quant}
	if mi.Quant == "" {
		mi.Quant = placement.QuantFromFileName(id.ModelPath)
	}
	slug := mi.FileName
	if slug == "" {
		slug = o.Model
	}
	if slug == "" {
		slug = SuiteName
	}
	tp := &tape.Tape{Schema: tape.SchemaVersion, Evals: res.Records, Summary: tape.RunSummary{
		ID:             startedAt.Format("20060102-150405") + "-" + tape.SlugFromModel(slug),
		ToktapeVersion: o.Version,
		StartedAt:      startedAt,
		FinishedAt:     finishedAt,
		Server:         tape.ServerInfo{Kind: id.Kind, URL: base, Host: host.Hostname, Build: id.Build, Commit: id.Commit},
		Model:          mi,
		Host:           host,
		Concurrency:    1,
		Warnings:       warnings,
		Mode:           tape.ModeEval,
		Tag:            o.Tag,
		Note:           o.Note,
		Eval: &tape.EvalSummary{
			Suites: rows, Temperature: 0, Seed: o.Seed, Thinking: th.Name(), MaxTokens: maxTokens,
			ReasoningItems: obs.ReasoningTurns, ReasoningKnown: obs.KnownTurns, ReasoningTokens: obs.ReasoningTokens, OutputTokens: obs.KnownOutputTokens,
			CapHits: obs.CapHitTurns, NoAnswer: obs.NoAnswerTurns, Sandbox: env.Kind(),
		},
	}}
	if stopped != nil {
		return tp, stopped
	}
	return tp, nil
}

// unreachable is a failed attach; a stop that cut it off is the stop's.
func unreachable(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %w", recorder.ErrUnreachable, err)
}

// suiteThinking resolves the thinking word and returns the notes a tape keeps
// about it.
func suiteThinking(ctx context.Context, client *http.Client, base, word string) (Thinking, []string, error) {
	th, err := ResolveThinking(ctx, client, base, word)
	if err != nil {
		if ctx.Err() != nil {
			return Thinking{}, nil, ctx.Err()
		}
		return Thinking{}, nil, &ThinkingWordError{Err: err}
	}
	var warnings []string
	switch {
	case th.Name() == tape.ThinkingOff:
		warning, err := checkOff(ctx, client, base)
		if err != nil {
			return Thinking{}, nil, &ThinkingWordError{Err: err}
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
	case th.Requested != "" && th.Requested != th.Name():
		warnings = append(warnings, fmt.Sprintf("--thinking %s sent the server's highest listed level, %s", th.Requested, th.Name()))
	}
	return th, warnings, nil
}

// firstPrompts is what each task's first request holds: the system prompt, the
// tool schema and the instruction.
func firstPrompts(tasks []*Task, seed uint64) ([]string, error) {
	var out []string
	for _, t := range tasks {
		inst, err := t.Instantiate(seed)
		if err != nil {
			return nil, err
		}
		out = append(out, SystemPrompt+"\n"+string(ToolsJSON())+"\n"+inst.Prompt)
	}
	return out, nil
}

// nothingCounted is the error of a run with no episode in n: it was stopped,
// its budget was spent, or every episode ended for an env reason. An env reason
// is the server's when no request of the run was answered, else the sandbox's.
func nothingCounted(ctx context.Context, res *RunResult, budget time.Duration, stopped *Stopped) error {
	if stopped != nil && errors.Is(stopped.Cause, context.Canceled) {
		return context.Canceled
	}
	if len(res.Records) == 0 {
		return fmt.Errorf("%w: the budget of %s ended the run before its first episode", ErrNothingRun, budget)
	}
	for _, r := range res.Records {
		for _, t := range r.Turns {
			if t.Error == "" {
				return fmt.Errorf("%w: %s", ErrSandboxFailed, firstEnvError(res.Records))
			}
		}
	}
	if len(res.Records[0].Turns) == 0 {
		return fmt.Errorf("%w: %s", ErrSandboxFailed, firstEnvError(res.Records)) // no request went out
	}
	return fmt.Errorf("%w: %s", recorder.ErrAllStreamsFailed, firstEnvError(res.Records))
}

func firstEnvError(recs []tape.EvalRecord) string {
	for _, r := range recs {
		if r.Error != "" {
			return clip(r.Error, 200)
		}
	}
	return "?"
}

// budgetWarnings names, per family, the episodes the budget left out.
func budgetWarnings(o SuiteOptions, res *RunResult) []string {
	planned := map[string]int{}
	for _, t := range o.Tasks {
		planned[t.Family] += o.Trials
	}
	skipped := res.SkippedByFamily()
	var fams []string
	for f := range skipped {
		fams = append(fams, f)
	}
	sort.Slice(fams, func(i, j int) bool { return familyOrder[fams[i]] < familyOrder[fams[j]] })
	var out []string
	for _, f := range fams {
		out = append(out, fmt.Sprintf("budget %s reached: %s: %d of %d episodes not run, the score is over the ones that ran", o.Budget, f, skipped[f], planned[f]))
	}
	return out
}

// suiteHost is the tape's host line: this machine's CPU, memory and GPUs when
// the server answers on its loopback, and nothing but the label when it does
// not. It is eval's rule (internal/eval/host.go, not exported).
func suiteHost(ctx context.Context, base string, o SuiteOptions) (tape.HostInfo, []string) {
	var host tape.HostInfo
	var warnings []string
	local := onLoopback(base)
	if local {
		h, err := procmon.HostInfo(o.FSRoot)
		host = h
		if err != nil {
			warnings = append(warnings, "/proc not readable, CPU, RAM and kernel unknown")
		}
	} else {
		warnings = append(warnings, fmt.Sprintf("the server answers at %s, which is not this machine's loopback: its CPU, memory and GPUs are not recorded", base))
	}
	switch {
	case o.HostLabel.Set:
		host.Hostname, host.HostnameSource = o.HostLabel.Text, tape.HostnameLabelled
	case host.Hostname != "":
		host.HostnameSource = tape.HostnameObserved
	}
	if !local {
		return host, warnings
	}
	gpus := o.GPU
	if gpus == nil {
		c, ws := gpu.Open(ctx)
		defer c.Close()
		gpus = c
		warnings = append(warnings, ws...)
	}
	if devices, err := gpus.Devices(ctx); err != nil {
		warnings = append(warnings, "GPU inventory unreadable, device list empty")
	} else {
		host.GPUs = devices
	}
	return host, warnings
}

func onLoopback(base string) bool {
	u, err := url.Parse(server.NormalizeBaseURL(base))
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Hostname(), "localhost") {
		return true
	}
	a, err := netip.ParseAddr(u.Hostname())
	return err == nil && a.Unmap().IsLoopback()
}
