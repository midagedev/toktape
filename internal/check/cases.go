package check

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/midagedev/toktape/internal/tape"
)

// The case set: a versioned file of pairs, embedded in the binary.
//
// A pair is one task asked twice. The plain case asks it through the smallest
// surface a chat template has, one user turn, so what it proves is the model:
// it can give that answer. The templated case asks for the same answer through
// one template feature, so when the plain case passes and this one fails, what
// changed is the structure the template had to serialize, and the pair points
// at the template or at the server's parser.
//
// Load refuses a set that would break that argument, here, before a request is
// ever sent: a plain case that carries a feature, a templated case that does
// not carry its own, a case an empty reply could pass. A pair that silently
// measured nothing is the failure this file exists to prevent.

//go:embed cases/cases.json
var defaultCases []byte

// The thinking modes a case is sent with (Case.Thinking).
const (
	// thinkOff asks for no reasoning by both spellings servers read:
	// reasoning_effort "none" (bloomery-serve reads it per template) and
	// chat_template_kwargs.enable_thinking false (llama-server's spelling of
	// the same switch). It is every case's mode unless the case says else.
	thinkOff = "off"
	// thinkOn asks for reasoning: enable_thinking true, and no effort.
	thinkOn = "on"
	// thinkServer sends no switch, so the server's own default applies.
	thinkServer = "server"
)

// DefaultMaxTokens caps the answer of every case that names no cap of its
// own. An answer with thinking off is a few dozen tokens; the cap is there
// for a server that ignores the switch, so a model that thinks anyway cannot
// run on, and the cap is what ends the reply rather than a clock.
const DefaultMaxTokens = 256

// Set is a loaded case set.
type Set struct {
	// Version names the set ("cases@v1"). Two tapes compare only when both
	// carry the same version, and a change to the cases is a new version.
	Version string
	// SHA256 is the hex sha256 of the file the set was loaded from.
	SHA256 string
	// Pairs are in file order.
	Pairs []Pair
	// Cases are in send order: each pair's plain case, then its templated one.
	Cases []*Case
}

// Pair is one task asked plainly and through one template feature.
type Pair struct {
	// ID names the feature on the card ("system", "tools", "tool_result").
	ID string
	// Title is the feature in a sentence ("a system turn").
	Title string
	// Plain and Templated are the pair's two cases.
	Plain     *Case
	Templated *Case
}

// Case is one request and the rules its answer is held to.
type Case struct {
	ID       string // <pair id>-plain or <pair id>-templated
	Pair     string
	Variant  string // tape.CheckPlain or tape.CheckTemplated
	Feature  string // the pair's id on a templated case, "" on a plain one
	Thinking string // thinkOff, thinkOn or thinkServer
	// MaxTokens is the cap the request carries; DefaultMaxTokens when the
	// case names none.
	MaxTokens int
	// Messages, Tools, ResponseFormat and Stop go on the wire as the file
	// wrote them.
	Messages       json.RawMessage
	Tools          json.RawMessage
	ResponseFormat json.RawMessage
	Stop           []string
	Assertions     []Rule

	msgs []messageFile // Messages, read once at load
}

// Rule is one assertion a case states.
type Rule struct {
	// Kind is one of the kinds below.
	Kind string
	// Want is the rule's argument as the case set states it: the text, the
	// regular expression, the stop sequence, or the JSON of a schema or a
	// tool call.
	Want string

	// What the kind needs compiled.
	re     *regexp.Regexp
	schema any
	call   toolWant
}

// The assertion kinds. contains, absent and regex read the reply's text;
// tool_call reads its structured tool_calls entry; stop its finish;
// reasoning its reasoning field ("none": the reply carries no reasoning,
// "present": it carries some); json_schema reads the whole reply as JSON
// against a schema.
const (
	kindContains   = "contains"
	kindAbsent     = "absent"
	kindRegex      = "regex"
	kindJSONSchema = "json_schema"
	kindToolCall   = "tool_call"
	kindStop       = "stop"
	kindReasoning  = "reasoning"
)

