package eval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/budget"
	"github.com/midagedev/toktape/internal/card"
	"github.com/midagedev/toktape/internal/kogen"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/tape"
)

// An item that hits the per-item wall limit (2026-12-07) stays in N as not
// correct and is counted apart, beside cap_hits and no_answer. Before, it was
// an error record and left N: a model that thinks past the limit on its hard
// items scored over the easy ones only, which is an accuracy raise nobody
// asked for. The record carries the flag "timed_out" in its Metrics (the
// schema is unchanged; FinishReason stays the server's word, and the server
// sent none); the row carries the count under the same name.

// timedOutRun asks the four tiny KMMLU items against a server that answers
// q1, q2 and q4 right and never answers q3 within the wall limit.
func timedOutRun(t *testing.T, mutate func(*Options)) (*tape.Tape, error) {
	t.Helper()
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		switch {
		case strings.Contains(p, "\n\nq1\n\n"):
			return 200, chatReply("B", "", "stop", 200, nil)
		case strings.Contains(p, "\n\nq2\n\n"):
			return 200, chatReply("C", "", "stop", 1500, nil)
		case strings.Contains(p, "\n\nq3\n\n"):
			time.Sleep(400 * time.Millisecond) // far past the 60 ms limit; the client has gone
			return 200, chatReply("D", "", "stop", 50, nil)
		}
		return 200, chatReply("A", "", "stop", 100, nil)
	})
	opts := defaultOpts(t, s, tinyDir(t))
	opts.MaxTokens, opts.RequestTimeout = 3000, 60*time.Millisecond
	if mutate != nil {
		mutate(&opts)
	}
	return Run(context.Background(), opts)
}

// FAIL-first: before the change q3 was an error record, N was 3, Errors 1,
// and the row was 3 of 3 right.
func TestATimedOutItemStaysInNAsNotCorrect(t *testing.T) {
	tp, err := timedOutRun(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	row := tp.Summary.Eval.Suites[0]
	if row.N != 4 || row.Correct != 3 || row.Errors != 0 {
		t.Fatalf("row %+v: the timed-out item is in n, not correct, and no error", row)
	}
	if row.WilsonLo != func() float64 { lo, _ := Wilson(3, 4); return lo }() {
		t.Errorf("the interval is over 3 of 4: %v", row.WilsonLo)
	}
	if row.Metrics["timed_out"] != 1 || row.Metrics[MetricCapHits] != 0 || row.Metrics[MetricNoAnswer] != 0 {
		t.Errorf("counts: timed_out %v cap_hits %v no_answer %v", row.Metrics["timed_out"], row.Metrics[MetricCapHits], row.Metrics[MetricNoAnswer])
	}
	r := tp.Evals[2]
	if r.Error != "" || len(r.Scores) != 1 || r.Scores[""] || r.Metrics["timed_out"] != 1 || r.FinishReason != "" || r.CompletionTokens != 0 {
		t.Errorf("record %+v: no error, a scored wrong answer, the flag, and none of the server's words", r)
	}
	if !strings.Contains(r.Detail, "per-item wall limit of 60ms") || !strings.Contains(r.Detail, "counted wrong") || len(r.Request) == 0 {
		t.Errorf("detail %q, request %d bytes", r.Detail, len(r.Request))
	}
	if r.Elapsed < 50*time.Millisecond {
		t.Errorf("the wall it used is recorded: %v", r.Elapsed)
	}
	// Not a Wilson-only trick: no warning claims an item "got no answer and
	// is not in n".
	if w := strings.Join(tp.Summary.Warnings, "\n"); strings.Contains(w, "got no answer") {
		t.Errorf("warnings %v", tp.Summary.Warnings)
	}
}

// The curve reads the same records: the timed-out item is in N and in no
// point, so the last point is the headline 3 of 4 and no budget reaches 4.
func TestATimedOutItemIsInNoPointOfTheCurve(t *testing.T) {
	tp, err := timedOutRun(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	row := tp.Summary.Eval.Suites[0]
	within := map[string]float64{}
	for k, v := range row.Metrics {
		if strings.HasPrefix(k, "correct_within_") {
			within[k] = v
		}
	}
	// q4 (100) and q1 (200) are within 1k, q2 (1500) joins at 2k; the cap is 3000
	want := map[string]float64{"correct_within_1024": 2, "correct_within_2048": 3, "correct_within_3000": 3}
	if len(within) != len(want) {
		t.Fatalf("points %v, want %v", within, want)
	}
	for k, v := range want {
		if within[k] != v {
			t.Errorf("%s = %v, want %v (all points %v)", k, within[k], v, within)
		}
	}
	if row.Metrics["tokens_unknown"] != 0 {
		t.Errorf("a timed-out item is not an item that reported no usage: %v", row.Metrics["tokens_unknown"])
	}
	c, ok := budget.FromMetrics(row.Metrics, row.N)
	if !ok || c.N != 4 || c.TimedOut != 1 {
		t.Errorf("the curve is over n=4 and says one timed out: %+v", c)
	}
}

// The progress line counts the timed-out item beside capped and no_answer,
// and counts it done (it is in n).
func TestProgressCountsATimedOutItem(t *testing.T) {
	var last Progress
	tp, err := timedOutRun(t, func(o *Options) {
		o.Progress = func(p Progress) { last = p }
	})
	if err != nil || tp == nil {
		t.Fatalf("%v", err)
	}
	if last.Done != 4 || last.Total != 4 || last.Correct != 3 || last.TimedOut != 1 || last.CapHits != 0 || last.NoAnswer != 0 {
		t.Errorf("last progress %+v", last)
	}
}

// A run of timeouts is still a server that is unusable: the stop stands, and
// the items before it stay in N.
func TestTimedOutItemsInARowStopTheRunAndStayInN(t *testing.T) {
	dir := t.TempDir()
	var body strings.Builder
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&body, `{"id": "kmmlu/x/%d", "subject": "x", "question": "q%d", "options": ["w", "x", "y", "z"], "answer": "A"}`+"\n", i, i)
	}
	if err := os.WriteFile(filepath.Join(dir, "kmmlu.jsonl"), []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		if n <= 2 {
			return 200, chatReply("A", "", "stop", 30, nil)
		}
		time.Sleep(300 * time.Millisecond)
		return 200, chatReply("A", "", "stop", 30, nil)
	})
	opts := defaultOpts(t, s, dir)
	opts.RequestTimeout = 40 * time.Millisecond
	tp, err := Run(context.Background(), opts)
	var stopped *Stopped
	if !errors.As(err, &stopped) || tp == nil {
		t.Fatalf("tape %v err %v, want a Stopped with a partial tape", tp != nil, err)
	}
	if !strings.Contains(stopped.Reason, "5 errors in a row") || !strings.Contains(stopped.Reason, "per-item wall limit") {
		t.Errorf("stopped %+v", stopped)
	}
	row := tp.Summary.Eval.Suites[0]
	if len(tp.Evals) != 7 || row.N != 7 || row.Correct != 2 || row.Errors != 0 || row.Metrics["timed_out"] != 5 {
		t.Errorf("records %d row %+v: the five timeouts are in n and wrong", len(tp.Evals), row)
	}
}

