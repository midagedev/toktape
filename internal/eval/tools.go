package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/midagedev/toktape/internal/eval/toolcall"
	"github.com/midagedev/toktape/internal/tape"
)

// The tools suite (internal/eval/toolcall): each item offers tools and is
// judged by the calls that come back. It runs under the run's thinking mode and
// token cap like every suite. The request carries `tools` and no tool_choice,
// so what is measured is the model as the server calls tools by default, the
// server's own call parser included.

// toolsDataset is the generated items, held to their pin: a build whose
// generator drifted would ask other items under the same name.
func toolsDataset() (*Dataset, error) {
	items := toolcall.Items()
	if got := toolcall.Sum(items); got != toolcall.SHA256 {
		return nil, fmt.Errorf("the tools items this build generates hash to %s and the pin says %s: this build cannot ask the items other runs were asked", got, toolcall.SHA256)
	}
	return &Dataset{Suite: SuiteTools, TC: items, Revision: toolcall.Revision, SHA256: toolcall.SHA256, Origin: "built in"}, nil
}

// ToolsBody is the request of a tools item.
func ToolsBody(model string, it toolcall.Item, maxTokens int, plan ThinkingPlan) json.RawMessage {
	return encodeBody(chatBody{Model: model, Messages: it.Messages, Tools: it.Tools, MaxTokens: maxTokens}, plan)
}

// toolsText is an item's messages and tools as text: what the token cap is
// fitted against. A template writes the tools its own way, about this long.
func toolsText(it toolcall.Item) string {
	return string(ToolsBody("", it, 0, ThinkingPlan{}))
}

func (r *runner) askTools(ctx context.Context, it toolcall.Item) (tape.EvalRecord, error) {
	body := ToolsBody(r.model, it, r.maxTokens, r.plan)
	rp, err := r.asker.post(ctx, body)
	if err != nil {
		return tape.EvalRecord{ItemID: it.ID, Family: it.Family, Request: body, SentAt: sinceStart(r)}, err
	}
	var calls []toolcall.Call
	if rp.called() {
		if calls, err = readCalls(rp.calls); err != nil {
			return tape.EvalRecord{ItemID: it.ID, Family: it.Family, Request: body, SentAt: sinceStart(r)}, err
		}
	}
	rec := r.record(it.ID, body, rp)
	rec.Family = it.Family
	if len(calls) > 0 {
		rec.Extracted = callsJSON(calls)
		rec.NoAnswer = false // a call is an answer here, with no text beside it
	}
	v := toolcall.Score(it, calls, rp.answer)
	if rp.timedOut || rp.capHit() {
		// A reply that did not end is wrong whatever it holds so far, as in
		// every suite.
		v = toolcall.Verdict{Code: toolcall.Cut, Detail: stopNote(rp, r.maxTokens)}
	}
	rec.Scores = map[string]bool{"": v.Pass}
	rec.FailCode, rec.Detail = v.Code, v.Detail
	return rec, nil
}

// readCalls reads a message's tool_calls. The arguments are the OpenAI string,
// or an object, which some servers send in its place and which is read as its
// text. A tool_calls of another shape is the server's error, not a wrong
// answer of the model.
func readCalls(raw json.RawMessage) ([]toolcall.Call, error) {
	var sent []struct {
		Function struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &sent); err != nil {
		return nil, &itemError{fmt.Sprintf("tool_calls is not a list of calls (%v): %s", err, clipText(string(raw), 300))}
	}
	calls := make([]toolcall.Call, len(sent))
	for i, c := range sent {
		calls[i] = toolcall.Call{Name: c.Function.Name, Arguments: string(c.Function.Arguments)}
		var text string
		if json.Unmarshal(c.Function.Arguments, &text) == nil {
			calls[i].Arguments = text
		}
	}
	return calls, nil
}

// callsJSON is the calls as the record keeps them: a JSON array of name and raw
// argument text.
func callsJSON(calls []toolcall.Call) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(calls); err != nil {
		panic(fmt.Sprintf("eval: calls: %v", err)) // two strings each
	}
	return strings.TrimSpace(b.String())
}

// summariseTools is the suite's row over every item and one per family. Each
// row counts its wrong items by code (toolcall.MetricFail + the code); a code
// with no item has no entry.
func summariseTools(d *Dataset, recs []tape.EvalRecord) []tape.EvalSuiteSummary {
	row := func(family string) tape.EvalSuiteSummary {
		var sel []tape.EvalRecord
		for _, r := range recs {
			if r.Suite == SuiteTools && (family == "" || r.Family == family) {
				sel = append(sel, r)
			}
		}
		planned := 0
		for _, it := range d.TC {
			if family == "" || it.Family == family {
				planned++
			}
		}
		s := scoreRow(d, family, "", sel, planned)
		for _, r := range sel {
			if r.Error == "" && r.FailCode != "" {
				s.Metrics[toolcall.MetricFail+r.FailCode]++
			}
		}
		return s
	}
	out := []tape.EvalSuiteSummary{row("")}
	for _, f := range toolcall.Families {
		for _, it := range d.TC {
			if it.Family == f {
				out = append(out, row(f))
				break
			}
		}
	}
	return out
}
