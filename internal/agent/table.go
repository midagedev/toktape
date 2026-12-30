package agent

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/midagedev/toktape/internal/tape"
)

// McNemarFunc is the two-sided exact McNemar p-value of b tasks only one side
// solved and c only the other did (internal/eval's McNemarExact).
type McNemarFunc func(b, c int) float64

// NamedTape is a tape under the name a table and its refusals call it by.
type NamedTape struct {
	Name string
	Tape *tape.Tape
}

// TableRow is one tape of a comparison, over the tasks every tape decided.
type TableRow struct {
	Name     string  `json:"name"`
	Solved   int     `json:"solved"`
	N        int     `json:"n"`
	WilsonLo float64 `json:"wilson_lo"`
	WilsonHi float64 `json:"wilson_hi"`
	// The rest is against the baseline and absent on its own row. Diff is in
	// percentage points, this tape less the baseline.
	Diff         *float64 `json:"diff_points,omitempty"`
	OnlyBaseline []string `json:"only_baseline,omitempty"`
	OnlyThis     []string `json:"only_this,omitempty"`
	P            *float64 `json:"mcnemar_p,omitempty"`
}

// Table is `toktape agent --table`: the first row is the baseline.
type Table struct {
	Rule     string     `json:"rule"`
	Thinking string     `json:"thinking"`
	Seed     int        `json:"seed"`
	Rows     []TableRow `json:"rows"`
	// LeftOut are the tasks some tape has no verdict on (not run, or env
	// failures only); they are in no row's n.
	LeftOut []string `json:"left_out,omitempty"`
	Notes   []string `json:"notes,omitempty"`
}

// TableRule is the sentence a table states its unit with.
const TableRule = "a task counts as solved when the majority of its trials passed, more than half; trials the server or the sandbox failed are left out, and a tie is not solved"

// TableMismatchError is a tape that cannot stand beside the baseline.
type TableMismatchError struct{ Name, Baseline, Why string }

func (e *TableMismatchError) Error() string {
	return fmt.Sprintf("%s does not compare with the baseline %s: %s", e.Name, e.Baseline, e.Why)
}

// verdict is one task of a tape: its trials that ran and the passes among them.
type verdict struct{ ran, passed int }

func (v verdict) solved() bool { return 2*v.passed > v.ran }

// side is one tape as the table reads it.
type side struct {
	name    string
	eval    *tape.EvalSummary
	row     tape.EvalSuiteSummary // the suite's own row
	tasks   map[string]verdict    // every task with a record, decided or not
	prompts map[string]string     // the instruction each task's first request held
	partial bool                  // the tape says it ran fewer episodes than planned
}

func readSide(t NamedTape) (*side, error) {
	s := &side{name: t.Name, eval: t.Tape.Summary.Eval, tasks: map[string]verdict{}, prompts: map[string]string{}}
	found := false
	if s.eval != nil {
		for _, r := range s.eval.Suites {
			if r.Suite == SuiteName && r.Family == "" && r.Variant == "" && r.Agent != nil {
				s.row, found = r, true
			}
		}
	}
	records := 0
	for _, r := range t.Tape.Evals {
		if r.Suite != SuiteName {
			continue
		}
		records++
		v := s.tasks[r.ItemID]
		if r.Outcome != tape.OutcomeEnv && r.Error == "" {
			v.ran++
			if r.Scores[""] {
				v.passed++
			}
		}
		s.tasks[r.ItemID] = v
		if len(r.Turns) > 0 && s.prompts[r.ItemID] == "" {
			s.prompts[r.ItemID] = instruction(r.Turns[0].Request)
		}
	}
	if !found || records == 0 {
		return nil, fmt.Errorf("%s holds no agent episodes: --table takes tapes of `toktape agent`", t.Name)
	}
	s.partial = float64(records) < s.row.Metrics[MetricPlanned]
	return s, nil
}

// instruction is the task text of an episode's first request, "" when the
// request does not read.
func instruction(request []byte) string {
	var b struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(request, &b) != nil {
		return ""
	}
	for _, m := range b.Messages {
		if m.Role == "user" {
			return m.Content
		}
	}
	return ""
}

