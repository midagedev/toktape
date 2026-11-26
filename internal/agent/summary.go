package agent

import (
	"sort"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// WilsonFunc is the 95 % Wilson interval of k in n (internal/eval's Wilson).
// It is a parameter because this package does not import eval.
type WilsonFunc func(k, n int) (lo, hi float64)

// Pins are what every episode of a run was held to; the suite summary records
// them.
type Pins struct {
	ToolMode string // "native"
	MaxTurns int    // the override, or the largest of the tasks' own caps
	Trials   int    // per task, as asked
	// PromptSHA is PromptSHA(); Revision and SHA identify the task set.
	PromptSHA, Revision, SHA string
}

// Summarize reads the episodes of a run into the suite's summary row followed
// by one row per family in ladder order.
//
// N is the episodes that ran (an env episode is not in N and counts in
// Errors); Correct is the passes among them. WilsonLo and WilsonHi are the
// interval of the first trials only (the trials of one task are not
// independent): their counts are the metrics first_trial_correct and
// first_trial_n of the row.
func Summarize(recs []tape.EvalRecord, pins Pins, wilson WilsonFunc) []tape.EvalSuiteSummary {
	rows := []tape.EvalSuiteSummary{summarizeRows(recs, "", pins, wilson)}
	var fams []string
	seen := map[string]bool{}
	for _, r := range recs {
		if r.Family != "" && !seen[r.Family] {
			seen[r.Family] = true
			fams = append(fams, r.Family)
		}
	}
	sort.Slice(fams, func(i, j int) bool { return familyOrder[fams[i]] < familyOrder[fams[j]] })
	for _, f := range fams {
		var sub []tape.EvalRecord
		for _, r := range recs {
			if r.Family == f {
				sub = append(sub, r)
			}
		}
		rows = append(rows, summarizeRows(sub, f, pins, wilson))
	}
	return rows
}

func summarizeRows(recs []tape.EvalRecord, family string, pins Pins, wilson WilsonFunc) tape.EvalSuiteSummary {
	row := tape.EvalSuiteSummary{Suite: "agent", Family: family, DataRevision: pins.Revision, DataSHA256: pins.SHA}
	ag := &tape.AgentSuiteSummary{
		ToolMode: pins.ToolMode, MaxTurns: pins.MaxTurns, Trials: pins.Trials, PromptSHA: pins.PromptSHA,
		Outcomes: map[string]int{}, Calls: map[string]int{},
	}
	row.Agent = ag
	type taskTally struct{ ran, passed int }
	tasks := map[string]*taskTally{}
	var passTurns []float64
	var passWall []time.Duration
	sums := map[string]float64{}
	counts := map[string]int{}
	first, firstOK := 0, 0
	for _, r := range recs {
		if tasks[r.ItemID] == nil {
			tasks[r.ItemID] = &taskTally{}
		}
		if r.Outcome == tape.OutcomeEnv || r.Error != "" {
			row.Errors++
			continue
		}
		ok := r.Scores[""]
		row.N++
		tasks[r.ItemID].ran++
		if ok {
			row.Correct++
			tasks[r.ItemID].passed++
			passTurns = append(passTurns, float64(len(r.Turns)))
			passWall = append(passWall, r.Elapsed)
		}
		if r.Trial == 0 {
			first++
			if ok {
				firstOK++
			}
		}
		ag.Outcomes[r.Outcome]++
		if r.Outcome == tape.OutcomeFormat {
			row.ParseFail++
		}
		for _, t := range r.Turns {
			if t.CallAsText {
				ag.CallAsText++
			}
			ag.PromptTokens += t.PromptTokens
			ag.CachedTokens += t.CachedTokens
			ag.OutputTokens += t.CompletionTokens
			for _, c := range t.Calls {
				ag.Calls[c.Validity]++
			}
		}
		for k, v := range r.Metrics {
			sums[k] += v
			counts[k]++
		}
	}
	ag.Tasks = len(tasks)
	for _, t := range tasks {
		if t.ran == pins.Trials && pins.Trials > 0 {
			ag.TasksAll++
			if t.passed == t.ran {
				ag.PassAll++
			}
		}
	}
	ag.MedianTurns = medianFloat(passTurns)
	sort.Slice(passWall, func(i, j int) bool { return passWall[i] < passWall[j] })
	if n := len(passWall); n > 0 {
		if n%2 == 1 {
			ag.MedianWall = passWall[n/2]
		} else {
			ag.MedianWall = (passWall[n/2-1] + passWall[n/2]) / 2
		}
	}
	row.WilsonLo, row.WilsonHi = wilson(firstOK, first)
	row.Metrics = map[string]float64{"first_trial_n": float64(first), "first_trial_correct": float64(firstOK)}
	if row.N > 0 {
		row.Metrics["completion_rate"] = float64(row.Correct) / float64(row.N)
	}
	for k, s := range sums {
		row.Metrics[k] = s / float64(counts[k])
	}
	return row
}

func medianFloat(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	sort.Float64s(v)
	if len(v)%2 == 1 {
		return v[len(v)/2]
	}
	return (v[len(v)/2-1] + v[len(v)/2]) / 2
}
