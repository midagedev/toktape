package png

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/card"
	"github.com/midagedev/toktape/internal/tape"
)

// pillRow builds the summaries the memory band's pill row is held to
// (recgap2, 2026-12-06). The ordinary card has four pills (maj/tok, cache,
// contended, throttled); each of the four below adds one more:
//
//	conditions   the clock cap moved under the run ("cap 3.6 → 2.4 GHz")
//	answer cut   the run thought to its token budget
//	limit        streams ended on the cap, one on the context ("cap 3 of 4 · ctx 1")
//	interrupted  a signal or a broken pipe stopped the run
func pillRow(conditions, answerCut, limit, interrupted bool) *tape.RunSummary {
	s := *card.Example()
	if conditions {
		s.Contention.Witnesses = append(s.Contention.Witnesses,
			tape.ContentionWitness{Edge: "start", CPUMaxKHz: 3_600_000},
			tape.ContentionWitness{Edge: "end", CPUMaxKHz: 2_400_000})
	}
	if answerCut {
		s.Timings.PredictedN, s.Timings.ReasoningN = 128, 128
	}
	if limit {
		s.Limit.EndingsObserved, s.Limit.CappedStreams, s.Limit.ContextExhaustedStreams = 4, 3, 1
	}
	if interrupted {
		s.Warnings = append(s.Warnings, "stopped after 8 tokens on 1 stream: interrupted by SIGTERM")
	}
	return &s
}

// The renders recgap2 looked at: the 7- and 8-pill states, written under the
// gitignored testdata/out beside the other cards.
func TestPillRowRenders(t *testing.T) {
	for name, s := range map[string]*tape.RunSummary{
		"pills4":             pillRow(false, false, false, false),
		"pills5-cut":         pillRow(false, true, false, false),
		"pills5-interrupted": pillRow(false, false, false, true),
		"pills5-limit":       pillRow(false, false, true, false),
		"pills5-conditions":  pillRow(true, false, false, false),
		"pills6":             pillRow(true, true, false, false),
		"pills7-limit":       pillRow(true, true, true, false),
		"pills7-interrupted": pillRow(true, true, false, true),
		"pills8":             pillRow(true, true, true, true),
	} {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := Write(filepath.Join(outDir, name+".png"), s); err != nil {
			t.Fatal(err)
		}
		c := contentOf(t, s)
		var texts []string
		for _, p := range c.pills {
			texts = append(texts, p.text)
		}
		cv, err := renderCanvas(s)
		if err != nil {
			t.Fatal(err)
		}
		pills, _, sum := pillMarks(t, cv)
		t.Logf("%s: %d pills %q; summary %q ends x=%d, row starts x=%d (%d px gap, rule %d)",
			name, len(c.pills), texts, sum.Text, sum.Rect.Max.X, pills[0].Rect.Min.X, pills[0].Rect.Min.X-sum.Rect.Max.X, pillGap)
	}
}

// pillMarks are the row's pills as drawn, left to right, and the label and
// summary beside them.
func pillMarks(t *testing.T, cv *canvas) (pills []mark, label, sum mark) {
	t.Helper()
	for _, m := range cv.marks {
		if m.Kind == "pill" {
			pills = append(pills, m)
		}
	}
	sort.Slice(pills, func(i, j int) bool { return pills[i].Rect.Min.X < pills[j].Rect.Min.X })
	var ok bool
	if label, ok = cv.markByID("memory.label"); !ok {
		t.Fatal("no memory label drawn")
	}
	if sum, ok = cv.markByID("memory.sum"); !ok {
		t.Fatal("no memory summary drawn")
	}
	return pills, label, sum
}

