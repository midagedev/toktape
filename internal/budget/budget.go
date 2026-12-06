// Package budget reads an eval run's token budget (2026-12-07).
//
// A reasoning model's score depends on how long it is allowed to think, and
// a run's cap is one arbitrary point on that axis. Measured on one RTX 5090,
// the same 60 KMMLU items at a cap of 1,024 tokens: 17 of 60 cut for
// DeepSeek-V4.1-Flash (median 249.5 output tokens), 29 for Inkling 2 Mini
// (median 820.5). The headline ranked how long each model thinks against the
// cap, not how well it answers.
//
// Two readings come out of the records of one run, which carry
// CompletionTokens and FinishReason on every item:
//
//   - the budget curve: the score the run would have had under a smaller
//     cap B, the items that finished within B output tokens and were
//     correct, over N. Its last point is the run's own cap and equals the
//     headline;
//   - the cap-bound mark: a row whose cut items are a share of N that the
//     headline cannot be read through (CapBoundPercent), or whose cap is
//     under CapFloor.
//
// Everything here is pure: it reads eval records and summary rows, so the
// run, the card and the paired comparison share one owner.
package budget

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/midagedev/toktape/internal/tape"
)

const (
	// CapBoundPercent is the share of a row's N, in percent, at which its
	// cut items make the headline a reading of the cap: 5 % of N or more.
	// The threshold is the lead's rule of 2026-12-07; the measured runs it
	// was set against (four models, 60 KMMLU items at a cap of 1,024 and 45
	// kogen items at 4,096) sit far above it, 13.3 % to 48.3 % of items cut,
	// so it is not what decides them. At n=60 it is 3 items, 5 points of
	// score.
	CapBoundPercent = 5
	// CapFloor is the cap, in tokens, under which a row is cap-bound whatever
	// it observed: a cap this small measures the cap. 4,096 is the larger of
	// the two caps of the measured runs (1,024 and 4,096), and at it all four
	// models still had 6 to 14 of 45 kogen items cut. It applies to a run
	// that asked for thinking (not "off"), whose replies are the long ones.
	CapFloor = 4096
)

// Metric names a suite row carries in EvalSuiteSummary.Metrics. The schema
// stays as it was: the curve is a set of counts under these names, beside
// cap_hits and median_output_tokens.
const (
	// MetricWithin + the budget in tokens: the row's items that were
	// correct and finished within that many output tokens.
	MetricWithin = "correct_within_"
	// MetricCurveCap is the cap the curve ends at, in tokens: the run's own
	// (or, for a tape that recorded none, the max_tokens its requests
	// carried).
	MetricCurveCap = "curve_cap"
	// MetricUnknown counts the answered items that reported no token usage:
	// they are in N, and count as correct only at the cap.
	MetricUnknown = "tokens_unknown"
	// MetricP90 is the 90th percentile of output tokens per item that
	// reported usage (nearest rank); the median is median_output_tokens.
	MetricP90 = "p90_output_tokens"
	// MetricTimedOut counts the items that hit the per-item wall limit and
	// got no reply: in N, not correct, and in no point of the curve. The
	// same name flags the item's own record (EvalRecord.Metrics, value 1),
	// and the row's count is the sum of the flags.
	MetricTimedOut = "timed_out"
)

// Standard is the budgets a curve is printed at, in tokens. k is 1024, as it
// is for a context ("16k" is -c 16384), so a cap of 1,024 or 4,096 is a point
// of the curve itself.
var Standard = []int{1024, 2048, 4096, 8192, 16384, 32768}

// Points is the budgets of a curve for a run capped at cap tokens: every
// standard budget up to cap, then cap itself. Never above the cap.
func Points(cap int) []int {
	if cap <= 0 {
		return nil
	}
	var out []int
	for _, b := range Standard {
		if b < cap {
			out = append(out, b)
		}
	}
	return append(out, cap)
}

