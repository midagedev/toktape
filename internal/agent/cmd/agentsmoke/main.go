// Command agentsmoke runs toktape's agent coding suite once against a server
// and prints one line per episode and a plain-text summary. `toktape agent` is
// the suite's command; this one keeps what a developer of the suite needs and
// the command does not offer: --reference, --summary, a temperature, and caps
// other than the tasks' own.
//
//	agentsmoke --base-url http://127.0.0.1:8080 --model NAME --out agent.tape.json
//	agentsmoke --base-url ... --model NAME --thinking off --trials 3 --budget 2h
//	agentsmoke --summary agent.tape.json   # reprint a tape's summary under the current rules
//	agentsmoke --reference                 # no model: the reference solutions through the sandbox
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/agent"
	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

func main() {
	os.Exit(runMain(os.Stdout, os.Stderr))
}

// runMain is main with its streams given: the one place the process's signals
// and broken pipes become the run's context, so a test can break a stream and
// watch what the process does (recgap2, 2026-12-06).
func runMain(stdout, stderr io.Writer) int {
	// SIGINT, SIGTERM and SIGHUP (a dropped ssh, recsig 2026-12-06) stop the
	// asking and keep the finished episodes; a second signal exits at once.
	ctx, stop := interrupt.Watch(context.Background(), stderr, interrupt.Options{SecondExits: true, Hangup: true})
	defer stop()
	// A dropped ssh with no pty is not a SIGHUP: the pipes of stdout and stderr
	// lose their reader, and the first episode line after it was a write that
	// killed the process with the finished episodes unwritten. The same stop,
	// then: a failed write ends the asking, the tape keeps what finished, exit
	// 6. The handler stays up until the last line below, which is a write too.
	ctx, wrap, release := interrupt.WatchPipe(ctx)
	defer release()
	stdout, stderr = wrap(stdout), wrap(stderr)
	err := run(ctx, stdout)
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, "agentsmoke:", err)
	var st stoppedError
	if errors.As(err, &st) || errors.Is(err, context.Canceled) {
		return interrupt.ExitCode
	}
	return 1
}

// openEnv opens the sandbox. A variable so the signal test, which runs this
// command as a child process, can give it an environment that needs no
// container tool and no namespaces (recgap, 2026-12-06).
var openEnv = agent.OpenEnv

// stoppedError is a run a signal ended after some episodes finished; its
// message is the one line naming the signal, the episodes and the file.
type stoppedError struct{ msg string }

func (e stoppedError) Error() string { return e.msg }

