package agent

import (
	"context"

	"github.com/midagedev/toktape/internal/tape"
)

// RunOptions is a suite run: which tasks, how many trials of each, and which
// fixture seed generates them.
type RunOptions struct {
	Tasks  []*Task
	Trials int
	// FixtureSeed generates every trial's fixture: the trials of a task are
	// the same task asked again, so what differs between them is the
	// model's sampling (the request seed), not the names in the files.
	FixtureSeed uint64
	// Progress is called after every episode.
	Progress func(tape.EvalRecord)
}

// Run runs the episodes trial by trial (every task's trial 0 before any
// trial 1, so a first-trial figure exists early and a stopped run still has
// one). A cancelled ctx returns the records so far and ctx's error.
func (c *Config) Run(ctx context.Context, o RunOptions) ([]tape.EvalRecord, error) {
	if o.Trials < 1 {
		o.Trials = 1
	}
	var recs []tape.EvalRecord
	for trial := 0; trial < o.Trials; trial++ {
		for _, t := range o.Tasks {
			if err := ctx.Err(); err != nil {
				return recs, err
			}
			inst, err := t.Instantiate(o.FixtureSeed)
			if err != nil {
				return recs, err
			}
			rec := c.RunEpisode(ctx, inst, trial, len(recs))
			recs = append(recs, rec)
			if o.Progress != nil {
				o.Progress(rec)
			}
		}
	}
	return recs, nil
}
