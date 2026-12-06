package card

import (
	"strings"
	"testing"
)

// A run its caller stopped is a caveat of its own (recgap, 2026-12-06). Before
// it, the recorder's stop marker was one of the tape's warnings and reached the
// card as "recorded": the caveat line counted it among the things the recorder
// noticed ("recorded ×2"), and a reader of `-o json` had a sentence and no
// code to branch on. Now the marker, word for word, is run_interrupted.

// stoppedMarker is the sentence recorder.Interrupted.Marker writes for a stop
// by SIGTERM after 8 tokens on one stream (the recorder's own test pins the
// spelling; internal/recorder holds the tie between the two packages).
const stoppedMarker = "stopped after 8 tokens on 1 stream: interrupted by SIGTERM"

// TestStopMarkerIsItsOwnCode: the marker is run_interrupted with its text
// untouched, the other warnings stay recorded, and the text card's caveat line
// names the code beside a figure caveat a stop usually brings — "recorded" is
// not what it says about the stop.
//
// FAIL-first: with the warning loop sending every warning to recorded, the
// codes are [short_generation recorded recorded] and the line reads
// "recorded ×2".
func TestStopMarkerIsItsOwnCode(t *testing.T) {
	s := clean(t)
	s.Timings.PredictedN = 8
	s.Timings.DecodeLabel = "sample"
	s.Warnings = []string{stoppedMarker, "the -ot rule was dropped"}

	var codes []string
	var texts []string
	for _, c := range Caveats(s) {
		codes = append(codes, c.Code)
		if c.Code == CodeRunInterrupted || c.Code == CodeRecorded {
			texts = append(texts, c.Text)
		}
	}
	if want := []string{CodeShortGeneration, CodeRunInterrupted, CodeRecorded}; strings.Join(codes, " ") != strings.Join(want, " ") {
		t.Fatalf("codes %v, want %v", codes, want)
	}
	if want := []string{stoppedMarker, "the -ot rule was dropped"}; strings.Join(texts, "|") != strings.Join(want, "|") {
		t.Errorf("texts %q, want the warnings verbatim %q", texts, want)
	}
	for _, c := range Caveats(s) {
		if c.Code == CodeRunInterrupted && c.Severity != SeverityRun {
			t.Errorf("run_interrupted has severity %q, want %q", c.Severity, SeverityRun)
		}
	}

	line := strings.Join(warningSection(s), " ")
	if !strings.Contains(line, "3 caveats") || !strings.Contains(line, CodeRunInterrupted) || strings.Contains(line, "recorded ×") {
		t.Errorf("the card line does not name the stop by its code, or still counts it as recorded:\n%s", line)
	}
	if !Interrupted(s) {
		t.Error("Interrupted(s) is false for a tape that carries the marker")
	}
}

// TestStopMarkerRanksAboveRecorded: the marker sits above the warnings it was
// lifted from, so a stopped run with another recorder warning prints the stop
// first.
func TestStopMarkerRanksAboveRecorded(t *testing.T) {
	s := clean(t)
	s.Warnings = []string{"the -ot rule was dropped", stoppedMarker}
	cs := Caveats(s)
	if len(cs) != 2 || cs[0].Code != CodeRunInterrupted || cs[1].Code != CodeRecorded {
		t.Fatalf("Caveats = %+v, want run_interrupted then recorded whatever the warnings' order", cs)
	}
	if caveatRank[CodeRunInterrupted] >= caveatRank[CodeRecorded] {
		t.Errorf("run_interrupted ranks %d, recorded %d", caveatRank[CodeRunInterrupted], caveatRank[CodeRecorded])
	}
}

// TestOnlyAStopByTheCallerIsRunInterrupted: toktape eval stops on its own too,
// with the same first words, and that run was not interrupted by anyone.
func TestOnlyAStopByTheCallerIsRunInterrupted(t *testing.T) {
	for _, tc := range []struct {
		warning string
		want    bool
	}{
		{"stopped after 8 tokens on 1 stream: interrupted by SIGTERM", true},
		{"stopped after 16 tokens on 2 streams: interrupted by SIGINT", true},
		{"stopped after 120 tokens on 3 of 4 streams in round 2 of 5: interrupted by SIGHUP", true},
		{"stopped after 8 tokens on 1 stream: interrupted by SIGPIPE", true},
		{"stopped after 3 of 12 items: interrupted by SIGTERM", true},
		{"stopped after 5 of 20 episodes: interrupted by SIGTERM", true},
		{"stopped after 8 tokens on 1 stream: interrupted", true},
		{"  stopped after 8 tokens on 1 stream: interrupted by SIGTERM  ", true},
		// a run that stopped on its own account
		{"stopped after 4 of 12 items: 5 errors in a row, the server is unusable (last: EOF)", false},
		// an error text that happens to say it, further along: not a reason
		{"stopped after 4 of 12 items: 5 errors in a row, the server is unusable (last: interrupted by SIGHUP)", false},
		// not a stop marker at all
		{"the -ot rule was dropped", false},
		{"stopped before the first token: interrupted by SIGTERM", false},
		{"interrupted by SIGTERM", false},
		{"stopped after 8 tokens on 1 stream", false},
		{"", false},
	} {
		if got := stopMarker(tc.warning); got != tc.want {
			t.Errorf("stopMarker(%q) = %v, want %v", tc.warning, got, tc.want)
		}
		s := clean(t)
		s.Warnings = []string{tc.warning}
		got := false
		for _, c := range Caveats(s) {
			got = got || c.Code == CodeRunInterrupted
		}
		if got != tc.want || Interrupted(s) != tc.want {
			t.Errorf("a tape warning %q: run_interrupted %v, Interrupted %v, want %v", tc.warning, got, Interrupted(s), tc.want)
		}
	}
}

// TestExplainSplitsTheWarningsBetweenTheTwoCodes: --explain counts the stop
// marker under run_interrupted and the rest under recorded, so the two rows
// add up to the warnings the tape carries.
func TestExplainSplitsTheWarningsBetweenTheTwoCodes(t *testing.T) {
	s := clean(t)
	s.Warnings = []string{stoppedMarker, "the -ot rule was dropped", "pid not found"}
	out := ExplainCaveats(s)
	for _, want := range []string{
		"run_interrupted",
		"1 of 3 warning(s) are a stop marker",
		"2 recorded warning(s)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("--explain lacks %q:\n%s", want, out)
		}
	}
}
