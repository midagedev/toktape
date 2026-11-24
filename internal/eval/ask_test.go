package eval

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The body is modelbench's ask() body for this prompt (json.dumps of it), the
// same keys and values; its compact spelling and key order are ours.
func TestRequestBodyMeansWhatModelbenchSends(t *testing.T) {
	const python = `{"model": "m", "messages": [{"role": "user", "content": "hi <b> & é"}], "temperature": 0, "seed": 0, "max_tokens": 16, "stream": false, "reasoning_effort": "none", "chat_template_kwargs": {"enable_thinking": false}}`
	got := RequestBody("m", "hi <b> & é", 16)
	var a, b map[string]any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatalf("RequestBody is not JSON: %v: %s", err, got)
	}
	if err := json.Unmarshal([]byte(python), &b); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Errorf("body differs from modelbench's:\n got %s\nwant %s", got, python)
	}
	// thinking is off in both spellings, and the prompt is not HTML-escaped
	for _, want := range []string{`"reasoning_effort":"none"`, `"chat_template_kwargs":{"enable_thinking":false}`, `"temperature":0`, `"seed":0`, `"stream":false`, `hi <b> & é`} {
		if !strings.Contains(string(got), want) {
			t.Errorf("body lacks %s: %s", want, got)
		}
	}
	if n := strings.Count(string(got), `"role"`); n != 1 {
		t.Errorf("a request carries one message, got %d", n)
	}
}

func TestRequestBodyWithoutAModelOmitsTheField(t *testing.T) {
	if got := RequestBody("", "x", 16); strings.Contains(string(got), `"model"`) {
		t.Errorf("an unnamed model is left out, got %s", got)
	}
}

func TestReadReplyThinkLeak(t *testing.T) {
	for _, c := range []struct {
		name, body string
		leak       bool
		content    string
	}{
		{"plain", `{"choices":[{"message":{"content":"B"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`, false, "B"},
		{"reasoning_content", `{"choices":[{"message":{"content":"B","reasoning_content":"hmm"}}]}`, true, "B"},
		{"reasoning", `{"choices":[{"message":{"content":"B","reasoning":"hmm"}}]}`, true, "B"},
		{"open tag in content", `{"choices":[{"message":{"content":"<think>x"}}]}`, true, "<think>x"},
		{"close tag in content", `{"choices":[{"message":{"content":"x</think>B"}}]}`, true, "x</think>B"},
		{"an empty reasoning field is no leak", `{"choices":[{"message":{"content":"B","reasoning_content":""}}]}`, false, "B"},
		{"null content", `{"choices":[{"message":{"content":null}}]}`, false, ""},
	} {
		r, err := readReply([]byte(c.body))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if r.thinkLeak != c.leak || r.content != c.content {
			t.Errorf("%s: leak=%v content=%q, want %v %q", c.name, r.thinkLeak, r.content, c.leak, c.content)
		}
	}
	r, _ := readReply([]byte(`{"choices":[{"message":{"content":"B"},"finish_reason":"length"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`))
	if r.finishReason != "length" || r.promptTokens != 5 || r.completionTokens != 2 {
		t.Errorf("usage and finish reason: %+v", r)
	}
	for _, bad := range []string{`{}`, `{"choices":[]}`, `not json`} {
		if _, err := readReply([]byte(bad)); !isItemError(err) {
			t.Errorf("readReply(%q) = %v, want an item error", bad, err)
		}
	}
}

func askerFor(srv *httptest.Server, slept *[]time.Duration) *asker {
	return &asker{
		http: srv.Client(), url: srv.URL, timeout: 5 * time.Second,
		sleep: func(d time.Duration) { *slept = append(*slept, d) },
	}
}

func TestPostRetriesTransportAndTransientStatuses(t *testing.T) {
	var calls atomic.Int32
	statuses := []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := statuses[calls.Add(1)-1]
		w.WriteHeader(st)
		if st == 200 {
			w.Write([]byte(`{"choices":[{"message":{"content":"C"}}]}`))
		}
	}))
	defer srv.Close()
	var slept []time.Duration
	r, err := askerFor(srv, &slept).post(context.Background(), RequestBody("m", "q", 16))
	if err != nil || r.content != "C" || r.attempts != 5 {
		t.Fatalf("post = %+v, %v", r, err)
	}
	if want := []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 120 * time.Second}; !reflect.DeepEqual(slept, want) {
		t.Errorf("waits between tries = %v, want modelbench's %v", slept, want)
	}
}

func TestPostGivesUpAfterFiveTriesAsAnItemError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	var slept []time.Duration
	_, err := askerFor(srv, &slept).post(context.Background(), []byte(`{}`))
	if !isItemError(err) || !strings.Contains(err.Error(), "gave up after 5 tries") || !strings.Contains(err.Error(), "HTTP 503") {
		t.Errorf("err = %v", err)
	}
	if calls.Load() != 5 || len(slept) != 4 {
		t.Errorf("tries=%d waits=%d, want 5 and 4", calls.Load(), len(slept))
	}
}

func TestPostEndsTheItemOnAnyOtherStatus(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "context too long", http.StatusBadRequest)
	}))
	defer srv.Close()
	var slept []time.Duration
	_, err := askerFor(srv, &slept).post(context.Background(), []byte(`{}`))
	if !isItemError(err) || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "context too long") {
		t.Errorf("err = %v", err)
	}
	if calls.Load() != 1 || len(slept) != 0 {
		t.Errorf("a 400 is not retried: tries=%d waits=%d", calls.Load(), len(slept))
	}
}

func TestPostRetriesAConnectionError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // nothing listens
	a := &asker{http: &http.Client{}, url: url, timeout: time.Second, sleep: func(time.Duration) {}}
	_, err := a.post(context.Background(), []byte(`{}`))
	if !isItemError(err) || !strings.Contains(err.Error(), "gave up after 5 tries") {
		t.Errorf("err = %v", err)
	}
}

func TestPostEndedByTheContextIsNotAnItemError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // the server notices a closed connection only once the body is read
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	var slept []time.Duration
	_, err := askerFor(srv, &slept).post(ctx, []byte(`{}`))
	if !errors.Is(err, context.Canceled) || isItemError(err) {
		t.Errorf("err = %v, want context.Canceled and no item error", err)
	}
}
