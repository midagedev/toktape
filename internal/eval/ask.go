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
)

// What every request carries. One user message, temperature 0, seed 0, no
// streaming, and thinking off in both spellings: `reasoning_effort: "none"` is
// the OpenAI-shaped switch (bloomery-serve reads it per chat template) and
// `chat_template_kwargs.enable_thinking: false` is llama-server's spelling of
// the same switch. A server reads the one it knows and ignores the other.
const (
	MCMaxTokens   = 16
	CodeMaxTokens = 1024
)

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

// chatBody is the request, its keys in modelbench's order.
type chatBody struct {
	Model              string         `json:"model,omitempty"`
	Messages           []chatMessage  `json:"messages"`
	Temperature        int            `json:"temperature"`
	Seed               int            `json:"seed"`
	MaxTokens          int            `json:"max_tokens"`
	Stream             bool           `json:"stream"`
	ReasoningEffort    string         `json:"reasoning_effort"`
	ChatTemplateKwargs templateKwargs `json:"chat_template_kwargs"`
}

// RequestBody is the JSON an item is sent as.
func RequestBody(model, prompt string, maxTokens int) json.RawMessage {
	body := chatBody{
		Model: model, Messages: []chatMessage{{Role: "user", Content: prompt}},
		MaxTokens: maxTokens, ReasoningEffort: "none",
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
// record, not as a wrong answer.
type itemError struct{ msg string }

func (e *itemError) Error() string { return e.msg }

// reply is what an answer is read as.
type reply struct {
	content          string
	reasoning        string
	finishReason     string
	promptTokens     int
	completionTokens int
	thinkLeak        bool
	sent, answered   time.Time
	attempts         int
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
			Reasoning        *string `json:"reasoning"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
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
		cancel()
		answered := time.Now()
		switch {
		case ctx.Err() != nil:
			return reply{}, ctx.Err()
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
			if !sleepOrDone(ctx, a.sleep, retrySleeps[attempt]) {
				return reply{}, ctx.Err()
			}
		}
	}
	return reply{}, &itemError{fmt.Sprintf("gave up after %d tries: %s", len(retrySleeps)+1, last)}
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
	r.thinkLeak = r.reasoning != "" || strings.Contains(r.content, "<think") || strings.Contains(r.content, "</think>")
	return r, nil
}

// isItemError reports whether err is an item's own failure (not ctx ending).
func isItemError(err error) bool {
	var ie *itemError
	return errors.As(err, &ie)
}
