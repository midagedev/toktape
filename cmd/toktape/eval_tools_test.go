package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/eval/toolcall"
	"github.com/midagedev/toktape/internal/tape"
)

// The tools suite by name through the verb: the card has its rows and the count
// of each code, and the tape the calls and the code of each item. The stub
// writes text and calls nothing, which is right for the family none alone.
func TestEvalToolsSuite(t *testing.T) {
	hermetic(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"stub.gguf"}]}`) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools      []json.RawMessage `json:"tools"`
			ToolChoice json.RawMessage   `json:"tool_choice"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Tools) == 0 || body.ToolChoice != nil {
			t.Errorf("the request holds %d tools and tool_choice %s (%v)", len(body.Tools), body.ToolChoice, err)
		}
		_, reply := letter("B")
		fmt.Fprint(w, reply)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	out := t.TempDir()
	code, stdout, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "tools", "--parallel", "4", "--out", out)
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	flat := strings.Join(strings.Fields(strings.ReplaceAll(stdout, "│", " ")), " ")
	for _, want := range []string{
		"tools 16.7 %", "tools/args 0.0 %", "tools/none 100.0 %",
		"tools: 50 of 60 wrong · no_call 50 (args 10, pick 10, two 10, escape 10, result 10)",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("the card lacks %q:\n%s", want, stdout)
		}
	}
	tp, _ := firstTape(t, out)
	if len(tp.Evals) != 60 {
		t.Fatalf("%d records", len(tp.Evals))
	}
	for _, r := range tp.Evals {
		if want := map[bool]string{true: "", false: toolcall.NoCall}[r.Family == toolcall.None]; r.FailCode != want {
			t.Errorf("%s: code %q, want %q", r.ItemID, r.FailCode, want)
		}
	}
	if s := tp.Summary.Eval.Suites[0]; s.DataSHA256 != toolcall.SHA256 || tp.Summary.Mode != tape.ModeEval {
		t.Errorf("suite %+v", s)
	}
	if code, help, _ := exec(t, "eval", "--help"); code != exitOK || !strings.Contains(help, "called_when_not_needed") || !strings.Contains(help, "tools, the tool-call suite") {
		t.Errorf("the help does not name the suite and its codes (exit %d)", code)
	}
	for _, c := range toolcall.Codes {
		if !strings.Contains(evalUsage, c) {
			t.Errorf("the help lacks the code %s", c)
		}
	}
}
