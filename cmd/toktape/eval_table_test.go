package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/tape"
)

// relabel rewrites a tape's model file, quant and tag, and what a comparison
// does not read is left as the run wrote it.
func relabel(t *testing.T, path, file, quant, tag string) {
	t.Helper()
	tp, err := tape.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	tp.Summary.Model.FileName, tp.Summary.Model.Path, tp.Summary.Model.Quant, tp.Summary.Tag = file, "/m/"+file, quant, tag
	if err := tape.Write(path, tp); err != nil {
		t.Fatal(err)
	}
}

func TestEvalTablePrintsARowPerTape(t *testing.T) {
	a, b := twoEvalTapes(t) // a answers all three right, b the third only
	relabel(t, a, "m-Q8_0.gguf", "Q8_0", "")
	relabel(t, b, "m.gguf", "Q2_K", "")
	code, stdout, stderr := exec(t, "eval", "--table", a, b, b)
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	lines := strings.Split(stdout, "\n")
	find := func(want string) string {
		for _, l := range lines {
			if strings.Contains(l, want) {
				return strings.Join(strings.Fields(l), " ")
			}
		}
		t.Fatalf("no line with %q:\n%s", want, stdout)
		return ""
	}
	if got := find("SUITE"); got != "SUITE FILE N SCORE 95 % INTERVAL DIFF ONLY BASE ONLY THIS MCNEMAR P MEDIAN TOK" {
		t.Errorf("header %q", got)
	}
	if got := find("(baseline)"); got != "kmmlu m-Q8_0 (baseline) 3 100.0 % [43.9, 100.0] - - - - 1" {
		t.Errorf("baseline row %q", got)
	}
	// the quant is added to a name that does not carry it; the suite is named once
	if got := find("m Q2_K"); !strings.HasPrefix(got, "m Q2_K (") || !strings.HasSuffix(got, "3 33.3 % [6.1, 79.2] -66.7 2 0 0.500 1") {
		t.Errorf("row %q", got)
	}
	find("2 comparisons: the p values are not corrected for the number of comparisons.")
}

func TestEvalTableAsJSONAndMarkdown(t *testing.T) {
	a, b := twoEvalTapes(t)
	code, stdout, stderr := exec(t, "eval", "--table", a, b, "-o", "json")
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	var got eval.EvalTable
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("not one JSON object: %v\n%s", err, stdout)
	}
	if len(got.Rows) != 2 || got.Rows[1].Versus == nil || got.Rows[1].Versus.OnlyBaseline != 2 || got.Rows[1].Versus.P != 0.5 || got.Rows[0].Versus != nil || !got.Rows[0].Baseline || got.Comparisons != 1 {
		t.Errorf("table %+v", got)
	}
	// two runs of one file: the tag tells them apart
	if got.Baseline != "stub Q4_K_M (engine-a)" || got.Rows[1].Label != "stub Q4_K_M (engine-b)" {
		t.Errorf("labels %q and %q", got.Baseline, got.Rows[1].Label)
	}

	_, md, _ := exec(t, "eval", "--table", "--markdown", a, b)
	if !strings.Contains(md, "| kmmlu | stub Q4_K_M (engine-b) | 3 | 33.3 % | [6.1, 79.2] | -66.7 | 2 | 0 | 0.500 | 1 |") {
		t.Errorf("markdown:\n%s", md)
	}
	if _, same, _ := exec(t, "eval", "--table", "-o", "md", a, b); same != md {
		t.Errorf("-o md is not --markdown:\n%s\n%s", same, md)
	}
}

func TestEvalTableLabelsFallBackToTheRunID(t *testing.T) {
	mk := func(id, tag string) *tape.Tape {
		return &tape.Tape{Summary: tape.RunSummary{ID: id, Tag: tag, Model: tape.ModelInfo{FileName: "m.gguf", Quant: "Q4_0"}}}
	}
	got := evalTableLabels([]*tape.Tape{mk("r1", ""), mk("r2", ""), mk("r3", "x")})
	if want := "m Q4_0 (r1),m Q4_0 (r2),m Q4_0 (x)"; strings.Join(got, ",") != want {
		t.Errorf("labels %v, want %s", got, want)
	}
	if got := evalTableLabels([]*tape.Tape{{Summary: tape.RunSummary{ID: "r"}}}); got[0] != "?" {
		t.Errorf("an unknown model is ?: %v", got)
	}
}

