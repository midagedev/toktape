package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/card"
	"github.com/midagedev/toktape/internal/check"
	"github.com/midagedev/toktape/internal/check/checktest"
	"github.com/midagedev/toktape/internal/tape"
)

// recordCheck runs `toktape check` against a stub and returns what it
// printed, the tape's path and the tape.
func recordCheck(t *testing.T, opts ...checktest.Option) (stdout, stderr, path string, tp *tape.Tape) {
	t.Helper()
	hermetic(t)
	srv := checktest.New(t, opts...)
	dir := t.TempDir()
	code, stdout, stderr := exec(t, "check", "--url", srv.URL, "--out", dir)
	if code != exitOK {
		t.Fatalf("exit %d\nstderr:\n%s", code, stderr)
	}
	tapes, _ := filepath.Glob(filepath.Join(dir, "*"+tape.Ext))
	if len(tapes) != 1 {
		t.Fatalf("tapes = %v", tapes)
	}
	tp, err := tape.Read(tapes[0])
	if err != nil {
		t.Fatal(err)
	}
	return stdout, stderr, tapes[0], tp
}

// TestCheckRecordsACheckTape: a correct server gets a clean check tape and
// a card that says so, and every case is on stderr as it finishes.
func TestCheckRecordsACheckTape(t *testing.T) {
	hermetic(t)
	srv := checktest.New(t)
	dir := t.TempDir()
	code, stdout, stderr := exec(t, "check", "--url", srv.URL, "--out", dir, "--tag", "t1", "--note", "n1")
	if code != exitOK {
		t.Fatalf("exit %d\nstderr:\n%s", code, stderr)
	}
	tapes, _ := filepath.Glob(filepath.Join(dir, "*"+tape.Ext))
	if len(tapes) != 1 {
		t.Fatalf("tapes = %v", tapes)
	}
	tp, err := tape.Read(tapes[0])
	if err != nil {
		t.Fatal(err)
	}
	set, err := check.Default()
	if err != nil {
		t.Fatal(err)
	}
	s := &tp.Summary
	if !s.IsCheck() || s.HasTokenStream() || len(tp.Checks) != len(set.Cases) || len(tp.Requests) != 0 {
		t.Fatalf("mode %q, %d check records, %d requests", s.Mode, len(tp.Checks), len(tp.Requests))
	}
	if s.Tag != "t1" || s.Note != "n1" || s.ToktapeVersion != version {
		t.Errorf("labels %q %q version %q", s.Tag, s.Note, s.ToktapeVersion)
	}
	if c := s.Check; c == nil || c.Passed != len(set.Cases) || c.Errors != 0 || len(c.TemplateSuspects) != 0 {
		t.Errorf("summary %+v", c)
	}
	n := fmt.Sprint(len(set.Cases))
	for _, want := range []string{"Template", n + "/" + n, "no suspect", "cases@v1", "sha256 " + set.SHA256[:8], "Qwen3.5-35B-A3B", "tape", filepath.Base(tapes[0]), "n1"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the output lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "failed rules") || strings.Contains(stdout, "no answer") {
		t.Errorf("a clean run lists failures:\n%s", stdout)
	}
	for _, c := range set.Cases {
		if !strings.Contains(stderr, c.ID) {
			t.Errorf("no progress line for %s:\n%s", c.ID, stderr)
		}
	}
}

// TestCheckCardNamesTheSuspect is the card line of the round: a server that
// returns a tool call as text prints the pair, the pass count and what
// "suspect" means, and the failed rule is under the card in the case's own
// words.
func TestCheckCardNamesTheSuspect(t *testing.T) {
	stdout, stderr, _, tp := recordCheck(t, checktest.WithFaults(checktest.ToolCallAsText))
	n := len(tp.Checks)
	want := fmt.Sprintf("Template      %d/%d · suspect: tools (plain ✓ templated ✗)", n-1, n)
	if !strings.Contains(stdout, want) {
		t.Errorf("the card lacks %q:\n%s", want, stdout)
	}
	for _, want := range []string{"failed rules", "tools-templated", "tool_call: the reply has no tool_calls entry"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the output lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "FAIL tool_call") {
		t.Errorf("progress does not say which case failed and how:\n%s", stderr)
	}
	if tp.Summary.Check.TemplateSuspects[0] != "tools" || len(tp.Summary.Check.TemplateSuspects) != 1 {
		t.Errorf("suspects %v", tp.Summary.Check.TemplateSuspects)
	}
}