// What a reasoning rule wants of the reply.
const (
	reasoningNone    = "none"
	reasoningPresent = "present"
)

// kinds are the kinds a case may state, and the only ones Load accepts.
var kinds = []string{kindContains, kindAbsent, kindRegex, kindJSONSchema, kindToolCall, kindStop, kindReasoning}

var (
	defaultOnce sync.Once
	defaultSet  *Set
	defaultErr  error
)

// Default returns the built-in case set. It is parsed once; a set that does
// not load is a build error and is returned, not hidden.
func Default() (*Set, error) {
	defaultOnce.Do(func() { defaultSet, defaultErr = Load(defaultCases) })
	return defaultSet, defaultErr
}

// The file's shape. The set, a pair, a case and a rule decode strictly: a key
// the struct does not name is an error, so a misspelled key cannot be a case
// that quietly asserts nothing.
type (
	setFile struct {
		Version string     `json:"version"`
		Pairs   []pairFile `json:"pairs"`
	}
	pairFile struct {
		ID    string     `json:"id"`
		Title string     `json:"title"`
		Cases []caseFile `json:"cases"`
	}
	caseFile struct {
		ID             string          `json:"id"`
		Variant        string          `json:"variant"`
		Thinking       string          `json:"thinking"`
		MaxTokens      int             `json:"max_tokens"`
		Messages       json.RawMessage `json:"messages"`
		Tools          json.RawMessage `json:"tools"`
		ResponseFormat json.RawMessage `json:"response_format"`
		Stop           json.RawMessage `json:"stop"`
		Assertions     []ruleFile      `json:"assertions"`
	}
	ruleFile struct {
		Kind string          `json:"kind"`
		Want json.RawMessage `json:"want"`
	}
)

