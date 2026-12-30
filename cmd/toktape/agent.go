package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/midagedev/toktape/internal/agent"
	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// `toktape agent`: whether a model finishes a coding task with tools. The
// suite is internal/agent; this file is its flags, its exit codes and its two
// modes that need no server (--list and --table).

const agentUsage = `toktape agent — give a model small coding tasks and tools, score what it leaves

Usage:
  toktape agent [flags]
  toktape agent --list [--tasks LIST]
  toktape agent --table BASE.toktape B.toktape [C.toktape ...]

  A task is a small directory of files and one instruction: fix a failing
  program, write one from a specification, change a file in several places,
  find where a wrong number comes from. The model gets the instruction and four
  tools (write_file, read_file, shell, done) through /v1/chat/completions, and
  works in as many turns as it needs up to the task's turn and wall caps. One
  attempt at one task is an episode. When it ends, a checker the model never
  saw runs on the files the model left, not on what it said. The task counts as
  solved only when the checker passes and the model called done.

  The commands a model writes run only in the sandbox: a container (docker or
  podman) with no network, or on Linux a network namespace. macOS needs a
  container. With no sandbox on the machine the suite is refused (exit 4) and
  never run bare.

  The score is solved / n, the share of episodes that were solved, with its
  Wilson 95 % interval. n is the episodes that ran to an end. An episode ends in
  one of:
    solved      done was called and the checker passed
    wrong       done was called and the checker failed
    no-done     the model stopped without calling done
    format      it ended on a tool call that could not be read
    budget      a turn, wall or token cap ended it, or the same call three times
    env         the server or the sandbox failed: counted apart, in no n
  A score says how this server's model did on these tasks, under these caps and
  this thinking mode. The set is small, so read the interval and not the
  percentage alone. With --trials above 1 the interval is over the first trials
  only, because the trials of one task are not independent.

  --table compares runs of the same tasks, the first tape as the baseline: the
  solved share and its interval, the difference, the tasks only one side solved,
  and McNemar's exact test on them. A task is solved there when the majority of
  its trials passed. Tapes with different tasks, seeds or thinking modes are
  refused by name.

  SIGINT or SIGTERM stops the run: the episode in flight is dropped, the ones
  that finished are written to a tape whose warnings read "stopped after N of M
  episodes: interrupted by SIGTERM", and the exit code is 6 (interrupted). A
  second signal exits at once and writes nothing. The run also stops, with exit
  code 3, after 5 env episodes in a row; the tape keeps what finished.

Flags:
  --url URL             server to attach to (default: discover)
  --model NAME          "model" to send (default: the model the server reports)
  --tasks LIST          task ids or families, separated by commas (default all);
                        upper is the harder rungs 2 to 4, floor rungs 0 and 1
  --trials N            episodes per task (default 1). Every task runs once
                        before any runs twice
  --seed N              the seed that generates the tasks' files (default 0);
                        trial t also sends the request seed N+t. Requests are at
                        temperature 0, where a server may answer every trial
                        the same way
  --thinking MODE       default (the default): send no thinking switch.
                        off: send reasoning_effort "none" and
                        chat_template_kwargs.enable_thinking false.
                        LEVEL: send reasoning_effort LEVEL, a level the
                        server's /props lists. max: the highest listed level
  --max-tokens N|auto   the cap of every turn, reasoning and answer together.
                        auto (the default) is the server's context less the
                        longest first prompt, room for the conversation to
                        grow and the template's margin, at most 65536; a server
                        that reports no context gets 65536
  --budget D            the run's wall limit (default none): no episode starts
                        after it, and the ones left are named per family; an
                        episode in flight finishes, within its own caps
  --request-timeout D   the wall limit of one turn's request (default 30m); an
                        episode whose request reaches it ends as budget. A
                        connection error, 429, 502, 503 and 504 are retried
                        twice within it, other errors end the episode as env
  --sandbox MODE        auto (default: a container, else Linux namespaces),
                        container or userns
  --sandbox-image IMG   container image with python3 and coreutils (default
                        python:3.12-slim); it is never pulled for you
  --python PATH         the python3 of the namespace sandboxes (default
                        python3); a container uses its image's
  --list                print the tasks and leave; needs no server
  --table               compare the agent tapes given as arguments
  -o, --output FORMAT   json or jsonl: one JSON object on stdout, the run
                        summary, the list or the table
  --out DIR             where the tape is written (default ~/.toktape/runs)
  --tag TEXT, --note TEXT  label the run; a tag also names its row in --table
  --host-label TEXT     store TEXT as the hostname
`

