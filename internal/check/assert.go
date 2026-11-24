package check

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/midagedev/toktape/internal/tape"
)

// The assertions. Each rule a case states is held to one reply, and what it
// leaves on the tape is its verdict and, when it failed, one line a reader
// can act on: what was wanted, and what came instead.

// reply is one answered case, read the way a client reads it.
type reply struct {
	// Content is choices[0].message.content: a string, or text parts joined.
	Content string
	// Reasoning is the thinking the reply carried under reasoning_content or
	// reasoning, the two spellings on the wire.
	Reasoning string
	// ToolCalls is the response's tool_calls array exactly as it came, nil
	// when the reply had none. Calls is the same array, read.
	ToolCalls json.RawMessage
	Calls     []toolCall
	// Finish is choices[0].finish_reason: "" when the server said none.
	Finish string
}

// toolCall is one entry of a reply's tool_calls array.
type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

// toolWant is a tool_call rule's argument: the function and the arguments.
type toolWant struct {
	Name      string
	Arguments map[string]any
}

// judge holds one reply to a case's rules, in the order the case states them.
func judge(c *Case, r reply) []tape.Assertion {
	out := make([]tape.Assertion, 0, len(c.Assertions))
	for _, rule := range c.Assertions {
		a := tape.Assertion{Kind: rule.Kind, Want: rule.Want}
		a.Pass, a.Detail = rule.check(c, r)
		out = append(out, a)
	}
	return out
}

// check is one rule's verdict. The string is "" when the rule passed.
func (rule Rule) check(c *Case, r reply) (bool, string) {
	switch rule.Kind {
	case kindContains:
		if strings.Contains(r.Content, rule.Want) {
			return true, ""
		}
		return false, "the reply does not contain " + quote(rule.Want) + r.why(c)
	case kindAbsent:
		if !strings.Contains(r.Content, rule.Want) {
			return true, ""
		}
		return false, "the reply contains " + quote(rule.Want) + r.why(c)
	case kindRegex:
		if rule.re != nil && rule.re.MatchString(r.Content) {
			return true, ""
		}
		return false, "the reply does not match /" + rule.Want + "/" + r.why(c)
	case kindJSONSchema:
		return rule.checkSchemaReply(r, c)
	case kindToolCall:
		return rule.checkToolCall(r, c)
	case kindStop:
		return rule.checkStop(r, c)
	case kindReasoning:
		has := strings.TrimSpace(r.Reasoning) != ""
		switch {
		case rule.Want == reasoningPresent && has, rule.Want == reasoningNone && !has:
			return true, ""
		case rule.Want == reasoningPresent:
			return false, "no reasoning came back, although thinking was switched on" + r.why(c)
		}
		return false, "reasoning came back: " + quote(clip(r.Reasoning, excerptRunes))
	}
	// Load refuses a kind that is not one of these, so this is a Rule built
	// by hand. Its failure names the kind rather than passing unrecognised.
	return false, "unknown assertion kind " + strconv.Quote(rule.Kind)
}

func (rule Rule) checkSchemaReply(r reply, c *Case) (bool, string) {
	v, err := parseJSON(r.Content)
	if err != nil {
		return false, "the reply is not JSON (" + err.Error() + ")" + r.why(c)
	}
	if err := matchSchema(rule.schema, v, ""); err != nil {
		return false, "the reply is JSON that does not fit the schema: " + err.Error()
	}
	return true, ""
}

func (rule Rule) checkToolCall(r reply, c *Case) (bool, string) {
	if len(r.Calls) == 0 {
		return false, "the reply has no tool_calls entry" + r.why(c)
	}
	if len(r.Calls) > 1 {
		return false, fmt.Sprintf("%d tool calls, want 1", len(r.Calls))
	}
	got := r.Calls[0]
	if got.Function.Name != rule.call.Name {
		return false, fmt.Sprintf("tool call %q, want %q", got.Function.Name, rule.call.Name)
	}
	args, err := argsOf(got.Function.Arguments)
	if err != nil {
		return false, "the tool call's arguments: " + err.Error()
	}
	if !jsonEqual(args, rule.call.Arguments) {
		return false, "arguments " + string(marshal(args)) + ", want " + string(marshal(rule.call.Arguments))
	}
	return true, ""
}

func (rule Rule) checkStop(r reply, c *Case) (bool, string) {
	if strings.Contains(r.Content, rule.Want) {
		return false, "the reply ran past the stop sequence " + quote(rule.Want)
	}
	if r.Finish == "length" {
		return false, fmt.Sprintf("the reply was cut at max_tokens %d, not by the stop sequence", c.MaxTokens)
	}
	if r.Finish != "" && r.Finish != "stop" {
		return false, "generation ended on finish_reason " + quote(r.Finish) + ", not on a stop"
	}
	return true, ""
}

