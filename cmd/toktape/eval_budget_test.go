package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/budget"
	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/tape"
)

// The cap and the budget (2026-12-07), through the real command.

func TestEvalMaxTokensIsAutoOrANumber(t *testing.T) {
	hermetic(t)
	data := evalData(t)
	for _, c := range []struct {
		args []string
		want float64
	}{
		{nil, eval.CapCeiling},
		{[]string{"--max-tokens", "auto"}, eval.CapCeiling},
		{[]string{"--max-tokens", "5000"}, 5000},
	} {
		srv, bodies := bodyServer(t, levelProps, func(int) string { return chatJSON("B", "", "stop", 1, 0) })
		args := append([]string{"eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", data, "--out", t.TempDir()}, c.args...)
		if code, _, stderr := exec(t, args...); code != exitOK {
			t.Fatalf("%v: exit %d\n%s", c.args, code, stderr)
		}
		if got := bodies()[0]["max_tokens"]; got != c.want {
			t.Errorf("%v: max_tokens %v, want %v", c.args, got, c.want)
		}
	}
	for _, bad := range []string{"0", "-5", "many", ""} {
		code, _, stderr := exec(t, "eval", "--max-tokens", bad)
		if code != exitUsage || !strings.Contains(stderr, "use a positive number of tokens, or auto") {
			t.Errorf("--max-tokens %q: exit %d\n%s", bad, code, stderr)
		}
	}
}

func TestEvalAutoCapSaysItsCapOnStderr(t *testing.T) {
	hermetic(t)
	srv, _ := bodyServer(t, `{"default_generation_settings":{"n_ctx":6000},"thinking_off":"both"}`, func(int) string { return chatJSON("B", "", "stop", 1, 0) })
	code, stdout, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", evalData(t), "--out", t.TempDir())
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "max_tokens auto: 5") || !strings.Contains(stderr, "the server's context 6000") {
		t.Errorf("stderr does not say how the cap was fitted:\n%s", stderr)
	}
	if !strings.Contains(strings.Join(strings.Fields(stdout), " "), "max_tokens auto set 5") {
		t.Errorf("the card does not carry the lowered cap:\n%s", stdout)
	}
}

func TestEvalHelpNamesTheBudgetCurveAndTheCapBoundRules(t *testing.T) {
	_, out, _ := exec(t, "eval", "--help")
	for _, want := range []string{"--max-tokens N|auto", "--allow-cap-bound", "budget curve", "cap-bound", "5 % of n", "4096"} {
		if !strings.Contains(out, want) {
			t.Errorf("the help lacks %q:\n%s", want, out)
		}
	}
}

// Two runs under the 4096 floor are cap-bound by it: the pair is refused by
// name, and compared at the common budget only with --allow-cap-bound.
func TestEvalPairedRefusesCapBoundRowsUnlessAllowed(t *testing.T) {
	hermetic(t)
	data := evalData(t)
	run := func(cap string) string {
		srv, _ := bodyServer(t, levelProps, func(n int) string { return chatJSON(string("BCD"[(n-1)%3]), "", "stop", 100*n, 0) })
		out := t.TempDir()
		if code, _, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", data, "--out", out, "--max-tokens", cap); code != exitOK {
			t.Fatalf("exit %d\n%s", code, stderr)
		}
		_, path := firstTape(t, out)
		return path
	}
	a, b := run("1000"), run("2000")
	code, _, stderr := exec(t, "eval", "--paired", a, b)
	if code != exitUsage || !strings.Contains(stderr, "cap-bound") || !strings.Contains(stderr, "--allow-cap-bound") {
		t.Errorf("refusal: exit %d\n%s", code, stderr)
	}
	code, out, stderr := exec(t, "eval", "--paired", a, b, "--allow-cap-bound")
	if code != exitOK || !strings.Contains(out, "at the common budget of 1000 output tokens") || !strings.Contains(out, "| kmmlu | 3 |") {
		t.Errorf("allowed: exit %d\n%s%s", code, out, stderr)
	}
	// the flag belongs to --paired
	if code, _, stderr := exec(t, "eval", "--allow-cap-bound"); code != exitUsage || !strings.Contains(stderr, "is for --paired") {
		t.Errorf("exit %d\n%s", code, stderr)
	}
	// two runs with room are paired by their headlines, flag or no flag
	big := func() string {
		srv, _ := bodyServer(t, levelProps, func(n int) string { return chatJSON(string("BCD"[(n-1)%3]), "", "stop", 100*n, 0) })
		out := t.TempDir()
		if code, _, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", data, "--out", out, "--max-tokens", "8192"); code != exitOK {
			t.Fatalf("exit %d\n%s", code, stderr)
		}
		_, path := firstTape(t, out)
		return path
	}
	if code, out, stderr := exec(t, "eval", "--paired", big(), big()); code != exitOK || strings.Contains(out, "common budget") {
		t.Errorf("not cap-bound: exit %d\n%s%s", code, out, stderr)
	}
}

