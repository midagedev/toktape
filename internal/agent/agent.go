package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// Defaults of Config. MaxTokens is large on purpose: a thinking model must
// not be zeroed by a cap that is smaller than its reasoning (thinking standard
// 6: the cap covers reasoning plus answer, and the bound that matters is time).
const (
	// DefaultMaxTokens is the per-turn cap of a Config that names none: the
	// ceiling `toktape eval` fits its cap under (eval.CapCeiling, 65,536;
	// 2026-12-07, it was a fixed 16,384). This package does not import eval,
	// so agentsmoke's test pins the two equal. The smoke does not use it as
	// it is: it fits the cap to the server's context with eval.AutoCapFor.
	DefaultMaxTokens = 65536
	// ConversationGrowth is the room an episode's conversation grows into
	// past its first request (replies and tool results), which a per-turn
	// cap fitted to a server's context must leave free. PIN(2026-12-07): the
	// largest growth measured, 19,857 tokens over 17 turns, in the three agent
	// tapes of 2026-11-26 (36 episodes, 12 of each of ernie55, hy4 and v41:
	// last turn's prompt tokens less the first's), rounded up to 20 * 1024.
	// A sample, not a bound: one read_file may return 64 KiB.
	ConversationGrowth = 20 * 1024
	checkerTimeout     = 120 * time.Second
	// repeatCap is how many identical calls in a row end an episode.
	repeatCap = 3
)

// PromptSHA is the sha256 of the system prompt and the tool schema, the pin
// the suite summary records.
func PromptSHA() string {
	h := sha256.New()
	h.Write([]byte(SystemPrompt))
	h.Write([]byte{0})
	h.Write(ToolsJSON())
	return hex.EncodeToString(h.Sum(nil))
}

// Config is how episodes are run. Every field that changes an outcome is a
// flag of the smoke binary or of `toktape agent` and is recorded.
type Config struct {
	BaseURL string // the server, "http://host:port"; /v1/chat/completions is added
	Model   string
	APIKey  string
	HTTP    *http.Client
	// Retries are the waits between tries of one request that failed in
	// transport or with 429, 502, 503 or 504; any other status is an env end.
	Retries []time.Duration

	Temperature float64
	// SeedBase + trial is the request's seed: the default, 0, is the trial
	// index.
	SeedBase  int
	MaxTokens int // per turn; 0 means DefaultMaxTokens
	// Thinking is the reasoning mode every request asks for; the zero value
	// is the default mode (no switch sent).
	Thinking Thinking
	// MaxTurns and Wall override the task's own caps when above zero.
	MaxTurns int
	Wall     time.Duration
	// RequestTimeout is the wall limit of one turn's request, its retries
	// included; 0 leaves the episode's wall cap as the only one. A request
	// that reaches it ends the episode as the wall cap does: a budget outcome,
	// or an env one when the request had already failed on its own.
	RequestTimeout time.Duration

	Env      Env
	WorkRoot string
	// Start is the run's start, from which SentAt counts; zero means each
	// episode's own start.
	Start time.Time
}

func (c *Config) maxTokens() int {
	if c.MaxTokens > 0 {
		return c.MaxTokens
	}
	return DefaultMaxTokens
}

// ChatURL is the endpoint a request goes to.
func ChatURL(base string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, "/v1") {
		return base + "/chat/completions"
	}
	return base + "/v1/chat/completions"
}

// The wire shapes of a request.
type (
	wireFunction struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	wireCall struct {
		ID       string       `json:"id"`
		Type     string       `json:"type"`
		Function wireFunction `json:"function"`
	}
	wireMessage struct {
		Role       string     `json:"role"`
		Content    string     `json:"content"`
		ToolCalls  []wireCall `json:"tool_calls,omitempty"`
		ToolCallID string     `json:"tool_call_id,omitempty"`
	}
	chatRequest struct {
		Model       string          `json:"model,omitempty"`
		Messages    []wireMessage   `json:"messages"`
		Tools       json.RawMessage `json:"tools"`
		ToolChoice  string          `json:"tool_choice"`
		Temperature float64         `json:"temperature"`
		Seed        int             `json:"seed"`
		MaxTokens   int             `json:"max_tokens"`
		Stream      bool            `json:"stream"`
		// The thinking switches, omitted in the default mode.
		ReasoningEffort    string          `json:"reasoning_effort,omitempty"`
		ChatTemplateKwargs *templateKwargs `json:"chat_template_kwargs,omitempty"`
	}
)