// why says what else was true of a reply that did not hold what a rule
// wanted: that the token cap ended it, that it is a tool call or all
// reasoning and no answer, and else the text itself. It is appended to a
// failure's sentence, so "the reply does not contain X" is never the whole of
// what a reader is told.
func (r reply) why(c *Case) string {
	var b strings.Builder
	if r.Finish == "length" {
		fmt.Fprintf(&b, "; the reply was cut at max_tokens %d", c.MaxTokens)
	}
	switch {
	case r.Content == "" && len(r.Calls) > 0:
		b.WriteString("; the reply is a tool call and no text")
	case r.Content == "" && r.Reasoning != "":
		fmt.Fprintf(&b, "; the reply has no answer text, only %d characters of reasoning", utf8.RuneCountInString(r.Reasoning))
	case r.Content == "":
		b.WriteString("; the reply text is empty")
	default:
		b.WriteString("; reply: " + quote(clip(r.Content, excerptRunes)))
	}
	return b.String()
}

// parseToolWant reads a tool_call rule's argument, written as a JSON value or
// as the JSON in a string: {"name": ..., "arguments": {...}}.
func parseToolWant(raw json.RawMessage) (toolWant, error) {
	text := string(compact(raw))
	var s string
	if json.Unmarshal(raw, &s) == nil {
		text = s
	}
	var w struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(text), &w); err != nil || w.Name == "" || len(w.Arguments) == 0 {
		return toolWant{}, errors.New(`want: want {"name": ..., "arguments": {...}}`)
	}
	args, err := argsOf(w.Arguments)
	if err != nil {
		return toolWant{}, fmt.Errorf("want: arguments: %w", err)
	}
	return toolWant{Name: w.Name, Arguments: args}, nil
}

// argsOf reads a tool call's arguments: an object, or the OpenAI shape, a
// string holding one.
func argsOf(raw json.RawMessage) (map[string]any, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		raw = []byte(text)
	}
	var args map[string]any
	if err := decodeNumber(bytes.NewReader(raw), &args); err != nil || args == nil {
		return nil, errors.New("not a JSON object")
	}
	return args, nil
}

// completion is the non-streaming chat-completion shape: the fields a check
// reads out of choices[0], and nothing else.
type completion struct {
	Choices []struct {
		Message struct {
			Content          json.RawMessage `json:"content"`
			ReasoningContent *string         `json:"reasoning_content"`
			Reasoning        *string         `json:"reasoning"`
			ToolCalls        json.RawMessage `json:"tool_calls"`
		} `json:"message"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
}

// readReply reads one response body the way a client reads it.
func readReply(raw []byte) (reply, error) {
	var c completion
	if err := json.Unmarshal(raw, &c); err != nil {
		return reply{}, fmt.Errorf("the response is not a chat completion: %w", err)
	}
	if len(c.Choices) == 0 {
		return reply{}, errors.New("the response has no choices")
	}
	ch := c.Choices[0]
	var r reply
	text, err := textOf(ch.Message.Content)
	if err != nil {
		return reply{}, err
	}
	r.Content = text
	// The thinking has two spellings on the wire and the first non-empty one
	// wins, which is internal/server/sse.go's rule for the streamed delta:
	// reasoning_content (llama.cpp on --reasoning-format deepseek, vLLM,
	// exl3-serve), then reasoning (Ollama).
	for _, p := range []*string{ch.Message.ReasoningContent, ch.Message.Reasoning} {
		if p != nil && *p != "" {
			r.Reasoning = *p
			break
		}
	}
	if len(ch.Message.ToolCalls) > 0 && !isNull(ch.Message.ToolCalls) {
		r.ToolCalls = ch.Message.ToolCalls
		if err := json.Unmarshal(r.ToolCalls, &r.Calls); err != nil {
			return reply{}, fmt.Errorf("the response's tool_calls: %w", err)
		}
	}
	if ch.FinishReason != nil {
		r.Finish = *ch.FinishReason
	}
	return r, nil
}

// textOf reads a message's content: a string, null (no text), or an array of
// parts whose text is joined.
func textOf(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || isNull(raw) {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String(), nil
	}
	return "", errors.New("content is neither a string nor text parts")
}

func isNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// parseJSON reads one JSON value and nothing after it, with every number as
// a json.Number.
func parseJSON(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var rest any
	if err := dec.Decode(&rest); err != io.EOF {
		return nil, errors.New("text follows the JSON value")
	}
	return v, nil
}

// jsonEqual compares two values read by decodeNumber: numbers by their value,
// so "9.70" and "9.7" are one answer.
func jsonEqual(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		fx, ex := x.Float64()
		fy, ey := y.Float64()
		if ex != nil || ey != nil {
			return x.String() == y.String()
		}
		return fx == fy
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !jsonEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !jsonEqual(v, w) {
				return false
			}
		}
		return true
	}
	return false
}

// excerptRunes is how much of a reply a failure's sentence quotes.
const excerptRunes = 80

// clip is the start of s on one line: whitespace collapsed, cut at n runes.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// quote is s in double quotes as Go prints it, which keeps readable text
// readable and shows control characters.
func quote(s string) string {
	return strconv.Quote(s)
}
