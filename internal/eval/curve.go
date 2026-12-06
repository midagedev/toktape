package eval

import (
	"encoding/json"

	"github.com/midagedev/toktape/internal/budget"
	"github.com/midagedev/toktape/internal/tape"
)

// The budget curve of a row (2026-12-07) is read from the records of one run:
// each answered item carries CompletionTokens and FinishReason, so the score
// the run would have had under a smaller cap needs no second run. The
// summary row keeps it as counts in Metrics (internal/budget names them), so
// a card, a JSON card and a paired comparison read it without the records.

// rowItems are the items a summary row counts, reduced to what the curve
// reads. The selection is summarise's own: an errored item is not in N, a
// timed-out item is (not correct, in no point), and a kogen row counts the
// items judged by their own family's scorer.
func rowItems(recs []tape.EvalRecord, s tape.EvalSuiteSummary) []budget.Item {
	var out []budget.Item
	for _, r := range recs {
		if r.Suite != s.Suite || r.Error != "" || (s.Family != "" && r.Family != s.Family) {
			continue
		}
		var ok bool
		if s.Suite == SuiteKogen {
			var has bool
			if ok, has = r.Scores[r.Family]; !has {
				continue
			}
		} else {
			ok = r.Scores[s.Variant]
		}
		out = append(out, budget.Item{Correct: ok, Capped: r.FinishReason == "length", TimedOut: TimedOut(r), Tokens: r.CompletionTokens})
	}
	return out
}

// withBudget adds the row's curve to its metrics: nothing for a row the cap
// does not act on, or for a run whose cap is not known.
func withBudget(s *tape.EvalSuiteSummary, recs []tape.EvalRecord, cap int) {
	if cap <= 0 || !budget.Accuracy(*s) {
		return
	}
	if s.Metrics == nil {
		s.Metrics = map[string]float64{}
	}
	for k, v := range budget.Build(rowItems(recs, *s), cap).Metrics() {
		s.Metrics[k] = v
	}
}

// TapeCap is the cap a tape's requests carried: the summary's, else the
// largest max_tokens its request bodies name (a tape from before the cap was
// recorded), else 0.
func TapeCap(tp *tape.Tape) int {
	if e := tp.Summary.Eval; e != nil && e.MaxTokens > 0 {
		return e.MaxTokens
	}
	cap := 0
	for _, r := range tp.Evals {
		var b struct {
			MaxTokens int `json:"max_tokens"`
		}
		if len(r.Request) > 0 && json.Unmarshal(r.Request, &b) == nil {
			cap = max(cap, b.MaxTokens)
		}
	}
	return cap
}

// FillBudget gives a read eval tape the curve its records hold, when its
// summary rows carry none: a tape from before the curve gets it up to its own
// cap (TapeCap). A row that has a curve is left as the run wrote it, and a
// tape with no cap to read gets none. It changes the in-memory summary only;
// the file is never rewritten.
func FillBudget(tp *tape.Tape) {
	e := tp.Summary.Eval
	if e == nil || len(tp.Evals) == 0 {
		return
	}
	cap := TapeCap(tp)
	for i := range e.Suites {
		if _, has := e.Suites[i].Metrics[budget.MetricCurveCap]; has {
			continue
		}
		withBudget(&e.Suites[i], tp.Evals, cap)
	}
}