// Label is a budget the way the card prints it: 4096 is "4k", 1500 is
// "1,500".
func Label(b int) string {
	if b > 0 && b%1024 == 0 {
		return strconv.Itoa(b/1024) + "k"
	}
	s := strconv.Itoa(b)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Item is one answered item of a row, reduced to what the curve reads.
type Item struct {
	Correct bool
	// Capped is true when the server ended the reply on the token cap
	// (finish_reason "length"): the item is in N and not correct.
	Capped bool
	// TimedOut is true when the item hit the per-item wall limit and got no
	// reply (2026-12-07): it is in N, never correct, and finished within no
	// budget. It has no token count, and is not one whose usage was missing.
	TimedOut bool
	// Tokens is the completion tokens the server reported; 0 is unknown.
	Tokens int
}

// Within reports whether the item counts as correct under a budget of b
// output tokens, for a run capped at cap: correct, not cut, not timed out,
// and no longer than b.
//
// At b >= cap the length does not decide (ttfix, 2026-12-07): the headline
// counts every correct item that was not cut, and the curve's last point is the
// headline, so a server that reports more than the cap on a reply it ended with
// finish=stop changes neither. Below the cap an item of unknown length is not
// placed (see Placed) and does not count, which makes every point below the cap
// a lower bound and the last point the headline.
func (it Item) Within(b, cap int) bool {
	if !it.Correct || it.Capped || it.TimedOut {
		return false
	}
	if b >= cap {
		return true
	}
	return it.Tokens > 0 && it.Tokens <= b
}

// Placed reports whether the item's standing at budget b is known, for a run
// capped at cap. Every item is, but one: a correct, finished item whose length
// the server did not report, at a budget under the cap, may or may not have
// fit. A curve counts it as not within (a lower bound); a comparison of two
// runs at a common budget must not score it wrong in one run while the other
// run's item is placed, so it leaves such an item out of the pair (eval.Paired).
func (it Item) Placed(b, cap int) bool {
	if !it.Correct || it.Capped || it.TimedOut {
		return true // wrong at every budget
	}
	return it.Tokens > 0 || b >= cap
}

// Point is one point of a curve.
type Point struct{ Budget, Correct int }

// Curve is a row's score by output budget.
type Curve struct {
	Cap, N int
	Points []Point
	// Unknown counts the items with no reported usage; TimedOut those that
	// got no reply within the wall limit (they are in N and in no point).
	Unknown, TimedOut int
	// P50 and P90 are over the items that reported usage; 0 is unknown.
	P50, P90 float64
}

// Build is the curve of a row's items for a run capped at cap.
func Build(items []Item, cap int) Curve {
	c := Curve{Cap: cap, N: len(items)}
	var tokens []float64
	for _, it := range items {
		switch {
		case it.TimedOut:
			c.TimedOut++
		case it.Tokens > 0:
			tokens = append(tokens, float64(it.Tokens))
		default:
			c.Unknown++
		}
	}
	for _, b := range Points(cap) {
		p := Point{Budget: b}
		for _, it := range items {
			if it.Within(b, cap) {
				p.Correct++
			}
		}
		c.Points = append(c.Points, p)
	}
	c.P50, c.P90 = Percentile(tokens, 50), Percentile(tokens, 90)
	return c
}

// Percentile is the nearest-rank percentile of v (0 for none), except that
// the 50th is the median, the mean of the two middle values of an even
// count, as the row's median_output_tokens is.
func Percentile(v []float64, pct int) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if pct == 50 {
		if n := len(s); n%2 == 1 {
			return s[n/2]
		} else {
			return (s[n/2-1] + s[n/2]) / 2
		}
	}
	rank := int(math.Ceil(float64(pct) / 100 * float64(len(s))))
	return s[max(rank, 1)-1]
}

// Metrics is the curve as the counts a summary row carries.
func (c Curve) Metrics() map[string]float64 {
	m := map[string]float64{MetricCurveCap: float64(c.Cap), MetricUnknown: float64(c.Unknown)}
	for _, p := range c.Points {
		m[MetricWithin+strconv.Itoa(p.Budget)] = float64(p.Correct)
	}
	if c.P90 > 0 {
		m[MetricP90] = c.P90
	}
	return m
}

