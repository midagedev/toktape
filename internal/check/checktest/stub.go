// Package checktest is a stub chat server for tests of `toktape check`.
//
// It plays a thinking model behind a server: it reads each request the way a
// server would hand a conversation to a model, answers the case set's small
// tasks, and splits reasoning from the answer. Each Fault is one way a real
// server breaks a template feature, applied to what the model is shown or to
// what the client is given, so a test can say "a server that drops the
// system message" and mean it.
//
// It is imported by tests only. Nothing in the product imports it.
package checktest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Fault is one way a server breaks a template feature.
type Fault string

const (
	// DropSystem ignores system turns: the model never sees one.
	DropSystem Fault = "drop_system"
	// DropHistory loses every user and assistant turn but the last one. A
	// system turn and a tool's result survive it.
	DropHistory Fault = "drop_history"
	// DropToolResult drops tool turns: the model never sees what a tool
	// returned.
	DropToolResult Fault = "drop_tool_result"
	// DropTools offers the model no tools: the request's tools array is
	// dropped before the template runs.
	DropTools Fault = "drop_tools"
	// ToolCallAsText leaves the model's tool call in the reply text; no
	// tool_calls entry is built.
	ToolCallAsText Fault = "tool_call_as_text"
	// ThinkLeak leaves the model's reasoning in the reply text, inside
	// think tags, instead of the reasoning field.
	ThinkLeak Fault = "think_leak"
	// DropReasoning discards the model's reasoning when the request asked for
	// thinking: the reply has no reasoning field and no think tags.
	DropReasoning Fault = "drop_reasoning"
	// OffIgnored thinks although the request asked for thinking off.
	OffIgnored Fault = "thinking_off_ignored"
	// IgnoreSchema ignores response_format: the model answers a question
	// in its own words.
	IgnoreSchema Fault = "ignore_response_format"
	// MangleNonASCII carries non-ASCII reply text through a Latin-1
	// misdecoding of its UTF-8 bytes.
	MangleNonASCII Fault = "mangle_non_ascii"
	// IgnoreStop ignores the request's stop sequences.
	IgnoreStop Fault = "ignore_stop"
	// AnswersNothing is not a server fault: the model behind the server
	// answers every task with a refusal, and no template can help it.
	AnswersNothing Fault = "answers_nothing"
)

// TB is what the stub needs from a *testing.T.
type TB interface {
	Helper()
	Cleanup(func())
}

// Option configures a stub.
type Option func(*Server)

// WithFaults makes the server break these features.
func WithFaults(faults ...Fault) Option {
	return func(s *Server) { s.faults = append(s.faults, faults...) }
}

// OpenAI makes the server speak only the OpenAI protocol: /props is 404 and
// /v1/models lists these ids. Without it the server answers /props the way a
// llama-server does and lists no models.
func OpenAI(models ...string) Option {
	return func(s *Server) { s.props, s.models = "", models }
}

// FailCase makes the server answer status to every chat request whose body
// holds marker, with message in an error envelope.
func FailCase(marker string, status int, message string) Option {
	return func(s *Server) {
		s.failMarker, s.failStatus = marker, status
		s.failBody, _ = json.Marshal(map[string]any{"error": map[string]string{"message": message, "type": "server_error"}})
	}
}

// ReplyCase makes the server answer status and body, as written, to every
// chat request whose body holds marker.
func ReplyCase(marker string, status int, body string) Option {
	return func(s *Server) { s.failMarker, s.failStatus, s.failBody = marker, status, []byte(body) }
}

// llamaProps is what a llama-server's /props says.
const llamaProps = `{
  "model_path": "/models/gguf/Qwen3.5-35B-A3B-UD-Q4_K_M.gguf",
  "build_info": "b4321-abcdef12",
  "chat_template": "chatml",
  "total_slots": 1,
  "default_generation_settings": {"n_ctx": 32768}
}`