// TestCheckServerErrorIsNeitherAFailureNorHidden: a case the server errors
// on has a row of its own and the server's words under the card.
func TestCheckServerErrorIsNeitherAFailureNorHidden(t *testing.T) {
	stdout, stderr, _, tp := recordCheck(t, checktest.FailCase("Use the weather tool to get the current weather", 500, "slot is busy"))
	if tp.Summary.Check.Errors != 1 || len(tp.Summary.Check.TemplateSuspects) != 0 {
		t.Fatalf("summary %+v", tp.Summary.Check)
	}
	n := len(tp.Checks)
	for _, want := range []string{
		fmt.Sprintf("Template      %d/%d · no suspect", n-1, n-1),
		fmt.Sprintf("No answer     1 of %d cases · in no figure", n),
		"no answer\n  tool_result-templated", "HTTP 500", "slot is busy",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the output lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "tool_result-templated") || !strings.Contains(stderr, "no answer: HTTP 500") {
		t.Errorf("progress:\n%s", stderr)
	}
}

// TestCheckCardRendersFromTheTape: `toktape card` reads the summary alone and
// says what the run printed; the box is exactly CardWidth columns wide.
func TestCheckCardRendersFromTheTape(t *testing.T) {
	_, _, path, _ := recordCheck(t, checktest.WithFaults(checktest.DropSystem, checktest.MangleNonASCII))
	code, out, stderr := exec(t, "card", path)
	if code != exitOK {
		t.Fatalf("card: exit %d: %s", code, stderr)
	}
	// Two suspects do not fit the Template row beside the definition, so the
	// count and the definition stay there and the names get a row.
	for _, want := range []string{"Template      16/18 · 2 suspects (plain ✓ templated ✗)", "Suspects      system, non_ascii", "cases@v1", "toktape · github.com/midagedev/toktape"} {
		if !strings.Contains(out, want) {
			t.Errorf("the card lacks %q:\n%s", want, out)
		}
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := card.Width(line); w != card.CardWidth {
			t.Errorf("line %d is %d columns, want %d: %q", i, w, card.CardWidth, line)
		}
	}
	code, md, _ := exec(t, "card", path, "-o", "md")
	if code != exitOK || !strings.HasPrefix(md, "```text\n") || strings.Contains(md, "llama-bench") || strings.Contains(md, "Reproduce") {
		t.Errorf("card -o md: exit %d\n%s", code, md)
	}
	code, js, _ := exec(t, "card", path, "-o", "json")
	if code != exitOK || !strings.Contains(js, `"mode": "check"`) || !strings.Contains(js, `"template_suspects"`) || !strings.Contains(js, `"caveats": []`) {
		t.Errorf("card -o json: exit %d\n%s", code, js)
	}
}

// TestCheckRefusals: every invocation the verb rejects exits 1 and sends
// nothing.
func TestCheckRefusals(t *testing.T) {
	hermetic(t)
	srv := checktest.New(t, checktest.OpenAI("a:1", "b:2"))
	for name, args := range map[string][]string{
		"stray argument":                   {"check", "extra"},
		"unknown flag":                     {"check", "--sessions", "2"},
		"a model the server does not list": {"check", "--url", srv.URL, "--model", "zzz", "--out", t.TempDir()},
	} {
		if code, _, stderr := exec(t, args...); code != exitUsage {
			t.Errorf("%s: exit %d, want %d\n%s", name, code, exitUsage, stderr)
		}
	}
	if n := len(srv.Requests()); n != 0 {
		t.Errorf("%d requests went out before a refusal", n)
	}
}