// FromMetrics reads a curve back from a row's metrics; ok is false when the
// row carries none (a tape from before the curve, whose card prints none).
func FromMetrics(m map[string]float64, n int) (Curve, bool) {
	cap := int(m[MetricCurveCap])
	if cap <= 0 {
		return Curve{}, false
	}
	c := Curve{Cap: cap, N: n, Unknown: int(m[MetricUnknown]), TimedOut: int(m[MetricTimedOut]), P50: m["median_output_tokens"], P90: m[MetricP90]}
	for k, v := range m {
		rest, ok := strings.CutPrefix(k, MetricWithin)
		if !ok {
			continue
		}
		b, err := strconv.Atoi(rest)
		if err != nil || b <= 0 {
			continue
		}
		c.Points = append(c.Points, Point{Budget: b, Correct: int(v)})
	}
	if len(c.Points) == 0 {
		return Curve{}, false
	}
	sort.Slice(c.Points, func(i, j int) bool { return c.Points[i].Budget < c.Points[j].Budget })
	return c, true
}

// At is the curve's correct count at budget b, when b is one of its points.
func (c Curve) At(b int) (int, bool) {
	for _, p := range c.Points {
		if p.Budget == b {
			return p.Correct, true
		}
	}
	return 0, false
}

// Bound is the verdict on one row: did the cap decide its score.
type Bound struct {
	// Capped of N items ended on the cap of Cap tokens (0 is unknown).
	Capped, N, Cap int
	// Over is true when Capped is CapBoundPercent of N or more; Floor when
	// Cap is under CapFloor on a run that asked for thinking.
	Over, Floor bool
}

// Is reports whether the row is cap-bound.
func (b Bound) Is() bool { return b.Over || b.Floor }

// Judge is the verdict for a row of n items, capped of which ended on the
// cap, in a run capped at cap tokens under the thinking mode. Unknown (cap
// 0, n 0) is never a verdict: the floor needs a cap that was recorded.
func Judge(capped, n, cap int, thinking string) Bound {
	b := Bound{Capped: capped, N: n, Cap: cap}
	if n <= 0 {
		return b
	}
	b.Over = capped*100 >= CapBoundPercent*n
	b.Floor = cap > 0 && cap < CapFloor && thinking != tape.ThinkingOff
	return b
}

// Line is the sentence a card and a summary print for a cap-bound row.
func (b Bound) Line() string {
	capS := "?"
	if b.Cap > 0 {
		capS = strconv.Itoa(b.Cap)
	}
	s := fmt.Sprintf("cap-bound: %d of %d items hit the cap (max_tokens %s)", b.Capped, b.N, capS)
	if b.Floor {
		s += fmt.Sprintf(", and the cap is below the %d-token floor", CapFloor)
	}
	return s
}

// Accuracy reports whether a summary row is an accuracy the cap acts on:
// not an agent suite (its episodes have their own turn and token bounds) and
// not one of kogen's verdicts every reply gets (stay, clean, health), which
// the cap does not change.
func Accuracy(s tape.EvalSuiteSummary) bool {
	if s.Agent != nil || s.Suite == "agent" {
		return false
	}
	return !(s.Suite == "kogen" && s.Variant != "")
}

// RowCap is the cap a row ran under: the run's, else the one its curve was
// read at (a tape from before the cap was recorded).
func RowCap(s tape.EvalSuiteSummary, e *tape.EvalSummary) int {
	if e != nil && e.MaxTokens > 0 {
		return e.MaxTokens
	}
	return int(s.Metrics[MetricCurveCap])
}

// OfRow is the verdict for a summary row. A row that is not an accuracy, or
// that has no answered item, is not cap-bound.
func OfRow(s tape.EvalSuiteSummary, e *tape.EvalSummary) Bound {
	if !Accuracy(s) {
		return Bound{}
	}
	thinking := ""
	if e != nil {
		thinking = e.Thinking
	}
	return Judge(int(s.Metrics["cap_hits"]), s.N, RowCap(s, e), thinking)
}