// mismatch is why s cannot stand beside base, "" when it can. The tapes must
// have been asked the same tasks, with the same files, in the same mode.
func (s *side) mismatch(base *side) string {
	a, b := base.row, s.row
	switch {
	case a.DataRevision != b.DataRevision || a.DataSHA256 != b.DataSHA256:
		why := fmt.Sprintf("the task sets differ (revision %s, sha256 %s; baseline revision %s, sha256 %s)",
			orQ(b.DataRevision), clip(orQ(b.DataSHA256), 12), orQ(a.DataRevision), clip(orQ(a.DataSHA256), 12))
		if only := missing(s.tasks, base.tasks); len(only) > 0 {
			why += "; only in this tape: " + strings.Join(only, ", ")
		}
		if only := missing(base.tasks, s.tasks); len(only) > 0 {
			why += "; only in the baseline: " + strings.Join(only, ", ")
		}
		return why
	case s.eval.Seed != base.eval.Seed:
		return fmt.Sprintf("the seeds differ (%d, baseline %d), so the tasks' files and the requests do", s.eval.Seed, base.eval.Seed)
	case s.eval.Thinking != base.eval.Thinking:
		return fmt.Sprintf("the thinking modes differ (%s, baseline %s)", orQ(s.eval.Thinking), orQ(base.eval.Thinking))
	case s.eval.Temperature != base.eval.Temperature:
		return fmt.Sprintf("the temperatures differ (%g, baseline %g)", s.eval.Temperature, base.eval.Temperature)
	case a.Agent.PromptSHA != b.Agent.PromptSHA:
		return "the system prompt or the tool schema differs: the tapes are from different versions of the suite"
	case a.Agent.MaxTurns != b.Agent.MaxTurns:
		return fmt.Sprintf("the turn caps differ (%d, baseline %d)", b.Agent.MaxTurns, a.Agent.MaxTurns)
	}
	for _, id := range missing(s.prompts, nil) {
		if p := base.prompts[id]; p != "" && s.prompts[id] != "" && p != s.prompts[id] {
			return fmt.Sprintf("the task %s was generated with other files (the fixture seeds differ)", id)
		}
	}
	// A tape that stopped early lacks tasks of the set it was asked; any other
	// tape that lacks one was asked fewer.
	if only := missing(base.tasks, s.tasks); len(only) > 0 && !s.partial {
		return "it was not asked the tasks " + strings.Join(only, ", ")
	}
	if only := missing(s.tasks, base.tasks); len(only) > 0 && !base.partial {
		return "the baseline was not asked the tasks " + strings.Join(only, ", ")
	}
	return ""
}