func run(ctx context.Context, w io.Writer) error {
	var (
		baseURL       = flag.String("base-url", "", "the OpenAI-compatible server, http://host:port")
		model         = flag.String("model", "", "the model name to send")
		apiKey        = flag.String("api-key", "", "bearer token, if the server wants one (default: OPENAI_API_KEY)")
		trials        = flag.Int("trials", 1, "episodes per task (trials differ by request seed; at temperature 0 a server may still return the same reply)")
		temp          = flag.Float64("temperature", 0, "sampling temperature")
		seed          = flag.Int("seed", 0, "request seed of trial 0; trial n sends seed+n")
		fixture       = flag.Uint64("fixture-seed", 0, "seed that generates the tasks' fixtures")
		tasksFlag     = flag.String("tasks", "all", "task ids, families, or upper (rungs 2-4) / floor (rungs 0-1), comma separated")
		maxTurns      = flag.Int("max-turns", 0, "override every task's turn cap (0: the task's own)")
		wall          = flag.Duration("wall", 0, "override every task's wall cap per episode; a turn in flight is cancelled at it (0: the task's own)")
		budget        = flag.Duration("budget", 0, "wall budget of the whole run: no episode starts after it, and the tasks left out are printed by family (0: none)")
		maxTokensFlag = flag.String("max-tokens", eval.MaxTokensAuto, "max_tokens per turn, reasoning plus answer: a number, or auto (the server's context less the first prompt, the conversation's growth and the template's margin, at most 65536)")
		thinking      = flag.String("thinking", "default", "default (send no switch), off, a level the server lists in /props, or max (its highest level)")
		out           = flag.String("out", "", "write the tape here")
		summary       = flag.String("summary", "", "reprint the summary of this tape under the current outcome rules and exit")
		sandbox       = flag.String("sandbox", "auto", "auto, container or userns")
		image         = flag.String("image", agent.DefaultImage, "container image (python3 and coreutils)")
		workRoot      = flag.String("work-root", "", "where episodes live; must be under $HOME for a container VM")
		list          = flag.Bool("list", false, "list the tasks and exit")
		reference     = flag.Bool("reference", false, "run each task's reference solution through the sandbox, no model")
	)
	flag.Parse()
	if *apiKey == "" { // not the flag's default: -h prints defaults
		*apiKey = os.Getenv("OPENAI_API_KEY")
	}

	if *summary != "" {
		return reprint(*summary, w)
	}
	all, err := agent.Tasks()
	if err != nil {
		return err
	}
	if *list {
		fmt.Fprintf(w, "%-14s %-12s %-4s %-5s %-9s %s\n", "id", "family", "rung", "ref", "max_turns", "wall")
		for _, t := range all {
			inst, err := t.Instantiate(*fixture)
			if err != nil {
				return err
			}
			fmt.Fprintf(w, "%-14s %-12s %-4d %-5d %-9d %ds\n", t.ID, t.Family, t.Rung, len(inst.Reference), t.MaxTurns, t.WallS)
		}
		return nil
	}
	tasks, err := agent.Select(all, *tasksFlag)
	if err != nil {
		return err
	}
	// The thinking mode is settled before any sandbox or episode: a level the
	// server does not list is refused by name here.
	var th agent.Thinking
	if !*reference {
		if *baseURL == "" {
			return fmt.Errorf("--base-url is required (or --reference, --list, --summary)")
		}
		th, err = agent.ResolveThinking(ctx, nil, *baseURL, *thinking)
		if err != nil {
			return err
		}
	}

	// The cap is settled before any sandbox or episode, as the thinking mode
	// is: a context with no room is refused by name here.
	var maxTokens int
	var capWarnings []string
	if !*reference {
		if maxTokens, capWarnings, err = resolveMaxTokens(ctx, w, *baseURL, *model, *maxTokensFlag, tasks, *fixture); err != nil {
			return err
		}
	}

	env, root, err := openEnv(ctx, agent.EnvConfig{Mode: *sandbox, Image: *image, WorkRoot: *workRoot})
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "sandbox %s, work root %s\n", env.Kind(), root)

	if *reference {
		bad := 0
		for _, t := range tasks {
			inst, err := t.Instantiate(*fixture)
			if err != nil {
				return err
			}
			v, n, err := agent.RunReference(ctx, env, root, inst)
			status := "pass"
			if err != nil || !v.Pass {
				status, bad = "FAIL", bad+1
			}
			fmt.Fprintf(w, "%-14s %s steps=%d checks=%d/%d %s %v\n", t.ID, status, n, v.Passed, v.Total, v.Detail, err)
		}
		if bad > 0 {
			return fmt.Errorf("%d reference solutions failed", bad)
		}
		return nil
	}

	cfg := &agent.Config{
		BaseURL: *baseURL, Model: *model, APIKey: *apiKey, Temperature: *temp, SeedBase: *seed,
		MaxTokens: maxTokens, MaxTurns: *maxTurns, Wall: *wall, Env: env, WorkRoot: root, Thinking: th,
		Retries: []time.Duration{2 * time.Second, 10 * time.Second}, Start: time.Now(),
	}
	fmt.Fprintf(w, "%s: %d tasks x %d trials, budget %s\n", agent.Meta{Model: *model, Thinking: th.Name(), Requested: th.Requested}.RowName(), len(tasks), *trials, orNone(*budget))
	started := time.Now()
	res, runErr := cfg.RunBudgeted(ctx, agent.RunOptions{Tasks: tasks, Trials: *trials, FixtureSeed: *fixture, Budget: *budget, Progress: func(r tape.EvalRecord) {
		var p, c, o int
		for _, t := range r.Turns {
			p, c, o = p+t.PromptTokens, c+t.CachedTokens, o+t.CompletionTokens
		}
		fmt.Fprintf(w, "%-14s trial=%d %-8s turns=%-2d wall=%-6s tokens in/cached/out=%d/%d/%d %s\n",
			r.ItemID, r.Trial, r.Outcome, len(r.Turns), r.Elapsed.Round(time.Second), p, c, o, firstNonEmpty(r.Error, r.Detail))
	}})
	recs := res.Records
	if len(recs) == 0 {
		if cause := interrupt.Cause(ctx); cause != nil {
			return stoppedError{cause.Error() + " before an episode finished; no tape written"}
		}
		if runErr != nil {
			return runErr
		}
		return fmt.Errorf("no episode ran")
	}

	sha, err := agent.SetSHA256()
	if err != nil {
		return err
	}
	mt := *maxTurns
	if mt == 0 {
		for _, t := range tasks {
			mt = max(mt, t.MaxTurns)
		}
	}
	pins := agent.Pins{ToolMode: "native", MaxTurns: mt, Trials: *trials, PromptSHA: agent.PromptSHA(), Revision: agent.TaskRevision, SHA: sha}
	rows := agent.Summarize(recs, pins, eval.Wilson)
	meta := agent.Meta{Model: *model, Server: *baseURL, Thinking: th.Name(), Requested: th.Requested, MaxTokens: maxTokens,
		Trials: *trials, Temperature: *temp, Seed: *seed, Sandbox: env.Kind(),
		Skipped: res.SkippedByFamily(), BudgetHit: res.BudgetHit, Budget: *budget, Elapsed: time.Since(started)}
	fmt.Fprintln(w)
	agent.WriteReport(w, recs, rows, meta)

	// A signal left episodes unrun: the tape says so in its warnings and its
	// note, and the run exits with the interrupted code, not as a failure.
	// (A signal after the last episode changes nothing: the run is whole.)
	var warnings []string
	planned := len(tasks) * *trials
	cause := interrupt.Cause(ctx)
	if cause != nil && len(recs) < planned {
		warnings = append(warnings, fmt.Sprintf("stopped after %d of %d episodes: %s", len(recs), planned, cause))
	}
	if *out != "" {
		obs := agent.Observe(recs)
		sum := &tape.EvalSummary{Suites: rows, Temperature: *temp, Seed: *seed, Thinking: th.Name(), MaxTokens: maxTokens,
			ReasoningItems: obs.ReasoningTurns, ReasoningKnown: obs.KnownTurns, ReasoningTokens: obs.ReasoningTokens, OutputTokens: obs.KnownOutputTokens,
			CapHits: obs.CapHitTurns, NoAnswer: obs.NoAnswerTurns, Sandbox: env.Kind()}
		note := fmt.Sprintf("agentsmoke: model=%s thinking=%s asked=%s max_tokens=%d wall=%s budget=%s fixture_seed=%d image=%s; reasoning counts are over turns",
			*model, th.Name(), *thinking, maxTokens, *wall, orNone(*budget), *fixture, *image)
		if n := len(res.Skipped); n > 0 {
			note += fmt.Sprintf("; %d episodes not run (%v)", n, res.SkippedByFamily())
		}
		if len(warnings) > 0 {
			note += "; " + warnings[0]
		}
		tp := &tape.Tape{Schema: tape.SchemaVersion, Evals: recs, Summary: tape.RunSummary{
			ID: started.Format("20060102-150405") + "-agent", StartedAt: started, FinishedAt: time.Now(), Concurrency: 1,
			Server: tape.ServerInfo{URL: *baseURL}, Mode: tape.ModeEval, Eval: sum, Note: note, Warnings: append(capWarnings, warnings...),
		}}
		if err := tape.Write(*out, tp); err != nil {
			return err
		}
		fmt.Fprintln(w, "tape:", *out)
	}
	if len(warnings) > 0 {
		file := *out
		if file == "" {
			file = "none (no --out)"
		}
		return stoppedError{fmt.Sprintf("%s after %d of %d episodes; partial tape %s", cause, len(recs), planned, file)}
	}
	return runErr
}

