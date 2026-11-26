package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// Meta is what a report names besides the episodes.
type Meta struct {
	Model, Server string
	// Thinking is the mode the run asked for (Thinking.Name()); Requested is
	// set when the user's word differs from it ("max").
	Thinking, Requested string
	MaxTokens, Trials   int
	Temperature         float64
	Seed                int
	Sandbox             string
	// Skipped counts the episodes not run, by family; BudgetHit says the
	// run's wall budget is why.
	Skipped   map[string]int
	BudgetHit bool
	Budget    time.Duration
	Elapsed   time.Duration
	// Moved is how many outcomes ReclassifyCap changed when a tape was
	// reprinted (0 on a live run).
	Moved int
	// Legacy is a note about a tape that predates a record this report reads.
	Legacy string
}

// RowName is the name a result prints under: model [server] / thinking mode
// (thinking standard 2).
func (m Meta) RowName() string {
	name := m.Model
	if name == "" {
		name = "?"
	}
	if m.Server != "" {
		name += " [" + m.Server + "]"
	}
	th := m.Thinking
	if th == "" {
		th = "?"
	}
	if m.Requested != "" && m.Requested != th {
		th += " (asked " + m.Requested + ")"
	}
	return name + " / thinking " + th
}

// ModelOf reads the model name from the first request of a record set.
func ModelOf(recs []tape.EvalRecord) string {
	for _, r := range recs {
		for _, t := range r.Turns {
			var b struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(t.Request, &b) == nil && b.Model != "" {
				return b.Model
			}
		}
	}
	return ""
}

// ObservedLine is the one line that says what the replies showed of
// reasoning: requested is not observed (thinking standard 4).
func ObservedLine(o Observed, thinking string) string {
	var sb strings.Builder
	if o.Turns == 0 {
		return "reasoning: no turns ran"
	}
	if thinking == tape.ThinkingOff {
		if o.ReasoningTurns > 0 {
			fmt.Fprintf(&sb, "off requested, reasoning seen on %d of %d turns", o.ReasoningTurns, o.Turns)
		} else {
			fmt.Fprintf(&sb, "off requested, no reasoning seen on %d turns", o.Turns)
		}
	} else {
		fmt.Fprintf(&sb, "reasoning seen on %d of %d turns", o.ReasoningTurns, o.Turns)
	}
	if share, ok := o.ReasoningShare(); ok {
		fmt.Fprintf(&sb, ", %.0f %% of output tokens (usage reported on %d turns)", 100*share, o.KnownTurns)
	} else {
		sb.WriteString(", n/a of output tokens (the server reported no reasoning count)")
	}
	return sb.String()
}

func pct(k, n int) string {
	if n == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.0f %%", 100*float64(k)/float64(n))
}

func fmtMedian(m map[string]float64, key string, scale float64, unit string) string {
	v, ok := m[key]
	if !ok {
		return "-"
	}
	return fmt.Sprintf("%.0f%s", v/scale, unit)
}