func TestCheckUnreachable(t *testing.T) {
	hermetic(t)
	code, _, stderr := exec(t, "check", "--url", "http://127.0.0.1:1", "--out", t.TempDir())
	if code != exitUnreachable || !strings.Contains(stderr, "--url") {
		t.Errorf("exit %d\n%s", code, stderr)
	}
}

// TestCheckEveryCaseRefused: a server that answers no case at all is exit 3
// with the server's own words, and no tape is written.
func TestCheckEveryCaseRefused(t *testing.T) {
	hermetic(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			fmt.Fprint(w, `{"model_path":"/m/x.gguf","build_info":"b1-abc"}`)
			return
		}
		http.Error(w, `{"error":"no such endpoint"}`, http.StatusNotFound)
	}))
	defer srv.Close()
	dir := t.TempDir()
	code, _, stderr := exec(t, "check", "--url", srv.URL, "--out", dir)
	if code != exitStreams || !strings.Contains(stderr, "no such endpoint") {
		t.Errorf("exit %d\n%s", code, stderr)
	}
	if tapes, _ := filepath.Glob(filepath.Join(dir, "*")); len(tapes) != 0 {
		t.Errorf("a run that answered nothing left %v", tapes)
	}
}

// TestCheckHelpIsReadFromTheSet: the usage text counts the case set it
// describes, lists its features by their titles, and is the same bytes
// whichever way it is asked for.
func TestCheckHelpIsReadFromTheSet(t *testing.T) {
	set, err := check.Default()
	if err != nil {
		t.Fatal(err)
	}
	code, out, _ := exec(t, "help", "check")
	if code != exitOK {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{
		fmt.Sprintf("Sends %d small cases", len(set.Cases)), fmt.Sprintf("cases are %d pairs", len(set.Pairs)),
		set.Version, "--url URL", "--model NAME", "--out DIR", "--tag TEXT", "template\n  suspect",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the usage lacks %q:\n%s", want, out)
		}
	}
	for _, p := range set.Pairs {
		if !strings.Contains(out, p.Title) {
			t.Errorf("the usage does not name the feature %q", p.Title)
		}
	}
}

// TestEveryReaderOfTokensRefusesACheckTape: a check tape is a table of
// verdicts, so every verb that reads a token stream refuses it by name or
// leaves it out, through RunSummary.HasTokenStream. FAIL-first: without the
// guards the clip, the replay and the ledger rows are built from a stream the
// tape never had.
func TestEveryReaderOfTokensRefusesACheckTape(t *testing.T) {
	hermetic(t)
	srv := checktest.New(t)
	dir := t.TempDir()
	if code, _, stderr := exec(t, "check", "--url", srv.URL, "--out", dir); code != exitOK {
		t.Fatalf("check: exit %d: %s", code, stderr)
	}
	tapes, _ := filepath.Glob(filepath.Join(dir, "*"+tape.Ext))
	path := tapes[0]
	other := shareTape(t, t.TempDir(), "20260913-100000-a", "rig", nil)
	pngPath := filepath.Join(t.TempDir(), "card.png")

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"card -o png", []string{"card", path, "-o", "png", pngPath}, "check tapes have no PNG card"},
		{"card -o csv", []string{"card", path, "-o", "csv"}, "check tapes have no ledger row"},
		{"card -o sql", []string{"card", path, "-o", "sql"}, "check tapes have no ledger row"},
		{"play", []string{"play", path}, "check tapes have no stream to replay"},
		{"render", []string{"render", path, "--gif", filepath.Join(t.TempDir(), "x.gif")}, "check tapes have no clip"},
		{"compare, as the first tape", []string{"compare", path, other}, "check tapes have no token stream to compare"},
		{"compare, as the second tape", []string{"compare", other, path}, "check tapes have no token stream to compare"},
		{"publish", []string{"publish", path, "--dry-run"}, "check tapes have no hub row"},
	} {
		code, stdout, stderr := exec(t, tc.args...)
		if code != exitUsage || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s: exit %d, want %d and %q\nstdout:\n%s\nstderr:\n%s", tc.name, code, exitUsage, tc.want, stdout, stderr)
		}
	}
	if _, err := os.Stat(pngPath); err == nil {
		t.Error("a PNG was written for a check tape")
	}
}