// A kogen row counts the item under its family's scorer, and the all row
// counts it: it is in N and not correct. The verdict rows (stay, clean,
// health) do not.
//
// Re-pinned 2026-12-07 (ttfix, the review of ttbudget). The test said every
// verdict row counts it too, and none passes it ("a reply that never came is
// not a healthy one"). Derivation: stay, clean and health are verdicts every
// REPLY gets, and the health row is the engine's byte defects (the card prints
// "byte_faults 0 over N replies, K clean"); an item that timed out has no
// reply, so it has no verdict, and counting it as a failed one read a slow model
// as an unhealthy engine. It is counted where the score is (the all and family
// rows) and in the timed_out count. FAIL-first: the old code gave the health
// row n=12 with 11 clean (TestAKogenTimeoutIsNotAnUnhealthyReply).
func TestATimedOutKogenItemStaysInEveryRow(t *testing.T) {
	items := kogen.Items()
	slow := items[3].ID
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		if n == 4 {
			time.Sleep(400 * time.Millisecond)
		}
		return 200, chatReply("한국어로 차분하게 설명하겠습니다. 먼저 기본 개념을 살펴봅니다.", "", "stop", 60+n, nil)
	})
	opts := defaultOpts(t, s, t.TempDir())
	opts.Suites, opts.Limit, opts.RequestTimeout = []string{SuiteKogen}, 12, 60*time.Millisecond
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	var rec tape.EvalRecord
	for _, r := range tp.Evals {
		if r.ItemID == slow {
			rec = r
		}
	}
	if rec.ItemID != slow || rec.Error != "" || rec.Metrics["timed_out"] != 1 || len(rec.Scores) == 0 {
		t.Fatalf("record %+v", rec)
	}
	for k, v := range rec.Scores {
		if v {
			t.Errorf("a timed-out item passes %q: %v", k, rec.Scores)
		}
	}
	for _, row := range tp.Summary.Eval.Suites {
		if row.Errors != 0 {
			t.Errorf("row %+v: no error", row)
		}
		if row.Family == "" && row.Variant == "" && row.N != 12 {
			t.Errorf("row %+v: the all row counts every item", row)
		}
		if row.Variant != "" && row.N != 11 {
			t.Errorf("row %+v: a verdict row is over the 11 replies, the timed-out item has none", row)
		}
		if row.Family == rec.Family && row.Variant == "" && row.Metrics["timed_out"] != 1 {
			t.Errorf("its family row says %v timed out", row.Metrics["timed_out"])
		}
	}
	all := tp.Summary.Eval.Suites[0]
	if all.Metrics["timed_out"] != 1 || all.Metrics[MetricReplies] != 11 {
		t.Errorf("all row: timed_out %v, replies %v (a reply that never came is not a reply)", all.Metrics["timed_out"], all.Metrics[MetricReplies])
	}
}

