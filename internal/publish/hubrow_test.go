package publish

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

func TestHasHubRow(t *testing.T) {
	for mode, want := range map[string]bool{
		"": true, tape.ModeChat: true, tape.ModeDecision: true, tape.ModeEmbedding: true,
		tape.ModeCheck: false, tape.ModeEval: false,
	} {
		if got := HasHubRow(&tape.Tape{Summary: tape.RunSummary{Mode: mode}}); got != want {
			t.Errorf("HasHubRow(mode %q) = %v, want %v", mode, got, want)
		}
	}
	if HasHubRow(nil) {
		t.Error("HasHubRow(nil)")
	}
}

// TestUploadRefusesATapeTheHubHasNoRowFor: Upload is the second gate behind
// the verbs' own refusal, and it asks before anything is encoded or sent.
func TestUploadRefusesATapeTheHubHasNoRowFor(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer srv.Close()
	for _, mode := range []string{tape.ModeEval, tape.ModeCheck} {
		view := &tape.Tape{Summary: tape.RunSummary{ID: "20261124-100000-x", Mode: mode}}
		c := &Client{BaseURL: srv.URL}
		if _, err := c.Upload(context.Background(), view, IndexOf(view), Options{}); !errors.Is(err, ErrNoHubRow) {
			t.Errorf("Upload(%s) = %v, want ErrNoHubRow", mode, err)
		}
	}
	if calls != 0 {
		t.Errorf("a refused tape reached the server %d times", calls)
	}
}

// TestIndexOfARunWithoutATokenStreamCarriesNoPrefillQualifier: the short-prompt
// and probe qualifiers describe a prefill the run never measured.
func TestIndexOfARunWithoutATokenStreamCarriesNoPrefillQualifier(t *testing.T) {
	probe := &tape.ProbeSummary{PrefillPerSecond: 900, FixedMs: 12}
	for _, mode := range []string{tape.ModeEval, tape.ModeCheck} {
		idx := IndexOf(&tape.Tape{Summary: tape.RunSummary{ID: "x", Mode: mode, Probe: probe}})
		if idx.ProbePrefillPerSec != nil || idx.ProbeFixedMs != nil || idx.ShortPrompt {
			t.Errorf("%s: probe %v, fixed %v, short %v", mode, idx.ProbePrefillPerSec, idx.ProbeFixedMs, idx.ShortPrompt)
		}
	}
	idx := IndexOf(&tape.Tape{Summary: tape.RunSummary{ID: "x", Probe: probe}})
	if idx.ProbePrefillPerSec == nil {
		t.Error("a token run keeps its probe qualifier")
	}
}
