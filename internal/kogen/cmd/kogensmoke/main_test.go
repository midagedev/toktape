package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/kogen"
	"github.com/midagedev/toktape/internal/tape"
)

// refSummaries reads each facts item's faithful short summary, the reply
// the facts scorer must pass.
func refSummaries(t *testing.T) map[string]string {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "testdata", "facts-ref.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var r struct{ ID, Reply string }
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		out[r.ID] = r.Reply
	}
	return out
}

func embedded() kogen.ItemSet {
	return kogen.ItemSet{Revision: kogen.Revision, SHA256: kogen.SHA256, Items: kogen.Items()}
}

func chat(content, finish string) []byte {
	body, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 20},
	})
	return body
}

// A fake server answers every item: a facts item with its reference
// summary, the first item with a broken byte, the last with an HTTP error,
// one with a cut at the token cap. The run prints a line per item, the
// family rows, the leak line and the health line, and its tape reads back.
func TestRunWritesATapeThatReadsBack(t *testing.T) {
	items := kogen.Items()
	refs := refSummaries(t)
	byPrompt := map[string]kogen.Item{}
	for _, it := range items {
		byPrompt[it.Prompt] = it
	}
	first, last, cut := items[0], items[len(items)-1], items[len(items)-2]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages    []struct{ Content string } `json:"messages"`
			MaxTokens   int                        `json:"max_tokens"`
			Temperature *int                       `json:"temperature"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 1 {
			t.Errorf("request: %v", err)
		}
		if req.MaxTokens != 2048 || req.Temperature == nil || *req.Temperature != 0 {
			t.Errorf("max_tokens %d, temperature %v", req.MaxTokens, req.Temperature)
		}
		it := byPrompt[req.Messages[0].Content]
		content, finish := "봄이 왔습니다. 꽃이 핍니다. 새가 웁니다.", "stop"
		switch {
		case it.ID == last.ID:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
			return
		case it.ID == first.ID:
			content = "봄이 왔습니다. 꽃이 \xff핍니다."
		case it.ID == cut.ID:
			content, finish = "봄이 왔습니다. 꽃이 피", "length"
		case it.Family == kogen.Facts:
			content = refs[it.ID]
		}
		_, _ = w.Write(chat(content, finish))
	}))
	defer srv.Close()

	var out bytes.Buffer
	cfg := config{base: srv.URL + "/", model: "m", maxTokens: 2048, timeout: time.Minute, set: embedded(), items: items}
	tp := run(context.Background(), srv.Client(), cfg, &out)
	text := out.String()
	t.Log("\n" + text)
	n := len(items)
	for _, want := range []string{
		"ERROR  HTTP 500",
		fmt.Sprintf("engine health: byte_faults 1 over %d replies, %d replies clean", n-1, n-2),
		"stay@all",
		fmt.Sprintf("leaks: 0/%d replies with a leak run (0 runs)", n-1),
		"finish=length",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q", want)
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
	if !back.Summary.IsEval() || len(back.Evals) != n {
		t.Fatalf("mode %q, %d evals, want %d", back.Summary.Mode, len(back.Evals), n)
	}
	errs := 0
	for _, r := range back.Evals {
		if r.Suite != suite || r.Family == "" {
			t.Errorf("%s: suite %q family %q", r.ItemID, r.Suite, r.Family)
		}
		if r.Error != "" {
			errs++
		}
		if r.ItemID == cut.ID && (r.Metrics["finish_length"] != 1 || !strings.HasPrefix(r.Detail, "finish=length")) {
			t.Errorf("%s: finish not recorded: metrics %v detail %q", r.ItemID, r.Metrics["finish_length"], r.Detail)
		}
	}
	if errs != 1 {
		t.Errorf("%d error records, want 1", errs)
	}
	s := back.Summary.Eval.Suites
	if s[0].N != n-1 || s[0].Errors != 1 || s[0].DataSHA256 != kogen.SHA256 || s[0].DataRevision != kogen.Revision {
		t.Errorf("suite row %+v", s[0])
	}
	for _, r := range s[1:5] {
		if r.Family == kogen.Facts && (r.N == 0 || r.Correct != r.N) {
			t.Errorf("facts row %d/%d, want every reference summary to pass", r.Correct, r.N)
		}
		if p := float64(r.Correct) / float64(max(r.N, 1)); r.N > 0 && !(r.WilsonLo-1e-9 <= p && p <= r.WilsonHi+1e-9) {
			t.Errorf("%s row: Wilson [%v, %v] does not hold %d/%d", r.Family, r.WilsonLo, r.WilsonHi, r.Correct, r.N)
		}
	}
}

// A 429 and a 503 are retried after the first two waits; a 400 ends the item
// at once; a server that never recovers is given up after every wait.
func TestAskRetries(t *testing.T) {
	cases := []struct {
		name     string
		statuses []int
		calls    int
		sleeps   []time.Duration
		err      string
	}{
		{"recovers", []int{429, 503, 200}, 3, retrySleeps[:2], ""},
		{"client error", []int{400}, 1, nil, "HTTP 400"},
		{"never", []int{502, 502, 502, 502, 502}, 5, retrySleeps, "gave up after 5 tries: HTTP 502"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1)) - 1
				if st := c.statuses[min(i, len(c.statuses)-1)]; st != 200 {
					w.WriteHeader(st)
					return
				}
				_, _ = w.Write(chat("네, 됩니다.", "stop"))
			}))
			defer srv.Close()
			var slept []time.Duration
			var said []string
			rep, err := ask(context.Background(), srv.Client(), srv.URL, []byte("{}"), time.Minute,
				func(d time.Duration) { slept = append(slept, d) }, func(s string) { said = append(said, s) })
			if int(calls.Load()) != c.calls || !slices.Equal(slept, c.sleeps) || len(said) != len(c.sleeps) {
				t.Errorf("calls %d sleeps %v said %q, want %d %v", calls.Load(), slept, said, c.calls, c.sleeps)
			}
			switch {
			case c.err == "" && (err != nil || rep.content != "네, 됩니다."):
				t.Errorf("got %q, %v", rep.content, err)
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Errorf("error %v, want %q", err, c.err)
			}
		})
	}
}

// A rescore judges a tape's replies with today's rules: a record carries its
// finish reason through Detail, a record whose prompt is not the item's is
// refused by name, and an item outside the selection is left out.
func TestRescore(t *testing.T) {
	set := embedded()
	var stay, follow kogen.Item
	for _, it := range set.Items {
		switch {
		case it.Family == kogen.Stay && stay.ID == "":
			stay = it
		case it.Family == kogen.Follow && follow.ID == "":
			follow = it
		}
	}
	old := &tape.Tape{Schema: tape.SchemaVersion, Summary: tape.RunSummary{ID: "old", Mode: tape.ModeEval}}
	old.Evals = []tape.EvalRecord{
		{Suite: suite, ItemID: stay.ID, Family: stay.Family, Request: eval.RequestBody("m", stay.Prompt, 2048),
			Content: "공부는 습관입니다. 因为 매일 하면 늘어요.", Detail: "finish=length old detail"},
		{Suite: suite, ItemID: follow.ID, Family: follow.Family, Request: eval.RequestBody("m", "다른 질문", 2048),
			Content: "답입니다."},
		{Suite: "other", ItemID: stay.ID, Family: stay.Family},
	}
	var out bytes.Buffer
	cfg := config{set: set, items: set.Items}
	tp := rescoreTape(old, cfg, &out)
	if len(tp.Evals) != 2 {
		t.Fatalf("%d records, want 2:\n%s", len(tp.Evals), out.String())
	}
	got := tp.Evals[0]
	if got.Metrics["leak_runs"] != 1 || got.Metrics["finish_length"] != 1 || got.Scores[kogen.Stay] {
		t.Errorf("rescored record: metrics %v scores %v", got.Metrics, got.Scores)
	}
	if e := tp.Evals[1].Error; !strings.Contains(e, "not item "+follow.ID+"'s in "+set.Revision) {
		t.Errorf("mismatched prompt: error %q", e)
	}
	if !strings.Contains(out.String(), "leaks: 1/1 replies with a leak run (1 runs); stay 1/1, other families 0/0") {
		t.Errorf("leak line missing:\n%s", out.String())
	}
	cfg.items, _ = selectItems(set.Items, follow.ID)
	if tp := rescoreTape(old, cfg, &bytes.Buffer{}); len(tp.Evals) != 1 || tp.Evals[0].ItemID != follow.ID {
		t.Errorf("--items %s: kept %d records", follow.ID, len(tp.Evals))
	}
}

func TestSelectItems(t *testing.T) {
	all := kogen.Items()
	got, err := selectItems(all, "facts, stay-01")
	if err != nil {
		t.Fatal(err)
	}
	facts := 0
	for _, it := range all {
		if it.Family == kogen.Facts {
			facts++
		}
	}
	if len(got) != facts+1 || got[0].ID != "stay-01" {
		t.Errorf("kept %d items starting %s, want %d starting stay-01", len(got), got[0].ID, facts+1)
	}
	if _, err := selectItems(all, "facts,nope"); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Errorf("unknown name: %v", err)
	}
	if got, _ := selectItems(all, " "); len(got) != len(all) {
		t.Errorf("empty selection kept %d of %d", len(got), len(all))
	}
}
