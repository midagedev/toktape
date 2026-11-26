package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/kogen"
	"github.com/midagedev/toktape/internal/tape"
)

// A fake server answers every item: a facts item with its own source, one
// item with a broken byte, one with an HTTP error. The run prints a line
// per item, the family rows and the health line, and its tape reads back.
func TestRunWritesATapeThatReadsBack(t *testing.T) {
	sources := map[string]string{}
	for _, it := range kogen.Items() {
		sources[it.Prompt] = it.Source
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages    []struct{ Content string } `json:"messages"`
			MaxTokens   int                        `json:"max_tokens"`
			Temperature *int                       `json:"temperature"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 1 {
			t.Errorf("request: %v", err)
		}
		if req.MaxTokens != maxTokens || req.Temperature == nil || *req.Temperature != 0 {
			t.Errorf("max_tokens %d, temperature %v", req.MaxTokens, req.Temperature)
		}
		prompt := req.Messages[0].Content
		content := "봄이 왔습니다. 꽃이 핍니다. 새가 웁니다."
		switch {
		case sources[prompt] != "":
			content = sources[prompt]
		case strings.Contains(prompt, "광합성"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
			return
		case strings.HasPrefix(prompt, kogen.Items()[0].Prompt):
			content = "봄이 왔습니다. 꽃이 \xff핍니다."
		}
		body, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 20},
		})
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	var out bytes.Buffer
	tp, err := run(context.Background(), srv.Client(), srv.URL+"/", "m", time.Minute, &out)
	if err != nil {
		t.Fatal(err)
	}
	text := out.String()
	t.Log("\n" + text)
	for _, want := range []string{"facts-01  facts  pass", "ERROR  HTTP 500", "engine health: byte_faults 1 over 39 replies, 38 replies clean", "stay@all"} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q:\n%s", want, text)
		}
	}
	path := filepath.Join(t.TempDir(), "k"+tape.Ext)
	if err := tape.Write(path, tp); err != nil {
		t.Fatal(err)
	}
	back, err := tape.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Summary.IsEval() || len(back.Evals) != 40 {
		t.Fatalf("mode %q, %d evals", back.Summary.Mode, len(back.Evals))
	}
	errs := 0
	for _, r := range back.Evals {
		if r.Suite != suite || r.Family == "" {
			t.Errorf("%s: suite %q family %q", r.ItemID, r.Suite, r.Family)
		}
		if r.Error != "" {
			errs++
		}
	}
	if errs != 1 {
		t.Errorf("%d error records, want 1", errs)
	}
	s := back.Summary.Eval.Suites
	if s[0].N != 39 || s[0].Errors != 1 || s[0].DataSHA256 != kogen.SHA256 || s[0].DataRevision != kogen.Revision {
		t.Errorf("suite row %+v", s[0])
	}
	for _, r := range s[1:5] {
		if r.Family == kogen.Facts && (r.N != 10 || r.Correct != 10) {
			t.Errorf("facts row %d/%d, want 10/10 (each source is its own summary)", r.Correct, r.N)
		}
	}
}