// The row never starts left of what the summary needs (recgap2, 2026-12-06).
// With seven pills and more the row used to start at x=18 on a card of eight,
// left of the content box and printed over the label and the summary; at six
// the summary was cut to "all …". Now the row gives pills up, lowest priority
// first, until the narrowest spelling of the summary has its room, and says how
// many in a "+N" pill. Every state from the ordinary card to the full row: the
// pills are in the content box, the summary has its room and the gap before
// the row, the pinned pills are drawn, the "+N" counts what is missing, and a
// row that fits keeps every pill and has no "+N". The 4- and 5-pill states are
// byte for byte what they were (checked against the commit before).
//
// FAIL-first: with the budget removed from drawMemory (an unbounded row) the
// 6-, 7- and 8-pill states start left of the summary's room and carry no "+N".
func TestPillRowFitsItsBudget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		s     *tape.RunSummary
		pills int  // pills the content has
		fits  bool // all of them fit: no "+N"
		// placed: the summary says "placed" after its figure. The four crowded
		// states read the same (recgap3, 2026-12-06): the row folds one more pill
		// before it takes the noun from the number.
		placed bool
	}{
		{"4", pillRow(false, false, false, false), 4, true, false},
		{"5 answer cut", pillRow(false, true, false, false), 5, true, false},
		{"5 interrupted", pillRow(false, false, false, true), 5, true, false},
		{"5 conditions", pillRow(true, false, false, false), 5, true, false},
		{"5 limit", pillRow(false, false, true, false), 5, true, false},
		{"6", pillRow(true, true, false, false), 6, false, true},
		{"7 limit", pillRow(true, true, true, false), 7, false, true},
		{"7 interrupted", pillRow(true, true, false, true), 7, false, true},
		{"8", pillRow(true, true, true, true), 8, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := contentOf(t, tc.s)
			if len(c.pills) != tc.pills {
				t.Fatalf("the fixture has %d pills, want %d", len(c.pills), tc.pills)
			}
			cv, err := renderCanvas(tc.s)
			if err != nil {
				t.Fatal(err)
			}
			pills, label, sum := pillMarks(t, cv)
			first := pills[0].Rect.Min.X
			if first < contentL || pills[len(pills)-1].Rect.Max.X != contentR {
				t.Errorf("the row spans x=%d..%d, want it inside the content box ending at %d", first, pills[len(pills)-1].Rect.Max.X, contentR)
			}
			if first < label.Rect.Max.X+pillGap {
				t.Errorf("the row starts at x=%d, on the label (ends %d) or too near it", first, label.Rect.Max.X)
			}
			if sum.Rect.Max.X+pillGap > first {
				t.Errorf("the summary %q ends at x=%d and the row starts at x=%d: under %d px apart", sum.Text, sum.Rect.Max.X, first, pillGap)
			}
			if strings.HasSuffix(sum.Text, "…") {
				t.Errorf("the summary was cut: %q", sum.Text)
			}
			if tc.placed && !strings.HasSuffix(sum.Text, " placed") {
				t.Errorf("the summary reads %q, want it to keep its noun (\"46.6 GiB placed\") as the other crowded states do", sum.Text)
			}
			var more string
			texts := map[string]bool{}
			for _, m := range pills {
				if strings.HasPrefix(m.Text, "+") {
					more = m.Text
				}
				texts[m.Text] = true
			}
			for _, p := range c.pills {
				if p.pinned && !texts[p.text] {
					t.Errorf("the pinned pill %q was given up", p.text)
				}
			}
			shown := len(pills)
			if more != "" {
				shown--
			}
			if tc.fits {
				if more != "" || shown != tc.pills {
					t.Errorf("a row that fits drew %d pills and %q, want all %d and no +N", shown, more, tc.pills)
				}
			} else if want := fmt.Sprintf("+%d", tc.pills-shown); more != want || shown >= tc.pills {
				t.Errorf("%d of %d pills drawn and the count reads %q, want %q", shown, tc.pills, more, want)
			}
		})
	}
}