// reply is what a response is read as.
type reply struct {
	content, reasoning string
	calls              []wireCall
	finish             string
	prompt, cached     int
	completion         int
	reasoningTokens    int
	reasoningKnown     bool // the usage block carried a reasoning count
}

type respBody struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Message struct {
			Content          *string `json:"content"`
			ReasoningContent string  `json:"reasoning_content"`
			Reasoning        string  `json:"reasoning"`
			ToolCalls        []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails struct {
			ReasoningTokens *int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
}

// argString reads the arguments field: a string (the OpenAI shape) or an
// object some servers send as one.
func argString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	}
	return string(raw)
}

func parseReply(body []byte, turn int) (reply, error) {
	var rb respBody
	if err := json.Unmarshal(body, &rb); err != nil {
		return reply{}, fmt.Errorf("the response is not JSON: %v", err)
	}
	if len(rb.Error) > 0 && string(rb.Error) != "null" {
		return reply{}, fmt.Errorf("the server answered an error: %s", clip(string(rb.Error), 300))
	}
	if len(rb.Choices) == 0 {
		return reply{}, errors.New("the response has no choices")
	}
	ch := rb.Choices[0]
	r := reply{finish: ch.FinishReason, prompt: rb.Usage.PromptTokens, completion: rb.Usage.CompletionTokens,
		cached: rb.Usage.PromptTokensDetails.CachedTokens}
	if n := rb.Usage.CompletionTokensDetails.ReasoningTokens; n != nil {
		r.reasoningTokens, r.reasoningKnown = *n, true
	}
	if ch.Message.Content != nil {
		r.content = *ch.Message.Content
	}
	r.reasoning = ch.Message.ReasoningContent
	if r.reasoning == "" {
		r.reasoning = ch.Message.Reasoning
	}
	for i, tc := range ch.Message.ToolCalls {
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d_%d", turn, i)
		}
		r.calls = append(r.calls, wireCall{ID: id, Type: "function", Function: wireFunction{Name: tc.Function.Name, Arguments: argString(tc.Function.Arguments)}})
	}
	return r, nil
}

// requestCut marks the failure of a request that its context's end cut: the
// stop, or the episode's wall cap. It keeps the failure's own words (the tape's
// turn Error is unchanged) and wraps it, so errors.Is still sees the cause.
// post spells it once and RunEpisode reads it, as the server package spells a
// cancel with CancelledStream and its readers ask IsCancelled (recgap5,
// 2026-12-06).
//
// retryCut says what was cut. False: the request was in flight, and its
// connection or body failed under the context's end. True: the request had
// already failed on its own account (a transient status, or a connection that
// failed with the context still live) and the end only prevented its retry; err
// is that failure, not the cause. RunEpisode classes the two apart, for the wall
// cap (recgap6, 2026-12-06): an outage the clock happened to end during its
// backoff is the server's, as it is when the retries run out first.
type requestCut struct {
	err      error
	retryCut bool
}

func (e *requestCut) Error() string { return e.err.Error() }
func (e *requestCut) Unwrap() error { return e.err }

// isRequestCut says whether err is a failure post spelled as cut.
func isRequestCut(err error) bool {
	var cut *requestCut
	return errors.As(err, &cut)
}

// isRetryCut says whether err is a cut that only prevented a retry (see
// requestCut): the request had failed before the context ended.
func isRetryCut(err error) bool {
	var cut *requestCut
	return errors.As(err, &cut) && cut.retryCut
}

// contextFull matches a server's refusal of a prompt longer than its context:
// bloomery ("the context holds"), llama.cpp (exceed_context_size_error), vLLM
// and SGLang ("maximum context length", "the model's context length"), and
// OpenAI's code (context_length_exceeded).
var contextFull = regexp.MustCompile(`(?i)^HTTP 4(?:00|13): .*(?:the context holds|exceed_context_size|context_length_exceeded|exceeds the available context|maximum context length|model's context length)`)

// isContextFull says whether err is that refusal.
func isContextFull(err error) bool { return contextFull.MatchString(err.Error()) }

