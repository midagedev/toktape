package eval

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// The default cap fits the server (2026-12-07): the context less the longest
// prompt and the template's margin, at most CapCeiling. Before, every run
// sent 16384 whatever the server held (FAIL-first: against that default the
// context-bound cases below fail, a server with 8192 got a cap its context
// could not hold and one with 131072 got a quarter of what a reasoning model
// is recommended).

// ctxServer is a chat server with a context to report: props is /props, models
// /v1/models, tokens the count /tokenize answers (0 is no /tokenize route).
type ctxServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []map[string]any
}

func newCtxServer(t *testing.T, props, models string, tokens int) *ctxServer {
	t.Helper()
	s := &ctxServer{}
	mux := http.NewServeMux()
	if props != "" {
		mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(props)) })
	}
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if models == "" {
			w.Write([]byte(`{"data":[{"id":"stub-model.gguf"}]}`))
			return
		}
		w.Write([]byte(models))
	})
	if tokens > 0 {
		mux.HandleFunc("/tokenize", func(w http.ResponseWriter, r *http.Request) {
			ids := make([]int, tokens)
			json.NewEncoder(w).Encode(map[string]any{"tokens": ids})
		})
	}
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.bodies = append(s.bodies, body)
		s.mu.Unlock()
		w.Write([]byte(reply1("B")))
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *ctxServer) run(t *testing.T, maxTokens int) (*tape.Tape, error) {
	t.Helper()
	st := &stub{srv: s.srv}
	opts := defaultOpts(t, st, tinyDir(t))
	opts.MaxTokens = maxTokens
	return Run(context.Background(), opts)
}

func (s *ctxServer) caps() []float64 {
	var out []float64
	for _, b := range s.bodies {
		out = append(out, b["max_tokens"].(float64))
	}
	return out
}