// agentRun and agentOpenEnv are the seams the tests use.
var (
	agentRun     = agent.RunSuite
	agentOpenEnv = agent.OpenEnv
)

func runAgent(ctx context.Context, c *cli, args []string) int {
	fs := newFlagSet("agent")
	url := fs.String("url", "", "server base URL (default: discover)")
	model := fs.String("model", "", "model to send")
	taskList := fs.String("tasks", "all", "task ids or families")
	trials := fs.Int("trials", 1, "episodes per task")
	seed := fs.Int("seed", 0, "seed of the tasks' files, and the request seed of trial 0")
	thinking := fs.String("thinking", eval.ThinkingDefaultMode, "default, off, max or a level the server lists")
	maxTokens := fs.String("max-tokens", eval.MaxTokensAuto, "cap of every turn, reasoning and answer together: a number, or auto")
	budget := fs.Duration("budget", 0, "wall limit of the run (0 is none)")
	requestTimeout := fs.Duration("request-timeout", eval.DefaultRequestTimeout, "per turn")
	sandboxMode := fs.String("sandbox", "auto", "auto, container or userns")
	sandboxImage := fs.String("sandbox-image", agent.DefaultImage, "container image with python3 and coreutils")
	python := fs.String("python", "python3", "interpreter for the namespace sandboxes")
	list := fs.Bool("list", false, "print the tasks and leave")
	table := fs.Bool("table", false, "compare agent tapes")
	output := declareOutputFlag(fs)
	outDir := fs.String("out", defaultRunsDir(), "where the tape is written")
	tag := fs.String("tag", "", "label the run")
	note := fs.String("note", "", "label the run")
	hostLabel := fs.String("host-label", "", "store this instead of the machine's hostname")
	extra, err := parseArgs(fs, args)
	if err != nil {
		return c.badFlags("agent", agentUsage, fs, args, err)
	}
	format, refused := outputFor("agent", *output)
	c.json = format.isJSON()
	if refused != nil {
		return c.fail(*refused)
	}
	if *table {
		if name := flagOutside(fs, "table", "o", "output"); name != "" {
			return c.usagef("toktape agent: --%s has no meaning with --table, which reads tapes and runs nothing", name)
		}
		return runAgentTable(c, extra, format)
	}
	if len(extra) > 0 {
		return c.usagef("toktape agent: unexpected argument %q (tapes are compared with --table)", extra[0])
	}
	all, err := agent.Tasks()
	if err != nil {
		return c.usagef("toktape agent: %v", err)
	}
	if strings.TrimSpace(*taskList) == "" {
		return c.usagef("toktape agent: --tasks names no task; leave it out for all of them")
	}
	tasks, err := agent.Select(all, *taskList)
	if err != nil {
		return c.fail(failure{code: exitUsage, msg: "toktape agent: " + err.Error(), hint: "toktape agent --list prints the ids and the families"})
	}
	if *list {
		if name := flagOutside(fs, "list", "tasks", "o", "output"); name != "" {
			return c.usagef("toktape agent: --%s has no meaning with --list, which prints the tasks and runs nothing", name)
		}
		return runAgentList(c, tasks, format)
	}

	*thinking = strings.TrimSpace(*thinking)
	capTokens, capErr := parseMaxTokens(*maxTokens)
	switch {
	case !eval.ValidThinkingMode(*thinking):
		return c.usagef("toktape agent: --thinking %q: use default, off, max or a reasoning level the server lists", *thinking)
	case capErr != nil:
		return c.usagef("toktape agent: --max-tokens %q: use a positive number of tokens, or %s", *maxTokens, eval.MaxTokensAuto)
	case *trials < 1:
		return c.usagef("toktape agent: --trials %d: use 1 or more", *trials)
	case *seed < 0:
		return c.usagef("toktape agent: --seed %d: use 0 or more", *seed)
	case *budget < 0:
		return c.usagef("toktape agent: --budget %s: use a positive duration, or 0 for none", *budget)
	case *requestTimeout <= 0:
		return c.usagef("toktape agent: --request-timeout takes a positive duration")
	}
	okMode := false
	for _, m := range agent.EnvModes {
		okMode = okMode || m == *sandboxMode
	}
	if !okMode {
		return c.usagef("toktape agent: --sandbox %q: use auto, container or userns", *sandboxMode)
	}

	pinned := pinCollectors(recorder.Options{})
	solved, env := 0, 0
	tp, err := agentRun(ctx, agent.SuiteOptions{
		BaseURL: *url, Model: *model, Thinking: *thinking, MaxTokens: capTokens,
		Tasks: tasks, Trials: *trials, Seed: *seed,
		Budget: *budget, RequestTimeout: *requestTimeout, MaxConsecutiveEnv: agent.DefaultMaxConsecutiveEnv,
		Sandbox: agent.EnvConfig{Mode: *sandboxMode, Image: *sandboxImage, Python: *python},
		OpenEnv: agentOpenEnv, AutoCap: agentCap, Wilson: eval.Wilson,
		Tag: *tag, Note: *note, Version: version,
		FSRoot: pinned.FSRoot, GPU: pinned.GPU,
		HostLabel: recorder.HostLabel{Set: flagSet(fs, "host-label"), Text: *hostLabel},
		Say:       func(s string) { fmt.Fprintf(c.stderr, "  %s\n", s) },
		Progress: func(r tape.EvalRecord, done, total int) {
			calls := 0
			for _, t := range r.Turns {
				calls += len(t.Calls)
			}
			switch r.Outcome {
			case tape.OutcomePass:
				solved++
			case tape.OutcomeEnv:
				env++
			}
			line := fmt.Sprintf("agent %d/%d solved=%d env=%d  %s trial=%d %s turns=%d calls=%d out_tok=%d wall_s=%.0f",
				done, total, solved, env, r.ItemID, r.Trial, r.Outcome, len(r.Turns), calls, r.CompletionTokens, r.Elapsed.Seconds())
			if r.Error != "" {
				line += "  " + clipLine(r.Error, 100)
			}
			fmt.Fprintln(c.stderr, line)
		},
	})
	var stopped *agent.Stopped
	if err != nil && !(errors.As(err, &stopped) && tp != nil) {
		return agentFailure(ctx, c, err, *url != "")
	}
	path := filepath.Join(*outDir, tp.Summary.ID+tape.Ext)
	if werr := tape.Write(path, tp); werr != nil {
		return c.usagef("toktape agent: saving the run file: %v", werr)
	}
	text, err := renderRun(tp, format)
	if err != nil {
		return c.usagef("toktape agent: %v", err)
	}
	if format == outputDefault {
		text = fmt.Sprintf("\n%s\n  tape  %s\n", text, tildePath(path))
	}
	_, werr := io.WriteString(c.stdout, text)
	if werr != nil {
		code := c.outputLost(werr, path)
		if stopped == nil {
			return code
		}
	}
	if stopped == nil {
		return exitOK
	}
	// The stop's line comes last and stays off stdout, which holds the run's one
	// object already.
	if errors.Is(stopped.Cause, context.Canceled) {
		return c.fail(failure{code: exitInterrupted, noJSON: true,
			msg: fmt.Sprintf("toktape agent: %s after %d of %d episodes; partial tape %s", stopped.Reason, stopped.Done, stopped.Total, tildePath(path))})
	}
	return c.fail(failure{code: exitStreams, noJSON: true, msg: "toktape agent: " + stopped.Error(),
		hint: "partial tape " + tildePath(path) + "; rerun to have every episode"})
}