// WriteReport prints a run's plain-text summary: the row name, the observed
// reasoning, the headline (upper-rung completion) beside the floor's health
// line and the partial-credit mean, completion per rung and family, the cost
// beside the score, repeats, and what the budget left out.
func WriteReport(w io.Writer, recs []tape.EvalRecord, rows []tape.EvalSuiteSummary, meta Meta) {
	table := RungTable()
	fmt.Fprintf(w, "%s\n", meta.RowName())
	tempNote := ""
	if meta.Trials > 1 {
		tempNote = "; trials differ by request seed, and at temperature 0 a server may still return the same reply"
	}
	fmt.Fprintf(w, "card: max_tokens %d (reasoning plus answer), temperature %g, seed %d, trials %d, sandbox %s%s\n",
		meta.MaxTokens, meta.Temperature, meta.Seed, meta.Trials, orQ(meta.Sandbox), tempNote)
	if meta.Legacy != "" {
		fmt.Fprintf(w, "note: %s\n", meta.Legacy)
	}
	obs := Observe(recs)
	fmt.Fprintf(w, "%s\n", ObservedLine(obs, meta.Thinking))
	fmt.Fprintf(w, "cap-hit turns %d, no-answer turns %d (episodes ending on one: %d): in N and not correct, counted apart, not wrong answers\n",
		obs.CapHitTurns, obs.NoAnswerTurns, obs.NoAnswerEpisodes)

	var all, upper, floor *tape.EvalSuiteSummary
	for i := range rows {
		r := &rows[i]
		switch {
		case r.Family == "" && r.Variant == "":
			all = r
		case r.Variant == VariantUpper:
			upper = r
		case r.Variant == VariantFloor:
			floor = r
		}
	}
	fmt.Fprintln(w)
	if upper != nil {
		fmt.Fprintf(w, "HEADLINE  upper rungs (2-4) completion %d/%d = %s (first-trial 95 %% interval %.0f-%.0f %%)",
			upper.Correct, upper.N, pct(upper.Correct, upper.N), 100*upper.WilsonLo, 100*upper.WilsonHi)
		if f, ok := upper.Metrics["checks_fraction"]; ok {
			fmt.Fprintf(w, " | partial credit (hidden checks passed, mean over the %.0f episodes whose checker has %d or more) %.0f %%, recorded, not the score",
				upper.Metrics["checks_fraction_n"], ManyChecks, 100*f)
		}
		fmt.Fprintln(w)
	} else {
		fmt.Fprintln(w, "HEADLINE  upper rungs (2-4): no episode of them ran")
	}
	if floor != nil {
		fa := floor.Agent
		fmt.Fprintf(w, "FLOOR     tool-call health, rungs 0-1: %d/%d = %s | calls %s | call-as-text turns %d | format outcomes %d\n",
			floor.Correct, floor.N, pct(floor.Correct, floor.N), counts(fa.Calls), fa.CallAsText, fa.Outcomes[tape.OutcomeFormat])
	} else {
		fmt.Fprintln(w, "FLOOR     tool-call health, rungs 0-1: no episode of them ran")
	}
	if all != nil {
		fmt.Fprintf(w, "ALL       %d/%d completion (first-trial 95 %% interval %.0f-%.0f %%), env errors %d\n",
			all.Correct, all.N, 100*all.WilsonLo, 100*all.WilsonHi, all.Errors)
	}

	// Per rung.
	type tally struct{ n, ok int }
	byRung := map[int]*tally{}
	for _, r := range recs {
		if r.Outcome == tape.OutcomeEnv || r.Error != "" {
			continue
		}
		rung, known := RungOf(r, table)
		if !known {
			rung = -1
		}
		if byRung[rung] == nil {
			byRung[rung] = &tally{}
		}
		byRung[rung].n++
		if r.Scores[""] {
			byRung[rung].ok++
		}
	}
	var rungs []int
	for k := range byRung {
		rungs = append(rungs, k)
	}
	sort.Ints(rungs)
	var parts []string
	for _, k := range rungs {
		label := fmt.Sprintf("rung %d", k)
		if k < 0 {
			label = "rung ?"
		}
		parts = append(parts, fmt.Sprintf("%s %d/%d", label, byRung[k].ok, byRung[k].n))
	}
	fmt.Fprintf(w, "per rung  %s\n", strings.Join(parts, " | "))

	// Families.
	for _, r := range rows {
		if r.Family == "" {
			continue
		}
		a := r.Agent
		fmt.Fprintf(w, "  %-12s %d/%d | outcomes %s | calls %s | median turns %.1f wall %s (passing)\n", r.Family, r.Correct, r.N,
			counts(a.Outcomes), counts(a.Calls), a.MedianTurns, a.MedianWall.Round(time.Second))
	}
	if all != nil {
		a := all.Agent
		fmt.Fprintf(w, "outcomes  %s | calls %s | call-as-text turns %d\n", counts(a.Outcomes), counts(a.Calls), a.CallAsText)
		fmt.Fprintf(w, "tokens    prompt %d (cached %d) output %d\n", a.PromptTokens, a.CachedTokens, a.OutputTokens)
		m := all.Metrics
		fmt.Fprintf(w, "cost      per episode, passing / failing: median output tokens %s / %s, median wall %s / %s\n",
			fmtMedian(m, "median_out_tokens_pass", 1, ""), fmtMedian(m, "median_out_tokens_fail", 1, ""),
			fmtMedian(m, "median_wall_s_pass", 1, " s"), fmtMedian(m, "median_wall_s_fail", 1, " s"))
		fmt.Fprintf(w, "          time to first answer text: n/a (the loop does not stream)\n")
	}

	// Repeats.
	if meta.Trials > 1 && all != nil {
		type tt struct{ ran, ok int }
		per := map[string]*tt{}
		var ids []string
		for _, r := range recs {
			if r.Outcome == tape.OutcomeEnv || r.Error != "" {
				continue
			}
			if per[r.ItemID] == nil {
				per[r.ItemID] = &tt{}
				ids = append(ids, r.ItemID)
			}
			per[r.ItemID].ran++
			if r.Scores[""] {
				per[r.ItemID].ok++
			}
		}
		var cells []string
		for _, id := range ids {
			cells = append(cells, fmt.Sprintf("%s %d/%d", id, per[id].ok, per[id].ran))
		}
		fmt.Fprintf(w, "per task  pass fraction over trials: %s\n", strings.Join(cells, ", "))
		fmt.Fprintf(w, "pass-all  %d of %d tasks that ran all %d trials (first-trial Wilson interval above)\n",
			all.Agent.PassAll, all.Agent.TasksAll, meta.Trials)
	}

	if meta.Moved > 0 || meta.Legacy != "" {
		fmt.Fprintf(w, "reclassified: %d outcomes moved by the cap rule (a turn that ends on length with no executed call is budget, not no-done or format)\n", meta.Moved)
	}
	if len(meta.Skipped) > 0 {
		var fams []string
		n := 0
		for f, c := range meta.Skipped {
			fams = append(fams, f)
			n += c
		}
		sort.Slice(fams, func(i, j int) bool { return familyOrder[fams[i]] < familyOrder[fams[j]] })
		var cells []string
		for _, f := range fams {
			cells = append(cells, fmt.Sprintf("%s %d", f, meta.Skipped[f]))
		}
		why := "the run stopped"
		if meta.BudgetHit {
			why = fmt.Sprintf("the %s budget was reached", meta.Budget.Round(time.Second))
		}
		fmt.Fprintf(w, "NOT RUN   %d episodes (%s): %s. Scores above are over N=%d episodes, fewer than the set names.\n",
			n, why, strings.Join(cells, ", "), allN(all))
	}
	if meta.Elapsed > 0 {
		fmt.Fprintf(w, "wall      %s\n", meta.Elapsed.Round(time.Second))
	}
}

