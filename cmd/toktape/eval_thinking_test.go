package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/kogen"
	"github.com/midagedev/toktape/internal/tape"
)

// bodyServer is evalServer that keeps the bodies it was sent.
func bodyServer(t *testing.T, props string, reply func(n int) string) (*httptest.Server, func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var bodies []map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, props) })
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"stub.gguf"}]}`) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		n := len(bodies)
		mu.Unlock()
		fmt.Fprint(w, reply(n))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() []map[string]any { mu.Lock(); defer mu.Unlock(); return append([]map[string]any(nil), bodies...) }
}

func chatJSON(content, reasoning, finish string, completion, reasoningTokens int) string {
	msg := map[string]any{"content": content}
	if reasoning != "" {
		msg["reasoning_content"] = reasoning
	}
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": msg, "finish_reason": finish}},
		"usage": map[string]any{"prompt_tokens": 30, "completion_tokens": completion,
			"completion_tokens_details": map[string]any{"reasoning_tokens": reasoningTokens}},
	})
	return string(b)
}

const levelProps = `{"model_path":"/m/stub.gguf","quant":"Q4_K_M","thinking_off":"both","reasoning_effort_levels":["low","medium","high"]}`

func TestEvalThinkingModesSendTheirOwnRequestBodies(t *testing.T) {
	hermetic(t)
	data := evalData(t)
	for _, c := range []struct {
		mode        string
		args        []string
		effort      any // nil: the key is absent
		kwargs      bool
		wantThink   string
		wantRowName string
	}{
		{"default", nil, nil, false, "default", "/ thinking default"},
		{"off", []string{"--thinking", "off"}, "none", true, "off", "/ thinking off"},
		{"level", []string{"--thinking", "high"}, "high", false, "high", "/ thinking high"},
	} {
		srv, bodies := bodyServer(t, levelProps, func(n int) string { return chatJSON("B", "", "stop", 1, 0) })
		out := t.TempDir()
		args := append([]string{"eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", data, "--out", out}, c.args...)
		code, stdout, stderr := exec(t, args...)
		if code != exitOK {
			t.Fatalf("%s: exit %d\n%s", c.mode, code, stderr)
		}
		b := bodies()[0]
		eff, has := b["reasoning_effort"]
		_, kw := b["chat_template_kwargs"]
		if has != (c.effort != nil) || (has && eff != c.effort) || kw != c.kwargs || b["max_tokens"] != float64(eval.CapCeiling) { // auto since 2026-12-07; this server reports no context
			t.Errorf("%s: body %v", c.mode, b)
		}
		raw, _ := json.Marshal(b)
		t.Logf("%s request: %s", c.mode, raw)
		tp, _ := firstTape(t, out)
		if tp.Summary.Eval.Thinking != c.wantThink || !strings.Contains(stdout, c.wantRowName) {
			t.Errorf("%s: thinking %q\n%s", c.mode, tp.Summary.Eval.Thinking, stdout)
		}
	}
}

func TestEvalThinkingLevelRefusedByName(t *testing.T) {
	hermetic(t)
	srv, bodies := bodyServer(t, levelProps, func(int) string { return chatJSON("B", "", "stop", 1, 0) })
	code, _, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", evalData(t), "--out", t.TempDir(), "--thinking", "xhigh")
	if code != exitUsage || !strings.Contains(stderr, `lists reasoning_effort_levels low, medium, high, not "xhigh"`) || len(bodies()) != 0 {
		t.Errorf("exit %d, %d requests\n%s", code, len(bodies()), stderr)
	}
	for name, args := range map[string][]string{
		"thinking with a space": {"eval", "--thinking", "very high"},
		"empty thinking":        {"eval", "--thinking", ""},
		"max tokens zero":       {"eval", "--max-tokens", "0"},
		"negative budget":       {"eval", "--budget", "-1s"},
		"both suite flags":      {"eval", "--suite", "kmmlu", "--suites", "kmmlu"},
		"unknown suite named":   {"eval", "--suites", "gsm8k"},
	} {
		if code, _, stderr := exec(t, args...); code != exitUsage {
			t.Errorf("%s: exit %d\n%s", name, code, stderr)
		}
	}
	if code, _, stderr := exec(t, "eval", "--suites", "gsm8k"); !strings.Contains(stderr, "kmmlu, mmlupro, humaneval, kogen") {
		t.Errorf("the refusal names the suites: %d\n%s", code, stderr)
	}
}

func TestEvalReasoningRunPrintsWhatWasObserved(t *testing.T) {
	hermetic(t)
	srv, _ := bodyServer(t, levelProps, func(n int) string {
		switch n {
		case 1:
			return chatJSON("B", "weighing the options", "stop", 900, 880)
		case 2:
			return chatJSON("", "thinking forever", "length", 16384, 16384)
		}
		return chatJSON("D", "", "stop", 1, 0)
	})
	out := t.TempDir()
	// the cap is named: the fake server's cut reply carries 16384 tokens
	code, stdout, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", evalData(t), "--out", out, "--max-tokens", "16384")
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	for _, want := range []string{
		"reasoning on 2 of 3 items, 100 % of output tokens",
		// 2026-12-07: one cut item of three is cap-bound (5 % of n or more), so the
		// card says it in the cap-bound line, and the plain "ended on the cap" line
		// of the same suite goes
		"* kmmlu: cap-bound: 1 of 3 items hit the cap (max_tokens 16384)",
		"! kmmlu: 1 had reasoning and no answer text and count as wrong",
		"med 900 tok",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "capped=1 no_answer=1 timed_out=0") {
		t.Errorf("progress:\n%s", stderr)
	}
}

func TestEvalPairedRefusesDifferentThinkingModes(t *testing.T) {
	hermetic(t)
	data := evalData(t)
	run := func(extra ...string) string {
		srv, _ := bodyServer(t, levelProps, func(int) string { return chatJSON("B", "", "stop", 1, 0) })
		out := t.TempDir()
		args := append([]string{"eval", "--url", srv.URL, "--suites", "kmmlu", "--data-dir", data, "--out", out}, extra...)
		if code, _, stderr := exec(t, args...); code != exitOK {
			t.Fatalf("exit %d\n%s", code, stderr)
		}
		_, path := firstTape(t, out)
		return path
	}
	a, b, c := run(), run("--thinking", "off"), run()
	code, _, stderr := exec(t, "eval", "--paired", a, b)
	if code != exitUsage || !strings.Contains(stderr, "thinking default in the first tape, thinking off in the second") {
		t.Errorf("exit %d\n%s", code, stderr)
	}
	if code, out, stderr := exec(t, "eval", "--paired", a, c); code != exitOK || !strings.Contains(out, "kmmlu") {
		t.Errorf("same mode: exit %d\n%s%s", code, out, stderr)
	}
}

func TestEvalKogenSuiteIsAskedByName(t *testing.T) {
	hermetic(t)
	srv, bodies := bodyServer(t, levelProps, func(int) string {
		return chatJSON("한국어로 차분하게 설명하겠습니다. 먼저 기본 개념을 살펴봅니다.", "", "stop", 40, 0)
	})
	out := t.TempDir()
	// no --data-dir: kogen's items are built in
	code, stdout, stderr := exec(t, "eval", "--url", srv.URL, "--suites", "kogen", "--out", out, "--limit", "5", "--max-tokens", "900")
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	if bs := bodies(); len(bs) != 5 || bs[0]["max_tokens"] != float64(900) {
		t.Errorf("%d requests: %v", len(bs), bs)
	}
	tp, _ := firstTape(t, out)
	if tp.Summary.Eval.Suites[0].Suite != "kogen" || tp.Summary.Eval.Suites[0].DataSHA256 != kogen.SHA256 || tp.Evals[0].Family == "" {
		t.Errorf("tape %+v", tp.Summary.Eval.Suites[0])
	}
	for _, want := range []string{"kogen ", "engine health: byte_faults 0 over 5 replies", "leak runs:"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	// the default set does not hold it
	srv2, bodies2 := bodyServer(t, levelProps, func(int) string { return chatJSON("B", "", "stop", 1, 0) })
	exec(t, "eval", "--url", srv2.URL, "--data-dir", evalData(t), "--out", t.TempDir(), "--suites", "kmmlu")
	if filepath.Base(srv2.URL) == "" || len(bodies2()) != 3 {
		t.Errorf("%d requests", len(bodies2()))
	}
	var _ tape.Tape
}