// flagOutside is the first flag given that is none of the names, "" for none.
func flagOutside(fs *flag.FlagSet, names ...string) string {
	out := ""
	fs.Visit(func(f *flag.Flag) {
		for _, n := range names {
			if f.Name == n {
				return
			}
		}
		if out == "" {
			out = f.Name
		}
	})
	return out
}

// agentCap is eval's rule for a cap fitted to the server, which the suite takes
// as a parameter.
func agentCap(ctx context.Context, sc *server.Client, model string, prompts []string, growth int) (int, string, string, error) {
	p, err := eval.AutoCapFor(ctx, sc, model, prompts, growth)
	if err != nil {
		return 0, "", "", err
	}
	return p.Cap, p.Say(), p.Warning(), nil
}

// agentFailure is the one place an agent run's error becomes an exit code.
func agentFailure(ctx context.Context, c *cli, err error, urlGiven bool) int {
	var word *agent.ThinkingWordError
	var room *eval.ContextTooSmallError
	switch {
	case errors.Is(err, context.Canceled):
		return c.failf(exitInterrupted, "toktape agent: %s before an episode was scored; no tape written", interrupt.Reason(ctx))
	case errors.As(err, &word):
		return c.fail(failure{code: exitUsage, msg: "toktape agent: " + err.Error(),
			hint: "--thinking default sends no switch and needs no listing"})
	case errors.As(err, &room):
		return c.fail(failure{code: exitUsage,
			msg: fmt.Sprintf("toktape agent: the server's context of %d tokens is too small: the longest first prompt is ~%d tokens and the conversation is given %d to grow, which leaves no room to answer",
				room.Ctx, room.Prompt, room.Growth),
			hint: "raise the server's context (llama-server's -c, vLLM's --max-model-len), or name the cap with --max-tokens N"})
	case errors.Is(err, recorder.ErrUnreachable):
		hint := "name the server with --url http://host:port"
		if urlGiven {
			hint = "check the host and port of --url, and that the server is up"
		}
		return c.fail(failure{code: exitUnreachable, msg: fmt.Sprintf("toktape: %v", err), hint: hint})
	case errors.Is(err, agent.ErrNothingRun):
		return c.fail(failure{code: exitUsage, msg: "toktape agent: " + err.Error(),
			hint: "--budget is the run's wall limit and no episode starts after it: raise it, or leave it out"})
	case errors.Is(err, recorder.ErrAllStreamsFailed):
		return c.fail(failure{code: exitStreams, msg: fmt.Sprintf("toktape: %v", err),
			hint: "the server was reachable but answered no episode; it has to serve POST /v1/chat/completions with tools"})
	case errors.Is(err, agent.ErrNoSandbox), errors.Is(err, agent.ErrSandboxFailed):
		return c.fail(failure{code: exitUnavailable, msg: "toktape agent: " + err.Error(),
			hint: "commands a model writes are never run without a sandbox; see toktape help agent"})
	default:
		return c.usagef("toktape agent: %v", err)
	}
}

