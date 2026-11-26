package agent

import (
	"regexp"
	"strings"

	"github.com/midagedev/toktape/internal/tape"
)

// facts are what an episode left, read by outcomeOf and by nothing else.
type facts struct {
	// Env is set when the sandbox, the checker or the server failed.
	Env string
	// DonePassed: done was called and the checker passed.
	DonePassed bool
	// Pending: the last call the loop could not read (malformed, schema,
	// call-as-text, or cut by the token cap) has no executed call after it.
	Pending bool
	// Capped: the turn cap, the wall cap or the same call three times
	// running ended the episode.
	Capped bool
	// Done: done was called (the checker said no).
	Done bool
}

// outcomeOf is the episode's one ending, the first rule that holds: env, pass,
// format, budget, wrong, no-done.
func outcomeOf(f facts) string {
	switch {
	case f.Env != "":
		return tape.OutcomeEnv
	case f.DonePassed:
		return tape.OutcomePass
	case f.Pending:
		return tape.OutcomeFormat
	case f.Capped:
		return tape.OutcomeBudget
	case f.Done:
		return tape.OutcomeWrong
	}
	return tape.OutcomeNoDone
}

var (
	thinkBlock   = regexp.MustCompile(`(?s)<think>.*?</think>`)
	thinkOpen    = regexp.MustCompile(`(?s)<think>.*$`)
	toolWordsRE  = `(?:write_file|read_file|shell|done)`
	callTagRE    = regexp.MustCompile(`(?i)<tool_call|\[TOOL_CALLS\]|<function[=_ >]|<\|tool_call|tool▁call|<invoke|<\|python_tag\|>|<tool_use`)
	callJSONRE   = regexp.MustCompile(`"name"\s*:\s*"` + toolWordsRE + `"`)
	callParenRE  = regexp.MustCompile(`(?m)(?:^|[\s>` + "`" + `])` + toolWordsRE + `\s*\(\s*(?:[A-Za-z_]+\s*=|["'{])`)
	toolNameOnly = regexp.MustCompile(`\b` + toolWordsRE + `\b`)
)

// looksLikeCall reports whether a reply that carried no tool_calls entry reads
// as a call written in its text: a call tag of a known template, a JSON object
// naming one of the four tools, or a call in function syntax with arguments.
// A bare mention of a tool ("I will write_file next", "done") is prose. The
// reasoning block is not read: a model thinking about a call has not made one.
func looksLikeCall(content string) bool {
	c := thinkBlock.ReplaceAllString(content, "")
	c = thinkOpen.ReplaceAllString(c, "")
	if !toolNameOnly.MatchString(c) {
		return false
	}
	return callTagRE.MatchString(c) || callJSONRE.MatchString(c) || callParenRE.MatchString(c) ||
		(strings.Contains(c, "<function") && toolNameOnly.MatchString(c))
}
