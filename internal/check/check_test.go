package check

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/check/checktest"
	"github.com/midagedev/toktape/internal/tape"
)

// The contracts of one run, each against a stub server. A stub with no
// fault is a correct server; each Fault is one way a real server breaks a
// template feature.

// runStub runs the built-in set against a stub and returns the tape and the
// stub, so a test can read what the server was asked.
func runStub(t *testing.T, opts ...checktest.Option) (*tape.Tape, *checktest.Server) {
	t.Helper()
	srv := checktest.New(t, opts...)
	tp, err := Run(context.Background(), Options{BaseURL: srv.URL, Version: "test"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return tp, srv
}

// failed lists the cases that answered and did not pass.
func failed(tp *tape.Tape) []string {
	var out []string
	for _, r := range tp.Checks {
		if r.Error == "" && !r.Pass {
			out = append(out, r.CaseID)
		}
	}
	return out
}

// errored lists the cases that got no answer.
func errored(tp *tape.Tape) []string {
	var out []string
	for _, r := range tp.Checks {
		if r.Error != "" {
			out = append(out, r.CaseID)
		}
	}
	return out
}

func record(tp *tape.Tape, id string) *tape.CheckRecord {
	for i := range tp.Checks {
		if tp.Checks[i].CaseID == id {
			return &tp.Checks[i]
		}
	}
	return nil
}

// everyCaseID is the set's ids in send order.
func everyCaseID(t *testing.T) []string {
	t.Helper()
	set, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range set.Cases {
		out = append(out, c.ID)
	}
	return out
}

// everyPairID is the set's pair ids in set order.
func everyPairID(t *testing.T) []string {
	t.Helper()
	set, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range set.Pairs {
		out = append(out, p.ID)
	}
	return out
}

// TestCorrectServerPassesEveryCase: a server that serves every feature
// right gets a clean tape — every case passes, nothing is a suspect, no case
// errored.
func TestCorrectServerPassesEveryCase(t *testing.T) {
	tp, _ := runStub(t)
	set, _ := Default()
	c := tp.Summary.Check
	if c == nil {
		t.Fatal("the summary has no Check")
	}
	if c.Cases != len(set.Cases) || c.Passed != len(set.Cases) {
		t.Errorf("passed %d of %d, want %d of %d", c.Passed, c.Cases, len(set.Cases), len(set.Cases))
	}
	if c.Errors != 0 || len(c.TemplateSuspects) != 0 {
		t.Errorf("errors %d, suspects %v: a correct server has neither", c.Errors, c.TemplateSuspects)
	}
	if f, e := failed(tp), errored(tp); len(f) != 0 || len(e) != 0 {
		t.Errorf("failed %v, errored %v", f, e)
	}
}

// TestEachBrokenFeatureFailsExactlyItsTemplatedCase is the pair argument
// itself. A server that breaks one feature fails that pair's templated case,
// that case alone, and the pair is the one suspect: the plain twin still
// passes, because the model can give the answer and only the structure
// broke. A model that cannot answer at all fails every case and implicates
// no template.
func TestEachBrokenFeatureFailsExactlyItsTemplatedCase(t *testing.T) {
	var all []checktest.Fault
	for _, f := range []checktest.Fault{checktest.DropSystem, checktest.DropHistory, checktest.DropToolResult, checktest.DropTools,
		checktest.ToolCallAsText, checktest.ThinkLeak, checktest.OffIgnored, checktest.IgnoreSchema,
		checktest.MangleNonASCII, checktest.IgnoreStop} {
		all = append(all, f)
	}
	// Two faults together can fail a plain twin: with the thinking-off switch
	// ignored and the reasoning split missing, reasoning_on's plain case is
	// answered with think tags in its text like its templated case. A pair
	// whose plain case fails is no suspect, however broken the server is.
	var allBroken, allButReasoningOn []string
	for _, id := range everyCaseID(t) {
		if strings.HasSuffix(id, "-templated") || id == "reasoning_on-plain" {
			allBroken = append(allBroken, id)
		}
	}
	for _, id := range everyPairID(t) {
		if id != "reasoning_on" {
			allButReasoningOn = append(allButReasoningOn, id)
		}
	}
	for _, tc := range []struct {
		name     string
		faults   []checktest.Fault
		failed   []string
		suspects []string
	}{
		{"nothing broken", nil, nil, nil},
		{"drops the system message", []checktest.Fault{checktest.DropSystem}, []string{"system-templated"}, []string{"system"}},
		{"keeps only the last turn", []checktest.Fault{checktest.DropHistory}, []string{"history-templated"}, []string{"history"}},
		{"drops the tool result", []checktest.Fault{checktest.DropToolResult}, []string{"tool_result-templated"}, []string{"tool_result"}},
		{"drops the tools array", []checktest.Fault{checktest.DropTools}, []string{"tools-templated"}, []string{"tools"}},
		{"returns a tool call as text", []checktest.Fault{checktest.ToolCallAsText}, []string{"tools-templated"}, []string{"tools"}},
		{"leaks think tags into the text", []checktest.Fault{checktest.ThinkLeak}, []string{"reasoning_on-templated"}, []string{"reasoning_on"}},
		{"drops the reasoning when thinking is on", []checktest.Fault{checktest.DropReasoning}, []string{"reasoning_on-templated"}, []string{"reasoning_on"}},
		{"ignores the thinking-off switch", []checktest.Fault{checktest.OffIgnored}, []string{"reasoning_off-templated"}, []string{"reasoning_off"}},
		{"ignores response_format", []checktest.Fault{checktest.IgnoreSchema}, []string{"json-templated"}, []string{"json"}},
		{"mangles non-ASCII text", []checktest.Fault{checktest.MangleNonASCII}, []string{"non_ascii-templated"}, []string{"non_ascii"}},
		{"ignores the stop sequence", []checktest.Fault{checktest.IgnoreStop}, []string{"stop-templated"}, []string{"stop"}},
		{"every feature broken at once", all, allBroken, allButReasoningOn},
		{"a model that cannot answer", []checktest.Fault{checktest.AnswersNothing}, everyCaseID(t), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp, _ := runStub(t, checktest.WithFaults(tc.faults...))
			c := tp.Summary.Check
			if got := failed(tp); !slices.Equal(got, tc.failed) {
				t.Errorf("failed cases = %v, want exactly %v", got, tc.failed)
			}
			if got := errored(tp); len(got) != 0 {
				t.Errorf("errored cases = %v, want none", got)
			}
			if !slices.Equal(c.TemplateSuspects, tc.suspects) {
				t.Errorf("template suspects = %v, want %v", c.TemplateSuspects, tc.suspects)
			}
			if c.Cases != len(everyCaseID(t)) {
				t.Errorf("cases = %d, want %d", c.Cases, len(everyCaseID(t)))
			}
			if want := len(everyCaseID(t)) - len(tc.failed); c.Passed != want {
				t.Errorf("passed = %d, want %d", c.Passed, want)
			}
			for _, id := range tc.failed {
				if r := record(tp, id); r.Pass || !allFailedRulesNamed(r) {
					t.Errorf("%s: pass = %v, assertions %+v", id, r.Pass, r.Assertions)
				}
			}
		})
	}
}

// allFailedRulesNamed reports whether every rule that failed says why.
func allFailedRulesNamed(r *tape.CheckRecord) bool {
	for _, a := range r.Assertions {
		if !a.Pass && a.Detail == "" {
			return false
		}
	}
	return true
}

// TestFailuresSayWhy: a failed rule's detail is a line a reader can act on,
// so the four breaks the spec names are read here, not just counted.
func TestFailuresSayWhy(t *testing.T) {
	for _, tc := range []struct {
		fault  checktest.Fault
		caseID string
		want   string
	}{
		{checktest.DropSystem, "system-templated", `the reply does not contain "AMBER-FALCON-31"; reply: "RIVER-STONE-08"`},
		{checktest.ToolCallAsText, "tools-templated", `the reply has no tool_calls entry; reply: "<tool_call>`},
		{checktest.ThinkLeak, "reasoning_on-templated", `the reply contains "<think>"; reply: "<think>6 rows`},
		{checktest.MangleNonASCII, "non_ascii-templated", `the reply does not contain "안녕하세요, 반갑습니다!"; reply:`},
		{checktest.DropReasoning, "reasoning_on-templated", `no reasoning came back, although thinking was switched on; reply: "114"`},
		{checktest.OffIgnored, "reasoning_off-templated", `reasoning came back: "8 boxes of 14 screws`},
		{checktest.IgnoreStop, "stop-templated", `the reply ran past the stop sequence "STOP-MARKER-9"`},
		{checktest.IgnoreSchema, "json-templated", `the reply is not JSON (`},
		{checktest.DropToolResult, "tool_result-templated", `the reply contains "STN-OLD-000"`},
	} {
		tp, _ := runStub(t, checktest.WithFaults(tc.fault))
		r := record(tp, tc.caseID)
		var got []string
		for _, a := range r.Assertions {
			if !a.Pass {
				got = append(got, a.Kind+" — "+a.Detail)
			}
		}
		if len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), tc.want) {
			t.Errorf("%s: no failed rule says %s; the failures are:\n%s", tc.caseID, tc.want, strings.Join(got, "\n"))
		}
	}
}