// resolveMaxTokens is the per-turn cap of a run: the number the user named, or
// for "auto" the one rule every eval suite fits its cap by (eval.AutoCapFor):
// the server's context less the longest first prompt of the tasks (the system
// prompt, the tool schema and the instruction), the conversation's growth
// (agent.ConversationGrowth) and the template's margin, at most the ceiling.
// A server that reports no context gets the ceiling, and the warning says so;
// a context with no room is refused by name. The tape keeps the warnings.
func resolveMaxTokens(ctx context.Context, w io.Writer, baseURL, model, value string, tasks []*agent.Task, fixture uint64) (int, []string, error) {
	value = strings.TrimSpace(value)
	if value != eval.MaxTokensAuto {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return 0, nil, fmt.Errorf("--max-tokens %q: use a positive number of tokens, or %s", value, eval.MaxTokensAuto)
		}
		return n, nil, nil
	}
	var prompts []string
	for _, t := range tasks {
		inst, err := t.Instantiate(fixture)
		if err != nil {
			return 0, nil, err
		}
		prompts = append(prompts, agent.SystemPrompt+"\n"+string(agent.ToolsJSON())+"\n"+inst.Prompt)
	}
	cp, err := eval.AutoCapFor(ctx, server.New(baseURL), model, prompts, agent.ConversationGrowth)
	if err != nil {
		return 0, nil, err
	}
	fmt.Fprintln(w, cp.Say())
	var warnings []string
	if cw := cp.Warning(); cw != "" {
		warnings = append(warnings, cw)
	}
	return cp.Cap, warnings, nil
}

// reprint prints a tape's summary under the current rules.
func reprint(path string, w io.Writer) error {
	tp, err := tape.Read(path)
	if err != nil {
		return err
	}
	recs, rows, meta := agent.SummaryFromTape(tp, eval.Wilson)
	if len(recs) == 0 {
		return fmt.Errorf("%s holds no agent episodes", path)
	}
	agent.WriteReport(w, recs, rows, meta)
	return nil
}

func orNone(d time.Duration) string {
	if d <= 0 {
		return "none"
	}
	return d.String()
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	if len(b) > 100 {
		b = b[:100]
	}
	return b
}
