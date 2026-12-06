package agent

import (
	"regexp"
	"strings"

	"github.com/midagedev/toktape/internal/tape"
)

// facts are what an episode left, read by outcomeOf and by nothing else.
type facts struct {
	// Env is set when the sandbox, the checker or the server failed. A request
	// that had failed (a transient status, a refused connection) when the wall
	// cap ended is the server's: Env, not Capped, because the wall only kept it
	// from a retry (recgap6, 2026-12-06).
	Env string
	// DonePassed: done was called and the checker passed.
	DonePassed bool
	// Pending: the last call the loop could not read (malformed, schema,
	// refused or call-as-text) has no executed call after it.
	Pending bool
	// CapCut: the last turn ended on the token cap (finish_reason "length")
	// and no executed call came after it: a call cut in the middle, or a
	// reply that spent the cap on reasoning and made no call. The cap, not
	// the model's format, ended the episode.
	CapCut bool
	// Capped: the turn cap, the wall cap or the same call three times
	// running ended the episode. The wall cap counts for a request in flight
	// when it ended, whose answer it cut.
	Capped bool
	// Done: done was called (the checker said no).
	Done bool
}

// outcomeOf is the episode's one ending, the first rule that holds: env, pass,
// format, budget (a turn, wall or token cap, or the same call three times
// running), wrong, no-done. A turn that ends on the token cap with no executed
// call after it is never no-done (a stop the model chose) and never format (a
// call the model got wrong): the cap hit is budget (thinking standard 6).
func outcomeOf(f facts) string {
	switch {
	case f.Env != "":
		return tape.OutcomeEnv
	case f.DonePassed:
		return tape.OutcomePass
	case f.Pending:
		return tape.OutcomeFormat
	case f.Capped || f.CapCut:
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

// EndState reads, from an episode's turns alone, the two facts the cap rule
// and the format rule need, the same way for a live episode and for a tape
// being reprinted: pending is true when the last call the loop could not read
// (malformed, schema, refused, or a reply that reads as a call in its text)
// has no executed call after it; capCut is true when the last turn the token
// cap ended (finish_reason "length") left no executed call as its last, and
// no executed call came after. The latest event wins; an executed call clears
// both. A length turn whose last call ran is not cut: the cap came after a
// whole call.
func EndState(turns []tape.AgentTurn) (pending, capCut bool) {
	for _, t := range turns {
		if t.Error != "" {
			continue // no reply came back: nothing to read
		}
		if len(t.Calls) == 0 {
			switch {
			case t.FinishReason == "length":
				pending, capCut = false, true
			case t.CallAsText:
				pending = true
			}
			continue
		}
		done := false
		for _, c := range t.Calls {
			if c.Validity == tape.CallExecuted {
				pending, capCut = false, false
				done = done || c.Name == ToolDone
			} else {
				pending, capCut = true, false
			}
		}
		if t.FinishReason == "length" && !done && t.Calls[len(t.Calls)-1].Validity != tape.CallExecuted {
			pending, capCut = false, true
		}
	}
	return pending, capCut
}

// ReclassifyCap applies the cap rule to an episode a loop of stage 1 recorded
// and returns the outcome the record carries now: a no-done or format episode
// whose turns leave the cap as its end (EndState) is budget. Other outcomes
// are not re-derived: stage 1 judged them with rules that still hold.
func ReclassifyCap(r tape.EvalRecord) string {
	if r.Outcome != tape.OutcomeNoDone && r.Outcome != tape.OutcomeFormat {
		return r.Outcome
	}
	if pending, capCut := EndState(r.Turns); capCut && !pending {
		return tape.OutcomeBudget
	}
	return r.Outcome
}