// TestServerErrorIsAnErrorNeverAFailure: a case the server errors on is
// counted on its own. It is not a failure, it is not a pass, it makes its
// pair no suspect, and its record carries the server's own words.
func TestServerErrorIsAnErrorNeverAFailure(t *testing.T) {
	// "Use the weather tool" is in one request only: the tool-result pair's
	// templated case.
	marker := "Use the weather tool to get the current weather"
	for _, tc := range []struct {
		name   string
		opts   []checktest.Option
		inErr  string
		failed []string
		// bodyKept: the reply was JSON, so the record keeps it beside the
		// error. An HTML error page cannot ride in a tape and does not.
		bodyKept bool
	}{
		{"HTTP 500", []checktest.Option{checktest.FailCase(marker, 500, "slot is busy")}, "HTTP 500", nil, true},
		{"HTTP 400, a server that refuses the tool turn", []checktest.Option{checktest.FailCase(marker, 400, `tool role is not supported`)}, "HTTP 400", nil, true},
		{"a body that is not a chat completion", []checktest.Option{checktest.ReplyCase(marker, 200, "<html>loading</html>")}, "not a chat completion", nil, false},
		{"no choices", []checktest.Option{checktest.ReplyCase(marker, 200, `{"object":"chat.completion","choices":[]}`)}, "no choices", nil, true},
		{"beside a broken feature", []checktest.Option{checktest.WithFaults(checktest.DropSystem), checktest.FailCase(marker, 503, "overloaded")}, "HTTP 503", []string{"system-templated"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tp, _ := runStub(t, tc.opts...)
			c := tp.Summary.Check
			if got := errored(tp); !slices.Equal(got, []string{"tool_result-templated"}) {
				t.Fatalf("errored cases = %v, want exactly [tool_result-templated]", got)
			}
			if got := failed(tp); !slices.Equal(got, tc.failed) {
				t.Errorf("failed cases = %v, want %v: an error is not a failure", got, tc.failed)
			}
			if c.Errors != 1 {
				t.Errorf("errors = %d, want 1", c.Errors)
			}
			if want := len(everyCaseID(t)) - 1 - len(tc.failed); c.Passed != want {
				t.Errorf("passed = %d, want %d", c.Passed, want)
			}
			if c.Cases != len(everyCaseID(t)) {
				t.Errorf("cases = %d, want %d: an errored case is still a case", c.Cases, len(everyCaseID(t)))
			}
			wantSuspects := []string(nil)
			if len(tc.failed) > 0 {
				wantSuspects = []string{"system"}
			}
			if !slices.Equal(c.TemplateSuspects, wantSuspects) {
				t.Errorf("suspects = %v, want %v: a case the server refused to run implicates no template", c.TemplateSuspects, wantSuspects)
			}
			r := record(tp, "tool_result-templated")
			if !strings.Contains(r.Error, tc.inErr) {
				t.Errorf("error = %q, want it to hold %q", r.Error, tc.inErr)
			}
			if r.Pass || len(r.Assertions) != 0 {
				t.Errorf("an errored record carries no verdict: pass %v, %d assertions", r.Pass, len(r.Assertions))
			}
			if got := len(r.Response) != 0; got != tc.bodyKept {
				t.Errorf("response kept = %v, want %v", got, tc.bodyKept)
			}
			if len(r.Request) == 0 || r.SentAt <= 0 || r.Elapsed <= 0 {
				t.Errorf("an errored record still says what was sent and when: %d request bytes, sent %v, elapsed %v", len(r.Request), r.SentAt, r.Elapsed)
			}
			if w := strings.Join(tp.Summary.Warnings, "\n"); !strings.Contains(w, "1 of "+strconv.Itoa(len(everyCaseID(t)))+" cases got no answer and are in no figure; first: "+r.Error) {
				t.Errorf("no warning names the errored case with the server's words:\n%s", w)
			}
		})
	}
}