func warned(tp *tape.Tape, sub string) bool {
	for _, w := range tp.Summary.Warnings {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}

func TestAutoCapIsTheCeilingWhenTheContextIsLarge(t *testing.T) {
	s := newCtxServer(t, `{"default_generation_settings":{"n_ctx":262144}}`, "", 0)
	tp, err := s.run(t, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tp.Summary.Eval.MaxTokens != CapCeiling {
		t.Errorf("cap %d, want the ceiling %d", tp.Summary.Eval.MaxTokens, CapCeiling)
	}
	if warned(tp, "max_tokens auto") {
		t.Errorf("a cap at the ceiling with a known context needs no warning: %v", tp.Summary.Warnings)
	}
}

func TestAutoCapFitsTheContextLessThePromptAndTheTemplate(t *testing.T) {
	// /tokenize says every prompt is 300 tokens
	s := newCtxServer(t, `{"default_generation_settings":{"n_ctx":8192}}`, "", 300)
	tp, err := s.run(t, 0)
	if err != nil {
		t.Fatal(err)
	}
	const want = 8192 - 300 - capTemplateTokens
	if tp.Summary.Eval.MaxTokens != want {
		t.Errorf("cap %d, want 8192 - 300 - %d = %d", tp.Summary.Eval.MaxTokens, capTemplateTokens, want)
	}
	for _, c := range s.caps() {
		if c != want {
			t.Errorf("a request carried %v, want one cap %d for the whole run", c, want)
		}
	}
	if !warned(tp, "max_tokens auto set 7700, below the 65536 ceiling: the server's context is 8192 and the longest prompt ~300 tokens (counted by the server)") {
		t.Errorf("the lowered cap is not said: %v", tp.Summary.Warnings)
	}
}

func TestAutoCapPricesThePromptWhenTheServerCannotCountIt(t *testing.T) {
	s := newCtxServer(t, `{"default_generation_settings":{"n_ctx":4096}}`, "", 0)
	tp, err := s.run(t, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := tp.Summary.Eval.MaxTokens
	// the tiny prompts are a few dozen bytes: the price is a few dozen tokens
	if got >= 4096-capTemplateTokens || got < 4096-capTemplateTokens-200 {
		t.Errorf("cap %d: want 4096 less the template and a priced prompt of under 200 tokens", got)
	}
	if !warned(tp, "priced at 2.4 bytes per token") {
		t.Errorf("the price is not named: %v", tp.Summary.Warnings)
	}
}

func TestAutoCapReadsAnOpenAIStyleListing(t *testing.T) {
	s := newCtxServer(t, "", `{"data":[{"id":"stub-model.gguf","max_model_len":6000}]}`, 0)
	tp, err := s.run(t, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := tp.Summary.Eval.MaxTokens; got >= 6000-capTemplateTokens || got < 6000-capTemplateTokens-200 {
		t.Errorf("cap %d, want 6000 less the template and a priced prompt", got)
	}
}

func TestAutoCapWithNoReportedContextIsTheCeilingAndSaysSo(t *testing.T) {
	s := newCtxServer(t, "", "", 0)
	tp, err := s.run(t, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tp.Summary.Eval.MaxTokens != CapCeiling || !warned(tp, "the server reported no context") {
		t.Errorf("cap %d warnings %v", tp.Summary.Eval.MaxTokens, tp.Summary.Warnings)
	}
}

func TestAutoCapRefusesAContextWithNoRoomByName(t *testing.T) {
	s := newCtxServer(t, `{"default_generation_settings":{"n_ctx":300}}`, "", 200)
	_, err := s.run(t, 0)
	var small *ContextTooSmallError
	if !errors.As(err, &small) || small.Ctx != 300 || small.Prompt != 200 {
		t.Fatalf("err %v", err)
	}
	for _, want := range []string{"context is 300 tokens", "longest prompt of this run is ~200", "raise the server's context"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal lacks %q: %v", want, err)
		}
	}
	if len(s.caps()) != 0 {
		t.Errorf("%d requests went out before the refusal", len(s.caps()))
	}
}

// --max-tokens N is the user's: it is used as given, even over the context.
func TestAnExplicitCapOverridesAuto(t *testing.T) {
	s := newCtxServer(t, `{"default_generation_settings":{"n_ctx":4096}}`, "", 100)
	tp, err := s.run(t, 20000)
	if err != nil {
		t.Fatal(err)
	}
	if tp.Summary.Eval.MaxTokens != 20000 || warned(tp, "max_tokens auto") {
		t.Errorf("cap %d warnings %v", tp.Summary.Eval.MaxTokens, tp.Summary.Warnings)
	}
}

// A tokenizer that counts some prompts and fails others is no ruler: the
// price is used for all.
func TestAutoCapFallsBackToThePriceWhenTheTokenizerFailsMidway(t *testing.T) {
	var n int
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"default_generation_settings":{"n_ctx":8192}}`))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"data":[{"id":"m"}]}`)) })
	mux.HandleFunc("/tokenize", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		fail := n > 1
		mu.Unlock()
		if fail {
			http.Error(w, "busy", 500)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"tokens": []int{1, 2, 3}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	d := &Dataset{Suite: SuiteKMMLU, MC: []MCItem{{Question: strings.Repeat("가", 100), Options: []string{"a", "b", "c", "d"}}, {Question: "short", Options: []string{"a", "b", "c", "d"}}}}
	plan, err := AutoCap(context.Background(), server.New(srv.URL), "m", []*Dataset{d})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Counted || plan.Prompt < 100 {
		t.Errorf("plan %+v: want the price of the longest prompt (over 100 tokens for 300+ bytes)", plan)
	}
}

// A conversation is not one request (2026-12-07): the agent suite's later
// turns carry the earlier replies and tool results, so the cap it fits to the
// context holds that growth back too. FAIL-first: with the growth ignored the
// cap is the single-request number below, which no later turn can hold.
func TestAutoCapForHoldsBackTheConversationsGrowth(t *testing.T) {
	s := newCtxServer(t, `{"default_generation_settings":{"n_ctx":49152}}`, "", 1000)
	c := server.New(s.srv.URL)
	prompts := []string{"a short one", strings.Repeat("a longer one ", 20)}
	one, err := AutoCapFor(context.Background(), c, "m", prompts, 0)
	if err != nil || one.Cap != 49152-1000-capTemplateTokens || one.Growth != 0 {
		t.Fatalf("no growth: %+v %v", one, err)
	}
	if strings.Contains(one.Say(), "growth") || strings.Contains(one.Warning(), "growth") {
		t.Errorf("a suite of single requests says nothing of growth: %q %q", one.Say(), one.Warning())
	}
	cp, err := AutoCapFor(context.Background(), c, "m", prompts, 20480)
	if err != nil || cp.Cap != 49152-1000-20480-capTemplateTokens || cp.Growth != 20480 || cp.Bound != CapBoundByContext {
		t.Fatalf("with growth: %+v %v", cp, err)
	}
	for _, line := range []string{cp.Say(), cp.Warning()} {
		if !strings.Contains(line, "plus 20480 tokens of conversation growth") {
			t.Errorf("the line lacks the growth: %q", line)
		}
	}
	// AutoCap over datasets is AutoCapFor with none
	d := &Dataset{Suite: SuiteKMMLU, MC: []MCItem{{ID: "x", Question: "q", Options: []string{"a", "b", "c", "d"}, Answer: "A"}}}
	if dp, err := AutoCap(context.Background(), c, "m", []*Dataset{d}); err != nil || dp.Cap != one.Cap || dp.Growth != 0 {
		t.Errorf("AutoCap %+v %v, want the cap of no growth %d", dp, err, one.Cap)
	}
	// too small once the growth is held back, and the error says so
	small := newCtxServer(t, `{"default_generation_settings":{"n_ctx":20000}}`, "", 1000)
	_, err = AutoCapFor(context.Background(), server.New(small.srv.URL), "m", prompts, 20480)
	var tooSmall *ContextTooSmallError
	if !errors.As(err, &tooSmall) || tooSmall.Growth != 20480 || !strings.Contains(err.Error(), "20480 tokens of conversation growth") {
		t.Errorf("err %v", err)
	}
}
