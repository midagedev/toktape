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

// ManyChecks is how many hidden checks a task needs for its checks_passed over
// checks_total to count as partial credit: a task whose checker has a few
// pass/fail modules (a visible test file and a hidden one) would otherwise
// read as half done.
const ManyChecks = 10

// Variants of the two rung-group rows of a summary: the headline (the upper
// rungs) and the tool-call health line (the floor).
const (
	VariantUpper = "rungs 2-4"
	VariantFloor = "rungs 0-1"
)

// Metric names of a summary row that a card reads: the medians over every
// episode that ran (AgentSuiteSummary.MedianTurns is over the passing ones),
// the episodes the run set out to do, which a stopped run has fewer of, and the
// turns that got a reply (EvalSummary counts reasoning and cap hits over them),
// and the per-request wall limit the run had (absent for none).
const (
	MetricMedianTurns = "median_turns"
	MetricMedianCalls = "median_calls"
	MetricPlanned     = "episodes_planned"
	MetricTurns       = "turns_answered"
	MetricRequestCap  = "request_timeout_s"
)

// RungTable maps a task id to its rung, from the task set. A record's own
// Metrics["rung"] wins when it has one; this table serves a tape written
// before the rung existed.
func RungTable() map[string]int {
	tasks, err := Tasks()
	if err != nil {
		return nil
	}
	m := map[string]int{}
	for _, t := range tasks {
		m[t.ID] = t.Rung
	}
	return m
}

// ChecksTable maps a task id to its declared hidden-check count (only tasks
// that declare one).
func ChecksTable() map[string]int {
	tasks, err := Tasks()
	if err != nil {
		return nil
	}
	m := map[string]int{}
	for _, t := range tasks {
		if t.Checks > 0 {
			m[t.ID] = t.Checks
		}
	}
	return m
}

// RungOf is a record's rung; ok is false when neither the record nor the
// table knows it.
func RungOf(r tape.EvalRecord, table map[string]int) (int, bool) {
	if v, ok := r.Metrics["rung"]; ok {
		return int(v), true
	}
	v, ok := table[r.ItemID]
	return v, ok
}