// agentTaskRow is one task of --list -o json.
type agentTaskRow struct {
	ID       string `json:"id"`
	Family   string `json:"family"`
	Rung     int    `json:"rung"`
	MaxTurns int    `json:"max_turns"`
	WallS    int    `json:"wall_s"`
}

func runAgentList(c *cli, tasks []*agent.Task, format outputFormat) int {
	rows := make([]agentTaskRow, len(tasks))
	for i, t := range tasks {
		rows[i] = agentTaskRow{ID: t.ID, Family: t.Family, Rung: t.Rung, MaxTurns: t.MaxTurns, WallS: t.WallS}
	}
	if format.isJSON() {
		return c.writeObject(format, struct {
			Revision string         `json:"task_revision"`
			Tasks    []agentTaskRow `json:"tasks"`
		}{agent.TaskRevision, rows})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%-14s %-12s %-5s %-10s %s\n", "TASK", "FAMILY", "RUNG", "MAX TURNS", "WALL CAP")
	for _, r := range rows {
		fmt.Fprintf(&b, "%-14s %-12s %-5d %-10d %d s\n", r.ID, r.Family, r.Rung, r.MaxTurns, r.WallS)
	}
	fmt.Fprintf(&b, "\n%d tasks, task set revision %s. A higher rung is a harder task.\n", len(rows), agent.TaskRevision)
	if _, err := io.WriteString(c.stdout, b.String()); err != nil {
		return c.outputLost(err, "")
	}
	return exitOK
}

// runAgentTable compares agent tapes, the first as the baseline.
func runAgentTable(c *cli, files []string, format outputFormat) int {
	if len(files) < 2 {
		return c.usagef("toktape agent --table: expected two agent tapes or more, the baseline first, got %d", len(files))
	}
	tapes := make([]agent.NamedTape, len(files))
	uses := map[string]int{}
	for i, f := range files {
		tp, err := tape.Read(f)
		if err != nil {
			return c.usagef("toktape: %v", err)
		}
		name := tp.Summary.Tag
		if name == "" {
			name = tp.Summary.ID
		}
		tapes[i] = agent.NamedTape{Name: name, Tape: tp}
		uses[name]++
	}
	for i, f := range files {
		if uses[tapes[i].Name] > 1 { // two tapes of one name are told apart by their files
			tapes[i].Name += " (" + filepath.Base(f) + ")"
		}
	}
	tab, err := agent.Compare(tapes, eval.Wilson, eval.McNemarExact)
	if err != nil {
		return c.usagef("toktape agent --table: %v", err)
	}
	if format.isJSON() {
		return c.writeObject(format, tab)
	}
	if _, err := io.WriteString(c.stdout, tab.Text()); err != nil {
		return c.outputLost(err, "")
	}
	return exitOK
}

// writeObject prints one JSON object, indented for json and on one line for
// jsonl.
func (c *cli) writeObject(format outputFormat, v any) int {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if format == outputJSON {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return c.usagef("toktape agent: %v", err)
	}
	if _, err := c.stdout.Write(buf.Bytes()); err != nil {
		return c.outputLost(err, "")
	}
	return exitOK
}
