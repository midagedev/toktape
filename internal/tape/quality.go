package tape

import (
	"encoding/json"
	"time"
)

// A check tape and an eval tape record what a model answers, not how fast it
// streams (2026-11-24). Both talk to the server only through its
// OpenAI-compatible API, so they run against any engine toktape reads, and
// two tapes of the same suite from two engines are a comparison of the same
// items.
//
// `toktape check` runs a fixed set of deterministic cases built as pairs: the
// same task asked plainly and asked through a template feature (a system
// turn, a tool offer, a tool result, reasoning on, non-ASCII text). A pair
// whose plain case passes and whose templated case fails points at the chat
// template or the server's parser, not at the model.
//
// `toktape eval` runs task suites (multiple choice, code, tool calls, long
// context) at temperature 0 with thinking off, and scores each item by a
// deterministic rule. Its figures are accuracies with their Wilson 95 %
// interval, never a single number without one.
//
// Neither is a token stream: Requests stays empty, and every reader that
// reads tokens branches on HasTokenStream first, as it does for a decision
// tape. A check case and an eval item are their own records, Tape.Checks and
// Tape.Evals, never RequestRecords wearing another meaning.

// Values of RunSummary.Mode.
const (
	ModeCheck = "check" // a `toktape check` run
	ModeEval  = "eval"  // a `toktape eval` run
)

// IsCheck reports whether the run is a `toktape check` run.
func (s *RunSummary) IsCheck() bool { return s != nil && s.Mode == ModeCheck }

// IsEval reports whether the run is a `toktape eval` run.
func (s *RunSummary) IsEval() bool { return s != nil && s.Mode == ModeEval }

// HasTokenStream reports whether the tape's runs are token streams a renderer
// can replay. It is the one predicate a reader of tokens asks, so a new mode
// that generates no replayable stream is added here and nowhere else.
func (s *RunSummary) HasTokenStream() bool {
	return s != nil && !s.IsDecision() && !s.IsCheck() && !s.IsEval() && s.Mode != ModeEmbedding
}

// Values of CheckRecord.Variant.
const (
	CheckPlain     = "plain"     // the task with no template feature
	CheckTemplated = "templated" // the same task through the pair's feature
	CheckSingle    = "single"    // a case with no pair
)

// Assertion is one rule a case's answer is held to, and its result.
type Assertion struct {
	// Kind names the rule: "contains", "absent", "regex", "json_schema",
	// "tool_call", "python_exec", "stop" (what the case set defines).
	Kind string `json:"kind"`
	// Want is the rule's argument as the case set states it.
	Want string `json:"want"`
	Pass bool   `json:"pass"`
	// Detail says why a failed rule failed, in a line a reader can act on.
	Detail string `json:"detail,omitempty"`
}

// CheckRecord is one case of a check run: what was sent, what came back, and
// every rule it was held to.
type CheckRecord struct {
	Index  int    `json:"index"`   // send order over the run, from 0
	CaseID string `json:"case_id"` // the case set's id ("tool-call-plain")
	// Pair names the pair the case belongs to; "" for a single case.
	Pair    string `json:"pair,omitempty"`
	Variant string `json:"variant"` // Check*
	// Feature is the template feature a templated case exercises
	// ("system", "tools", "tool_result", "reasoning", "non_ascii", ...).
	Feature string `json:"feature,omitempty"`
	// Request is the body sent, byte for byte; Response the body received.
	Request  json.RawMessage `json:"request"`
	Response json.RawMessage `json:"response,omitempty"`
	// Content, Reasoning and ToolCalls are read out of Response the way a
	// client reads them; "" / nil when the response had none.
	Content    string          `json:"content,omitempty"`
	Reasoning  string          `json:"reasoning,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	Assertions []Assertion     `json:"assertions"`
	Pass       bool            `json:"pass"`
	SentAt     time.Duration   `json:"sent_at"` // since run start
	Elapsed    time.Duration   `json:"elapsed"` // send to the last byte
	Error      string          `json:"error,omitempty"`
}

// CheckSummary is a check run's summary (ModeCheck), nil on every other tape.
type CheckSummary struct {
	// SetVersion and SetSHA256 identify the case set: two tapes compare only
	// when both match.
	SetVersion string `json:"set_version"`
	SetSHA256  string `json:"set_sha256"`
	Cases      int    `json:"cases"`
	Passed     int    `json:"passed"`
	Errors     int    `json:"errors"` // cases that got no answer
	// TemplateSuspects are the pairs whose plain case passed and whose
	// templated case failed.
	TemplateSuspects []string `json:"template_suspects,omitempty"`
}

// EvalRecord is one item of an eval run.
type EvalRecord struct {
	Index  int    `json:"index"`   // send order over the run, from 0
	Suite  string `json:"suite"`   // "mmlupro", "humaneval", ...
	ItemID string `json:"item_id"` // the item's id in the suite's data
	// Request is the body sent, byte for byte.
	Request   json.RawMessage `json:"request"`
	Content   string          `json:"content,omitempty"`
	Reasoning string          `json:"reasoning,omitempty"`
	// ThinkLeak is true when reasoning came back although thinking was asked
	// off (a reasoning field, or a think tag in Content).
	ThinkLeak bool `json:"think_leak,omitempty"`
	// Extracted is what the scorer read as the answer (a letter, a number,
	// the code block); ParseFail is true when it found none.
	Extracted string `json:"extracted,omitempty"`
	ParseFail bool   `json:"parse_fail,omitempty"`
	// Scores are the item's results by variant: "" for a suite with one
	// rule, "base" and "plus" for HumanEval+'s two test sets.
	Scores map[string]bool `json:"scores"`
	// Detail says why the item failed (a test's error line, the expected
	// answer), for a reader auditing the score.
	Detail           string        `json:"detail,omitempty"`
	PromptTokens     int           `json:"prompt_tokens,omitempty"`
	CompletionTokens int           `json:"completion_tokens,omitempty"`
	SentAt           time.Duration `json:"sent_at"`
	Elapsed          time.Duration `json:"elapsed"`
	// Error is set when the item got no answer; such an item is not in N.
	Error string `json:"error,omitempty"`
}

// EvalSuiteSummary is one suite (and variant) of an eval run.
type EvalSuiteSummary struct {
	Suite   string `json:"suite"`
	Variant string `json:"variant,omitempty"`
	// DataRevision and DataSHA256 identify the items: two tapes compare
	// only when both match.
	DataRevision string  `json:"data_revision"`
	DataSHA256   string  `json:"data_sha256"`
	N            int     `json:"n"`
	Correct      int     `json:"correct"`
	WilsonLo     float64 `json:"wilson_lo"` // 95 % interval of Correct/N
	WilsonHi     float64 `json:"wilson_hi"`
	ParseFail    int     `json:"parse_fail"`
	Errors       int     `json:"errors"`
	ThinkLeak    int     `json:"think_leak"`
}

// EvalSummary is an eval run's summary (ModeEval), nil on every other tape.
type EvalSummary struct {
	Suites []EvalSuiteSummary `json:"suites"`
	// The request settings every item was sent with.
	Temperature float64 `json:"temperature"`
	Seed        int     `json:"seed"`
	Thinking    string  `json:"thinking"` // "off", or what the server allowed
	// Sandbox says how model-written code ran ("container", "nobody-nonet").
	// "" on a run with no code suite.
	Sandbox string `json:"sandbox,omitempty"`
}