// Summarize reads the episodes of a run into the suite's summary row, the two
// rung-group rows (the upper rungs, then the floor, when the rungs are known)
// and one row per family in ladder order.
//
// N is the episodes that ran (an env episode is not in N and counts in
// Errors); Correct is the passes among them. WilsonLo and WilsonHi are the
// interval of the first trials only (the trials of one task are not
// independent): their counts are the metrics first_trial_correct and
// first_trial_n of the row.
func Summarize(recs []tape.EvalRecord, pins Pins, wilson WilsonFunc) []tape.EvalSuiteSummary {
	rows := []tape.EvalSuiteSummary{summarizeRows(recs, "", pins, wilson)}
	table := RungTable()
	for _, g := range []struct {
		variant string
		in      func(int) bool
	}{{VariantUpper, func(r int) bool { return r >= UpperRung }}, {VariantFloor, func(r int) bool { return r < UpperRung }}} {
		var sub []tape.EvalRecord
		for _, r := range recs {
			if rung, ok := RungOf(r, table); ok && g.in(rung) {
				sub = append(sub, r)
			}
		}
		if len(sub) > 0 {
			row := summarizeRows(sub, "", pins, wilson)
			row.Variant = g.variant
			rows = append(rows, row)
		}
	}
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
	checksTable := ChecksTable()
	type taskTally struct{ ran, passed int }
	tasks := map[string]*taskTally{}
	var passTurns []float64
	var passWall []time.Duration
	sums := map[string]float64{}
	counts := map[string]int{}
	first, firstOK := 0, 0
	var turnsAll, callsAll []float64
	var outPass, outFail []float64
	var wallPass, wallFail []float64
	var fracSum float64
	fracN := 0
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
		out, calls := 0, 0
		for _, t := range r.Turns {
			out += t.CompletionTokens
			calls += len(t.Calls)
		}
		turnsAll = append(turnsAll, float64(len(r.Turns)))
		callsAll = append(callsAll, float64(calls))
		if ok {
			row.Correct++
			tasks[r.ItemID].passed++
			passTurns = append(passTurns, float64(len(r.Turns)))
			passWall = append(passWall, r.Elapsed)
			outPass = append(outPass, float64(out))
			wallPass = append(wallPass, r.Elapsed.Seconds())
		} else {
			outFail = append(outFail, float64(out))
			wallFail = append(wallFail, r.Elapsed.Seconds())
		}
		passed, tot := r.Metrics["checks_passed"], r.Metrics["checks_total"]
		if d := float64(checksTable[r.ItemID]); d > 0 { // a record that has no count (an early exit, an old tape) still has the task's
			if tot != d {
				passed = 0
			}
			tot = d
		}
		if tot >= ManyChecks {
			fracSum += passed / tot
			fracN++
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
			for i := range t.Calls {
				ag.Calls[CallLabel(t, i)]++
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
		if k == "rung" {
			continue // a label, not a measure
		}
		row.Metrics[k] = s / float64(counts[k])
	}
	if fracN > 0 {
		row.Metrics["checks_fraction"] = fracSum / float64(fracN) // partial credit: recorded, never the score
		row.Metrics["checks_fraction_n"] = float64(fracN)
	}
	for k, v := range map[string][]float64{"median_out_tokens_pass": outPass, "median_out_tokens_fail": outFail,
		"median_wall_s_pass": wallPass, "median_wall_s_fail": wallFail,
		MetricMedianTurns: turnsAll, MetricMedianCalls: callsAll} {
		if len(v) > 0 {
			row.Metrics[k] = medianFloat(v)
		}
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

// CallLabelCut is the label of a call whose arguments the token cap cut: the
// tape keeps the schema's "malformed" for it, and the summary counts it apart
// so a cap hit is not read as the model writing bad JSON.
const CallLabelCut = "cut"

// CallLabel is the validity a summary counts call i of a turn under: the
// tape's, except that the last call of a turn that ended on the cap, when it
// is malformed, is a cut call.
func CallLabel(t tape.AgentTurn, i int) string {
	v := t.Calls[i].Validity
	if v == tape.CallMalformed && t.FinishReason == "length" && i == len(t.Calls)-1 {
		return CallLabelCut
	}
	return v
}

// Observed is what a run's replies showed of reasoning and the cap, counted
// over turns (an agent episode is many requests; the thinking standard's
// "items" are its turns here). Requested is not observed: these figures are
// read from the replies whatever mode the run asked for.
type Observed struct {
	Turns          int
	ReasoningTurns int // turns that carried reasoning
	KnownTurns     int // turns whose usage reported a reasoning count
	// ReasoningTokens and KnownOutputTokens are sums over the KnownTurns.
	ReasoningTokens, KnownOutputTokens int
	CapHitTurns                        int // turns that ended on finish_reason length
	NoAnswerTurns                      int // turns with reasoning (or a cap) and no call and no answer text
	NoAnswerEpisodes                   int // episodes whose last turn was one
}

// Observe reads the observed-reasoning figures of the episodes that ran.
func Observe(recs []tape.EvalRecord) Observed {
	var o Observed
	for _, r := range recs {
		if r.Outcome == tape.OutcomeEnv || r.Error != "" {
			continue
		}
		for _, t := range r.Turns {
			if t.Error != "" {
				continue
			}
			o.Turns++
			if HasReasoning(t) {
				o.ReasoningTurns++
			}
			if t.ReasoningKnown {
				o.KnownTurns++
				o.ReasoningTokens += t.ReasoningTokens
				o.KnownOutputTokens += t.CompletionTokens
			}
			if t.FinishReason == "length" {
				o.CapHitTurns++
			}
			if NoAnswerTurn(t) {
				o.NoAnswerTurns++
			}
		}
		// Read from the last turn, not from the record's flag, so a tape of
		// stage 1 (which has none) reads the same.
		if n := len(r.Turns); n > 0 && NoAnswerTurn(r.Turns[n-1]) {
			o.NoAnswerEpisodes++
		}
	}
	return o
}

// ReasoningShare is the reasoning tokens over the output tokens of the turns
// that reported them; ok is false when none did (it prints as n/a, never 0).
func (o Observed) ReasoningShare() (share float64, ok bool) {
	if o.KnownTurns == 0 || o.KnownOutputTokens == 0 {
		return 0, false
	}
	return float64(o.ReasoningTokens) / float64(o.KnownOutputTokens), true
}