// TestACheckTapeIsInNoLedgerAndNoShare: the ledger holds token figures only,
// and share publishes "the newest run": a check tape is neither a row nor a
// pick, so a check run never goes up by accident.
func TestACheckTapeIsInNoLedgerAndNoShare(t *testing.T) {
	publishHome(t, "")
	shareTerminal(t, false, "")
	hub := newShareHub(t, 0)
	srv := checktest.New(t)
	dir := t.TempDir()
	// A token run first, so the ledger and ls have something beside the check.
	token := shareTape(t, dir, "20260913-100000-a", "rig", nil)
	if code, _, stderr := exec(t, "check", "--url", srv.URL, "--out", dir); code != exitOK {
		t.Fatalf("check: exit %d: %s", code, stderr)
	}

	// ls lists it, as what it is.
	_, ls, _ := exec(t, "ls", "--out", dir)
	if !strings.Contains(ls, "check") {
		t.Errorf("ls does not show the check run's kind:\n%s", ls)
	}
	// log rebuilds the ledger from every tape and holds the token run only.
	code, log, stderr := exec(t, "log", "--out", dir, "--rebuild", "-o", "tsv")
	if code != exitOK {
		t.Fatalf("log: exit %d: %s", code, stderr)
	}
	if rows := strings.Count(strings.TrimSpace(log), "\n"); rows != 1 || !strings.Contains(log, strings.TrimSuffix(filepath.Base(token), tape.Ext)) {
		t.Errorf("the ledger holds %d rows, want the token run alone:\n%s", rows, log)
	}
	// share: the newest tape is the check run; the pick is the token run.
	code, _, stderr = exec(t, "share", "--out", dir, "--url", hub.srv.URL, "--yes")
	if code != exitOK || hub.count() != 1 {
		t.Fatalf("share: exit %d, %d uploads, want the token run only: %s", code, hub.count(), stderr)
	}
	if !strings.Contains(stderr, "skipped 1 check or eval tape") {
		t.Errorf("share does not say it skipped the check tape:\n%s", stderr)
	}
}

// TestRecordsPreviousRunIsNeverACheckTape: the run `record` compares itself
// with is a token run. Candidates are picked by the model's slug, so the
// current run here is of the model the check tape was recorded for.
func TestRecordsPreviousRunIsNeverACheckTape(t *testing.T) {
	hermetic(t)
	srv := checktest.New(t)
	dir := t.TempDir()
	if code, _, stderr := exec(t, "check", "--url", srv.URL, "--out", dir); code != exitOK {
		t.Fatalf("check: exit %d: %s", code, stderr)
	}
	tapes, _ := filepath.Glob(filepath.Join(dir, "*"+tape.Ext))
	checked, err := tape.Read(tapes[0])
	if err != nil {
		t.Fatal(err)
	}
	current := &tape.Tape{Summary: *card.Example()}
	current.Summary.Model = checked.Summary.Model
	current.Summary.ID = "99990101-000000-" + tape.SlugFromModel(checked.Summary.Model.FileName)
	if got := previousTape(dir, current); got != "" {
		t.Errorf("the previous run is %s, a check tape", got)
	}
	// The same directory with a token run of that model in it: that one is
	// the previous run, so the answer above was the guard and not an empty
	// candidate list.
	earlier := card.Example()
	earlier.Model = checked.Summary.Model
	earlier.ID = "20260101-000000-" + tape.SlugFromModel(checked.Summary.Model.FileName)
	want := writeTape(t, dir, earlier)
	if got := previousTape(dir, current); got != want {
		t.Errorf("the previous run is %q, want the token run %q", got, want)
	}
}
