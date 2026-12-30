package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// eval and agent answer -o json with one document (eval090, 2026-12-30).

// oneObject decodes stdout as exactly one JSON object.
func oneObject(t *testing.T, stdout string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, stdout)
	}
	return doc
}

// printsItsCard checks a run printed under format: stdout is what card prints
// for the tape it wrote, byte for byte, and the path is on stderr.
func printsItsCard(t *testing.T, out, format, stdout, stderr string) *tape.Tape {
	t.Helper()
	tp, path := firstTape(t, out)
	if _, again, _ := exec(t, "card", path, "-o", format); stdout != again || stdout == "" {
		t.Errorf("-o %s is not what card prints for the tape:\n%s\n--- card\n%s", format, stdout, again)
	}
	if !strings.Contains(stderr, "  tape  "+tildePath(path)+"\n") {
		t.Errorf("stderr does not name the tape %s:\n%s", path, stderr)
	}
	return tp
}

func TestEvalRunPrintsOneDocument(t *testing.T) {
	hermetic(t)
	data := evalData(t)
	for _, format := range []string{"json", "md"} {
		srv, _ := evalServer(t, bothProps, rightAnswers)
		out := t.TempDir()
		code, stdout, stderr := exec(t, "eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", data, "--out", out, "-o", format)
		if code != exitOK {
			t.Fatalf("exit %d\n%s", code, stderr)
		}
		printsItsCard(t, out, format, stdout, stderr)
		if !strings.Contains(stderr, "kmmlu 3/3 correct=3") {
			t.Errorf("the progress is not on stderr:\n%s", stderr)
		}
		if format == "json" {
			if doc := oneObject(t, stdout); doc["mode"] != "eval" || doc["error"] != nil {
				t.Errorf("the object: %v", doc)
			}
		}
	}
}

// A run the server ended keeps its exit code and prints what it kept, once.
func TestEvalStoppedRunPrintsOneDocument(t *testing.T) {
	hermetic(t)
	srv, _ := evalServer(t, bothProps, func(n int32) (int, string) {
		if n <= 3 {
			return letter("A")
		}
		return 400, "nope"
	})
	out := t.TempDir()
	code, stdout, stderr := exec(t, "eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", evalData12(t), "--out", out, "-o", "json")
	if code != exitStreams || !strings.Contains(stderr, "toktape eval: stopped after 8 of 12 items") {
		t.Errorf("exit %d, want %d\n%s", code, exitStreams, stderr)
	}
	if doc := oneObject(t, stdout); doc["error"] != nil {
		t.Errorf("the run's object holds an error: %v", doc["error"])
	}
	if tp := printsItsCard(t, out, "json", stdout, stderr); len(tp.Evals) != 8 {
		t.Errorf("%d records", len(tp.Evals))
	}
}

// Every way a run or a comparison fails before it has a result is one error
// object, as it is for the other verbs.
func TestEvalFailuresAnswerInJSON(t *testing.T) {
	a, b := twoEvalTapes(t)
	refusing, _ := evalServer(t, bothProps, func(int32) (int, string) { return 400, "no" })
	gone, _ := evalServer(t, bothProps, rightAnswers)
	gone.Close()
	data := evalData(t)
	other, _ := evalServer(t, bothProps, rightAnswers)
	off := t.TempDir()
	if code, _, stderr := exec(t, "eval", "--url", other.URL, "--suite", "kmmlu", "--data-dir", data, "--out", off, "--thinking", "off"); code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	_, thinkingOff := firstTape(t, off)
	for name, c := range map[string]struct {
		code int
		args []string
	}{
		"usage":             {exitUsage, []string{"--limit", "-1"}},
		"two formats":       {exitUsage, []string{"--markdown"}},
		"unreachable":       {exitUnreachable, []string{"--url", gone.URL, "--suite", "kmmlu", "--data-dir", data}},
		"no item answered":  {exitStreams, []string{"--url", refusing.URL, "--suite", "kmmlu", "--data-dir", data}},
		"nothing asked":     {exitUsage, []string{"--url", other.URL, "--suite", "kmmlu", "--data-dir", data, "--budget", "1ns"}},
		"paired, one file":  {exitUsage, []string{"--paired", a}},
		"paired, two modes": {exitUsage, []string{"--paired", a, thinkingOff}},
		"table, two modes":  {exitUsage, []string{"--table", a, b, thinkingOff}},
	} {
		code, stdout, stderr := exec(t, append([]string{"eval", "-o", "json", "--out", t.TempDir()}, c.args...)...)
		var got errorReport
		if err := json.Unmarshal([]byte(stdout), &got); err != nil || code != c.code || got.Error.Exit != code || got.Error.Code != exitCodeNames[code] {
			t.Errorf("%s: exit %d, want %d and its error object (%v)\n%s%s", name, code, c.code, err, stdout, stderr)
		}
	}
}

