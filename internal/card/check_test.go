package card

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// checkSummary is a check run with the figures in c. The identity block is a
// llama-server's, as a stub's /props gives it.
func checkSummary(c *tape.CheckSummary, note string) *tape.RunSummary {
	if c != nil && c.SetVersion == "" {
		c.SetVersion, c.SetSHA256 = "cases@v1", "688d26149d1b9ea655ef77b003e04c030183d1b00a8d8ffc9a19e42f413c000e"
	}
	return &tape.RunSummary{
		ID:             "20261124-201500-qwen3-5-35b-a3b-ud-q4-k",
		ToktapeVersion: "0.9.0",
		Server:         tape.ServerInfo{Kind: tape.ServerLlamaCPP, Build: "b4321", Commit: "abcdef12"},
		Model:          tape.ModelInfo{FileName: "Qwen3.5-35B-A3B-UD-Q4_K_M.gguf", Quant: "UD-Q4_K_M"},
		Concurrency:    1,
		Mode:           tape.ModeCheck,
		Check:          c,
		Note:           note,
	}
}

func TestCheckTextGolden(t *testing.T) {
	golden(t, "check-example.txt", []byte(Text(checkSummary(&tape.CheckSummary{
		Cases: 18, Passed: 17, TemplateSuspects: []string{"tools"},
	}, ""))))
}

// TestCheckRows pins every shape the card's rows take, in the card's own
// words: the Template row's figure counts answered cases only, a suspect is
// named with what that word means, and a failure that is in no suspect pair
// or a case with no answer is a row, never a dropped number.
func TestCheckRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    *tape.CheckSummary
		want []string
	}{
		{"no check figures", nil, []string{"Template      ?"}},
		{"a summary with no cases", &tape.CheckSummary{}, []string{"Template      ?"}},
		{"everything passes", &tape.CheckSummary{Cases: 18, Passed: 18}, []string{
			"Template      18/18 · no suspect",
			"Cases         18 cases · cases@v1 · sha256 688d2614"}},
		{"one suspect", &tape.CheckSummary{Cases: 18, Passed: 17, TemplateSuspects: []string{"tools"}}, []string{
			"Template      17/18 · suspect: tools (plain ✓ templated ✗)",
			"Cases         18 cases · cases@v1 · sha256 688d2614"}},
		{"two short names fit one row", &tape.CheckSummary{Cases: 18, Passed: 16, TemplateSuspects: []string{"json", "stop"}}, []string{
			"Template      16/18 · suspects: json, stop (plain ✓ templated ✗)",
			"Cases         18 cases · cases@v1 · sha256 688d2614"}},
		{"names that do not fit get a row", &tape.CheckSummary{Cases: 18, Passed: 14, TemplateSuspects: []string{"system", "tool_result", "reasoning_on", "non_ascii"}}, []string{
			"Template      14/18 · 4 suspects (plain ✓ templated ✗)",
			"Suspects      system, tool_result, reasoning_on, non_ascii",
			"Cases         18 cases · cases@v1 · sha256 688d2614"}},
		{"a failure in no suspect pair is counted", &tape.CheckSummary{Cases: 18, Passed: 14, TemplateSuspects: []string{"tools"}}, []string{
			"Template      14/18 · suspect: tools (plain ✓ templated ✗)",
			"Failed        3 more · in pairs whose plain case did not pass",
			"Cases         18 cases · cases@v1 · sha256 688d2614"}},
		{"a model that fails everything has no suspect", &tape.CheckSummary{Cases: 18, Passed: 0}, []string{
			"Template      0/18 · no suspect pair",
			"Failed        18 more · in pairs whose plain case did not pass",
			"Cases         18 cases · cases@v1 · sha256 688d2614"}},
		{"an unanswered case is in no figure", &tape.CheckSummary{Cases: 18, Passed: 17, Errors: 1}, []string{
			"Template      17/17 · no suspect",
			"No answer     1 of 18 cases · in no figure",
			"Cases         18 cases · cases@v1 · sha256 688d2614"}},
		{"nothing answered", &tape.CheckSummary{Cases: 18, Errors: 18}, []string{
			"Template      ?",
			"No answer     18 of 18 cases · in no figure",
			"Cases         18 cases · cases@v1 · sha256 688d2614"}},
		{"a set the tape does not name", &tape.CheckSummary{Cases: 18, Passed: 18, SetVersion: "?", SetSHA256: ""}, []string{
			"Template      18/18 · no suspect",
			"Cases         18 cases · ? · sha256 ?"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := Text(checkSummary(tc.c, ""))
			var got []string
			for _, line := range strings.Split(out, "\n") {
				line = strings.TrimSuffix(strings.TrimPrefix(line, "│ "), " │")
				for _, label := range []string{"Template", "Suspects", "Failed", "No answer", "Cases"} {
					if strings.HasPrefix(line, label+" ") {
						got = append(got, strings.TrimRight(line, " "))
					}
				}
			}
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("rows:\n%s\nwant:\n%s\n\nthe card:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"), out)
			}
		})
	}
}

// TestCheckTextIsATokenFreeCard: no figure of a token run is on it, no line is
// wider than the card, the note is whole, and "?" is the word for an unknown.
func TestCheckTextIsATokenFreeCard(t *testing.T) {
	note := "after switching to --jinja with the model's own template file, rerun of the Tuesday check"
	out := Text(checkSummary(&tape.CheckSummary{Cases: 18, Passed: 17, TemplateSuspects: []string{"tools"}}, note))
	for _, banned := range []string{"Decode", "Prefill", "tok/s", "TTFT", "RIG", "MEMORY", "FLAGS", "Streams", "Context"} {
		if strings.Contains(out, banned) {
			t.Errorf("a check card carries %q:\n%s", banned, out)
		}
	}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := Width(line); w != CardWidth {
			t.Errorf("line %d is %d columns, want %d: %q", i, w, CardWidth, line)
		}
	}
	flat := strings.Join(strings.Fields(strings.ReplaceAll(strings.ReplaceAll(out, "│", " "), "─", " ")), " ")
	if !strings.Contains(flat, note) {
		t.Errorf("the note is cut:\n%s", out)
	}

	empty := Text(&tape.RunSummary{Mode: tape.ModeCheck})
	for _, want := range []string{"MODEL    ?", "ENGINE   ?", "Template      ?"} {
		if !strings.Contains(empty, want) {
			t.Errorf("an all-unknown check card lacks %q:\n%s", want, empty)
		}
	}
	if Text(nil) == empty {
		t.Error("a nil summary renders as a check card")
	}
}

// TestCheckMarkdownAndJSON: the Markdown paste is the card alone, and the JSON
// is the summary with an empty caveats array: the token-stream caveats are
// about a stream this run never had.
func TestCheckMarkdownAndJSON(t *testing.T) {
	s := checkSummary(&tape.CheckSummary{Cases: 18, Passed: 17, TemplateSuspects: []string{"tools"}}, "")
	md := Markdown(s)
	if want := "```text\n" + Text(s) + "```\n"; md != want {
		t.Errorf("Markdown:\n%s\nwant the card in a fence alone", md)
	}
	raw, err := JSON(s)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Mode    string             `json:"mode"`
		Check   *tape.CheckSummary `json:"check"`
		Caveats []map[string]any   `json:"caveats"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	if doc.Mode != tape.ModeCheck || doc.Check == nil || doc.Check.Passed != 17 || doc.Caveats == nil || len(doc.Caveats) != 0 {
		t.Errorf("mode %q, check %+v, caveats %v\n%s", doc.Mode, doc.Check, doc.Caveats, raw)
	}
}
