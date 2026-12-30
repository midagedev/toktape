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
// `toktape eval` runs task suites at temperature 0 and scores each item by a
// deterministic rule: multiple choice (KMMLU, MMLU-Pro), code (HumanEval and
// HumanEval+), Korean generation (kogen), and the agent coding suite's
// tool-using episodes (internal/agent, written to an eval tape by its smoke).
// By default no thinking switch is sent, so a run measures the model as the
// server serves it; EvalSummary.Thinking says which mode was asked and
// EvalSummary.MaxTokens the cap on every request, which fits the server's
// context unless the user named one. Its figures are accuracies with their
// Wilson 95 % interval, never a single number without one.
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
	Detail string `json:"detail,omitempty"`
	// FailCode is why the item failed as one of its suite's fixed codes, for a
	// suite that has them (tools: "no_call", "wrong_args", ...); "" on an item
	// that is right and on every other suite.
	FailCode         string        `json:"fail_code,omitempty"`
	PromptTokens     int           `json:"prompt_tokens,omitempty"`
	CompletionTokens int           `json:"completion_tokens,omitempty"`
	SentAt           time.Duration `json:"sent_at"`
	Elapsed          time.Duration `json:"elapsed"`
	// Error is set when the item got no answer; such an item is not in N.
	Error string `json:"error,omitempty"`

	// FinishReason is the server's for the item's one request ("stop",
	// "length"); "" when it sent none or on an episode (its turns hold
	// theirs).
	FinishReason string `json:"finish_reason,omitempty"`
	// ReasoningTokens is the reasoning part of CompletionTokens as the
	// server reported it; ReasoningKnown is false when it reported none, and
	// then the count is unknown, not zero.
	ReasoningTokens int  `json:"reasoning_tokens,omitempty"`
	ReasoningKnown  bool `json:"reasoning_known,omitempty"`
	// NoAnswer is true when the reply held reasoning and no answer text (the
	// cap ran out inside the reasoning, or the model stopped there). Such an
	// item is in N and scored as not correct, and counted apart.
	NoAnswer bool `json:"no_answer,omitempty"`
	// FirstAnswer is the time from send to the first byte of answer text
	// (after any reasoning); 0 when the request was not streamed.
	FirstAnswer time.Duration `json:"first_answer,omitempty"`

	// Family groups a suite's items ("tool-io", "fix", "build" of the agent
	// suite; "stay", "follow", "facts", "clean" of kogen; "args", "pick",
	// "two", "none", "escape", "result" of tools); "" when the suite has none.
	Family string `json:"family,omitempty"`
	// Trial counts an item's repeats from 0. A suite that sends an item once
	// leaves it 0.
	Trial int `json:"trial,omitempty"`
	// Metrics are the item's measured values by name, for a scorer whose
	// result is a number and not only a verdict (a fraction of Hangul
	// sentences, facts kept of facts asked). Scores stays the verdict.
	Metrics map[string]float64 `json:"metrics,omitempty"`
	// Turns are the requests of an agent episode, in order; nil on a
	// single-request item, whose one request is Request. On an episode
	// Request is the first turn's body and Content the last turn's.
	Turns []AgentTurn `json:"turns,omitempty"`
	// Outcome is an episode's one ending, an Outcome* value; "" on a
	// single-request item.
	Outcome string `json:"outcome,omitempty"`
}

// Values of EvalRecord.Outcome: every episode ends in exactly one.
const (
	OutcomePass   = "pass"    // done was called and the checker passed
	OutcomeFormat = "format"  // ended or stalled on a call the server or the loop could not read
	OutcomeBudget = "budget"  // a turn, wall or token cap, a full context, or the same call three times running
	OutcomeWrong  = "wrong"   // done was called and the checker failed
	OutcomeNoDone = "no-done" // the model stopped calling tools without done
	OutcomeEnv    = "env"     // the sandbox or the server failed; not in N
)

// Values of AgentCall.Validity, each one step further than the last.
const (
	CallMalformed = "malformed" // arguments are not JSON, or the tool has no such name
	CallSchema    = "schema"    // JSON of a known tool, a required argument missing or of another type
	CallRefused   = "refused"   // well-formed and to schema; the tool refused it (a path outside the workspace)
	CallExecuted  = "executed"  // the tool ran; its own exit code is in Result
)

// AgentCall is one tool call of a turn, as the response carried it.
type AgentCall struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // the raw string, unparsed
	Validity  string `json:"validity"`  // Call*
	// Result is what the loop sent back as the tool message, cut to the
	// length the model was given.
	Result  string        `json:"result,omitempty"`
	Elapsed time.Duration `json:"elapsed,omitempty"` // the tool's own run
}