// TestNoCaseAnsweredFailsTheRun: a server that answers no case at all fails
// the run with the server's own words, and writes no verdicts.
func TestNoCaseAnsweredFailsTheRun(t *testing.T) {
	// "messages" is in every request body.
	srv := checktest.New(t, checktest.FailCase("messages", 404, `no such endpoint`))
	_, err := Run(context.Background(), Options{BaseURL: srv.URL})
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("Run error = %v, want ErrNoAnswer", err)
	}
	if !strings.Contains(err.Error(), "HTTP 404") || !strings.Contains(err.Error(), "no such endpoint") {
		t.Errorf("the error does not carry the server's words: %v", err)
	}
}

// TestUnreachableFailsTheRun: a server that cannot be reached is
// ErrUnreachable, whether it was named or discovered.
func TestUnreachableFailsTheRun(t *testing.T) {
	dead := "http://127.0.0.1:1" // port 1: nothing listens
	if _, err := Run(context.Background(), Options{BaseURL: dead}); !errors.Is(err, ErrUnreachable) {
		t.Errorf("--url: error = %v, want ErrUnreachable", err)
	}
	if _, err := Run(context.Background(), Options{Candidates: []string{dead}}); !errors.Is(err, ErrUnreachable) {
		t.Errorf("discovery: error = %v, want ErrUnreachable", err)
	}
}

