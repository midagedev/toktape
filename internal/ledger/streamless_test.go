package ledger

import (
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// TestHoldsRefusesEveryRunWithoutATokenStream: every ledger column is a token
// figure, so the one gate both doors use asks tape.RunSummary.HasTokenStream
// and a mode added there is kept out here without a change to this file.
func TestHoldsRefusesEveryRunWithoutATokenStream(t *testing.T) {
	for _, mode := range []string{tape.ModeDecision, tape.ModeEmbedding, tape.ModeCheck, tape.ModeEval, tape.ModeChat} {
		if Holds(&tape.Tape{Summary: tape.RunSummary{Mode: mode}}) {
			t.Errorf("Holds accepted a %s tape", mode)
		}
	}
	if Holds(nil) {
		t.Error("Holds accepted nil")
	}
}