// AgentTurn is one request of an agent episode and what came back.
type AgentTurn struct {
	// Request is the body sent, byte for byte; a reader rebuilds the
	// conversation from it.
	Request   json.RawMessage `json:"request"`
	Content   string          `json:"content,omitempty"`
	Reasoning string          `json:"reasoning,omitempty"`
	// ReasoningTokens is the reasoning part of CompletionTokens when the
	// server reported it (ReasoningKnown).
	ReasoningTokens int         `json:"reasoning_tokens,omitempty"`
	ReasoningKnown  bool        `json:"reasoning_known,omitempty"`
	Calls           []AgentCall `json:"calls,omitempty"`
	// FinishReason is the server's ("stop", "tool_calls", "length"); ""
	// when it sent none.
	FinishReason string `json:"finish_reason,omitempty"`
	// CallAsText is true when the response had no tool_calls entry and its
	// content reads as a call.
	CallAsText       bool          `json:"call_as_text,omitempty"`
	PromptTokens     int           `json:"prompt_tokens,omitempty"`
	CachedTokens     int           `json:"cached_tokens,omitempty"` // of PromptTokens, when the server says
	CompletionTokens int           `json:"completion_tokens,omitempty"`
	SentAt           time.Duration `json:"sent_at"`
	Elapsed          time.Duration `json:"elapsed"`
	Error            string        `json:"error,omitempty"`
}

// AgentSuiteSummary is the episode side of an agent suite's summary.
type AgentSuiteSummary struct {
	// The pins every episode ran under.
	ToolMode  string `json:"tool_mode"` // "native" or "text"
	MaxTurns  int    `json:"max_turns"`
	Trials    int    `json:"trials"` // per task, as asked
	PromptSHA string `json:"prompt_sha256"`
	// Tasks is the task count; N of the suite summary counts episodes.
	Tasks int `json:"tasks"`
	// PassAll counts the tasks whose every trial passed, over TasksAll, the
	// tasks that ran every asked trial.
	PassAll  int `json:"pass_all"`
	TasksAll int `json:"tasks_all"`
	// Outcomes counts episodes by Outcome* value.
	Outcomes map[string]int `json:"outcomes"`
	// Calls counts tool calls by Call* value over every episode.
	Calls map[string]int `json:"calls"`
	// CallAsText counts the turns whose call came back as text.
	CallAsText   int `json:"call_as_text"`
	PromptTokens int `json:"prompt_tokens"`
	CachedTokens int `json:"cached_tokens"`
	OutputTokens int `json:"output_tokens"`
	// MedianTurns and MedianWall are over passing episodes; 0 with none.
	MedianTurns float64       `json:"median_turns"`
	MedianWall  time.Duration `json:"median_wall"`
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
	// Family is set on a per-family row of a suite that has families; ""
	// on the suite's own row.
	Family string `json:"family,omitempty"`
	// Metrics are the suite's means of EvalRecord.Metrics by name.
	Metrics map[string]float64 `json:"metrics,omitempty"`
	// Agent is the episode side of an agent suite; nil on every other.
	Agent *AgentSuiteSummary `json:"agent,omitempty"`
}

// Values of EvalSummary.Thinking besides a server's own level names.
const (
	ThinkingDefault = "default"
	ThinkingOff     = "off"
)

// EvalSummary is an eval run's summary (ModeEval), nil on every other tape.
type EvalSummary struct {
	Suites []EvalSuiteSummary `json:"suites"`
	// The request settings every item was sent with.
	Temperature float64 `json:"temperature"`
	Seed        int     `json:"seed"`
	// Thinking is the mode the run asked for: ThinkingDefault (no switch
	// sent: the model as the server serves it), ThinkingOff, or a level name
	// the server lists. What came back is in the Reasoning* fields: an "off"
	// that a server could not honour still shows its reasoning there.
	Thinking string `json:"thinking"`
	// MaxTokens is the cap every request carried, reasoning and answer
	// together.
	MaxTokens int `json:"max_tokens,omitempty"`
	// ReasoningItems counts the items whose reply carried reasoning;
	// ReasoningTokens and OutputTokens are sums over the items the server
	// reported usage for (ReasoningKnown counts those; with 0 the share is
	// unknown and prints as n/a).
	ReasoningItems  int `json:"reasoning_items,omitempty"`
	ReasoningKnown  int `json:"reasoning_known,omitempty"`
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
	OutputTokens    int `json:"output_tokens,omitempty"`
	// CapHits counts the items that ended on the token cap; NoAnswer those
	// with reasoning and no answer text.
	CapHits  int `json:"cap_hits,omitempty"`
	NoAnswer int `json:"no_answer,omitempty"`
	// Sandbox says how model-written code ran ("container", "nobody-nonet").
	// "" on a run with no code suite.
	Sandbox string `json:"sandbox,omitempty"`
}
