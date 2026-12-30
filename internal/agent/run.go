package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// interruptedPrefix opens the Error of an episode the run's context cut off
// (a signal): it is no result, so a run drops it and counts it as not run.
const interruptedPrefix = "interrupted: "

// RunOptions is a suite run: which tasks, how many trials of each, and which
// fixture seed generates them.
type RunOptions struct {
	Tasks  []*Task
	Trials int
	// FixtureSeed generates every trial's fixture: the trials of a task are
	// the same task asked again, so what differs between them is the
	// model's sampling (the request seed), not the names in the files.
	FixtureSeed uint64
	// Budget is the run's wall budget: no episode starts once it is spent.
	// An episode in flight runs to its own wall cap (so a run may end up to
	// one cap past the budget). 0 means no budget.
	Budget time.Duration
	// MaxConsecutiveEnv ends the run after that many episodes in a row ended
	// for an env reason (a server that went away, a sandbox that stopped
	// working): the episodes after them would only say the same. 0 is no limit.
	MaxConsecutiveEnv int
	// Progress is called after every episode.
	Progress func(tape.EvalRecord)
}

// Skip is an episode a run did not start.
type Skip struct {
	TaskID, Family string
	Trial          int
}

// RunResult is a run's records and what it left out.
type RunResult struct {
	Records []tape.EvalRecord
	// Skipped are the episodes never started, in run order; BudgetHit is
	// true when the budget (and not an interrupt) is why.
	Skipped   []Skip
	BudgetHit bool
	// Unusable says why the run gave up on its own (MaxConsecutiveEnv); "" on
	// a run that did not.
	Unusable string
	Elapsed  time.Duration
}

// SkippedByFamily counts the skipped episodes by family.
func (r *RunResult) SkippedByFamily() map[string]int {
	m := map[string]int{}
	for _, s := range r.Skipped {
		m[s.Family]++
	}
	return m
}

// Run runs the episodes trial by trial (every task's trial 0 before any
// trial 1, so a first-trial figure exists early and a stopped run still has
// one). A cancelled ctx returns the records so far and ctx's error.
func (c *Config) Run(ctx context.Context, o RunOptions) ([]tape.EvalRecord, error) {
	res, err := c.RunBudgeted(ctx, o)
	return res.Records, err
}

// RunBudgeted is Run that also reports the episodes it left out, whether the
// budget or an interrupt stopped it. Reaching the budget is not an error.
func (c *Config) RunBudgeted(ctx context.Context, o RunOptions) (*RunResult, error) {
	if o.Trials < 1 {
		o.Trials = 1
	}
	res := &RunResult{}
	started := time.Now()
	defer func() { res.Elapsed = time.Since(started) }()
	type item struct {
		t     *Task
		trial int
	}
	var queue []item
	for trial := 0; trial < o.Trials; trial++ {
		for _, t := range o.Tasks {
			queue = append(queue, item{t, trial})
		}
	}
	skipFrom := func(i int) {
		for _, it := range queue[i:] {
			res.Skipped = append(res.Skipped, Skip{TaskID: it.t.ID, Family: it.t.Family, Trial: it.trial})
		}
	}
	envRow := 0 // env episodes in a row, the last one included
	for i, it := range queue {
		if err := ctx.Err(); err != nil {
			skipFrom(i)
			return res, err
		}
		if o.Budget > 0 && time.Since(started) >= o.Budget {
			res.BudgetHit = true
			skipFrom(i)
			return res, nil
		}
		inst, err := it.t.Instantiate(o.FixtureSeed)
		if err != nil {
			skipFrom(i)
			return res, err
		}
		rec := c.RunEpisode(ctx, inst, it.trial, len(res.Records))
		if err := ctx.Err(); err != nil && rec.Outcome == tape.OutcomeEnv && strings.HasPrefix(rec.Error, interruptedPrefix) {
			// The interrupt cut this episode off in the middle. Kept, it would
			// read in the tape as the sandbox or the server failing, and the
			// run would hold one episode that never finished (evalsig,
			// 2026-12-06). It is left out like the episodes after it.
			skipFrom(i)
			return res, err
		}
		res.Records = append(res.Records, rec)
		if o.Progress != nil {
			o.Progress(rec)
		}
		if rec.Outcome != tape.OutcomeEnv {
			envRow = 0
			continue
		}
		if envRow++; o.MaxConsecutiveEnv > 0 && envRow >= o.MaxConsecutiveEnv {
			res.Unusable = fmt.Sprintf("%d env failures in a row, the server or the sandbox is unusable (last: %s)", envRow, clip(rec.Error, 200))
			skipFrom(i + 1)
			return res, nil
		}
	}
	return res, nil
}