// missing is the ids of have that want lacks, sorted; every id of have when
// want is nil.
func missing[V any](have, want map[string]V) []string {
	var out []string
	for id := range have {
		if _, ok := want[id]; !ok {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// Compare reads two or more agent tapes, the first the baseline, into a table.
// Every figure is over the tasks each of the tapes has a verdict on.
func Compare(tapes []NamedTape, wilson WilsonFunc, mcnemar McNemarFunc) (*Table, error) {
	if len(tapes) < 2 {
		return nil, fmt.Errorf("expected two agent tapes or more, the baseline first, got %d", len(tapes))
	}
	var sides []*side
	for _, t := range tapes {
		s, err := readSide(t)
		if err != nil {
			return nil, err
		}
		if len(sides) > 0 {
			if why := s.mismatch(sides[0]); why != "" {
				return nil, &TableMismatchError{Name: s.name, Baseline: sides[0].name, Why: why}
			}
		}
		sides = append(sides, s)
	}
	base := sides[0]

	union := map[string]verdict{}
	for _, s := range sides {
		for id := range s.tasks {
			union[id] = verdict{}
		}
	}
	tab := &Table{Rule: TableRule, Thinking: base.eval.Thinking, Seed: base.eval.Seed}
	var common []string
	for _, id := range missing(union, nil) {
		decided := true
		for _, s := range sides {
			decided = decided && s.tasks[id].ran > 0
		}
		if decided {
			common = append(common, id)
		} else {
			tab.LeftOut = append(tab.LeftOut, id)
		}
	}
	if len(common) == 0 {
		return nil, fmt.Errorf("no task has a verdict in every tape, so there is nothing to compare")
	}
	for i, s := range sides {
		row := TableRow{Name: s.name, N: len(common)}
		for _, id := range common {
			mine, theirs := s.tasks[id].solved(), base.tasks[id].solved()
			if mine {
				row.Solved++
			}
			switch {
			case mine && !theirs:
				row.OnlyThis = append(row.OnlyThis, id)
			case theirs && !mine:
				row.OnlyBaseline = append(row.OnlyBaseline, id)
			}
		}
		row.WilsonLo, row.WilsonHi = wilson(row.Solved, row.N)
		if i > 0 {
			diff := 100 * float64(row.Solved-tab.Rows[0].Solved) / float64(row.N)
			p := mcnemar(len(row.OnlyBaseline), len(row.OnlyThis))
			row.Diff, row.P = &diff, &p
		}
		tab.Rows = append(tab.Rows, row)
	}
	tab.Notes = tableNotes(sides)
	return tab, nil
}

// tableNotes names what differs between the tapes and does not stop the
// comparison, and what the p-values do not account for.
func tableNotes(sides []*side) []string {
	var notes []string
	differs := func(what string, of func(*side) string) {
		var cells []string
		same := true
		for _, s := range sides {
			cells = append(cells, s.name+" "+of(s))
			same = same && of(s) == of(sides[0])
		}
		if !same {
			notes = append(notes, what+" differ: "+strings.Join(cells, ", "))
		}
	}
	differs("trials per task", func(s *side) string { return fmt.Sprint(s.row.Agent.Trials) })
	differs("max_tokens per turn", func(s *side) string { return fmt.Sprint(s.eval.MaxTokens) })
	differs("request timeouts", func(s *side) string {
		if v, ok := s.row.Metrics[MetricRequestCap]; ok {
			return fmt.Sprintf("%g s", v)
		}
		return "none"
	})
	differs("sandboxes", func(s *side) string { return orQ(s.eval.Sandbox) })
	var partial []string
	for _, s := range sides {
		if s.partial {
			partial = append(partial, s.name)
		}
	}
	if len(partial) > 0 {
		notes = append(notes, "ended before the last planned episode: "+strings.Join(partial, ", "))
	}
	if len(sides) > 2 {
		notes = append(notes, fmt.Sprintf("the %d p-values are each tape against the baseline and are not corrected for being several", len(sides)-1))
	}
	return notes
}

// Text is the table as Markdown, with the rule it counts by above it and what
// it left out below.
func (t *Table) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Agent suite, %d tasks with a verdict in every tape, thinking %s, seed %d. %s is the baseline.\n",
		t.Rows[0].N, orQ(t.Thinking), t.Seed, t.Rows[0].Name)
	fmt.Fprintf(&b, "By task: %s.\n", t.Rule)
	b.WriteString("diff is in points against the baseline; p is McNemar's exact two-sided test on the tasks only one of the two solved.\n\n")
	b.WriteString("| tape | solved | % | 95 % interval | diff | only baseline | only this | McNemar p |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|\n")
	for _, r := range t.Rows {
		fmt.Fprintf(&b, "| %s | %d/%d | %.1f %% | [%.1f, %.1f] |", strings.ReplaceAll(r.Name, "|", `\|`), r.Solved, r.N,
			100*float64(r.Solved)/float64(r.N), 100*r.WilsonLo, 100*r.WilsonHi)
		if r.Diff == nil {
			b.WriteString(" baseline | | | |\n")
			continue
		}
		fmt.Fprintf(&b, " %+.1f | %d | %d | %.3f |\n", *r.Diff, len(r.OnlyBaseline), len(r.OnlyThis), *r.P)
	}
	for _, r := range t.Rows[1:] {
		if len(r.OnlyBaseline) > 0 {
			fmt.Fprintf(&b, "\nonly %s solved, against %s: %s", t.Rows[0].Name, r.Name, strings.Join(r.OnlyBaseline, ", "))
		}
		if len(r.OnlyThis) > 0 {
			fmt.Fprintf(&b, "\nonly %s solved, against %s: %s", r.Name, t.Rows[0].Name, strings.Join(r.OnlyThis, ", "))
		}
	}
	if len(t.LeftOut) > 0 {
		fmt.Fprintf(&b, "\nleft out, no verdict in some tape: %s", strings.Join(t.LeftOut, ", "))
	}
	for _, n := range t.Notes {
		fmt.Fprintf(&b, "\nnote: %s", n)
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}