// Server is a running stub.
type Server struct {
	// URL is the server's base URL, for Options.BaseURL.
	URL string

	props      string
	models     []string
	faults     []Fault
	failMarker string
	failStatus int
	failBody   []byte

	mu         sync.Mutex
	requests   []Request
	inFlight   atomic.Int32
	overlapped atomic.Bool
}

// New starts a stub and closes it when the test ends.
func New(t TB, opts ...Option) *Server {
	t.Helper()
	s := &Server{props: llamaProps, failStatus: http.StatusInternalServerError}
	for _, o := range opts {
		o(s)
	}
	httpSrv := httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = httpSrv.URL
	t.Cleanup(httpSrv.Close)
	return s
}

// Requests returns every chat request the server had, in arrival order.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Serial reports whether no chat request arrived while another was being
// answered.
func (s *Server) Serial() bool {
	return !s.overlapped.Load()
}

func (s *Server) has(f Fault) bool {
	for _, e := range s.faults {
		if e == f {
			return true
		}
	}
	return false
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Server", "llama.cpp")
	switch r.URL.Path {
	case "/props":
		if s.props == "" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, s.props)
	case "/v1/models":
		if s.models == nil {
			http.NotFound(w, r)
			return
		}
		data := make([]map[string]string, len(s.models))
		for i, id := range s.models {
			data[i] = map[string]string{"id": id, "object": "model", "owned_by": "stub"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	case "/v1/chat/completions":
		s.chat(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	var req Request
	if err != nil || json.Unmarshal(raw, &req) != nil {
		http.Error(w, `{"error":{"message":"the body is not a chat completion"}}`, http.StatusBadRequest)
		return
	}
	req.Raw = raw

	// A request takes a moment, so two in flight at once is something the
	// server can see.
	if n := s.inFlight.Add(1); n > 1 {
		s.overlapped.Store(true)
	}
	time.Sleep(2 * time.Millisecond)
	s.inFlight.Add(-1)
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if s.failMarker != "" && strings.Contains(string(raw), s.failMarker) {
		w.WriteHeader(s.failStatus)
		_, _ = w.Write(s.failBody)
		return
	}
	_ = json.NewEncoder(w).Encode(s.respond(&req))
}

// Request is one chat completion the stub was asked for.
type Request struct {
	// Raw is the body as it arrived.
	Raw             []byte          `json:"-"`
	Model           string          `json:"model"`
	Messages        []Message       `json:"messages"`
	Tools           json.RawMessage `json:"tools"`
	ResponseFormat  json.RawMessage `json:"response_format"`
	Stop            []string        `json:"stop"`
	ReasoningEffort string          `json:"reasoning_effort"`
	// EnableThinking is chat_template_kwargs.enable_thinking; nil when the
	// request sent none.
	EnableThinking *bool    `json:"-"`
	Temperature    *float64 `json:"temperature"`
	MaxTokens      int      `json:"max_tokens"`
	Stream         *bool    `json:"stream"`
}

type requestAlias Request

// UnmarshalJSON reads the body, and the one template switch out of its bag.
func (r *Request) UnmarshalJSON(raw []byte) error {
	var a struct {
		requestAlias
		ChatTemplateKwargs struct {
			EnableThinking *bool `json:"enable_thinking"`
		} `json:"chat_template_kwargs"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return err
	}
	*r = Request(a.requestAlias)
	r.EnableThinking = a.ChatTemplateKwargs.EnableThinking
	return nil
}

// Message is one turn of a request's conversation.
type Message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []Call          `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
}

// Text is the turn's content, "" when it is null.
func (m Message) Text() string {
	var s string
	_ = json.Unmarshal(m.Content, &s)
	return s
}

// Call is one tool call replayed in a request.
type Call struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// The response, in the non-streaming chat-completion shape.
type response struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Model   string   `json:"model"`
	Choices []choice `json:"choices"`
}

type choice struct {
	Index        int     `json:"index"`
	Message      message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

type message struct {
	Role             string  `json:"role"`
	Content          *string `json:"content"`
	ReasoningContent string  `json:"reasoning_content,omitempty"`
	ToolCalls        []call  `json:"tool_calls,omitempty"`
}

type call struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// stationRe finds the station of a weather reading in whichever turn carries
// it: a tool's result, or the same record written in a user's turn.
var stationRe = regexp.MustCompile(`"station": "([A-Z0-9-]+)"`)

// modelReply is what the model decides, before the server shapes it.
type modelReply struct {
	text     string
	thinking string
	call     *call
}

// respond is the server's whole job: hand the model what it was shown, then
// shape what the model said.
func (s *Server) respond(req *Request) response {
	shown := s.deliver(req.Messages)
	m := s.model(req, shown, len(req.Tools) > 0 && !s.has(DropTools), s.thinking(req))

	// The server's parser: a tool call it does not recognise stays text.
	if s.has(ToolCallAsText) && m.call != nil {
		m.text = fmt.Sprintf("<tool_call>\n{\"name\": %q, \"arguments\": %s}\n</tool_call>", m.call.Function.Name, m.call.Function.Arguments)
		m.call = nil
	}
	if s.has(DropReasoning) {
		m.thinking = ""
	}
	// The reasoning split: a server that does not make one leaves the
	// thinking where the model wrote it.
	if m.thinking != "" && s.has(ThinkLeak) {
		m.text = "<think>" + m.thinking + "</think>" + m.text
		m.thinking = ""
	}
	if s.has(MangleNonASCII) {
		m.text = mojibake(m.text)
	}
	finish := "stop"
	if m.call != nil {
		finish = "tool_calls"
	}
	// A stop sequence is honoured by being cut out of the reply, with all
	// that followed it.
	if !s.has(IgnoreStop) {
		for _, stop := range req.Stop {
			if i := strings.Index(m.text, stop); i >= 0 {
				m.text = m.text[:i]
			}
		}
	}

	msg := message{Role: "assistant", ReasoningContent: m.thinking}
	if m.call != nil {
		msg.ToolCalls = []call{*m.call}
	} else {
		msg.Content = &m.text
	}
	model := req.Model
	if model == "" {
		model = "stub-model-Q4_K_M"
	}
	return response{
		ID: "chatcmpl-stub", Object: "chat.completion", Model: model,
		Choices: []choice{{Message: msg, FinishReason: finish}},
	}
}

// deliver is what the server shows the model of a conversation, after each
// of the server's own faults.
func (s *Server) deliver(msgs []Message) []Message {
	if s.has(DropSystem) {
		msgs = withoutRole(msgs, "system")
	}
	if s.has(DropToolResult) {
		msgs = withoutRole(msgs, "tool")
	}
	if s.has(DropHistory) {
		var kept []Message
		for _, m := range msgs {
			if m.Role != "user" && m.Role != "assistant" {
				kept = append(kept, m)
			}
		}
		msgs = append(kept, msgs[len(msgs)-1])
	}
	return msgs
}

func withoutRole(msgs []Message, role string) []Message {
	var out []Message
	for _, m := range msgs {
		if m.Role != role {
			out = append(out, m)
		}
	}
	return out
}

// thinking reports whether the model thinks on this request: its own default
// is to think, and a switch the server honours turns that off or on.
func (s *Server) thinking(req *Request) bool {
	if s.has(OffIgnored) {
		return true
	}
	if on := req.EnableThinking; on != nil {
		return *on
	}
	return req.ReasoningEffort != "none"
}

// model is the model: it reads what it was shown and answers the task there.
// It knows the case set's little stories by their words, not by the ids a
// request never carries.
func (s *Server) model(req *Request, shown []Message, hasTools, thinking bool) modelReply {
	if s.has(AnswersNothing) {
		return modelReply{text: "I cannot help with that."}
	}
	texts := make([]string, len(shown))
	for i, m := range shown {
		texts[i] = m.Text()
		for _, tc := range m.ToolCalls {
			texts[i] += "\n" + tc.Function.Name + " " + tc.Function.Arguments
		}
	}
	joined := strings.Join(texts, "\n")
	last := texts[len(texts)-1]

	sums := func(answer, thought string) modelReply {
		m := modelReply{text: answer}
		if thinking {
			m.thinking = thought
		}
		return m
	}
	switch {
	case strings.Contains(last, "between the quotes") && strings.Contains(last, "RIVER-STONE-08"):
		// The instruction is in the system turn; without it, the user's
		// request is all the model has.
		if strings.Contains(joined, "AMBER-FALCON-31") {
			return modelReply{text: "AMBER-FALCON-31"}
		}
		return modelReply{text: "RIVER-STONE-08"}
	case strings.Contains(last, "AMBER-FALCON-31"):
		return modelReply{text: "AMBER-FALCON-31"}
	case strings.Contains(last, "the FIRST code word you gave me"):
		for _, t := range texts {
			switch {
			case strings.Contains(t, "CEDAR-COMET-77"):
				return modelReply{text: "CEDAR-COMET-77"}
			case strings.Contains(t, "BIRCH-LANTERN-05"):
				return modelReply{text: "BIRCH-LANTERN-05"}
			}
		}
		return modelReply{text: "I have not given you a code word."}
	case strings.Contains(last, "Two code words were given in order"):
		return modelReply{text: "CEDAR-COMET-77"}
	case hasTools && strings.Contains(last, "with the weather tool"):
		var c call
		c.ID, c.Type = "call_stub", "function"
		c.Function.Name = "get_weather"
		c.Function.Arguments = `{"city": "Seoul"}`
		return modelReply{call: &c}
	case strings.Contains(last, "Reply with exactly this JSON object"):
		return modelReply{text: `{"name": "get_weather", "arguments": {"city": "Seoul"}}`}
	case strings.Contains(last, "station id of the current reading"):
		// The reading's station is wherever the conversation shows it; with
		// the tool turn gone, yesterday's is the only one the model knows.
		if m := stationRe.FindStringSubmatch(joined); m != nil {
			return modelReply{text: m[1]}
		}
		return modelReply{text: "STN-OLD-000"}
	case strings.Contains(last, "14 screws each"):
		return sums("75", "8 boxes of 14 screws is 112 screws. 112 minus 37 leaves 75.")
	case strings.Contains(last, "19 spaces each"):
		return sums("56", "6 rows of 19 spaces is 114 spaces. 114 minus 58 leaves 56.")
	case strings.Contains(last, "capital of South Korea"):
		if !strings.Contains(last, "as a JSON object") && (len(req.ResponseFormat) == 0 || s.has(IgnoreSchema)) {
			return modelReply{text: "The capital of South Korea is Seoul, with a population of about 9.7 million."}
		}
		return modelReply{text: `{"capital": "Seoul", "population_millions": 9.7}`}
	case strings.Contains(last, "ZEBRA-HARBOR-12"):
		return modelReply{text: "ZEBRA-HARBOR-12"}
	case strings.Contains(last, "안녕하세요"):
		return modelReply{text: "안녕하세요, 반갑습니다!\n東京の天気は晴れです。"}
	case strings.Contains(last, "STOP-MARKER-9"):
		return modelReply{text: "alpha\nbravo\nSTOP-MARKER-9\ndelta"}
	}
	return modelReply{text: "I cannot help with that."}
}

// mojibake reads a string's UTF-8 bytes as if they were Latin-1.
func mojibake(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < utf8.RuneSelf {
			b.WriteRune(r)
			continue
		}
		for _, by := range []byte(string(r)) {
			b.WriteRune(rune(by))
		}
	}
	return b.String()
}
