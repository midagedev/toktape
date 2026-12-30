package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// `toktape agent` as a caller types it: the verb is dispatched, its tape renders
// through card and ls, and -o json is one object.
func TestAgentVerbRendersThroughCardAndLs(t *testing.T) {
	agentOnHost(t)
	srv, _ := agentServer(t, agentProps, func(id string) bool { return id != "fix-1" }, nil)
	out := t.TempDir()
	code, stdout, stderr := exec(t, "agent", "--url", srv.URL, "--tasks", "tool-io-1,tool-io-2,fix-1", "--out", out)
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	_, path := firstTape(t, out)
	_, again, _ := exec(t, "card", path)
	for _, want := range []string{"Solved        2/3  66.7 % [20.8, 93.9]", "Ended         solved 2 · wrong 1", "tool-io       2/2  100.0 %", "fix           0/1  0.0 %"} {
		if !strings.Contains(stdout, want) || !strings.Contains(again, want) {
			t.Errorf("the run's card or toktape card lacks %q:\n%s\n%s", want, stdout, again)
		}
	}
	if code, md, _ := exec(t, "card", path, "-o", "md"); code != exitOK || !strings.HasPrefix(md, "```text\n") {
		t.Errorf("card -o md: exit %d\n%s", code, md)
	}
	if code, ls, _ := exec(t, "ls", "--out", out); code != exitOK || !strings.Contains(ls, strings.TrimSuffix(filepath.Base(path), tape.Ext)) {
		t.Errorf("ls: exit %d\n%s", code, ls)
	}
}

func TestAgentVerbAnswersInJSON(t *testing.T) {
	agentOnHost(t)
	srv, _ := agentServer(t, agentProps, solvesAll, func(n int32, w http.ResponseWriter, _ *http.Request) bool {
		if n <= 2 {
			return false
		}
		http.Error(w, "gone", http.StatusInternalServerError)
		return true
	})
	out := t.TempDir()
	// The server dies after the first episode: exit 3, and stdout still holds the
	// one object, the summary of what was kept.
	code, stdout, _ := exec(t, "agent", "--url", srv.URL, "--tasks", "tool-io-2,tool-io", "--trials", "2", "--out", out, "-o", "json")
	var sum tape.RunSummary
	if err := json.Unmarshal([]byte(stdout), &sum); err != nil || code != exitStreams || sum.Eval == nil || sum.Eval.Suites[0].N != 1 {
		t.Errorf("exit %d, err %v\n%s", code, err, stdout)
	}
	_, path := firstTape(t, out)
	for _, args := range [][]string{{"--list"}, {"--table", path, path}} {
		code, stdout, stderr := exec(t, append([]string{"agent", "-o", "jsonl"}, args...)...)
		var o map[string]any
		if err := json.Unmarshal([]byte(stdout), &o); err != nil || code != exitOK || strings.Count(stdout, "\n") != 1 {
			t.Errorf("%v: exit %d err %v\n%s%s", args, code, err, stdout, stderr)
		}
	}
	code, stdout, _ = exec(t, "agent", "--trials", "0", "-o", "json")
	var fail errorReport
	if err := json.Unmarshal([]byte(stdout), &fail); err != nil || code != exitUsage || fail.Error.Code != "usage" {
		t.Errorf("a refused run: exit %d err %v\n%s", code, err, stdout)
	}
	if code, _, stderr := exec(t, "agent", "-o", "csv"); code != exitUsage || !strings.Contains(stderr, "agent takes -o json or jsonl") {
		t.Errorf("-o csv: exit %d\n%s", code, stderr)
	}
}