func TestAgentRunPrintsOneDocument(t *testing.T) {
	agentOnHost(t)
	for _, format := range []string{"json", "jsonl"} {
		srv, _ := agentServer(t, agentProps, solvesAll, nil)
		out := t.TempDir()
		code, stdout, stderr := exec(t, "agent", "--url", srv.URL, "--tasks", "tool-io-2", "--out", out, "-o", format)
		if code != exitOK || !strings.Contains(stderr, "agent 1/1 solved=1") {
			t.Fatalf("exit %d\n%s", code, stderr)
		}
		oneObject(t, stdout)
		printsItsCard(t, out, format, stdout, stderr)
	}
}

func TestAgentStoppedRunPrintsOneDocument(t *testing.T) {
	agentOnHost(t)
	srv, _ := agentServer(t, agentProps, solvesAll, func(n int32, w http.ResponseWriter, _ *http.Request) bool {
		if n > 2 {
			http.Error(w, "gone", http.StatusInternalServerError)
		}
		return n > 2
	})
	out := t.TempDir()
	code, stdout, stderr := exec(t, "agent", "--url", srv.URL, "--tasks", "tool-io-2,tool-io", "--trials", "2", "--out", out, "-o", "json")
	if code != exitStreams {
		t.Errorf("exit %d, want %d\n%s", code, exitStreams, stderr)
	}
	printsItsCard(t, out, "json", stdout, stderr)
}

// The pair's object holds what its table prints.
func TestEvalPairedAsJSONAndMarkdown(t *testing.T) {
	a, b := twoEvalTapes(t)
	tpa, _ := tape.Read(a)
	tpb, _ := tape.Read(b)
	tpb.Summary.Concurrency = 4
	if err := tape.Write(b, tpb); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := exec(t, "eval", "--paired", a, b, "-o", "json")
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	doc := oneObject(t, stdout)
	want := `{"a":{"label":"engine-a","run_id":"` + tpa.Summary.ID + `"},"b":{"label":"engine-b","run_id":"` + tpb.Summary.ID + `"},` +
		`"notes":["Items in flight differ: engine-a 1, engine-b 4. A server that batches streams may answer differently than one stream at a time."],` +
		`"rows":[{"a_minus_b_points":66.66666666666667,"both":1,"mcnemar_p":0.5,"n":3,"neither":0,"only_a":2,"only_b":0,"score_a_pct":100,"score_b_pct":33.333333333333336,"suite":"kmmlu"}]}`
	if got, _ := json.Marshal(doc); string(got) != want {
		t.Errorf("the object:\n%s\nwant\n%s", got, want)
	}

	_, text, _ := exec(t, "eval", "--paired", a, b)
	if !strings.Contains(text, "| kmmlu | 3 | 1 | 2 | 0 | 0 | 100.0 % | 33.3 % | +66.7 | 0.500 |\n\nItems in flight differ: engine-a 1, engine-b 4.") {
		t.Errorf("the table:\n%s", text)
	}
	for _, flag := range [][]string{{"--markdown"}, {"-o", "md"}} {
		if code, md, stderr := exec(t, append([]string{"eval", "--paired", a, b}, flag...)...); code != exitOK || md != text {
			t.Errorf("%v: exit %d, not the table\n%s%s", flag, code, md, stderr)
		}
	}
}

// At the common budget the object names it, and counts what the pair left out.
func TestEvalPairedJSONAtTheCommonBudget(t *testing.T) {
	hermetic(t)
	data := evalData(t)
	run := func(cap string, tokens int) string {
		srv, _ := bodyServer(t, levelProps, func(n int) string { return chatJSON(string("BCD"[(n-1)%3]), "", "stop", tokens, 0) })
		out := t.TempDir()
		if code, _, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", data, "--out", out, "--max-tokens", cap); code != exitOK {
			t.Fatalf("exit %d\n%s", code, stderr)
		}
		_, path := firstTape(t, out)
		return path
	}
	// the larger cap's server reports no length on item 1
	small, large := run("1000", 100), run("2000", 100)
	tp, err := tape.Read(large)
	if err != nil {
		t.Fatal(err)
	}
	tp.Evals[0].CompletionTokens = 0
	if err := tape.Write(large, tp); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := exec(t, "eval", "--paired", small, large, "--allow-cap-bound", "-o", "json")
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	doc := oneObject(t, stdout)
	row := doc["rows"].([]any)[0].(map[string]any)
	notes := doc["notes"].([]any)
	if doc["budget"] != 1000.0 || row["unplaced"] != 1.0 || row["n"] != 2.0 || len(notes) != 1 || !strings.HasPrefix(notes[0].(string), "Left out of the pair, by suite: kmmlu 1.") {
		t.Errorf("the object: %v", doc)
	}
	if code, stdout, _ = exec(t, "eval", "--paired", small, large, "-o", "json"); code != exitUsage || !strings.Contains(stdout, `"code":"usage"`) || !strings.Contains(stdout, "--allow-cap-bound") {
		t.Errorf("a cap-bound pair: exit %d\n%s", code, stdout)
	}
}
