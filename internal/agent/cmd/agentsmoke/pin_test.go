package main

import (
	"testing"

	"github.com/midagedev/toktape/internal/agent"
	"github.com/midagedev/toktape/internal/eval"
)

// internal/agent does not import internal/eval, so the agent's own default cap
// is a number of its own (2026-12-07): it must be the ceiling the eval suites
// fit their cap under, and this command, which imports both, is where the two
// are held equal.
func TestTheAgentDefaultCapIsTheEvalCeiling(t *testing.T) {
	if agent.DefaultMaxTokens != eval.CapCeiling {
		t.Errorf("agent.DefaultMaxTokens %d, eval.CapCeiling %d", agent.DefaultMaxTokens, eval.CapCeiling)
	}
	// the growth the auto cap holds back is the measured pin, rounded up
	if agent.ConversationGrowth != 20480 {
		t.Errorf("agent.ConversationGrowth %d: a re-pin needs a new measurement (agent.go)", agent.ConversationGrowth)
	}
}
