package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/eval/toolcall"
	"github.com/midagedev/toktape/internal/server"
)

// What every request carries. One user message, temperature 0, seed 0, no
// streaming, and a thinking switch that depends on the run's ThinkingPlan:
//
//   - default sends no switch at all (the model as the server serves it);
//   - off sends both spellings: `reasoning_effort: "none"` is the
//     OpenAI-shaped switch (bloomery-serve reads it per chat template) and
//     `chat_template_kwargs.enable_thinking: false` is llama-server's spelling
//     of the same switch. A server reads the one it knows and ignores the
//     other;
//   - a level sends `reasoning_effort: "<level>"` and nothing else.
//
// The token cap covers reasoning and answer together (see AutoCap).

// retrySleeps are the waits between tries of one request that failed in
// transport or with 429, 502, 503 or 504; any other status ends the item.
var retrySleeps = []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 120 * time.Second}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type templateKwargs struct {
	EnableThinking bool `json:"enable_thinking"`
}

// Kinds of a ThinkingPlan.
const (
	thinkDefault = iota // no switch sent
	thinkOff            // both off spellings
	thinkLevel          // reasoning_effort: Level
)

// ThinkingPlan is the thinking switch a run sends with every request. The
// zero value is the default: no switch.
type ThinkingPlan struct {
	kind  int
	Level string // the reasoning_effort a thinkLevel plan sends
}

// ThinkingOffPlan is the plan --thinking off sends.
var ThinkingOffPlan = ThinkingPlan{kind: thinkOff}

// chatBody is the request, its keys in modelbench's order.
type chatBody struct {
	Model    string `json:"model,omitempty"`
	Messages any    `json:"messages"` // []chatMessage, or a tools item's own messages
	// Tools is what a tools item offers; no tool_choice goes with it, so the
	// server's default ("auto") decides.
	Tools              []toolcall.Tool `json:"tools,omitempty"`
	Temperature        int             `json:"temperature"`
	Seed               int             `json:"seed"`
	MaxTokens          int             `json:"max_tokens"`
	Stream             bool            `json:"stream"`
	ReasoningEffort    string          `json:"reasoning_effort,omitempty"`
	ChatTemplateKwargs *templateKwargs `json:"chat_template_kwargs,omitempty"`
}

// RequestBody is the JSON an item is sent as with thinking off, the shape
// every run sent before --thinking existed.
func RequestBody(model, prompt string, maxTokens int) json.RawMessage {
	return RequestBodyFor(model, prompt, maxTokens, ThinkingOffPlan)
}

// RequestBodyFor is the JSON an item is sent as under a thinking plan.
func RequestBodyFor(model, prompt string, maxTokens int, plan ThinkingPlan) json.RawMessage {
	return encodeBody(chatBody{Model: model, Messages: []chatMessage{{Role: "user", Content: prompt}}, MaxTokens: maxTokens}, plan)
}

