package agent

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// TestRunStoppedMidEpisodeKeepsTheFinishedOnes (evalsig, 2026-12-06): a run
// whose context ends while an episode is in its request returns the episodes
// that finished, and not the one cut off. Before, that episode stayed in the
// records as an "env" outcome with an "interrupted" error, which reads in the
// tape as the sandbox or the server failing, and a run could not tell its
// finished episodes from its stopped one.
func TestRunStoppedMidEpisodeKeepsTheFinishedOnes(t *testing.T) {
	first, second := instance(t, "tool-io-1"), instance(t, "tool-io-2")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := errors.New("the signal")
	// episode 1 passes on the reference steps; episode 2's first request ends
	// the run's context, and the server answers it a moment later
	replies := steps(first)
	replies = append(replies, func(w http.ResponseWriter) {
		cancel(cause)
		time.Sleep(200 * time.Millisecond)
	})
	f := newFake(t, replies...)
	cfg := toolCfg(t, f)

	var tasks []*Task
	all, err := Tasks()
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range all {
		if tk.ID == first.Task.ID || tk.ID == second.Task.ID {
			tasks = append(tasks, tk)
		}
	}
	if len(tasks) != 2 {
		t.Fatalf("%d of the two tasks found", len(tasks))
	}
	res, err := cfg.RunBudgeted(ctx, RunOptions{Tasks: tasks, Trials: 2})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want the context's", err)
	}
	if len(res.Records) != 1 || res.Records[0].Outcome != tape.OutcomePass || res.Records[0].ItemID != first.Task.ID {
		var got []string
		for _, r := range res.Records {
			got = append(got, r.ItemID+" "+r.Outcome+" "+r.Error)
		}
		t.Fatalf("%d records %q, want the one finished episode, passed", len(res.Records), got)
	}
	// the cut-off episode and the two after it were not run
	if len(res.Skipped) != 3 || res.BudgetHit {
		t.Errorf("skipped %v, budget hit %v, want 3 skipped and no budget", res.Skipped, res.BudgetHit)
	}
}