func allN(r *tape.EvalSuiteSummary) int {
	if r == nil {
		return 0
	}
	return r.N
}

func orQ(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

func counts(m map[string]int) string {
	var parts []string
	for _, k := range []string{"pass", "format", "budget", "wrong", "no-done", "env", "malformed", CallLabelCut, "schema", "refused", "executed"} {
		if v, ok := m[k]; ok {
			parts = append(parts, fmt.Sprintf("%s=%d", k, v))
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}

// SummaryFromTape reprints what a tape holds: it applies the cap rule to the
// episodes (counting the outcomes it moves), summarises them again and
// returns the pieces WriteReport needs.
func SummaryFromTape(tp *tape.Tape, wilson WilsonFunc) (recs []tape.EvalRecord, rows []tape.EvalSuiteSummary, meta Meta) {
	recs = append(recs, tp.Evals...)
	for i := range recs {
		if recs[i].Suite != "agent" {
			continue
		}
		if now := ReclassifyCap(recs[i]); now != recs[i].Outcome {
			recs[i].Outcome = now
			meta.Moved++
		}
	}
	var agentRecs []tape.EvalRecord
	for _, r := range recs {
		if r.Suite == "agent" {
			agentRecs = append(agentRecs, r)
		}
	}
	recs = agentRecs
	trials := 1
	for _, r := range recs {
		trials = max(trials, r.Trial+1)
	}
	meta.Trials = trials
	meta.Model = ModelOf(recs)
	meta.Server = tp.Summary.Server.URL
	pins := Pins{ToolMode: "native", Trials: trials, PromptSHA: PromptSHA(), Revision: "", SHA: ""}
	if ev := tp.Summary.Eval; ev != nil {
		meta.Temperature, meta.Seed, meta.Sandbox, meta.MaxTokens = ev.Temperature, ev.Seed, ev.Sandbox, ev.MaxTokens
		meta.Thinking = ev.Thinking
		for _, s := range ev.Suites {
			if s.Agent != nil {
				pins.Revision, pins.SHA, pins.MaxTurns = s.DataRevision, s.DataSHA256, s.Agent.MaxTurns
				break
			}
		}
	}
	switch meta.Thinking {
	case "", "server default":
		meta.Thinking = tape.ThinkingDefault
		meta.Legacy = "this tape predates the thinking record: it was run with no switch (default mode); reasoning is read from the turns"
	}
	if meta.MaxTokens == 0 {
		for _, r := range recs {
			for _, t := range r.Turns {
				var b struct {
					MaxTokens int `json:"max_tokens"`
				}
				if json.Unmarshal(t.Request, &b) == nil && b.MaxTokens > 0 {
					meta.MaxTokens = b.MaxTokens
				}
			}
			if meta.MaxTokens > 0 {
				break
			}
		}
	}
	rows = Summarize(recs, pins, wilson)
	return recs, rows, meta
}