// encodeBody writes a request under a thinking plan.
func encodeBody(body chatBody, plan ThinkingPlan) json.RawMessage {
	switch plan.kind {
	case thinkOff:
		body.ReasoningEffort = "none"
		body.ChatTemplateKwargs = &templateKwargs{EnableThinking: false}
	case thinkLevel:
		body.ReasoningEffort = plan.Level
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil {
		panic(fmt.Sprintf("eval: request body: %v", err)) // a struct of strings and ints
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// itemError is a request that did not give an answer: recorded as an error
// record, not as a wrong answer. A request that hit the per-item wall limit is
// not one: the model was asked and gave none in the time it was allowed, which
// is a wrong answer for the item (reply.timedOut).
type itemError struct{ msg string }

func (e *itemError) Error() string { return e.msg }

// reply is what an answer is read as.
type reply struct {
	content   string // as the server sent it
	answer    string // content with any think block removed: the only text scored
	reasoning string
	// reasoned is true when the reply carried reasoning: a reasoning field, a
	// think block in the content, or a reported reasoning token count above 0.
	reasoned         bool
	finishReason     string
	promptTokens     int
	completionTokens int
	// reasoningTokens is the server's count when it reported one
	// (reasoningKnown); with none it is unknown, not 0.
	reasoningTokens int
	reasoningKnown  bool
	thinkLeak       bool
	sent, answered  time.Time
	attempts        int
	// timedOut is true for the request that hit the per-item wall limit
	// (wallLimit): no reply came, so every text and count above is empty. It
	// is a result, not an error: the item stays in N as not correct.
	timedOut  bool
	wallLimit time.Duration
	// calls is the message's tool_calls as the server sent it, nil when it
	// sent none.
	calls json.RawMessage
}

// noAnswer is true when the reply held reasoning and no answer text.
func (r reply) noAnswer() bool { return r.reasoned && strings.TrimSpace(r.answer) == "" }

// called is true when the reply carried a tool call.
func (r reply) called() bool {
	c := strings.TrimSpace(string(r.calls))
	return c != "" && c != "null" && c != "[]"
}

// capHit is true when the server ended the reply on the token cap.
func (r reply) capHit() bool { return r.finishReason == "length" }

// StripThink removes a reasoning block from a reply's content: everything up
// to the last </think>, or the whole text when a <think> opens and never
// closes.
func StripThink(s string) string {
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		return s[i+len("</think>"):]
	}
	if strings.HasPrefix(strings.TrimSpace(s), "<think>") {
		return ""
	}
	return s
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
			Reasoning        *string `json:"reasoning"`
			// ToolCalls is read by the suite that offers tools (readCalls); the
			// others take a reply whatever is in it.
			ToolCalls json.RawMessage `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens            int `json:"prompt_tokens"`
		CompletionTokens        int `json:"completion_tokens"`
		CompletionTokensDetails *struct {
			ReasoningTokens *int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
}

// asker posts items to one server.
type asker struct {
	http    *http.Client
	url     string // the chat completions URL
	timeout time.Duration
	sleep   func(time.Duration)
	say     func(string)
}

func (a *asker) post(ctx context.Context, body []byte) (reply, error) {
	var last string
	for attempt := 0; attempt <= len(retrySleeps); attempt++ {
		rctx, cancel := context.WithTimeout(ctx, a.timeout)
		req, err := http.NewRequestWithContext(rctx, http.MethodPost, a.url, bytes.NewReader(body))
		if err != nil {
			cancel()
			return reply{}, &itemError{err.Error()}
		}
		req.Header.Set("Content-Type", "application/json")
		sent := time.Now()
		resp, err := a.http.Do(req)
		var raw []byte
		status := 0
		if err == nil {
			status = resp.StatusCode
			raw, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		wallHit := ctx.Err() == nil && errors.Is(rctx.Err(), context.DeadlineExceeded)
		cancel()
		answered := time.Now()
		switch {
		case err != nil && server.ClientCancelled(ctx, err):
			// The connection, or its body, failed under a ctx that ended: the
			// stop's, whatever words the transport used for it. Only a transport
			// failure is asked. A status the server answered is the item's own
			// result below, a 4xx that arrived just before the stop included:
			// asked of ctx alone, it was dropped as a stop and the item left no
			// error record (recgap6, 2026-12-06).
			return reply{}, stoppedBy(ctx, err)
		case wallHit:
			// The per-item wall limit is the bound that matters for a model
			// that reasons: a retry would only spend it again. The item stays in
			// N as not correct (2026-12-07; as an error it left N, and the score
			// rose by the hardest items). A model that thinks past the limit and
			// a server that hangs look the same from here: a run of them is
			// stopped as unusable (MaxConsecutiveErrors), a lone one is wrong.
			return reply{sent: sent, answered: answered, attempts: attempt + 1, timedOut: true, wallLimit: a.timeout}, nil
		case err != nil:
			last = err.Error()
		case status == http.StatusTooManyRequests || status == http.StatusBadGateway ||
			status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout:
			last = fmt.Sprintf("HTTP %d: %s", status, clipText(strings.TrimSpace(string(raw)), 500))
		case status < 200 || status >= 300:
			return reply{}, &itemError{fmt.Sprintf("HTTP %d: %s", status, clipText(strings.TrimSpace(string(raw)), 500))}
		default:
			r, err := readReply(raw)
			if err != nil {
				return reply{}, err
			}
			r.sent, r.answered, r.attempts = sent, answered, attempt+1
			return r, nil
		}
		if attempt < len(retrySleeps) {
			if a.say != nil {
				a.say(fmt.Sprintf("retry %d/%d in %s: %s", attempt+1, len(retrySleeps), retrySleeps[attempt], last))
			}
			// A stop in the wait before a retry is the stop's: the item never got
			// its answer, and a retry the stop prevented is no failure to record.
			if !sleepOrDone(ctx, a.sleep, retrySleeps[attempt]) {
				return reply{}, ctx.Err()
			}
		}
	}
	return reply{}, &itemError{fmt.Sprintf("gave up after %d tries: %s", len(retrySleeps)+1, last)}
}

// stoppedBy is the error of an item whose request the stop cut: ctx's own,
// which the run keeps as the Stopped's cause, or err when ctx is live and only
// err says it was cancelled.
func stoppedBy(ctx context.Context, err error) error {
	if cause := ctx.Err(); cause != nil {
		return cause
	}
	return err
}

// sleepOrDone waits d (through sleep when a test gave one) and reports false
// when ctx ended first.
func sleepOrDone(ctx context.Context, sleep func(time.Duration), d time.Duration) bool {
	if sleep != nil {
		sleep(d)
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// readReply reads the first choice of a chat completion the way a client does.
func readReply(raw []byte) (reply, error) {
	var resp chatResponse
	if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Choices) == 0 {
		return reply{}, &itemError{"no choices in the response: " + clipText(string(raw), 300)}
	}
	ch := resp.Choices[0]
	r := reply{
		finishReason:     ch.FinishReason,
		promptTokens:     resp.Usage.PromptTokens,
		completionTokens: resp.Usage.CompletionTokens,
		calls:            ch.Message.ToolCalls,
	}
	if ch.Message.Content != nil {
		r.content = *ch.Message.Content
	}
	for _, f := range []*string{ch.Message.ReasoningContent, ch.Message.Reasoning} {
		if f != nil && *f != "" {
			r.reasoning = *f
			break
		}
	}
	if d := resp.Usage.CompletionTokensDetails; d != nil && d.ReasoningTokens != nil {
		r.reasoningTokens, r.reasoningKnown = *d.ReasoningTokens, true
	}
	r.answer = StripThink(r.content)
	thinkBlock := r.answer != r.content
	r.reasoned = r.reasoning != "" || thinkBlock || r.reasoningTokens > 0
	r.thinkLeak = r.reasoned || strings.Contains(r.content, "<think") || strings.Contains(r.content, "</think>")
	return r, nil
}

// isItemError reports whether err is an item's own failure (not ctx ending).
func isItemError(err error) bool {
	var ie *itemError
	return errors.As(err, &ie)
}