// kmmluDir is a data directory of n KMMLU items, q0 .. q<n-1>, all "A".
func kmmluDir(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	var body strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&body, `{"id": "kmmlu/x/%d", "subject": "x", "question": "q%d", "options": ["w", "x", "y", "z"], "answer": "A"}`+"\n", i, i)
	}
	if err := os.WriteFile(filepath.Join(dir, "kmmlu.jsonl"), []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A run in which every item timed out is a result, 0 of N (ttfix, 2026-12-07,
// the review of ttbudget). Before, "answered" counted only the items that got a
// reply, so a run of timeouts left no tape and said "no item was asked", and
// the hours it had spent were lost.
func TestARunOfOnlyTimedOutItemsKeepsItsTape(t *testing.T) {
	s := newStub(t, `{}`, func(string, int) (int, string) {
		time.Sleep(300 * time.Millisecond) // far past the limit; the client has gone
		return 200, chatReply("A", "", "stop", 30, nil)
	})
	opts := defaultOpts(t, s, tinyDir(t))
	opts.RequestTimeout = 40 * time.Millisecond
	tp, err := Run(context.Background(), opts)
	if err != nil || tp == nil {
		t.Fatalf("tape %v err %v: a run that timed out on every item still has its tape", tp != nil, err)
	}
	row := tp.Summary.Eval.Suites[0]
	if row.N != 4 || row.Correct != 0 || row.Errors != 0 || row.Metrics["timed_out"] != 4 {
		t.Errorf("row %+v: 0 of 4, four timed out, no error", row)
	}
}

// The five-in-a-row stop is no different: the stop stands, and the tape holds
// the five timed-out items although none was correct and none was answered.
func TestTheStopAfterFiveTimeoutsLeavesATapeWhenNoItemWasCorrect(t *testing.T) {
	s := newStub(t, `{}`, func(string, int) (int, string) {
		time.Sleep(300 * time.Millisecond)
		return 200, chatReply("A", "", "stop", 30, nil)
	})
	opts := defaultOpts(t, s, kmmluDir(t, 12))
	opts.RequestTimeout = 40 * time.Millisecond
	tp, err := Run(context.Background(), opts)
	var stopped *Stopped
	if !errors.As(err, &stopped) || tp == nil {
		t.Fatalf("tape %v err %v, want a Stopped with the tape of the five", tp != nil, err)
	}
	row := tp.Summary.Eval.Suites[0]
	if len(tp.Evals) != 5 || row.N != 5 || row.Correct != 0 || row.Metrics["timed_out"] != 5 {
		t.Errorf("records %d row %+v", len(tp.Evals), row)
	}
	if !strings.Contains(stopped.Reason, "per-item wall limit") {
		t.Errorf("the stop does not say what the five were: %q", stopped.Reason)
	}
}

// A run that failed otherwise names the first item's error, not a later one's,
// and is not "nothing was asked".
func TestARunWithNoCountedItemNamesTheFirstItemsError(t *testing.T) {
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		return 400, fmt.Sprintf("failure-of-request-%d", n)
	})
	tp, err := Run(context.Background(), defaultOpts(t, s, tinyDir(t)))
	if tp != nil || !errors.Is(err, recorder.ErrAllStreamsFailed) || errors.Is(err, ErrNothingAsked) {
		t.Fatalf("tape %v err %v", tp != nil, err)
	}
	if !strings.Contains(err.Error(), "failure-of-request-1") || strings.Contains(err.Error(), "failure-of-request-2") {
		t.Errorf("the error does not name the first item's: %v", err)
	}
}

