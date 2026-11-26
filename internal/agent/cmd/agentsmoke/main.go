// Command agentsmoke runs toktape's agent coding suite once against a server
// and prints one line per episode and a plain-text summary. It is the smoke
// of internal/agent before the suite is wired into `toktape eval`.
//
//	agentsmoke --base-url http://127.0.0.1:8080 --model NAME --trials 2 --out agent.tape.json
//	agentsmoke --reference            # no model: the reference solutions through the sandbox
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/agent"
	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/tape"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "agentsmoke:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		baseURL   = flag.String("base-url", "", "the OpenAI-compatible server, http://host:port")
		model     = flag.String("model", "", "the model name to send")
		apiKey    = flag.String("api-key", os.Getenv("OPENAI_API_KEY"), "bearer token, if the server wants one")
		trials    = flag.Int("trials", 1, "episodes per task")
		temp      = flag.Float64("temperature", 0, "sampling temperature")
		seed      = flag.Int("seed", 0, "request seed of trial 0; trial n sends seed+n")
		fixture   = flag.Uint64("fixture-seed", 0, "seed that generates the tasks' fixtures")
		tasksFlag = flag.String("tasks", "all", "task ids or families, comma separated")
		maxTurns  = flag.Int("max-turns", 0, "override every task's turn cap (0: the task's own)")
		wall      = flag.Duration("wall", 0, "override every task's wall cap per episode (0: the task's own)")
		maxTokens = flag.Int("max-tokens", agent.DefaultMaxTokens, "max_tokens per turn")
		out       = flag.String("out", "", "write the tape here")
		sandbox   = flag.String("sandbox", "auto", "auto, container or userns")
		image     = flag.String("image", agent.DefaultImage, "container image (python3 and coreutils)")
		workRoot  = flag.String("work-root", "", "where episodes live; must be under $HOME for a container VM")
		list      = flag.Bool("list", false, "list the tasks and exit")
		reference = flag.Bool("reference", false, "run each task's reference solution through the sandbox, no model")
	)
	flag.Parse()

	all, err := agent.Tasks()
	if err != nil {
		return err
	}
	if *list {
		for _, t := range all {
			fmt.Printf("%-10s %-8s max_turns=%d wall=%ds\n", t.ID, t.Family, t.MaxTurns, t.WallS)
		}
		return nil
	}
	tasks, err := agent.Select(all, *tasksFlag)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	env, root, err := agent.OpenEnv(ctx, agent.EnvConfig{Mode: *sandbox, Image: *image, WorkRoot: *workRoot})
	if err != nil {
		return err
	}
	fmt.Printf("sandbox %s, work root %s\n", env.Kind(), root)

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
			fmt.Printf("%-10s %s steps=%d %s %v\n", t.ID, status, n, v.Detail, err)
		}
		if bad > 0 {
			return fmt.Errorf("%d reference solutions failed", bad)
		}
		return nil
	}
	if *baseURL == "" {
		return fmt.Errorf("--base-url is required (or --reference, --list)")
	}

	cfg := &agent.Config{
		BaseURL: *baseURL, Model: *model, APIKey: *apiKey, Temperature: *temp, SeedBase: *seed,
		MaxTokens: *maxTokens, MaxTurns: *maxTurns, Wall: *wall, Env: env, WorkRoot: root,
		Retries: []time.Duration{2 * time.Second, 10 * time.Second}, Start: time.Now(),
	}
	started := time.Now()
	recs, runErr := cfg.Run(ctx, agent.RunOptions{Tasks: tasks, Trials: *trials, FixtureSeed: *fixture, Progress: func(r tape.EvalRecord) {
		var p, c, o int
		for _, t := range r.Turns {
			p, c, o = p+t.PromptTokens, c+t.CachedTokens, o+t.CompletionTokens
		}
		fmt.Printf("%-10s trial=%d %-8s turns=%-2d wall=%-6s tokens in/cached/out=%d/%d/%d %s\n",
			r.ItemID, r.Trial, r.Outcome, len(r.Turns), r.Elapsed.Round(time.Second), p, c, o, firstNonEmpty(r.Error, r.Detail))
	}})
	if len(recs) == 0 {
		return runErr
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
	printSummary(rows)

	if *out != "" {
		sum := &tape.EvalSummary{Suites: rows, Temperature: *temp, Seed: *seed, Thinking: "server default", Sandbox: env.Kind()}
		tp := &tape.Tape{Schema: tape.SchemaVersion, Evals: recs, Summary: tape.RunSummary{
			ID: started.Format("20060102-150405") + "-agent", StartedAt: started, FinishedAt: time.Now(), Concurrency: 1,
			Server: tape.ServerInfo{URL: *baseURL}, Mode: tape.ModeEval, Eval: sum,
			Note: fmt.Sprintf("agentsmoke: model=%s max_tokens=%d wall=%s fixture_seed=%d image=%s", *model, *maxTokens, *wall, *fixture, *image),
		}}
		if err := tape.Write(*out, tp); err != nil {
			return err
		}
		fmt.Println("tape:", *out)
	}
	return runErr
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

func printSummary(rows []tape.EvalSuiteSummary) {
	fmt.Println()
	for _, r := range rows {
		name := "agent"
		if r.Family != "" {
			name += "/" + r.Family
		}
		a := r.Agent
		fmt.Printf("%-14s completion %d/%d (first-trial 95%% interval %.0f-%.0f%%), pass-all %d/%d tasks, env errors %d\n",
			name, r.Correct, r.N, 100*r.WilsonLo, 100*r.WilsonHi, a.PassAll, a.TasksAll, r.Errors)
		fmt.Printf("%-14s outcomes %s | calls %s | call-as-text turns %d\n", "", counts(a.Outcomes), counts(a.Calls), a.CallAsText)
		fmt.Printf("%-14s tokens prompt %d (cached %d) output %d | median turns %.1f wall %s (passing)\n", "",
			a.PromptTokens, a.CachedTokens, a.OutputTokens, a.MedianTurns, a.MedianWall.Round(time.Second))
	}
}

func counts(m map[string]int) string {
	var parts []string
	for _, k := range []string{"pass", "format", "budget", "wrong", "no-done", "env", "malformed", "schema", "refused", "executed"} {
		if v, ok := m[k]; ok {
			parts = append(parts, fmt.Sprintf("%s=%d", k, v))
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}