// TestRunFindsTheServerItself: with no URL the run discovers a server the
// way record does, and the tape names where it attached.
func TestRunFindsTheServerItself(t *testing.T) {
	srv := checktest.New(t)
	tp, err := Run(context.Background(), Options{Candidates: []string{"http://127.0.0.1:1", srv.URL}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if tp.Summary.Server.URL != srv.URL {
		t.Errorf("attached to %q, want the one server that answered, %q", tp.Summary.Server.URL, srv.URL)
	}
	if tp.Summary.Check.Passed != len(everyCaseID(t)) {
		t.Errorf("passed %d of %d", tp.Summary.Check.Passed, tp.Summary.Check.Cases)
	}
}

// TestTheTapeIsACheckTape: what `toktape check` writes is a check tape by
// the schema's own predicates, and it is not a token stream.
func TestTheTapeIsACheckTape(t *testing.T) {
	tp, _ := runStub(t)
	s, set := &tp.Summary, mustDefault(t)
	if s.Mode != tape.ModeCheck || !s.IsCheck() {
		t.Errorf("mode %q: want %q", s.Mode, tape.ModeCheck)
	}
	if s.HasTokenStream() {
		t.Error("a check tape says it has a token stream")
	}
	if s.IsDecision() || s.IsEmbedding() || s.IsEval() || s.IsChat() {
		t.Error("a check tape claims another mode")
	}
	if len(tp.Requests) != 0 || len(tp.Decisions) != 0 || len(tp.Embeddings) != 0 || len(tp.Evals) != 0 {
		t.Errorf("requests %d, decisions %d, embeddings %d, evals %d: only Checks is filled",
			len(tp.Requests), len(tp.Decisions), len(tp.Embeddings), len(tp.Evals))
	}
	if tp.Schema != tape.SchemaVersion {
		t.Errorf("schema %d, want %d", tp.Schema, tape.SchemaVersion)
	}
	if len(tp.Checks) != len(set.Cases) {
		t.Fatalf("%d records, want %d", len(tp.Checks), len(set.Cases))
	}
	for i, r := range tp.Checks {
		c := set.Cases[i]
		if r.Index != i || r.CaseID != c.ID || r.Pair != c.Pair || r.Variant != c.Variant || r.Feature != c.Feature {
			t.Errorf("record %d: index %d, %s/%s/%s/%s; want %d, %s/%s/%s/%s",
				i, r.Index, r.CaseID, r.Pair, r.Variant, r.Feature, i, c.ID, c.Pair, c.Variant, c.Feature)
		}
		if r.Error != "" || !r.Pass {
			t.Errorf("%s: error %q, pass %v", r.CaseID, r.Error, r.Pass)
		}
		if len(r.Assertions) != len(c.Assertions) {
			t.Errorf("%s: %d verdicts for %d rules", r.CaseID, len(r.Assertions), len(c.Assertions))
		}
		for j, a := range r.Assertions {
			if a.Kind != c.Assertions[j].Kind || a.Want != c.Assertions[j].Want || !a.Pass || a.Detail != "" {
				t.Errorf("%s rule %d: %s %s pass %v detail %q", r.CaseID, j, a.Kind, a.Want, a.Pass, a.Detail)
			}
		}
	}
	c := s.Check
	if c.SetVersion != set.Version || c.SetSHA256 != set.SHA256 {
		t.Errorf("the summary names set %s %s, the set is %s %s", c.SetVersion, c.SetSHA256, set.Version, set.SHA256)
	}
	if s.Concurrency != 1 {
		t.Errorf("concurrency %d: cases go one at a time", s.Concurrency)
	}
	if s.ID == "" || s.StartedAt.IsZero() || s.FinishedAt.Before(s.StartedAt) || s.ToktapeVersion != "test" {
		t.Errorf("id %q, started %v, finished %v, version %q", s.ID, s.StartedAt, s.FinishedAt, s.ToktapeVersion)
	}
}

// TestRequestsCarryTheRunSettings: every case goes to the chat endpoint of
// the server, one at a time, at temperature 0, not streamed, under a token
// cap, with thinking off by both spellings — except the two cases whose
// feature is the switch. What the tape says was sent is what the server got.
func TestRequestsCarryTheRunSettings(t *testing.T) {
	tp, srv := runStub(t)
	got := srv.Requests()
	if len(got) != len(tp.Checks) {
		t.Fatalf("the server had %d requests, the tape has %d records", len(got), len(tp.Checks))
	}
	if !srv.Serial() {
		t.Error("two requests were in flight at once")
	}
	for i, r := range tp.Checks {
		q := got[i]
		if !bytes.Equal(r.Request, q.Raw) {
			t.Errorf("%s: the taped request is not the bytes the server received", r.CaseID)
		}
		if q.Temperature == nil || *q.Temperature != 0 {
			t.Errorf("%s: temperature %v, want 0", r.CaseID, q.Temperature)
		}
		if q.Stream == nil || *q.Stream {
			t.Errorf("%s: stream %v, want false", r.CaseID, q.Stream)
		}
		if q.MaxTokens != mustCase(t, r.CaseID).MaxTokens || q.MaxTokens <= 0 {
			t.Errorf("%s: max_tokens %d", r.CaseID, q.MaxTokens)
		}
		if q.Model != "" {
			t.Errorf("%s: the request names model %q; a server that answered /props hosts what it loaded", r.CaseID, q.Model)
		}
		off := q.EnableThinking != nil && !*q.EnableThinking && q.ReasoningEffort == "none"
		switch r.CaseID {
		case "reasoning_on-templated":
			if q.EnableThinking == nil || !*q.EnableThinking || q.ReasoningEffort != "" {
				t.Errorf("%s: thinking %v, effort %q; want enable_thinking true and no effort", r.CaseID, q.EnableThinking, q.ReasoningEffort)
			}
		case "reasoning_off-plain":
			if q.EnableThinking != nil || q.ReasoningEffort != "" {
				t.Errorf("%s: thinking %v, effort %q; want no switch", r.CaseID, q.EnableThinking, q.ReasoningEffort)
			}
		default:
			if !off {
				t.Errorf("%s: thinking %v, effort %q; want enable_thinking false and reasoning_effort none", r.CaseID, q.EnableThinking, q.ReasoningEffort)
			}
		}
	}
}

// TestTheTapeNamesTheServerAndItsModel: the identity block is what the
// server said about itself.
func TestTheTapeNamesTheServerAndItsModel(t *testing.T) {
	tp, _ := runStub(t)
	s := &tp.Summary
	if s.Server.Kind != tape.ServerLlamaCPP || s.Server.Build != "b4321" || s.Server.Commit != "abcdef12" {
		t.Errorf("server %s %s %s", s.Server.Kind, s.Server.Build, s.Server.Commit)
	}
	if s.Model.FileName != "Qwen3.5-35B-A3B-UD-Q4_K_M.gguf" || s.Model.Quant != "UD-Q4_K_M" {
		t.Errorf("model %q quant %q", s.Model.FileName, s.Model.Quant)
	}
	if !strings.HasSuffix(s.ID, "-qwen3-5-35b-a3b-ud-q4-k") {
		t.Errorf("id %q does not end in the model's slug", s.ID)
	}
	if !reflect.DeepEqual(tp.Summary.Host, tape.HostInfo{}) {
		t.Errorf("a check run reads no host figures, and the tape has %+v", tp.Summary.Host)
	}
}

// TestModelChoice: a server that hosts several models is told which one, the
// way record settles it (TTP-157), and the tape's stamp is the model the
// requests named.
func TestModelChoice(t *testing.T) {
	t.Run("listed, none named", func(t *testing.T) {
		srv := checktest.New(t, checktest.OpenAI("b:latest", "a:1b"))
		tp, err := Run(context.Background(), Options{BaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range srv.Requests() {
			if q.Model != "b:latest" {
				t.Fatalf("the request names %q, want the first id the server lists", q.Model)
			}
		}
		if w := strings.Join(tp.Summary.Warnings, "\n"); !strings.Contains(w, "the server lists 2 models; the run requested b:latest, the first one. Name one with --model (b:latest, a:1b)") {
			t.Errorf("no warning says which model was taken:\n%s", w)
		}
		if tp.Summary.Model.FileName != "b:latest" || tp.Summary.Server.Kind != tape.ServerOpenAI {
			t.Errorf("model %q, kind %s", tp.Summary.Model.FileName, tp.Summary.Server.Kind)
		}
	})
	t.Run("listed, one named", func(t *testing.T) {
		srv := checktest.New(t, checktest.OpenAI("b:latest", "a:1b"))
		tp, err := Run(context.Background(), Options{BaseURL: srv.URL, Model: "a:1b"})
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range srv.Requests() {
			if q.Model != "a:1b" {
				t.Fatalf("the request names %q, want a:1b", q.Model)
			}
		}
		if len(tp.Summary.Warnings) != 0 || tp.Summary.Model.FileName != "a:1b" {
			t.Errorf("warnings %v, model %q", tp.Summary.Warnings, tp.Summary.Model.FileName)
		}
	})
	t.Run("one listed, none named", func(t *testing.T) {
		srv := checktest.New(t, checktest.OpenAI("only:1"))
		tp, err := Run(context.Background(), Options{BaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		if q := srv.Requests()[0]; q.Model != "only:1" || len(tp.Summary.Warnings) != 0 {
			t.Errorf("model %q, warnings %v", q.Model, tp.Summary.Warnings)
		}
	})
	t.Run("a name the server does not list", func(t *testing.T) {
		srv := checktest.New(t, checktest.OpenAI("b:latest", "a:1b"))
		_, err := Run(context.Background(), Options{BaseURL: srv.URL, Model: "zzz"})
		if err == nil || !strings.Contains(err.Error(), `--model "zzz" is not one of the 2 models the server lists (b:latest, a:1b)`) {
			t.Fatalf("error = %v, want the name refused with the listing", err)
		}
		if len(srv.Requests()) != 0 {
			t.Errorf("%d requests went out before the name was refused", len(srv.Requests()))
		}
	})
	t.Run("named on a server that answered /props", func(t *testing.T) {
		srv := checktest.New(t)
		tp, err := Run(context.Background(), Options{BaseURL: srv.URL, Model: "Qwen3.5-35B-A3B-UD-Q6_K.gguf"})
		if err != nil {
			t.Fatal(err)
		}
		if q := srv.Requests()[0]; q.Model != "Qwen3.5-35B-A3B-UD-Q6_K.gguf" {
			t.Errorf("the request names %q", q.Model)
		}
		if tp.Summary.Model.FileName != "Qwen3.5-35B-A3B-UD-Q6_K.gguf" || tp.Summary.Model.Quant != "UD-Q6_K" {
			t.Errorf("stamp %q %q: the model the requests named", tp.Summary.Model.FileName, tp.Summary.Model.Quant)
		}
	})
}

// TestProgressSeesEveryCaseInSendOrder: the callback is called once per case,
// as each finishes, with the finished record.
func TestProgressSeesEveryCaseInSendOrder(t *testing.T) {
	srv := checktest.New(t, checktest.WithFaults(checktest.DropSystem))
	var seen []string
	var passes []bool
	_, err := Run(context.Background(), Options{BaseURL: srv.URL, Progress: func(r tape.CheckRecord) {
		seen = append(seen, r.CaseID)
		passes = append(passes, r.Pass)
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen, everyCaseID(t)) {
		t.Errorf("progress saw %d cases: %v", len(seen), seen)
	}
	if i := slices.Index(seen, "system-templated"); i < 0 || passes[i] {
		t.Errorf("progress did not report the broken case as failed: %v", passes)
	}
}

// TestACutRunSaysSo: a run the user interrupts returns the cases it had, and
// its tape says it is partial in words, so a short tape is never read as a
// run of a smaller set.
func TestACutRunSaysSo(t *testing.T) {
	srv := checktest.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tp, err := Run(ctx, Options{BaseURL: srv.URL, Progress: func(r tape.CheckRecord) {
		if r.Index == 3 {
			cancel()
		}
	}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	set := mustDefault(t)
	if len(tp.Checks) != 4 || tp.Summary.Check.Cases != 4 {
		t.Fatalf("%d records, summary says %d cases; want the 4 that were answered", len(tp.Checks), tp.Summary.Check.Cases)
	}
	want := "the run was cut after 4 of " + strconv.Itoa(len(set.Cases)) + " cases"
	if w := strings.Join(tp.Summary.Warnings, "\n"); !strings.Contains(w, want) {
		t.Errorf("no warning says %q:\n%s", want, w)
	}
	if full, _ := runStub(t); len(full.Summary.Warnings) != 0 {
		t.Errorf("a complete run warns: %v", full.Summary.Warnings)
	}
}

// TestTapeRoundTrips: what Run returns is what internal/tape's reader gives
// back, summary and records alike.
func TestTapeRoundTrips(t *testing.T) {
	tp, _ := runStub(t)
	path := filepath.Join(t.TempDir(), "check.toktape")
	if err := tape.Write(path, tp); err != nil {
		t.Fatalf("tape.Write: %v", err)
	}
	back, err := tape.Read(path)
	if err != nil {
		t.Fatalf("tape.Read: %v", err)
	}
	if !reflect.DeepEqual(back.Summary.Check, tp.Summary.Check) {
		t.Errorf("the summary's Check changed:\n got %+v\nwant %+v", back.Summary.Check, tp.Summary.Check)
	}
	if !sameRecords(back.Checks, tp.Checks) {
		t.Errorf("the records changed through the file")
	}
	if back.Summary.ID != tp.Summary.ID || back.Summary.Mode != tp.Summary.Mode || !back.Summary.IsCheck() {
		t.Errorf("the summary's identity changed: %q %q", back.Summary.ID, back.Summary.Mode)
	}
	// A leaked think tag is HTML-escaped on the way into the file (the tape
	// is JSON inside JSON); what a reader parses out of it is the same JSON.
	srv := checktest.New(t, checktest.WithFaults(checktest.ThinkLeak))
	leaky, err := Run(context.Background(), Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "leak.toktape")
	if err := tape.Write(path, leaky); err != nil {
		t.Fatal(err)
	}
	if back, err = tape.Read(path); err != nil {
		t.Fatal(err)
	}
	if !sameRecords(back.Checks, leaky.Checks) || !reflect.DeepEqual(back.Summary.Check, leaky.Summary.Check) {
		t.Error("a tape whose responses hold think tags does not survive its own file")
	}
}

// sameRecords reports whether the reader gave back what the run recorded.
// The tape is JSON inside JSON: on its way into the file a body is compacted
// and its <, > and & are escaped, so a body compares as the JSON it is.
func sameRecords(a, b []tape.CheckRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		xr, yr := x.Request, y.Request
		xs, ys := x.Response, y.Response
		xt, yt := x.ToolCalls, y.ToolCalls
		x.Request, x.Response, x.ToolCalls, y.Request, y.Response, y.ToolCalls = nil, nil, nil, nil, nil, nil
		if !reflect.DeepEqual(x, y) || !sameJSON(xr, yr) || !sameJSON(xs, ys) || !sameJSON(xt, yt) {
			return false
		}
	}
	return true
}

// sameJSON reports whether two bodies are the same JSON, or both absent.
func sameJSON(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	var va, vb any
	if decodeNumber(bytes.NewReader(a), &va) != nil || decodeNumber(bytes.NewReader(b), &vb) != nil {
		return false
	}
	return jsonEqual(va, vb)
}

// TestTagsAndNotesAreKept.
func TestTagsAndNotesAreKept(t *testing.T) {
	srv := checktest.New(t)
	tp, err := Run(context.Background(), Options{BaseURL: srv.URL, Tag: "jinja-on", Note: "after --jinja"})
	if err != nil {
		t.Fatal(err)
	}
	if tp.Summary.Tag != "jinja-on" || tp.Summary.Note != "after --jinja" {
		t.Errorf("tag %q note %q", tp.Summary.Tag, tp.Summary.Note)
	}
}

func mustDefault(t *testing.T) *Set {
	t.Helper()
	set, err := Default()
	if err != nil {
		t.Fatalf("the built-in set: %v", err)
	}
	return set
}

func mustCase(t *testing.T, id string) *Case {
	t.Helper()
	set := mustDefault(t)
	for _, c := range set.Cases {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no case %q", id)
	return nil
}