// A run that asked nothing says so: it is not a server that answered no item.
func TestARunThatAskedNothingSaysSo(t *testing.T) {
	s := newStub(t, `{}`, func(string, int) (int, string) { return 200, chatReply("A", "", "stop", 30, nil) })
	opts := defaultOpts(t, s, tinyDir(t))
	opts.Budget = time.Nanosecond
	tp, err := Run(context.Background(), opts)
	if tp != nil || !errors.Is(err, ErrNothingAsked) || errors.Is(err, recorder.ErrAllStreamsFailed) {
		t.Fatalf("tape %v err %v, want ErrNothingAsked and not all-streams-failed", tp != nil, err)
	}
	if !strings.Contains(err.Error(), "no item was asked") || !strings.Contains(err.Error(), "budget") {
		t.Errorf("the error does not say that nothing was asked, and why: %v", err)
	}
	if len(s.bodies) != 0 {
		t.Errorf("%d requests reached the server", len(s.bodies))
	}
}

// kogenTimeoutRun asks 12 kogen items; the 4th gets no reply within the limit.
// reply is the content every other item answers.
func kogenTimeoutRun(t *testing.T, reply string) *tape.Tape {
	t.Helper()
	s := newStub(t, `{}`, func(p string, n int) (int, string) {
		if n == 4 {
			time.Sleep(400 * time.Millisecond)
		}
		return 200, chatReply(reply, "", "stop", 60+n, nil)
	})
	opts := defaultOpts(t, s, t.TempDir())
	opts.Suites, opts.Limit, opts.RequestTimeout = []string{SuiteKogen}, 12, 60*time.Millisecond
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return tp
}

// A kogen item that timed out is no unhealthy reply (ttfix, 2026-12-07). The
// health row is the engine's byte defects over the replies; every reply here
// is clean, so every one of the 11 is clean, and the engine-health line on the
// card says 0 faults over 11 replies and 11 clean. Before, the health row was
// over 12, with 11 clean, and read as a defect nobody had seen.
func TestAKogenTimeoutIsNotAnUnhealthyReply(t *testing.T) {
	tp := kogenTimeoutRun(t, "한국어로 차분하게 설명하겠습니다. 먼저 기본 개념을 살펴봅니다.")
	for _, row := range tp.Summary.Eval.Suites {
		if row.Variant != kogen.Health {
			continue
		}
		if row.N != 11 || row.Correct != 11 || row.Metrics["byte_faults"] != 0 {
			t.Errorf("health row %+v: 11 replies, all clean, no fault", row)
		}
	}
	out := card.Text(&tp.Summary)
	if flat := strings.Join(strings.Fields(out), " "); !strings.Contains(flat, "engine health: byte_faults 0 over 11 replies, 11 replies clean") {
		t.Errorf("the health line:\n%s", out)
	}
}

// The kogen means are over the items that have the measure (ttfix,
// 2026-12-07): the replies. A timed-out item has none, so it does not pull
// every mean down by its share of N. Every reply here holds one control
// character, which is one byte fault, so the mean of byte_faults is 1 on every
// row that has a reply; before, it was 11/12 on the all row.
func TestKogenMeansAreOverTheAnsweredItems(t *testing.T) {
	tp := kogenTimeoutRun(t, "한국어로 차분하게 설명하겠습니다.\x01 먼저 기본 개념을 살펴봅니다.")
	if f := kogen.Score(kogen.Items()[0], "한국어로 차분하게 설명하겠습니다.\x01 먼저 기본 개념을 살펴봅니다.", "stop").Metrics["byte_faults"]; f != 1 {
		t.Fatalf("fixture: one control character is %v faults, not 1", f)
	}
	rows := 0
	for _, row := range tp.Summary.Eval.Suites {
		answered := row.N - int(row.Metrics["timed_out"])
		if row.Variant != "" {
			answered = row.N // a verdict row never counted the timed-out item
		}
		if answered == 0 {
			continue
		}
		rows++
		if got := row.Metrics["byte_faults"]; got != 1 {
			t.Errorf("row kogen/%s/%s: mean byte_faults %v over %d items of which %v timed out, want 1", row.Family, row.Variant, got, row.N, row.Metrics["timed_out"])
		}
	}
	if rows < 5 {
		t.Errorf("only %d rows checked", rows)
	}
}
