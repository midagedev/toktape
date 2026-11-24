package png

import (
	"bytes"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// TestRunsWithoutATokenStreamHaveNoPNGCard: the share image is drawn from
// token figures, so a mode with no stream is refused by name instead of
// drawing a card of unknowns.
func TestRunsWithoutATokenStreamHaveNoPNGCard(t *testing.T) {
	for _, mode := range []string{tape.ModeEval, tape.ModeCheck} {
		var buf bytes.Buffer
		err := Encode(&buf, &tape.RunSummary{Mode: mode})
		if err == nil || !strings.Contains(err.Error(), mode+" tapes have no PNG card") || buf.Len() != 0 {
			t.Errorf("%s: err = %v, %d bytes written", mode, err, buf.Len())
		}
	}
}
