package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// replayServer serves a recorded SSE fixture, flushing after every event so
// the client sees a stream rather than one buffered response. delay is slept
// between events.
func replayServer(t *testing.T, fixture string, delay time.Duration, seen *[]byte) *httptest.Server {
	t.Helper()
	sse, err := os.ReadFile(filepath.Join("testdata", fixture))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ChatPath {
			http.NotFound(w, r)
			return
		}
		body, _ := readAllLimited(r)
		if seen != nil {
			mu.Lock()
			*seen = body
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for _, ev := range bytes.SplitAfter(sse, []byte("\n\n")) {
			if len(bytes.TrimSpace(ev)) == 0 {
				continue
			}
			if _, err := w.Write(ev); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			if delay > 0 {
				time.Sleep(delay)
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func readAllLimited(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	buf := new(bytes.Buffer)
	_, err := buf.ReadFrom(r.Body)
	return buf.Bytes(), err
}

func TestStreamAgainstServer(t *testing.T) {
	var sent []byte
	srv := replayServer(t, "stream_basic.sse", 0, &sent)

	var (
		tokens   []tape.TokenEvent
		progress []tape.PromptProgress
	)
	c := New(srv.URL)
	rec, tim, err := c.Stream(context.Background(), StreamRequest{
		Messages:            []tape.Message{{Role: "user", Content: "explain mmap"}},
		MaxTokens:           320,
		Params:              map[string]any{"temperature": 0.2, "reasoning_effort": "none"},
		ActiveBytesPerToken: 2 << 30,
		RenderedPrompt:      "<|user|>explain mmap<|assistant|>",
	}, StreamHooks{
		OnToken:    func(ev tape.TokenEvent) { tokens = append(tokens, ev) },
		OnProgress: func(ev tape.PromptProgress) { progress = append(progress, ev) },
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	if got, want := len(rec.Tokens), 44; got != want {
		t.Errorf("tokens = %d, want %d", got, want)
	}
	if len(tokens) != len(rec.Tokens) {
		t.Errorf("OnToken fired %d times, want %d", len(tokens), len(rec.Tokens))
	}
	if got, want := len(progress), 4; got != want {
		t.Errorf("OnProgress fired %d times, want %d (return_progress chunks)", got, want)
	}
	if got, want := rec.Prompt.FinishReason, "stop"; got != want {
		t.Errorf("FinishReason = %q, want %q", got, want)
	}
	if got, want := tim.PredictedN, 44; got != want {
		t.Errorf("server predicted_n = %d, want %d", got, want)
	}
	if got, want := rec.Timings.PredictedPerSecond, 45.45454545454545; got != want {
		t.Errorf("PredictedPerSecond = %v, want %v", got, want)
	}
	if rec.Timings.DecodeLabel != "decode" {
		t.Errorf("DecodeLabel = %q, want decode", rec.Timings.DecodeLabel)
	}
	if rec.Timings.EffectiveBandwidthBytesPerSec == 0 {
		t.Error("EffectiveBandwidthBytesPerSec = 0 with ActiveBytesPerToken set")
	}
	if got, want := rec.Prompt.RenderedPrompt, "<|user|>explain mmap<|assistant|>"; got != want {
		t.Errorf("RenderedPrompt = %q, want %q", got, want)
	}
	if len(rec.Prompt.Messages) != 1 || rec.Prompt.Messages[0].Content != "explain mmap" {
		t.Errorf("Messages = %+v, want the request recorded verbatim", rec.Prompt.Messages)
	}
	// Params record what went over the wire, not what the caller typed, so a
	// cap the caller set through a field is still on the card (lesson 4).
	if got, want := rec.Prompt.Params["max_tokens"], 320; got != want {
		t.Errorf("Params[max_tokens] = %v, want %v", got, want)
	}
	if got, want := rec.Prompt.Params["reasoning_effort"], "none"; got != want {
		t.Errorf("Params[reasoning_effort] = %v, want %v", got, want)
	}
	if _, ok := rec.Prompt.Params["messages"]; ok {
		t.Error("Params duplicated the messages, which have their own field")
	}
	// TTFT comes from the wall clock here, so only its ordering is asserted.
	if rec.Timings.TTFTMs <= 0 {
		t.Errorf("TTFTMs = %v, want a positive measurement", rec.Timings.TTFTMs)
	}

	// The request must ask for everything the tape needs to record.
	var body map[string]any
	if err := json.Unmarshal(sent, &body); err != nil {
		t.Fatalf("decode sent body: %v", err)
	}
	for _, k := range []string{"timings_per_token", "return_progress", "stream"} {
		if body[k] != true {
			t.Errorf("request %q = %v, want true", k, body[k])
		}
	}
	so, ok := body["stream_options"].(map[string]any)
	if !ok || so["include_usage"] != true {
		t.Errorf("stream_options = %v, want include_usage true", body["stream_options"])
	}
	if body["max_tokens"] != float64(320) {
		t.Errorf("max_tokens = %v, want 320", body["max_tokens"])
	}
	if body["reasoning_effort"] != "none" {
		t.Errorf("reasoning_effort = %v, want none (Params merged into the body)", body["reasoning_effort"])
	}
}

// TestStreamIgnoresControlTimeout is the regression test for the classic
// streaming bug: http.Client.Timeout and the control-call deadline both bound
// a whole request, so applying either to Stream truncates any generation
// longer than it. WithTimeout must reach Props and Slots and nothing else.
func TestStreamIgnoresControlTimeout(t *testing.T) {
	srv := replayServer(t, "stream_reasoning.sse", 20*time.Millisecond, nil)
	c := New(srv.URL, WithTimeout(30*time.Millisecond))
	rec, _, err := c.Stream(context.Background(), StreamRequest{
		Messages: []tape.Message{{Role: "user", Content: "hi"}},
	}, StreamHooks{})
	if err != nil {
		t.Fatalf("Stream died on the control timeout: %v", err)
	}
	// 7 = the fixture's 3 reasoning tokens plus its 4 content ones; both kinds
	// are decode tokens (TTP-20, 2026-09-13). What this test is actually
	// about is that none of them were cut off by the 30 ms control timeout.
	if got, want := len(rec.Tokens), 7; got != want {
		t.Errorf("tokens = %d, want %d", got, want)
	}
}

func TestStreamHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"model not loaded"}}`, http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	rec, _, err := New(srv.URL).Stream(context.Background(), StreamRequest{}, StreamHooks{})
	if err == nil {
		t.Fatal("Stream returned no error for 503")
	}
	if rec != nil {
		t.Errorf("rec = %+v, want nil when the request never became a stream", rec)
	}
	if !strings.Contains(err.Error(), "model not loaded") {
		t.Errorf("err = %v, want the server's message", err)
	}
}

func TestStreamErrorFrameKeepsPartialRecord(t *testing.T) {
	srv := replayServer(t, "stream_error.sse", 0, nil)
	rec, _, err := New(srv.URL).Stream(context.Background(), StreamRequest{}, StreamHooks{})
	if err == nil {
		t.Fatal("Stream returned no error for an error frame")
	}
	if rec == nil {
		t.Fatal("Stream discarded the partial record")
	}
	if got, want := len(rec.Tokens), 2; got != want {
		t.Errorf("tokens = %d, want %d", got, want)
	}
	if !strings.Contains(rec.Error, "context shift is disabled") {
		t.Errorf("rec.Error = %q", rec.Error)
	}
}

func TestStreamContextCancel(t *testing.T) {
	srv := replayServer(t, "stream_basic.sse", 20*time.Millisecond, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	rec, _, err := New(srv.URL).Stream(ctx, StreamRequest{}, StreamHooks{})
	if err == nil {
		t.Fatal("Stream ignored the cancelled context")
	}
	if rec == nil {
		t.Fatal("a cancelled stream discarded its partial record")
	}
	// The cause must survive: reporting only "no finish chunk" would hide
	// that the run was cancelled rather than mis-served.
	if !strings.Contains(rec.Error, "context") {
		t.Errorf("rec.Error = %q, want the read failure that caused it", rec.Error)
	}
}

// TestStreamMidAnswerCloseNamesTheEvent is the TTP-169 gate for a stream cut
// mid-answer (matrix gap 4, 2026-09-21): the read failure used to surface as
// Go's own "server: stream: read: unexpected EOF" — transport jargon where a
// sentence should be. The OOM-killed llama-server mid-generation is the
// classic big-model low-RAM story, and the reader needs the event, the
// likely cause and where the answer is, with the underlying error still
// wrapped so errors.Is keeps working.
//
// FAIL-first (2026-09-21, pre-change source): the sentence assertion failed
// with err = "server: stream: read: unexpected EOF".
func TestStreamMidAnswerCloseNamesTheEvent(t *testing.T) {
	var tokens atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		for i := 0; i < 6; i++ {
			fmt.Fprintf(w, "data: %s\n\n",
				`{"id":"c","choices":[{"index":0,"delta":{"content":"w"}}]}`)
			flusher.Flush()
			tokens.Add(1)
			time.Sleep(5 * time.Millisecond)
		}
		// Cut the connection with no finish chunk and no [DONE]: what a
		// server that dies mid-generation leaves behind.
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()

	rec, _, err := New(srv.URL).Stream(context.Background(), StreamRequest{}, StreamHooks{})
	if err == nil {
		t.Fatal("Stream returned no error for a connection cut mid-answer")
	}
	if rec == nil {
		t.Fatal("Stream discarded the partial record")
	}
	if got := tokens.Load(); got < 2 {
		t.Fatalf("the fake emitted %d tokens; the test needs a stream that was under way", got)
	}
	msg := err.Error()
	for _, want := range []string{
		"the connection closed mid-answer",
		"after " + strconv.Itoa(int(tokens.Load())) + " tokens",
		"crashed or been killed",
		"its log says which",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("err = %q, want it to contain %q", msg, want)
		}
	}
	// The cause survives the translation: errors.Is on the wrapped read
	// failure is what tells a transport drop from anything else.
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("errors.Is(err, io.ErrUnexpectedEOF) = false; the underlying error was lost in the wrap: %v", err)
	}
	if !strings.Contains(rec.Error, "mid-answer") {
		t.Errorf("rec.Error = %q, want the same sentence the error carries", rec.Error)
	}
}

// TestStreamCancelSentenceBlamesTheClientHalf: a cancelled stream is the
// client's act (this run's clock, or the caller giving up), and the sentence
// must not tell the user their server crashed. FAIL-first (2026-09-21,
// pre-change source): the cancelled read surfaced as bare Go jargon
// ("read: context canceled") — same wrap site, no sentence at all.
func TestStreamCancelSentenceBlamesTheClientHalf(t *testing.T) {
	srv := replayServer(t, "stream_basic.sse", 20*time.Millisecond, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _, err := New(srv.URL).Stream(ctx, StreamRequest{}, StreamHooks{})
	if err == nil {
		t.Fatal("Stream ignored the cancelled context")
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("err = %q, want the plain cancellation sentence", err)
	}
	if strings.Contains(err.Error(), "crashed") {
		t.Errorf("err = %q blames the server for a client-side cancellation", err)
	}
	// The cause survives: this fixture ends by deadline, a cancellation by
	// cancel() carries context.Canceled — both are the client's own act.
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Errorf("errors.Is on the context cause = false; the cause was lost: %v", err)
	}
}

// holdingServer answers a chat request by waiting for its client to leave. With
// tokens > 0 it first sends the 200, the event-stream header and that many
// tokens, so the client is inside the body read when the cancel lands; with
// tokens < 0 it sends the headers and no token; with 0 the client is still
// waiting for the server to answer at all.
func holdingServer(t *testing.T, tokens int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The body is read first: the server notices a client that left only
		// once the request is consumed, and a handler that never read it would
		// hold its connection until the 10 s guard below.
		_, _ = io.Copy(io.Discard, r.Body)
		if tokens != 0 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for k := 0; k < tokens; k++ {
				fmt.Fprintf(w, "data: %s\n\n", `{"id":"c","choices":[{"index":0,"delta":{"content":"w"}}]}`)
			}
			w.(http.Flusher).Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Every cancel the client makes reads the same way in the record, wherever in
// the stream it landed (recgap3, 2026-12-06): before the server answered (the
// POST was cut, Go's own "Post ...: context canceled"), after its headers with
// no token yet, and after tokens (the body read was cut). One prefix,
// CancelledPrefix, opens all three, and a failure that is not a cancel does not
// carry it. The recorder decides whether a zero-token stream was the stop's by
// that prefix, so a cancel that took Go's wording instead would read as a
// stream that failed on its own.
//
// FAIL-first: with the POST's cancel left as "server: POST ...: %w" the first
// case has no prefix, and the recorder's TestStoppedRunBeforeAnyTokenHasNoTape
// reads a stop before the first token as every stream failing.
func TestEveryClientCancelCarriesTheCancelledPrefix(t *testing.T) {
	cancelLater := func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, 150*time.Millisecond)
	}
	for _, tc := range []struct {
		name string
		srv  *httptest.Server
		want string // what follows the prefix
	}{
		{"before the server answered", holdingServer(t, 0), " before a token arrived: "},
		{"after the headers, no token", holdingServer(t, -1), " before a token arrived: "},
		{"after tokens", holdingServer(t, 3), " after 3 tokens: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := cancelLater(context.Background())
			defer cancel()
			recs, err := RunConcurrent(ctx, New(tc.srv.URL), []StreamRequest{{}}, nil)
			if err == nil || len(recs) != 1 {
				t.Fatalf("err = %v with %d records; want one cancelled stream", err, len(recs))
			}
			msg := recs[0].Error
			if !IsCancelled(msg) || !strings.HasPrefix(msg, CancelledPrefix+tc.want) {
				t.Errorf("record Error = %q, want it to open %q", msg, CancelledPrefix+tc.want)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("the cause is lost in the wrap: %v", err)
			}
			if strings.Contains(msg, "crashed") {
				t.Errorf("a client-side cancel blames the server: %q", msg)
			}
		})
	}
	for _, msg := range []string{
		"",
		"server: POST /v1/chat/completions: 500 Internal Server Error: no",
		"server: the connection closed mid-answer after 3 tokens — the server may have crashed: unexpected EOF",
		"stream ended without a finish chunk",
		"context canceled",
	} {
		if IsCancelled(msg) {
			t.Errorf("IsCancelled(%q) = true: this is not a cancel the client made", msg)
		}
	}
}

// roundTripFunc is a transport written as a function: the test decides what
// the connection says and when the context ends.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A POST the cancel cut is a cancel whatever the transport called it (recgap4,
// 2026-12-06). Go's transport does not always answer a cancelled context with
// "context canceled": a connection reset, or a close of the socket under the
// request, can win the race, and the POST then failed with words that carried
// neither Canceled nor DeadlineExceeded. It was classed a failure, and a run
// the user had stopped read as a stream that failed on its own. With ctx done
// at that point the Error opens CancelledPrefix and the cause stays readable
// (errors.Is Canceled, and the transport's own error).
//
// The rows that are not cancels are the other half of the rule: the same
// transport error with ctx still live is a failure of the POST, and so is a
// deadline that passed while ctx was live (an http.Client.Timeout), which is
// the transport's and no one's cancel.
//
// FAIL-first: with the POST's test back to a bare errors.Is(err, Canceled or
// DeadlineExceeded) the first row is "server: POST /v1/chat/completions: ...",
// without the prefix.
func TestPostCutByATransportErrorUnderACancelledContextIsACancel(t *testing.T) {
	reset := errors.New("read tcp 127.0.0.1:50000->127.0.0.1:8080: use of closed network connection")
	for _, tc := range []struct {
		name      string
		cancelled bool // ctx is cancelled inside the transport, before it fails
		err       error
		cancel    bool
	}{
		{"closed connection under a cancelled ctx", true, reset, true},
		{"context canceled under a cancelled ctx", true, context.Canceled, true},
		{"closed connection, ctx live", false, reset, false},
		{"deadline in the transport, ctx live", false, context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				if tc.cancelled {
					cancel()
				}
				return nil, tc.err
			})}
			c := New("http://stub.invalid", WithHTTPClient(hc))
			recs, err := RunConcurrent(ctx, c, []StreamRequest{{}}, nil)
			if err == nil || len(recs) != 1 {
				t.Fatalf("err = %v with %d records; want one failed stream", err, len(recs))
			}
			msg := recs[0].Error
			if got := IsCancelled(msg); got != tc.cancel {
				t.Fatalf("IsCancelled(%q) = %v, want %v", msg, got, tc.cancel)
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("the transport's own error is lost in the wrap: %v", err)
			}
			if tc.cancel {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("a cancel whose transport error was not Canceled lost the cause: %v", err)
				}
				if !strings.HasPrefix(msg, CancelledPrefix+" before a token arrived: ") {
					t.Errorf("record Error = %q, want it to open %q", msg, CancelledPrefix+" before a token arrived: ")
				}
			} else if !strings.HasPrefix(msg, "server: POST "+ChatPath+": ") {
				t.Errorf("a failure of the POST's own = %q, want it to open %q", msg, "server: POST "+ChatPath+": ")
			}
		})
	}
}

// A server that refuses the stream is a failure with its status, never a cancel
// (recgap4, 2026-12-06): this is the path `toktape`'s exit 3 relies on (the
// server answered and every stream failed), and the prefix is what the
// recorder reads to tell a stop's cancel from a failure, so a refusal that
// began to carry it would turn a failed run into an interrupted one. The
// refusal is also what a stop that comes a moment later must not turn into a
// cancel: the context is cancelled once the 500 is in hand.
//
// FAIL-first: with the non-2xx return wrapped by CancelledStream the error
// opens CancelledPrefix and both checks fail.
func TestStreamRefusalIsNotACancelAndCarriesItsStatus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "stub: every stream refused", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	rec, _, err := New(srv.URL).Stream(ctx, StreamRequest{}, StreamHooks{})
	cancel() // the stop arrives after the refusal
	if err == nil || rec != nil {
		t.Fatalf("Stream = %v, %v; want a refusal and no record", rec, err)
	}
	if IsCancelled(err.Error()) {
		t.Errorf("IsCancelled(%q) = true: a refusal is not a cancel the client made", err)
	}
	if !strings.Contains(err.Error(), "500 Internal Server Error") || !strings.Contains(err.Error(), "stub: every stream refused") {
		t.Errorf("err = %q, want the status and the server's words", err)
	}
	recs, rerr := RunConcurrent(context.Background(), New(srv.URL), []StreamRequest{{}}, nil)
	if rerr == nil || len(recs) != 1 || IsCancelled(recs[0].Error) || !strings.Contains(recs[0].Error, "500") {
		t.Errorf("RunConcurrent: err %v, records %+v; want one failed stream with the status and no cancel prefix", rerr, recs)
	}
}

// bodyFunc is a response body written as a function: the test decides what the
// read says and when the context ends.
type bodyFunc func(p []byte) (int, error)

func (f bodyFunc) Read(p []byte) (int, error) { return f(p) }
func (f bodyFunc) Close() error               { return nil }

// A read the cancel cut in the middle of the answer is a cancel whatever the
// transport called it, and a read that failed with the clock of something else
// is not (recgap5, 2026-12-06): the mid-body path asks the one rule the POST
// asks, ClientCancelled(ctx, err). It used to ask a bare "is this error
// Canceled or DeadlineExceeded", so the two halves of one stream disagreed in
// both directions: a reset or a closed connection under a cancelled ctx was
// "the server may have crashed" mid-answer (and "cancelled" at the POST), and a
// DeadlineExceeded with ctx still live — an http.Client.Timeout reading the
// body — was a cancel mid-answer and a failure at the POST.
//
// The body gives one token and then fails; the rows say whether ctx is
// cancelled as it does, and with what. The rows that are not cancels keep the
// server-blaming sentence and the cause.
//
// FAIL-first: with midStreamReadError back to errors.Is(err, Canceled) ||
// errors.Is(err, DeadlineExceeded) the first row reads as a failure and the
// third reads as a cancel.
func TestMidBodyReadFailureIsACancelOnlyUnderTheRuleThePOSTUses(t *testing.T) {
	reset := errors.New("read tcp 127.0.0.1:50000->127.0.0.1:8080: use of closed network connection")
	for _, tc := range []struct {
		name      string
		cancelled bool // ctx is cancelled inside the read, before it fails
		err       error
		cancel    bool
	}{
		{"closed connection under a cancelled ctx", true, reset, true},
		{"context canceled under a cancelled ctx", true, context.Canceled, true},
		{"deadline in the body read, ctx live", false, context.DeadlineExceeded, false},
		{"closed connection, ctx live", false, reset, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			chunk := []byte(fmt.Sprintf("data: %s\n\n", `{"id":"c","choices":[{"index":0,"delta":{"content":"w"}}]}`))
			sent := false
			hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: bodyFunc(func(p []byte) (int, error) {
						if !sent {
							sent = true
							return copy(p, chunk), nil
						}
						if tc.cancelled {
							cancel()
						}
						return 0, tc.err
					})}, nil
			})}
			c := New("http://stub.invalid", WithHTTPClient(hc))
			recs, err := RunConcurrent(ctx, c, []StreamRequest{{}}, nil)
			if err == nil || len(recs) != 1 {
				t.Fatalf("err = %v with %d records; want one failed stream", err, len(recs))
			}
			msg := recs[0].Error
			if got := IsCancelled(msg); got != tc.cancel {
				t.Fatalf("IsCancelled(%q) = %v, want %v", msg, got, tc.cancel)
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("the transport's own error is lost in the wrap: %v", err)
			}
			if tc.cancel {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("a cancel whose read error was not Canceled lost the cause: %v", err)
				}
				if want := CancelledPrefix + " after 1 tokens: "; !strings.HasPrefix(msg, want) {
					t.Errorf("record Error = %q, want it to open %q", msg, want)
				}
			} else if want := "server: the connection closed mid-answer after 1 tokens"; !strings.HasPrefix(msg, want) {
				t.Errorf("a failure of the body's own = %q, want it to open %q", msg, want)
			}
		})
	}
}
