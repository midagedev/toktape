package eval

import (
	"context"
	"time"

	"github.com/midagedev/toktape/internal/kogen"
	"github.com/midagedev/toktape/internal/tape"
)

// The kogen suite (internal/kogen): Korean generation items, each reply
// judged by the four rule scorers. It runs under the run's thinking mode and
// token cap like every suite; the scorers read the answer text only
// (reasoning is removed first).

func (r *runner) askKogen(ctx context.Context, it kogen.Item) (tape.EvalRecord, error) {
	body := RequestBodyFor(r.model, it.Prompt, r.maxTokens, r.plan)
	rp, err := r.asker.post(ctx, body)
	if err != nil {
		return tape.EvalRecord{ItemID: it.ID, Family: it.Family, Request: body, SentAt: sinceStart(r)}, err
	}
	rec := r.record(it.ID, body, rp)
	rec.Family = it.Family
	if rp.timedOut {
		// No reply to score: every scorer the item has is wrong, health too (a
		// reply that never came is not a healthy one), and none of a reply's
		// measures enter the rows' means.
		rec.Scores = map[string]bool{}
		for name := range kogen.Score(it, "", "").Scores {
			rec.Scores[name] = false
		}
		rec.Detail = it.Family + ": " + stopNote(rp, r.maxTokens)
		return rec, nil
	}
	res := kogen.Score(it, rp.answer, rp.finishReason)
	rec.Scores, rec.Metrics, rec.Detail = res.Scores, res.Metrics, res.Detail
	if note := stopNote(rp, r.maxTokens); note != "" {
		// A reply the cap cut, or one with no answer text, is wrong for its
		// own family; the other scorers (above all health, the byte layer)
		// keep what they found.
		rec.Scores[it.Family] = false
		rec.Detail = joinDetail(it.Family+": "+note, rec.Detail)
	}
	return rec, nil
}

func joinDetail(a, b string) string {
	if b == "" {
		return a
	}
	return a + "; " + b
}

// summariseKogen makes the suite's rows: one over every item and one per
// family (each item judged by its own family's scorer), then the verdicts
// every reply gets (stay, clean, health) over all answered items as variant
// rows. The all row also carries the leak counts the leak line prints.
func summariseKogen(d *Dataset, recs []tape.EvalRecord) []tape.EvalSuiteSummary {
	var mine []tape.EvalRecord
	for _, r := range recs {
		if r.Suite == SuiteKogen {
			mine = append(mine, r)
		}
	}
	row := func(family, variant string, pick func(tape.EvalRecord) (bool, bool)) tape.EvalSuiteSummary {
		s := tape.EvalSuiteSummary{Suite: SuiteKogen, Variant: variant, Family: family, DataRevision: d.Revision, DataSHA256: d.SHA256}
		sums := map[string]float64{}
		answered := 0 // the items of the row that got a reply: the denominator of its means
		var sel []tape.EvalRecord
		for _, r := range mine {
			if family != "" && r.Family != family {
				continue
			}
			sel = append(sel, r)
			if r.Error != "" {
				s.Errors++
				continue
			}
			if r.ThinkLeak {
				s.ThinkLeak++
			}
			ok, counted := pick(r)
			if !counted {
				continue
			}
			// An item that timed out has no reply (ttfix, 2026-12-07). The score
			// rows (the all row and the families) keep it in n, not correct; a
			// verdict row (stay, clean, health) is a verdict every REPLY gets, so
			// it has none for this item and does not count it. It is in the
			// timed_out count either way, and it adds nothing to a mean.
			if TimedOut(r) && variant != "" {
				continue
			}
			s.N++
			if ok {
				s.Correct++
			}
			if TimedOut(r) {
				continue
			}
			answered++
			for k, v := range r.Metrics {
				sums[k] += v
			}
		}
		s.WilsonLo, s.WilsonHi = Wilson(s.Correct, s.N)
		s.Metrics = map[string]float64{}
		// The means are over the items that have the measure: the answered ones.
		if answered > 0 {
			for k, v := range sums {
				s.Metrics[k] = v / float64(answered)
			}
		}
		planned := len(sel)
		if family == "" {
			planned = d.Len()
		} else {
			planned = 0
			for _, it := range d.KG {
				if it.Family == family {
					planned++
				}
			}
		}
		for k, v := range suiteCost(sel, planned) {
			s.Metrics[k] = v
		}
		return s
	}
	own := func(r tape.EvalRecord) (bool, bool) { ok, has := r.Scores[r.Family]; return ok, has }
	out := []tape.EvalSuiteSummary{row("", "", own)}
	for _, f := range kogen.Families {
		if _, ok := familyItems(d, f); ok {
			out = append(out, row(f, "", own))
		}
	}
	for _, v := range []string{kogen.Stay, kogen.Clean, kogen.Health} {
		v := v
		out = append(out, row("", v, func(r tape.EvalRecord) (bool, bool) { ok, has := r.Scores[v]; return ok, has }))
	}
	// The leak line's counts: replies holding a leak run, over every answered
	// reply and apart for the stay family.
	all := &out[0]
	for _, r := range mine {
		if r.Error != "" || r.Metrics == nil || TimedOut(r) {
			continue
		}
		all.Metrics[MetricReplies]++
		all.Metrics[MetricLeakRuns] += r.Metrics["leak_runs"]
		if r.Family == kogen.Stay {
			all.Metrics[MetricRepliesStay]++
		}
		if r.Metrics["leak_runs"] > 0 {
			all.Metrics[MetricLeakReplies]++
			if r.Family == kogen.Stay {
				all.Metrics[MetricLeakStay]++
			}
		}
	}
	return out
}

// Metric names of the kogen all row's leak counts.
const (
	MetricReplies     = "replies"           // answered replies
	MetricRepliesStay = "replies_stay"      // of them, the stay family's
	MetricLeakReplies = "leak_replies"      // replies holding at least one leak run
	MetricLeakStay    = "leak_replies_stay" // of them, the stay family's
	MetricLeakRuns    = "leak_runs_total"   // leak runs over every reply
)

func familyItems(d *Dataset, family string) (int, bool) {
	n := 0
	for _, it := range d.KG {
		if it.Family == family {
			n++
		}
	}
	return n, n > 0
}

func sinceStart(r *runner) time.Duration { return time.Since(r.t0) }