// post sends one request, retrying the transient failures. A non-200 is an
// error that names the status.
//
// A failure of the connection or of its body under a context that has ended is
// the context's, and is returned as a requestCut without a retry; whether it is
// one is the rule every stoppable request here asks, server.ClientCancelled. A
// status the server answered never is: the server failed on its own account,
// whenever the stop arrived. A failure that earned a retry the context's end
// then prevented (a transient status, or a connection that failed with the
// context still live) is returned as a requestCut with retryCut set: the request
// never got its answer, and RunEpisode reads who ended the episode off the
// context (the stop's; the wall's is the failure's).
func (c *Config) post(ctx context.Context, body []byte) ([]byte, error) {
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	var last error
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ChatURL(c.BaseURL), bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if c.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.APIKey)
		}
		resp, err := client.Do(req)
		transport, retry := true, true // the connection or its body failed: tried again
		if err == nil {
			b, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			switch {
			case rerr != nil:
				err = rerr
			case resp.StatusCode == http.StatusOK:
				return b, nil
			default:
				transport = false
				err = fmt.Errorf("HTTP %d: %s", resp.StatusCode, clip(strings.TrimSpace(string(b)), 300))
				retry = resp.StatusCode == 429 || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504
			}
		}
		if transport && server.ClientCancelled(ctx, err) {
			return nil, &requestCut{err: err}
		}
		last = err
		if !retry || try >= len(c.Retries) {
			return nil, last
		}
		if ctx.Err() != nil {
			return nil, &requestCut{err: last, retryCut: true}
		}
		select {
		case <-time.After(c.Retries[try]):
		case <-ctx.Done():
			// the failure that earned the wait stays the error's words, not the
			// context's: it is what the episode ends on when the wall cut the wait
			return nil, &requestCut{err: last, retryCut: true}
		}
	}
}

// historyArguments is what a call's arguments are sent back as. A server may
// parse them again, and one that gets text that is not JSON can answer 500,
// which would turn a model's malformed call (a format outcome) into the
// server's fault (env): such arguments go back as {}. The tape's AgentCall
// keeps the raw string.
func historyArguments(raw string) string {
	if json.Valid([]byte(raw)) {
		return raw
	}
	return "{}"
}

// state is what the loop tracks between calls.
type state struct {
	done    bool
	capped  bool
	ctxFull bool // capped by the server's context, which the conversation outgrew
	envErr  string
	lastSig string
	streak  int
}

