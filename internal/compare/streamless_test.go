package compare_test

import (
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/compare"
	"github.com/midagedev/toktape/internal/tape"
)

// TestTapesRefusesARunWithoutATokenStream: the table is token figures side by
// side, so either arm without a stream is refused by name, whichever side.
func TestTapesRefusesARunWithoutATokenStream(t *testing.T) {
	plain := &tape.Tape{Summary: tape.RunSummary{ID: "a", Concurrency: 1}}
	for _, mode := range []string{tape.ModeEval, tape.ModeCheck} {
		other := &tape.Tape{Summary: tape.RunSummary{ID: "b", Mode: mode}}
		for name, pair := range map[string][2]*tape.Tape{"first": {other, plain}, "second": {plain, other}} {
			_, err := compare.Tapes(pair[0], pair[1])
			if err == nil || !strings.Contains(err.Error(), mode+" tapes have no token stream to compare") {
				t.Errorf("%s arm %s: err = %v", name, mode, err)
			}
		}
	}
}