// A tape from before the curve: `card` prints the curve its records hold,
// up to its own cap, and the tape file is not rewritten.
func TestCardPrintsTheCurveOfATapeFromBeforeIt(t *testing.T) {
	hermetic(t)
	srv, _ := bodyServer(t, levelProps, func(n int) string { return chatJSON(string("BCD"[(n-1)%3]), "", "stop", 700*n, 0) })
	out := t.TempDir()
	if code, _, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", evalData(t), "--out", out, "--max-tokens", "2048"); code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	tp, path := firstTape(t, out)
	for i := range tp.Summary.Eval.Suites {
		m := tp.Summary.Eval.Suites[i].Metrics
		for k := range m {
			if strings.HasPrefix(k, budget.MetricWithin) || k == budget.MetricCurveCap || k == budget.MetricUnknown || k == budget.MetricP90 {
				delete(m, k)
			}
		}
	}
	tp.Summary.Eval.MaxTokens = 0
	if err := tape.Write(path, tp); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	code, stdout, stderr := exec(t, "card", path)
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	// 700, 1400, 2100 tokens: the third is over the cap of 2048 but the fake
	// server sent it with finish=stop, and the headline scored it right.
	//
	// Re-pinned 2026-12-07 (ttfix, the review of ttbudget). The assertion said
	// "2k 66.7 % (cap)": the over-reported item was excluded at the cap, so the
	// last point read 2 of 3 under a headline of 3 of 3. Derivation: the curve's
	// last point IS the headline (round ttbudget's rule, standard item 10), the
	// headline counts every correct item that was not cut whatever
	// completion_tokens says, so at b >= cap the length does not decide
	// (budget.Item.Within); 1k keeps the length (700 only: 33.3 %). FAIL-first:
	// TestTheCurveEndsAtTheHeadlineWhenTheServerOverReportsTokens and
	// budget's TestWithin fail on the old rule.
	flat := strings.Join(strings.Fields(strings.ReplaceAll(stdout, "│", " ")), " ")
	if !strings.Contains(flat, "kmmlu: 1k 33.3 % · 2k 100.0 % (cap)") {
		t.Errorf("the older tape's curve:\n%s", stdout)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) || filepath.Ext(path) != tape.Ext {
		t.Error("card rewrote the tape")
	}
}

// A run that timed out on every item has a tape (ttfix, 2026-12-07): 0 of N,
// the timed_out count on the card, exit 0. Before, the run said "answered no
// item", exit 3, and wrote nothing.
func TestEvalOfOnlyTimedOutItemsWritesItsTapeAndSaysTheyTimedOut(t *testing.T) {
	hermetic(t)
	srv, _ := evalServer(t, bothProps, func(int32) (int, string) {
		time.Sleep(300 * time.Millisecond) // past the 40 ms limit; the client has gone
		return letter("B")
	})
	out := t.TempDir()
	code, stdout, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", evalData(t), "--out", out, "--request-timeout", "40ms")
	if code != exitOK {
		t.Fatalf("exit %d, want %d\n%s", code, exitOK, stderr)
	}
	tp, _ := firstTape(t, out)
	if row := tp.Summary.Eval.Suites[0]; row.N != 3 || row.Correct != 0 || row.Metrics["timed_out"] != 3 {
		t.Errorf("row %+v: 0 of 3, three timed out", row)
	}
	if !strings.Contains(strings.Join(strings.Fields(stdout), " "), "3 got no reply within the per-item wall limit") {
		t.Errorf("the card does not say the items timed out:\n%s", stdout)
	}
}

// A budget that ends the run before its first item is no server that answered
// nothing: the message says that nothing was asked, and why.
func TestEvalWhoseBudgetEndsItBeforeTheFirstItemSaysNothingWasAsked(t *testing.T) {
	hermetic(t)
	srv, n := evalServer(t, bothProps, rightAnswers)
	out := t.TempDir()
	code, _, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", evalData(t), "--out", out, "--budget", "1ns")
	if code != exitUsage {
		t.Errorf("exit %d, want %d\n%s", code, exitUsage, stderr)
	}
	if !strings.Contains(stderr, "no item was asked") || !strings.Contains(stderr, "--budget") || strings.Contains(stderr, "answered no item") {
		t.Errorf("the message must say nothing was asked and name the budget:\n%s", stderr)
	}
	if n.Load() != 0 {
		t.Errorf("%d requests reached the server", n.Load())
	}
	if paths, _ := filepath.Glob(filepath.Join(out, "*"+tape.Ext)); len(paths) != 0 {
		t.Errorf("a run that asked nothing wrote %v", paths)
	}
}