func TestEvalTableRefusals(t *testing.T) {
	a, b := twoEvalTapes(t)
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"one tape":       {[]string{"eval", "--table", a}, "one or more to compare with it"},
		"with paired":    {[]string{"eval", "--table", "--paired", a, b}, "pass one"},
		"two formats":    {[]string{"eval", "--table", "--markdown", "-o", "json", a, b}, "two formats"},
		"unknown format": {[]string{"eval", "--table", "-o", "csv", a, b}, "eval takes -o json or md"},
		// Re-pinned 2026-12-30 (eval090): three rows here said that --markdown
		// and -o are refused without --table. A run and --paired take both now
		// (eval_json_test.go), so what is refused is a format eval does not have.
		"unknown format, a run":   {[]string{"eval", "-o", "csv"}, "eval takes -o json or md"},
		"unknown format, paired":  {[]string{"eval", "--paired", a, b, "-o", "jsonl"}, "eval takes -o json or md"},
		"two formats, paired":     {[]string{"eval", "--paired", "--markdown", "-o", "json", a, b}, "two formats"},
		"missing file":            {[]string{"eval", "--table", a, "none.toktape"}, "none.toktape"},
		"parallel 0":              {[]string{"eval", "--parallel", "0"}, "--parallel 0"},
		"allow-cap-bound, no use": {[]string{"eval", "--allow-cap-bound"}, "--paired and --table"},
	} {
		code, stdout, stderr := exec(t, c.args...)
		if code != exitUsage || !strings.Contains(stdout+stderr, c.want) {
			t.Errorf("%s: exit %d, want %d and %q\n%s%s", name, code, exitUsage, c.want, stdout, stderr)
		}
	}

	tp, err := tape.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	tp.Summary.Eval.Thinking = tape.ThinkingOff
	if err := tape.Write(b, tp); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := exec(t, "eval", "--table", a, b)
	if code != exitUsage || stdout != "" || !strings.Contains(stderr, "different thinking modes") {
		t.Errorf("thinking modes: exit %d\n%s%s", code, stdout, stderr)
	}
}

// --parallel is on the card and in the tape, and the two comparisons name a
// difference in it without refusing.
func TestEvalParallelIsRecordedAndNamed(t *testing.T) {
	hermetic(t)
	data := evalData(t)
	run := func(tag string, args ...string) (path, stdout string) {
		var here sync.WaitGroup
		here.Add(3)
		held := len(args) > 0
		mux := http.NewServeMux()
		mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, bothProps) })
		mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"stub.gguf"}]}`) })
		mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
			if held {
				// answered only once all three items are in flight
				here.Done()
				all := make(chan struct{})
				go func() { here.Wait(); close(all) }()
				select {
				case <-all:
				case <-time.After(5 * time.Second):
					t.Error("three items were never in flight together")
				}
			}
			_, body := letter("B")
			fmt.Fprint(w, body)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		out := t.TempDir()
		code, stdout, stderr := exec(t, append([]string{"eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", data, "--out", out, "--tag", tag}, args...)...)
		if code != exitOK {
			t.Fatalf("%s: exit %d\n%s", tag, code, stderr)
		}
		_, path = firstTape(t, out)
		return path, stdout
	}
	one, card1 := run("one")
	three, card3 := run("three", "--parallel", "3")
	if strings.Contains(card1, "in flight") || !strings.Contains(card3, "Parallel      3 items in flight") {
		t.Errorf("the cards:\n%s\n%s", card1, card3)
	}
	tp, err := tape.Read(three)
	if err != nil {
		t.Fatal(err)
	}
	if tp.Summary.Concurrency != 3 {
		t.Errorf("the tape records %d", tp.Summary.Concurrency)
	}
	for _, verb := range []string{"--paired", "--table"} {
		code, stdout, stderr := exec(t, "eval", verb, one, three)
		if code != exitOK || !strings.Contains(stdout, "Items in flight differ: ") {
			t.Errorf("%s: exit %d\n%s%s", verb, code, stdout, stderr)
		}
		if code, stdout, _ = exec(t, "eval", verb, one, one); code != exitOK || strings.Contains(stdout, "Items in flight") {
			t.Errorf("%s of equal runs: exit %d\n%s", verb, code, stdout)
		}
	}
	// card re-prints the tape with the same line
	if _, again, _ := exec(t, "card", three); !strings.Contains(again, "3 items in flight") {
		t.Errorf("card:\n%s", again)
	}
}