// RunEpisode runs one episode of a task and returns its record. It always
// returns one: a failure of the sandbox or the server is the record's Outcome
// (env) and Error, and the episode is then not in N. index is the record's
// send order.
func (c *Config) RunEpisode(ctx context.Context, inst *Instance, trial, index int) tape.EvalRecord {
	t := inst.Task
	rec := tape.EvalRecord{Index: index, Suite: "agent", ItemID: t.ID, Family: t.Family, Trial: trial, Scores: map[string]bool{"": false}}
	fail := func(msg string) tape.EvalRecord {
		rec.Outcome, rec.Error = tape.OutcomeEnv, msg
		return rec
	}
	if c.Env == nil {
		return fail("no sandbox")
	}
	dirs, err := newEpisodeDirs(c.WorkRoot)
	if err != nil {
		return fail(err.Error())
	}
	defer dirs.remove()
	if err := materialise(dirs, inst); err != nil {
		return fail(err.Error())
	}
	root, err := os.OpenRoot(dirs.work)
	if err != nil {
		return fail(err.Error())
	}
	defer root.Close()
	box := &toolbox{root: root, dir: dirs.work, env: c.Env}

	maxTurns, wall := t.MaxTurns, time.Duration(t.WallS)*time.Second
	if c.MaxTurns > 0 {
		maxTurns = c.MaxTurns
	}
	if c.Wall > 0 {
		wall = c.Wall
	}
	started := time.Now()
	runStart := c.Start
	if runStart.IsZero() {
		runStart = started
	}
	ectx, cancel := context.WithTimeout(ctx, wall)
	defer cancel()

	req := chatRequest{
		Model: c.Model, Tools: ToolsJSON(), ToolChoice: "auto", Temperature: c.Temperature,
		Seed: c.SeedBase + trial, MaxTokens: c.maxTokens(),
		Messages: []wireMessage{{Role: "system", Content: SystemPrompt}, {Role: "user", Content: inst.Prompt}},
	}
	c.Thinking.apply(&req)
	var st state
	var reasoningTokens, capHitTurns, reasoningTurns int
	var reasoningKnown bool
	for turn := 0; ; turn++ {
		if turn >= maxTurns {
			st.capped = true
			break
		}
		body, err := marshalNoEscape(req)
		if err != nil {
			return fail(err.Error())
		}
		at := time.Now()
		tt := tape.AgentTurn{Request: body, SentAt: at.Sub(runStart)}
		rctx, endRequest := ectx, context.CancelFunc(func() {})
		if c.RequestTimeout > 0 {
			rctx, endRequest = context.WithTimeout(ectx, c.RequestTimeout)
		}
		raw, err := c.post(rctx, body)
		requestEnded := rctx.Err() != nil // read before endRequest, which ends it too
		endRequest()
		tt.Elapsed = time.Since(at)
		if err != nil {
			// A context that ended is the reason only for a request it cut
			// (isRequestCut): a failure the server made on its own account is
			// an env end whenever a stop or the wall cap came after it.
			//
			// One rule for a failure whose retry the end prevented (isRetryCut),
			// so the same outage is not classed by the clock: for the stop it is
			// the stop's (the episode never reached its end, and is dropped); for
			// the wall it is the server's, an env end naming the failure, as it
			// is when the retries run out first. The wall is the episode's
			// budget only for a request in flight when it ended, whose answer it
			// cut. The per-request limit reads as the wall does.
			switch {
			case ctx.Err() != nil && isRequestCut(err):
				st.envErr = interruptedPrefix + ctx.Err().Error()
			case requestEnded && isRequestCut(err) && !isRetryCut(err):
				st.capped = true // the wall cap or the request's own limit, in the middle of a request
			case turn > 0 && isContextFull(err):
				// The first request fitted, so what filled the context is what
				// the model asked to read and wrote since. A first request that
				// does not fit is a server too small for the suite: env.
				st.capped, st.ctxFull = true, true
			default:
				st.envErr = "request: " + err.Error()
			}
			tt.Error = err.Error()
			rec.Turns = append(rec.Turns, tt)
			break
		}
		r, err := parseReply(raw, turn)
		if err != nil {
			st.envErr = err.Error()
			tt.Error = err.Error()
			rec.Turns = append(rec.Turns, tt)
			break
		}
		tt.Content, tt.Reasoning, tt.FinishReason = r.content, r.reasoning, r.finish
		tt.PromptTokens, tt.CachedTokens, tt.CompletionTokens = r.prompt, r.cached, r.completion
		tt.ReasoningTokens, tt.ReasoningKnown = r.reasoningTokens, r.reasoningKnown
		if r.reasoningKnown {
			reasoningTokens += r.reasoningTokens
			reasoningKnown = true
		}
		if r.finish == "length" {
			capHitTurns++
		}
		if HasReasoning(tt) {
			reasoningTurns++
		}
		rec.PromptTokens += r.prompt
		rec.CompletionTokens += r.completion

		if len(r.calls) == 0 {
			tt.CallAsText = looksLikeCall(r.content)
			rec.Turns = append(rec.Turns, tt)
			break // a turn with no call ends the episode
		}
		asst := wireMessage{Role: "assistant", Content: r.content}
		var results []wireMessage
		for i, call := range r.calls {
			if st.done {
				break // nothing after done is run
			}
			cutHere := r.finish == "length" && i == len(r.calls)-1
			ac, msg := c.runCall(ectx, box, call, &st, cutHere)
			tt.Calls = append(tt.Calls, ac)
			asst.ToolCalls = append(asst.ToolCalls, wireCall{ID: call.ID, Type: "function",
				Function: wireFunction{Name: call.Function.Name, Arguments: historyArguments(call.Function.Arguments)}})
			results = append(results, wireMessage{Role: "tool", ToolCallID: call.ID, Content: msg})
			if st.capped {
				break
			}
		}
		rec.Turns = append(rec.Turns, tt)
		if st.done || st.capped {
			break
		}
		req.Messages = append(req.Messages, asst)
		req.Messages = append(req.Messages, results...)
	}
	rec.Elapsed = time.Since(started)
	cancel()

	pending, capCut := EndState(rec.Turns)
	f := facts{Env: st.envErr, Pending: pending, CapCut: capCut, Capped: st.capped, Done: st.done}
	v := Verdict{}
	if st.envErr == "" {
		v, err = judge(ctx, c.Env, dirs, inst)
		switch {
		case err != nil && ctx.Err() != nil:
			// The stop cut the checker off: the episode has no verdict, which is
			// not the sandbox failing. The run leaves it out like one cut in a
			// request.
			f.Env = interruptedPrefix + ctx.Err().Error()
		case err != nil:
			f.Env = "checker: " + err.Error()
		}
	}
	f.DonePassed = st.done && v.Pass
	rec.Outcome = outcomeOf(f)
	rec.Error = f.Env
	rec.Scores[""] = rec.Outcome == tape.OutcomePass
	if rec.Outcome != tape.OutcomePass && f.Env == "" {
		rec.Detail = v.Detail
		if st.ctxFull {
			rec.Detail = strings.TrimSpace("the conversation outgrew the server's context. " + v.Detail)
		}
	}
	rec.Metrics = map[string]float64{"checker_pass": b2f(v.Pass), "done_called": b2f(st.done)}
	rec.ReasoningTokens, rec.ReasoningKnown = reasoningTokens, reasoningKnown
	rec.Metrics["rung"] = float64(t.Rung)
	rec.Metrics["cap_hit_turns"] = float64(capHitTurns)
	rec.Metrics["reasoning_turns"] = float64(reasoningTurns)
	if reasoningKnown {
		rec.Metrics["reasoning_tokens"] = float64(reasoningTokens)
	}
	if passed, total := declaredChecks(t, v); total > 0 {
		rec.Metrics["checks_passed"], rec.Metrics["checks_total"] = float64(passed), float64(total)
	}
	if len(rec.Turns) > 0 {
		rec.Request = rec.Turns[0].Request
		last := rec.Turns[len(rec.Turns)-1]
		rec.Content, rec.Reasoning = last.Content, last.Reasoning
		rec.SentAt = rec.Turns[0].SentAt
		rec.NoAnswer = NoAnswerTurn(last)
	}
	return rec
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// runCall reads and runs one call, updates the state and returns the tape's
// record of it and the tool message the model is sent.
// cutHere is true for the last call of a turn the token cap ended: its
// arguments are cut, which is the cap's doing, and the message says so.
func (c *Config) runCall(ctx context.Context, box *toolbox, call wireCall, st *state, cutHere bool) (tape.AgentCall, string) {
	name, args := call.Function.Name, call.Function.Arguments
	ac := tape.AgentCall{ID: call.ID, Name: name, Arguments: args}
	cc := checkCall(name, args)
	var msg string
	if cc.validity != tape.CallExecuted {
		ac.Validity, msg = cc.validity, cc.msg
		if cutHere && cc.validity == tape.CallMalformed {
			msg = CutCallMessage(name)
		}
	} else {
		r := box.run(ctx, name, cc.args)
		ac.Validity, msg, ac.Elapsed = r.validity, r.result, r.elapsed
		if r.validity == tape.CallExecuted {
			if name == ToolDone {
				st.done = true
			}
		}
	}
	ac.Result = msg
	sig := name + "\x00" + args
	if sig == st.lastSig {
		st.streak++
	} else {
		st.lastSig, st.streak = sig, 1
	}
	if st.streak >= repeatCap && !st.done {
		st.capped = true
	}
	return ac, msg
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// episodeDirs are one episode's directories under the work root: the
// workspace the model's tools see, and the checker's own, which is bound
// beside it only for the checker.
type episodeDirs struct{ root, work, check string }

func newEpisodeDirs(workRoot string) (*episodeDirs, error) {
	if workRoot == "" {
		return nil, errors.New("no work root")
	}
	root, err := os.MkdirTemp(workRoot, "ep-")
	if err != nil {
		return nil, err
	}
	// MkdirTemp makes 0700, and a sandbox that runs as another user (nobody,
	// when toktape is root) must pass through the episode directory to reach
	// the workspace and the checker's files.
	if err := os.Chmod(root, 0o755); err != nil {
		os.RemoveAll(root)
		return nil, err
	}
	d := &episodeDirs{root: root, work: filepath.Join(root, "work"), check: filepath.Join(root, "check")}
	for _, p := range []string{d.work, d.check} {
		if err := os.Mkdir(p, 0o755); err != nil {
			os.RemoveAll(root)
			return nil, err
		}
	}
	return d, nil
}

func (d *episodeDirs) remove() { _ = os.RemoveAll(d.root) }

// randomMarker is a per-run token the checker must echo, so a workspace
// cannot pass by printing a verdict-shaped line of its own: the checker's
// output is read only from the checker, but a marker the model cannot know
// costs nothing.
func randomMarker() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("agent: random marker: %v", err))
	}
	return hex.EncodeToString(b[:])
}

// declaredChecks is the checks_passed and checks_total an episode records. A
// task that declares its check count (Task.Checks) always reports it, so a
// checker that exits early with no count (a missing file) is 0 of N and stays
// in the partial-credit mean instead of leaving it; a task that declares none
// reports what its checker said.
func declaredChecks(t *Task, v Verdict) (passed, total int) {
	if t.Checks <= 0 {
		return v.Passed, v.Total
	}
	if v.Total == t.Checks {
		return v.Passed, t.Checks
	}
	return 0, t.Checks
}
