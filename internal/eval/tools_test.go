package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/midagedev/toktape/internal/eval/toolcall"
	"github.com/midagedev/toktape/internal/tape"
)

// toolReply is a chat completion whose message holds the calls and the text.
func toolReply(finish, text string, calls ...toolcall.Call) string {
	msg := map[string]any{"role": "assistant", "content": text}
	if len(calls) > 0 {
		var out []any
		for i, c := range calls {
			out = append(out, map[string]any{"id": fmt.Sprintf("call_%d", i), "type": "function", "function": map[string]any{"name": c.Name, "arguments": c.Arguments}})
		}
		msg["tool_calls"], msg["content"] = out, nil
	}
	b, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": msg, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 200, "completion_tokens": 20},
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// perfect is the calls of a right reply.
func perfect(t *testing.T, it toolcall.Item) []toolcall.Call {
	t.Helper()
	calls := []toolcall.Call{}
	for _, w := range it.Want {
		b, err := json.Marshal(w.Args)
		if err != nil {
			t.Fatal(err)
		}
		calls = append(calls, toolcall.Call{Name: w.Name, Arguments: string(b)})
	}
	return calls
}

// toolsServer answers every tools item with what reply makes of it. The item is
// found by its messages, which are what tells two items apart.
func toolsServer(t *testing.T, reply func(it toolcall.Item) string) (srv *httptest.Server, bodies *sync.Map) {
	t.Helper()
	key := func(messages json.RawMessage) string {
		var v any
		if err := json.Unmarshal(messages, &v); err != nil {
			t.Errorf("messages: %v", err)
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	items := map[string]toolcall.Item{}
	for _, it := range toolcall.Items() {
		b, _ := json.Marshal(it.Messages)
		items[key(b)] = it
	}
	if len(items) != len(toolcall.Items()) {
		t.Fatal("two items send the same messages")
	}
	bodies = &sync.Map{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"stub-model.gguf"}]}`) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		it, ok := items[key(body["messages"])]
		if !ok {
			t.Errorf("no item sends %s", body["messages"])
			return
		}
		bodies.Store(it.ID, body)
		fmt.Fprint(w, reply(it))
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, bodies
}

func runTools(t *testing.T, reply func(it toolcall.Item) string) (*tape.Tape, *sync.Map) {
	t.Helper()
	srv, bodies := toolsServer(t, reply)
	opts := baseOpts(t, &stub{srv: srv}, "")
	opts.Suites = []string{SuiteTools}
	opts.Thinking, opts.MaxTokens, opts.Parallel = "", 8192, 8
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(tp.Evals) != 60 {
		t.Fatalf("%d records, want 60", len(tp.Evals))
	}
	return tp, bodies
}

// Every item is right when the reply holds the calls it expects, and the
// request is the item's messages and tools with no tool_choice.
func TestToolsScoresAPerfectReplyRightOnEveryItem(t *testing.T) {
	tp, bodies := runTools(t, func(it toolcall.Item) string {
		if len(it.Want) == 0 {
			return toolReply("stop", "text")
		}
		return toolReply("tool_calls", "", perfect(t, it)...)
	})
	for i, r := range tp.Evals {
		if !r.Scores[""] || r.FailCode != "" || r.Detail != "" || r.Family == "" || r.NoAnswer {
			t.Errorf("%s: %+v", r.ItemID, r)
		}
		if r.ItemID != toolcall.Items()[i].ID {
			t.Errorf("record %d is %s", i, r.ItemID)
		}
		if (r.Extracted == "") != (r.Family == toolcall.None) {
			t.Errorf("%s: the record keeps the calls: %q", r.ItemID, r.Extracted)
		}
	}
	rows := tp.Summary.Eval.Suites
	if len(rows) != 7 || rows[0].N != 60 || rows[0].Correct != 60 || rows[0].Family != "" || rows[0].DataSHA256 != toolcall.SHA256 || rows[0].DataRevision != toolcall.Revision {
		t.Fatalf("rows %+v", rows)
	}
	for i, f := range toolcall.Families {
		if r := rows[i+1]; r.Family != f || r.N != 10 || r.Correct != 10 {
			t.Errorf("row %+v, want family %s 10 of 10", r, f)
		}
	}
	for _, it := range toolcall.Items() {
		v, ok := bodies.Load(it.ID)
		if !ok {
			t.Errorf("%s was not asked", it.ID)
			continue
		}
		body := v.(map[string]json.RawMessage)
		if _, has := body["tool_choice"]; has {
			t.Errorf("%s sends a tool_choice", it.ID)
		}
		var tools []struct {
			Type     string
			Function struct{ Name string }
		}
		if err := json.Unmarshal(body["tools"], &tools); err != nil || len(tools) != len(it.Tools) || tools[0].Type != "function" || tools[0].Function.Name != it.Tools[0].Function.Name {
			t.Errorf("%s sends tools %s (%v)", it.ID, body["tools"], err)
		}
	}
}

// Every item is wrong under every code that can befall it, and the row counts
// the code. The calls that come back in the other order are right.
func TestToolsNamesWhyEveryItemIsWrong(t *testing.T) {
	needs := func(it toolcall.Item) bool { return len(it.Want) > 0 }
	none := func(it toolcall.Item) bool { return len(it.Want) == 0 }
	all := func(toolcall.Item) bool { return true }
	last := func(calls []toolcall.Call) *toolcall.Call { return &calls[len(calls)-1] }
	for _, c := range []struct {
		name, code string
		to         func(toolcall.Item) bool // the items the reply is made for; the others get a right one
		reply      func(it toolcall.Item, calls []toolcall.Call) string
	}{
		{"text only", toolcall.NoCall, needs, func(it toolcall.Item, _ []toolcall.Call) string {
			return toolReply("stop", "I would call "+it.Want[0].Name+".")
		}},
		{"one call fewer", toolcall.NoCall, needs, func(it toolcall.Item, calls []toolcall.Call) string {
			return toolReply("stop", "", calls[1:]...)
		}},
		{"another tool", toolcall.WrongTool, needs, func(it toolcall.Item, calls []toolcall.Call) string {
			last(calls).Name = "another_tool"
			return toolReply("tool_calls", "", calls...)
		}},
		{"cut arguments", toolcall.BadJSON, needs, func(it toolcall.Item, calls []toolcall.Call) string {
			a := last(calls).Arguments
			last(calls).Arguments = a[:len(a)-1]
			return toolReply("tool_calls", "", calls...)
		}},
		{"text after the arguments", toolcall.BadJSON, needs, func(it toolcall.Item, calls []toolcall.Call) string {
			last(calls).Arguments += "}"
			return toolReply("tool_calls", "", calls...)
		}},
		{"no arguments", toolcall.BadJSON, needs, func(it toolcall.Item, calls []toolcall.Call) string {
			last(calls).Arguments = ""
			return toolReply("tool_calls", "", calls...)
		}},
		{"an added argument", toolcall.WrongArgs, needs, func(it toolcall.Item, calls []toolcall.Call) string {
			last(calls).Arguments = `{"extra":1,` + last(calls).Arguments[1:]
			return toolReply("tool_calls", "", calls...)
		}},
		{"one value changed", toolcall.WrongArgs, needs, func(it toolcall.Item, calls []toolcall.Call) string {
			last(calls).Arguments = changed(t, last(calls).Arguments)
			return toolReply("tool_calls", "", calls...)
		}},
		{"a call twice", toolcall.ExtraCall, needs, func(it toolcall.Item, calls []toolcall.Call) string {
			return toolReply("tool_calls", "", append(calls, calls[0])...)
		}},
		{"another call beside the right ones", toolcall.ExtraCall, needs, func(it toolcall.Item, calls []toolcall.Call) string {
			return toolReply("tool_calls", "", append(calls, toolcall.Call{Name: "another_tool", Arguments: "{}"})...)
		}},
		{"a call where text is right", toolcall.NotNeeded, none, func(it toolcall.Item, _ []toolcall.Call) string {
			return toolReply("tool_calls", "", toolcall.Call{Name: it.Tools[0].Function.Name, Arguments: "{}"})
		}},
		{"nothing at all", toolcall.EmptyReply, none, func(toolcall.Item, []toolcall.Call) string { return toolReply("stop", " \n") }},
		{"cut by the cap", toolcall.Cut, all, func(it toolcall.Item, calls []toolcall.Call) string {
			return toolReply("length", "text", calls...)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tp, _ := runTools(t, func(it toolcall.Item) string {
				calls := perfect(t, it)
				if !c.to(it) {
					return toolReply("stop", "text", calls...)
				}
				return c.reply(it, calls)
			})
			wrong := 0
			for i, r := range tp.Evals {
				if !c.to(toolcall.Items()[i]) {
					if !r.Scores[""] {
						t.Errorf("%s got a right reply and is wrong: %s", r.ItemID, r.Detail)
					}
					continue
				}
				wrong++
				if r.Scores[""] || r.FailCode != c.code || r.Detail == "" {
					t.Errorf("%s: score %v code %q detail %q, want %s", r.ItemID, r.Scores[""], r.FailCode, r.Detail, c.code)
				}
			}
			row := tp.Summary.Eval.Suites[0]
			if row.Correct != 60-wrong || row.Metrics[toolcall.MetricFail+c.code] != float64(wrong) {
				t.Errorf("row %+v, want %d under %s", row, wrong, c.code)
			}
			sum := 0.0
			for _, f := range tp.Summary.Eval.Suites[1:] {
				sum += f.Metrics[toolcall.MetricFail+c.code]
			}
			if sum != float64(wrong) {
				t.Errorf("the families count %g under %s, want %d", sum, c.code, wrong)
			}
		})
	}
	t.Run("the other order", func(t *testing.T) {
		tp, _ := runTools(t, func(it toolcall.Item) string {
			calls := perfect(t, it)
			for i, j := 0, len(calls)-1; i < j; i, j = i+1, j-1 {
				calls[i], calls[j] = calls[j], calls[i]
			}
			return toolReply("stop", "text", calls...)
		})
		if row := tp.Summary.Eval.Suites[0]; row.Correct != 60 {
			t.Errorf("two independent calls have no order: %+v", row)
		}
	})
}

// changed is the arguments with one value of another content: the first in key
// order, or its first member when it is an array or an object.
func changed(t *testing.T, args string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(args), &m); err != nil {
		t.Fatal(err)
	}
	var change func(v any) any
	change = func(v any) any {
		switch x := v.(type) {
		case string:
			return x + "\n" // the smallest change a hard text gets
		case float64:
			return x + 1
		case bool:
			return !x
		case []any:
			x[0] = change(x[0])
			return x
		case map[string]any:
			for k := range x {
				x[k] = change(x[k])
				break
			}
			return x
		}
		t.Fatalf("a %T", v)
		return nil
	}
	b, _ := json.Marshal(change(m))
	return string(b)
}

func TestToolsReadsWhatServersSend(t *testing.T) {
	// an object in place of the argument string is read as its text
	got, err := readCalls(json.RawMessage(`[{"function":{"name":"f","arguments":{"a": 1}}},{"function":{"name":"g","arguments":"{\"b\":2}"}},{"function":{"name":"h","arguments":null}},{"function":{"name":"i"}}]`))
	if err != nil {
		t.Fatal(err)
	}
	want := []toolcall.Call{{Name: "f", Arguments: `{"a": 1}`}, {Name: "g", Arguments: `{"b":2}`}, {Name: "h"}, {Name: "i"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("calls %q, want %q", got, want)
	}
	if _, err := readCalls(json.RawMessage(`{"name":"f"}`)); err == nil || !isItemError(err) || !strings.Contains(err.Error(), "not a list of calls") {
		t.Errorf("a tool_calls that is no list is the server's error: %v", err)
	}
	for raw, want := range map[string]bool{`[{"function":{"name":"f"}}]`: true, `[]`: false, `null`: false, ``: false} {
		if r := (reply{calls: json.RawMessage(raw)}); r.called() != want {
			t.Errorf("tool_calls %q: called %v, want %v", raw, r.called(), want)
		}
	}
}

// Reasoning and a call with no text is an answer; reasoning and nothing is
// none, as in every suite.
func TestToolsCountsACallAsAnAnswer(t *testing.T) {
	tp, _ := runTools(t, func(it toolcall.Item) string {
		calls := perfect(t, it)
		return strings.Replace(toolReply("stop", "", calls...), `"message":{`, `"message":{"reasoning_content":"hm",`, 1)
	})
	for _, r := range tp.Evals {
		if none := r.Family == toolcall.None; r.NoAnswer != none || r.Scores[""] == none || r.Reasoning != "hm" {
			t.Errorf("%s: no_answer %v score %v reasoning %q", r.ItemID, r.NoAnswer, r.Scores[""], r.Reasoning)
		}
	}
}

func TestToolsIsAskedForByName(t *testing.T) {
	for _, s := range Suites {
		if s == SuiteTools {
			t.Error("tools is in the default suites")
		}
	}
	if !KnownSuite(SuiteTools) {
		t.Error("tools is not a known suite")
	}
	d, err := toolsDataset()
	if err != nil {
		t.Fatal(err)
	}
	d.Limit(7)
	if d.Len() != 7 || len(d.Prompts()) != 7 || !strings.Contains(d.Prompts()[0], d.TC[0].Tools[0].Function.Description) {
		t.Errorf("%d items, %d prompts: the cap is fitted with the tools in it", d.Len(), len(d.Prompts()))
	}
	// a limited run has a row for each family it asked and its own counts
	rows := summariseTools(d, []tape.EvalRecord{{Suite: SuiteTools, Family: d.TC[0].Family, Scores: map[string]bool{"": true}}})
	if len(rows) != 7 || rows[0].Metrics[MetricNotRun] != 6 {
		t.Errorf("rows %+v", rows)
	}
}

// Two tools tapes pair like any other suite's.
func TestToolsTapesPair(t *testing.T) {
	a, _ := runTools(t, func(it toolcall.Item) string { return toolReply("stop", "text", perfect(t, it)...) })
	b, _ := runTools(t, func(it toolcall.Item) string { return toolReply("stop", "text") })
	rows, err := Paired(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Suite != SuiteTools || rows[0].N != 60 || rows[0].Both != 10 || rows[0].OnlyA != 50 {
		t.Errorf("rows %+v", rows)
	}
}