// The order a full row gives pills up in is the one written at pillRank*:
// pinned never, then by colour (a finding outlasts a reading outlasts an
// unobserved one), then by kind. givenUp is checked on its own, with widths that
// make every drop visible.
func TestGivenUpOrder(t *testing.T) {
	cut := pill{text: "answer cut", col: colBad, pinned: true}
	stopped := pill{text: "interrupted", col: colWarn, pinned: true}
	cache := pill{text: "cache", col: colDim, rank: pillRankCache}
	maj := pill{text: "maj", col: colDim, rank: pillRankMajFault}
	contended := pill{text: "contended", col: colDim, rank: pillRankContended}
	throttled := pill{text: "throttled", col: colDim, rank: pillRankThrottled}
	limit := pill{text: "limit", col: colWarn, rank: pillRankLimit}
	conditions := pill{text: "conditions", col: colWarn, rank: pillRankConditions}
	const w, gap = 100, 10
	moreW := func(int) int { return 40 }
	row := func(budget int, pills ...pill) (kept []string, hidden int) {
		widths := make([]int, len(pills))
		for i := range widths {
			widths[i] = w
		}
		shown, hidden := givenUp(pills, widths, gap, budget, moreW)
		for i, p := range pills {
			if shown[i] {
				kept = append(kept, p.text)
			}
		}
		return kept, hidden
	}
	// n pills of 100 with the gaps, and the +N pill when any are given up
	width := func(n int, more bool) int {
		total := n*w + (n-1)*gap
		if more {
			total += gap + 40
		}
		return total
	}
	for _, tc := range []struct {
		name   string
		budget int
		pills  []pill
		want   []string
		hidden int
	}{
		{"fits", width(8, false), []pill{maj, cache, contended, throttled, conditions, cut, limit, stopped},
			[]string{"maj", "cache", "contended", "throttled", "conditions", "answer cut", "limit", "interrupted"}, 0},
		{"one over: the cache goes first", width(8, false) - 1, []pill{maj, cache, contended, throttled, conditions, cut, limit, stopped},
			[]string{"maj", "contended", "throttled", "conditions", "answer cut", "limit", "interrupted"}, 1},
		// the +N pill is counted: seven pills and its own width do not fit in
		// the room of seven pills, so a second one goes
		{"the +N pill is part of the row", width(7, false), []pill{maj, cache, contended, throttled, conditions, cut, limit, stopped},
			[]string{"contended", "throttled", "conditions", "answer cut", "limit", "interrupted"}, 2},
		{"kind order within a colour", width(5, true), []pill{conditions, limit, throttled, contended, maj, cache, cut, stopped},
			[]string{"conditions", "limit", "throttled", "answer cut", "interrupted"}, 3},
		{"a finding outlasts a reading", width(3, true),
			[]pill{pill{text: "contended yes", col: colBad, rank: pillRankContended}, limit, throttled, cut, stopped},
			[]string{"contended yes", "answer cut", "interrupted"}, 2},
		{"a warning outlasts a clean reading of a higher kind", width(3, true),
			[]pill{pill{text: "maj warm", col: colWarn, rank: pillRankMajFault}, throttled, cut, stopped},
			[]string{"maj warm", "answer cut", "interrupted"}, 1},
		{"an unobserved reading goes before a clean one", width(3, true),
			[]pill{cache, pill{text: "throttled ?", col: colFaint, rank: pillRankThrottled}, cut, stopped},
			[]string{"cache", "answer cut", "interrupted"}, 1},
		{"pinned pills stay when nothing fits", 0, []pill{maj, cache, cut, stopped, limit},
			[]string{"answer cut", "interrupted"}, 3},
	} {
		got, hidden := row(tc.budget, tc.pills...)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") || hidden != tc.hidden {
			t.Errorf("%s: kept %q and hid %d, want %q and %d", tc.name, got, hidden, tc.want, tc.hidden)
		}
	}
}

// The row gives up pills for the room "46.6 GiB placed" needs, and for the room of
// the narrowest spelling only when the pinned pills and "+N" cannot leave the
// first (recgap3, 2026-12-06). Pills of 100, gaps of 10, "+N" of 40: with the
// budget for three pills and "+N" (370) two give way; with one under the pinned
// pair and "+N" (250 < 260) the first room is out of reach, and the row is given
// up again against the floor (480, four pills and "+N"), so one goes, not three.
//
// FAIL-first: with choosePills as a bare givenUp(budget) the second case keeps
// only the pinned two and hides three.
func TestChoosePillsFallsBackToTheFloor(t *testing.T) {
	cut := pill{text: "answer cut", col: colBad, pinned: true}
	stopped := pill{text: "interrupted", col: colWarn, pinned: true}
	cache := pill{text: "cache", col: colDim, rank: pillRankCache}
	maj := pill{text: "maj", col: colDim, rank: pillRankMajFault}
	contended := pill{text: "contended", col: colDim, rank: pillRankContended}
	pills := []pill{maj, cache, contended, cut, stopped}
	widths := []int{100, 100, 100, 100, 100}
	const gap = 10
	moreW := func(int) int { return 40 }
	for _, tc := range []struct {
		name          string
		budget, floor int
		want          string
		hidden        int
	}{
		{"the first room is reachable", 370, 480, "contended|answer cut|interrupted", 2},
		{"the pinned pair cannot leave it", 250, 480, "maj|contended|answer cut|interrupted", 1},
		{"neither room is reachable", 250, 250, "answer cut|interrupted", 3},
	} {
		shown, hidden := choosePills(pills, widths, gap, tc.budget, tc.floor, moreW)
		var kept []string
		for i, p := range pills {
			if shown[i] {
				kept = append(kept, p.text)
			}
		}
		if got := strings.Join(kept, "|"); got != tc.want || hidden != tc.hidden {
			t.Errorf("%s: kept %q and hid %d, want %q and %d", tc.name, got, hidden, tc.want, tc.hidden)
		}
	}
}