// messageFile and callFile are a conversation as the chat endpoint takes it.
type messageFile struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []callFile      `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
}

type callFile struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// pairIDRe is what a pair's id may be: a word the card prints as a feature.
var pairIDRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Load parses and validates a case set. raw is the file's bytes; the set's
// SHA256 is of those bytes, so two tapes of one set were the same cases.
func Load(raw []byte) (*Set, error) {
	var f setFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("case set: %w", err)
	}
	if strings.TrimSpace(f.Version) == "" {
		return nil, errors.New("case set: no version")
	}
	if len(f.Pairs) == 0 {
		return nil, errors.New("case set: no pairs")
	}
	sum := sha256.Sum256(raw)
	s := &Set{Version: f.Version, SHA256: hex.EncodeToString(sum[:])}
	seen := map[string]bool{}
	for _, pf := range f.Pairs {
		if !pairIDRe.MatchString(pf.ID) {
			return nil, fmt.Errorf("case set: pair id %q: use lower-case letters, digits and _", pf.ID)
		}
		if seen[pf.ID] {
			return nil, fmt.Errorf("case set: pair %q is written twice", pf.ID)
		}
		seen[pf.ID] = true
		if strings.TrimSpace(pf.Title) == "" {
			return nil, fmt.Errorf("case set: pair %q: no title", pf.ID)
		}
		feature, known := features[pf.ID]
		if !known {
			return nil, fmt.Errorf("case set: pair %q: unknown feature; teach check.features what its templated case carries", pf.ID)
		}
		p := Pair{ID: pf.ID, Title: pf.Title}
		for _, cf := range pf.Cases {
			c, err := loadCase(pf.ID, cf)
			if err != nil {
				return nil, err
			}
			switch c.Variant {
			case tape.CheckPlain:
				if p.Plain != nil {
					return nil, fmt.Errorf("case set: pair %q has two plain cases", pf.ID)
				}
				p.Plain = c
			case tape.CheckTemplated:
				if p.Templated != nil {
					return nil, fmt.Errorf("case set: pair %q has two templated cases", pf.ID)
				}
				p.Templated = c
			}
		}
		if p.Plain == nil || p.Templated == nil {
			return nil, fmt.Errorf("case set: pair %q needs one plain and one templated case", pf.ID)
		}
		if err := plainCaseIsFeatureless(p.Plain); err != nil {
			return nil, err
		}
		if err := feature(p); err != nil {
			return nil, err
		}
		s.Pairs = append(s.Pairs, p)
		s.Cases = append(s.Cases, p.Plain, p.Templated)
	}
	return s, nil
}

// loadCase reads one case and everything it states.
func loadCase(pair string, f caseFile) (*Case, error) {
	c := &Case{
		ID: f.ID, Pair: pair, Variant: f.Variant, Thinking: f.Thinking,
		MaxTokens: f.MaxTokens, Messages: f.Messages, Tools: f.Tools, ResponseFormat: f.ResponseFormat,
	}
	if c.Thinking == "" {
		c.Thinking = thinkOff
	}
	switch c.Variant {
	case tape.CheckPlain, tape.CheckTemplated:
	default:
		return nil, fmt.Errorf("case set: case %q: variant %q: use plain or templated", c.ID, c.Variant)
	}
	if c.ID != pair+"-"+c.Variant {
		return nil, fmt.Errorf("case set: case %q: a %s case of pair %q is named %q", c.ID, c.Variant, pair, pair+"-"+c.Variant)
	}
	if c.Variant == tape.CheckTemplated {
		c.Feature = pair
	}
	switch c.Thinking {
	case thinkOff, thinkOn, thinkServer:
	default:
		return nil, fmt.Errorf("case set: case %q: thinking %q: use off, on or server", c.ID, c.Thinking)
	}
	if c.MaxTokens == 0 {
		c.MaxTokens = DefaultMaxTokens
	}
	if c.MaxTokens < 0 {
		return nil, fmt.Errorf("case set: case %q: max_tokens %d: a token count", c.ID, c.MaxTokens)
	}
	if err := c.loadStop(f.Stop); err != nil {
		return nil, err
	}
	if err := c.loadMessages(); err != nil {
		return nil, err
	}
	if err := c.loadResponseFormat(); err != nil {
		return nil, err
	}
	if len(f.Assertions) == 0 {
		return nil, fmt.Errorf("case set: case %q: no assertions", c.ID)
	}
	presence := false
	for _, rf := range f.Assertions {
		r, err := loadRule(rf)
		if err != nil {
			return nil, fmt.Errorf("case set: case %q: assertion %d: %w", c.ID, len(c.Assertions), err)
		}
		if err := c.checkRule(r); err != nil {
			return nil, fmt.Errorf("case set: case %q: assertion %d (%s): %w", c.ID, len(c.Assertions), r.Kind, err)
		}
		switch r.Kind {
		case kindContains, kindRegex, kindJSONSchema, kindToolCall:
			presence = true
		}
		c.Assertions = append(c.Assertions, r)
	}
	// absent, stop and reasoning hold an empty reply to nothing: each says
	// what must not be there. A case needs one rule that says what must.
	if !presence {
		return nil, fmt.Errorf("case set: case %q: no contains, regex, json_schema or tool_call assertion, so an empty reply would pass", c.ID)
	}
	return c, nil
}

func (c *Case) loadStop(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, &c.Stop); err != nil {
		return fmt.Errorf("case set: case %q: stop: %w", c.ID, err)
	}
	if len(c.Stop) == 0 || slices.Contains(c.Stop, "") {
		return fmt.Errorf("case set: case %q: stop holds only non-empty sequences", c.ID)
	}
	return nil
}

// loadMessages reads the conversation a case sends and checks it: roles the
// chat endpoint takes, the user's turn last, text where there must be text.
func (c *Case) loadMessages() error {
	if len(c.Messages) == 0 {
		return fmt.Errorf("case set: case %q: no messages", c.ID)
	}
	if err := json.Unmarshal(c.Messages, &c.msgs); err != nil {
		return fmt.Errorf("case set: case %q: messages: %w", c.ID, err)
	}
	if len(c.msgs) == 0 {
		return fmt.Errorf("case set: case %q: messages: no messages", c.ID)
	}
	for i, m := range c.msgs {
		switch m.Role {
		case "system", "user":
			if len(m.ToolCalls) > 0 || m.ToolCallID != "" {
				return fmt.Errorf("case set: case %q: message %d: a %s turn carries no tool call", c.ID, i, m.Role)
			}
		case "assistant":
			if m.ToolCallID != "" {
				return fmt.Errorf("case set: case %q: message %d: an assistant turn carries no tool_call_id", c.ID, i)
			}
		case "tool":
			if m.ToolCallID == "" {
				return fmt.Errorf("case set: case %q: message %d: a tool turn needs a tool_call_id", c.ID, i)
			}
		default:
			return fmt.Errorf("case set: case %q: message %d: role %q: use system, user, assistant or tool", c.ID, i, m.Role)
		}
		text, err := textOf(m.Content)
		if err != nil {
			return fmt.Errorf("case set: case %q: message %d: content %w", c.ID, i, err)
		}
		// An assistant turn may speak only through its tool calls; every
		// other turn has to say something.
		if text == "" && !(m.Role == "assistant" && len(m.ToolCalls) > 0) {
			return fmt.Errorf("case set: case %q: message %d: no content", c.ID, i)
		}
		for j, tc := range m.ToolCalls {
			if tc.ID == "" || tc.Type != "function" || tc.Function.Name == "" {
				return fmt.Errorf("case set: case %q: message %d: tool call %d needs an id, type function and a name", c.ID, i, j)
			}
			var args map[string]any
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
				return fmt.Errorf("case set: case %q: message %d: tool call %d: arguments are not a JSON object: %w", c.ID, i, j, err)
			}
		}
	}
	if last := c.msgs[len(c.msgs)-1]; last.Role != "user" {
		return fmt.Errorf("case set: case %q: the last message is a %s turn, not the user's", c.ID, last.Role)
	}
	return nil
}

// loadResponseFormat checks that a response_format is the JSON-schema shape.
func (c *Case) loadResponseFormat() error {
	if len(c.ResponseFormat) == 0 {
		return nil
	}
	var rf struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Schema any `json:"schema"`
		} `json:"json_schema"`
	}
	if err := json.Unmarshal(c.ResponseFormat, &rf); err != nil || rf.Type != "json_schema" || rf.JSONSchema.Schema == nil {
		return fmt.Errorf("case set: case %q: response_format: want {\"type\": \"json_schema\", \"json_schema\": {\"schema\": ...}}", c.ID)
	}
	return nil
}

// loadRule reads one assertion's argument into the form its kind checks.
func loadRule(f ruleFile) (Rule, error) {
	r := Rule{Kind: f.Kind}
	if !slices.Contains(kinds, f.Kind) {
		return r, fmt.Errorf("kind %q: use %s", f.Kind, strings.Join(kinds, ", "))
	}
	if len(f.Want) == 0 {
		return r, errors.New("no want")
	}
	// A want is a word or text written as a JSON string, or a JSON value.
	r.Want = string(compact(f.Want))
	var text string
	if json.Unmarshal(f.Want, &text) == nil {
		r.Want = text
	}
	switch f.Kind {
	case kindContains, kindAbsent:
		if r.Want == "" {
			return r, errors.New("want is empty")
		}
	case kindRegex:
		re, err := regexp.Compile(r.Want)
		if err != nil {
			return r, fmt.Errorf("want is not a regular expression: %w", err)
		}
		r.re = re
	case kindJSONSchema:
		var schema any
		if err := decodeNumber(strings.NewReader(r.Want), &schema); err != nil {
			return r, fmt.Errorf("want is not a JSON schema: %w", err)
		}
		if err := checkSchema(schema, ""); err != nil {
			return r, fmt.Errorf("want: %w", err)
		}
		r.schema = schema
	case kindToolCall:
		call, err := parseToolWant(f.Want)
		if err != nil {
			return r, err
		}
		r.call = call
	}
	return r, nil
}

// checkRule holds a rule to the case it is stated in: a stop rule names one
// of the case's stop sequences, a reasoning rule is "none" or "present".
func (c *Case) checkRule(r Rule) error {
	switch r.Kind {
	case kindStop:
		if len(c.Stop) == 0 {
			return fmt.Errorf("want %q: the case sends no stop sequence", r.Want)
		}
		if !slices.Contains(c.Stop, r.Want) {
			return fmt.Errorf("want %q: the case's stop sequences are %s", r.Want, strings.Join(c.Stop, ", "))
		}
	case kindReasoning:
		if r.Want != reasoningNone && r.Want != reasoningPresent {
			return fmt.Errorf("want %q: use %s or %s", r.Want, reasoningNone, reasoningPresent)
		}
	}
	return nil
}

// plainCaseIsFeatureless is what every plain case has to be: one user turn
// and nothing a template serializes beyond it. It is the half of the pair
// that claims to need no template feature, so it may carry none.
func plainCaseIsFeatureless(c *Case) error {
	what := fmt.Sprintf("case set: case %q: a plain case", c.ID)
	if n := len(c.msgs); n != 1 {
		return fmt.Errorf("%s is one user turn, not %d messages", what, n)
	}
	if len(c.Tools) > 0 || len(c.ResponseFormat) > 0 || len(c.Stop) > 0 {
		return fmt.Errorf("%s offers no tools, no response_format and no stop sequence", what)
	}
	if c.Thinking == thinkOn {
		return fmt.Errorf("%s does not ask for reasoning", what)
	}
	return nil
}

// features is what each pair's templated case has to carry, by pair id. The
// plain case is checked the same way for every pair (plainCaseIsFeatureless);
// this is the half that names the feature, and a pair id that is not here is
// a feature nobody has defined.
var features = map[string]func(p Pair) error{
	"system": func(p Pair) error {
		t := p.Templated
		if len(t.msgs) == 0 || t.msgs[0].Role != "system" {
			return errors.New("case set: pair system: the templated case opens with a system turn")
		}
		return nil
	},
	"history": func(p Pair) error {
		t := p.Templated
		if len(t.msgs) < 3 || !t.hasRole("assistant") {
			return errors.New("case set: pair history: the templated case needs at least three turns, an assistant turn among them")
		}
		return nil
	},
	"tools": func(p Pair) error {
		t := p.Templated
		if len(t.Tools) == 0 || t.hasRole("tool") || t.hasToolCalls() {
			return errors.New("case set: pair tools: the templated case offers tools and replays no tool call or result")
		}
		return nil
	},
	"tool_result": func(p Pair) error {
		t := p.Templated
		if len(t.Tools) == 0 || !t.hasRole("tool") || !t.hasToolCalls() {
			return errors.New("case set: pair tool_result: the templated case offers the tool, replays its call and carries a tool turn")
		}
		return nil
	},
	"reasoning_off": func(p Pair) error {
		if p.Plain.Thinking != thinkServer || p.Templated.Thinking != thinkOff {
			return errors.New("case set: pair reasoning_off: the plain case sends no thinking switch and the templated case asks for thinking off")
		}
		if !p.Templated.hasReasoningRule(reasoningNone) {
			return errors.New("case set: pair reasoning_off: the templated case holds its reply to a reasoning rule, want none")
		}
		return nil
	},
	"reasoning_on": func(p Pair) error {
		if p.Plain.Thinking != thinkOff || p.Templated.Thinking != thinkOn {
			return errors.New("case set: pair reasoning_on: the plain case asks for thinking off and the templated case for thinking on")
		}
		if !p.Templated.hasReasoningRule(reasoningPresent) {
			return errors.New("case set: pair reasoning_on: the templated case holds its reply to a reasoning rule, want present")
		}
		return nil
	},
	"json": func(p Pair) error {
		t := p.Templated
		var rf struct {
			JSONSchema struct {
				Schema any `json:"schema"`
			} `json:"json_schema"`
		}
		if len(t.ResponseFormat) == 0 || decodeNumber(bytes.NewReader(t.ResponseFormat), &rf) != nil {
			return errors.New("case set: pair json: the templated case states a response_format")
		}
		// The reply is held to the schema the request asked for, so a server
		// that ignores response_format cannot pass on its own wording.
		for _, r := range t.Assertions {
			if r.Kind == kindJSONSchema && jsonEqual(r.schema, rf.JSONSchema.Schema) {
				return nil
			}
		}
		return errors.New("case set: pair json: the templated case holds its reply to the schema it sends")
	},
	"non_ascii": func(p Pair) error {
		if !p.Templated.hasNonASCII() || p.Plain.hasNonASCII() {
			return errors.New("case set: pair non_ascii: only the templated case sends non-ASCII text")
		}
		return nil
	},
	"stop": func(p Pair) error {
		if len(p.Templated.Stop) == 0 || len(p.Plain.Stop) > 0 {
			return errors.New("case set: pair stop: the templated case sends a stop sequence and the plain case none")
		}
		return nil
	},
}

func (c *Case) hasRole(role string) bool {
	for _, m := range c.msgs {
		if m.Role == role {
			return true
		}
	}
	return false
}

// hasReasoningRule reports whether one of c's rules is a reasoning rule with
// that want.
func (c *Case) hasReasoningRule(want string) bool {
	for _, r := range c.Assertions {
		if r.Kind == kindReasoning && r.Want == want {
			return true
		}
	}
	return false
}

func (c *Case) hasToolCalls() bool {
	for _, m := range c.msgs {
		if len(m.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

// hasNonASCII reports whether a turn's text holds a rune outside ASCII.
func (c *Case) hasNonASCII() bool {
	for _, m := range c.msgs {
		for _, r := range string(m.Content) {
			if r > utf8.RuneSelf {
				return true
			}
		}
	}
	return false
}

// body is the request body of the case: its messages and whatever feature it
// carries, then the settings every case shares, in a fixed key order so the
// same case is the same bytes on every run. model goes first when there is
// one to name.
func (c *Case) body(model string) []byte {
	var o obj
	if model != "" {
		o.add("model", model)
	}
	o.raw("messages", c.Messages)
	if len(c.Tools) > 0 {
		o.raw("tools", c.Tools)
	}
	if len(c.ResponseFormat) > 0 {
		o.raw("response_format", c.ResponseFormat)
	}
	if len(c.Stop) > 0 {
		o.add("stop", c.Stop)
	}
	switch c.Thinking {
	case thinkOn:
		o.add("chat_template_kwargs", map[string]any{"enable_thinking": true})
	case thinkServer:
	default:
		o.add("reasoning_effort", "none")
		o.add("chat_template_kwargs", map[string]any{"enable_thinking": false})
	}
	o.add("temperature", 0)
	o.add("max_tokens", c.MaxTokens)
	o.add("stream", false)
	return o.bytes()
}

// obj builds a JSON object that keeps the order its keys were added in.
// encoding/json sorts a map's keys, and a request is a record: the order the
// case states is the order sent.
type obj struct {
	keys []string
	vals []json.RawMessage
}

func (o *obj) add(key string, v any) { o.raw(key, marshal(v)) }

func (o *obj) raw(key string, v json.RawMessage) {
	o.keys = append(o.keys, key)
	o.vals = append(o.vals, compact(v))
}

func (o obj) bytes() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(marshal(k))
		b.WriteByte(':')
		b.Write(o.vals[i])
	}
	b.WriteByte('}')
	return b.Bytes()
}

// marshal is encoding/json without the HTML escaping: these bytes go on the
// wire, and a "<" in a case is sent as that, not as three escapes.
func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic("check: marshal: " + err.Error())
	}
	return bytes.TrimRight(b.Bytes(), "\n")
}

// compact removes the whitespace of a JSON value and nothing else. A value
// that is not JSON cannot get here: every caller hands over bytes that were
// just decoded.
func compact(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return raw
	}
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		panic("check: compact: " + err.Error())
	}
	return b.Bytes()
}

// decodeNumber reads JSON with every number as a json.Number, so a schema's
// "integer" is told from "1.0" and two documents compare without float noise.
func decodeNumber(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	return dec.Decode(v)
}
