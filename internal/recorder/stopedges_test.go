package recorder_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/tape"
)

// Edges of a stop (recgap, 2026-12-06, the review of cfc6e8b): a stream that
// had the server's finish word when the stop or the clock reached it, and a
// stream that died on its own before a later stop. Both run through the real
// client and the real recorder against a server that scripts what each request
// gets.

// scripted serves the routes a run touches and gives the generation requests
// to gen, numbered from 1 in arrival order.
func scripted(t *testing.T, gen func(w http.ResponseWriter, r *http.Request, n int)) *paced {
	t.Helper()
	var asked atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "llama.cpp")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(propsJSON))
	})
	mux.HandleFunc("/slots", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":0,"is_processing":true,"n_ctx":32768,"n_past":12}]`))
	})
	mux.HandleFunc("/apply-template", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"prompt": "<|user|>hi<|assistant|>"})
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		gen(w, r, int(asked.Add(1)))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &paced{Server: srv}
}

// sendToken writes token k with the server's own timings, as a llama-server
// does under timings_per_token, and flushes it. A non-empty finish rides in the
// same chunk, which the client reads as the token and then the finish word:
// the finish word is known by the time the token's event reaches the caller.
func sendToken(w http.ResponseWriter, k int, finish string) {
	choice := map[string]any{"index": 0, "delta": map[string]any{"content": fmt.Sprintf(" t%d", k)}}
	if finish != "" {
		choice["finish_reason"] = finish
	}
	b, _ := json.Marshal(map[string]any{
		"choices": []any{choice},
		"timings": map[string]any{
			"prompt_n": 12, "prompt_ms": 40.0, "prompt_per_second": 300.0,
			"predicted_n": k + 1, "predicted_ms": float64(k+1) * 10, "predicted_per_second": 100.0,
		},
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

const finishChunk = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"

// finishThenHold sends n tokens with the finish word on the last chunk (inline)
// or on a chunk of its own after them, then holds without "[DONE]" until its
// client goes away (gone counts that); one that is not cancelled within 10 s is
// finished, so a missing cancel shows as a failed assertion and not a hang.
type finishThenHold struct {
	inline bool
	gone   atomic.Int32
}

func (f *finishThenHold) handle(n int) func(http.ResponseWriter, *http.Request, int) {
	return func(w http.ResponseWriter, r *http.Request, _ int) {
		for k := 0; k < n; k++ {
			finish := ""
			if f.inline && k == n-1 {
				finish = "stop"
			}
			sendToken(w, k, finish)
		}
		if !f.inline {
			_, _ = fmt.Fprint(w, finishChunk)
			w.(http.Flusher).Flush()
		}
		select {
		case <-r.Context().Done():
			f.gone.Add(1)
		case <-time.After(10 * time.Second):
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}
}

// goneWithin waits up to 2 s for want requests to have seen their client leave:
// the handler learns of the disconnect after Record has returned, so reading
// the count at once races it.
func (f *finishThenHold) goneWithin(want int32) int32 {
	deadline := time.Now().Add(2 * time.Second)
	for f.gone.Load() < want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	return f.gone.Load()
}

// A signal between a stream's finish chunk and its "[DONE]" costs the stream
// its closing usage and timings, not its answer. Before, the cancel was the
// stream's Error, markStopped skipped it for having a finish word, the one
// stream counted failed, and the run said "before a stream answered; no tape
// written": the finished answer was lost.
//
// FAIL-first: with keepFinished out of markStopped the run ends as a stop with
// no tape.
func TestStopBetweenTheFinishWordAndDoneKeepsTheAnswer(t *testing.T) {
	// the finish word rides with the 3rd token, so the caller's event for that
	// token is the moment the client has the word and not yet "[DONE]"
	hold := &finishThenHold{inline: true}
	srv := scripted(t, hold.handle(3))
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	opts := stoppedOptions(t, srv)
	opts.Progress = func(ev recorder.Event) {
		if ev.Kind == recorder.EventToken && ev.Token.Index == 2 {
			cancel(&interrupt.Signal{Sig: syscall.SIGTERM})
		}
	}

	tp, err := recorder.Record(ctx, opts)

	if tp == nil {
		t.Fatalf("no tape: a finished answer was lost to a signal that came before \"[DONE]\" (err %v)", err)
	}
	var stop *recorder.Interrupted
	if err != nil && !errors.As(err, &stop) {
		t.Fatalf("err = %v", err)
	}
	if len(tp.Requests) != 1 {
		t.Fatalf("the tape holds %d streams, want 1", len(tp.Requests))
	}
	if r := tp.Requests[0]; len(r.Tokens) != 3 || r.Prompt.FinishReason != "stop" || r.Prompt.Cut || r.Error != "" {
		t.Errorf("stream: %d tokens, finish %q, cut %v, error %q; want the 3 tokens, the server's word, whole, no error",
			len(r.Tokens), r.Prompt.FinishReason, r.Prompt.Cut, r.Error)
	}
	if tp.Summary.Aggregate.StreamsFailed != 0 {
		t.Errorf("%d streams counted failed, want 0", tp.Summary.Aggregate.StreamsFailed)
	}
	if got := hold.goneWithin(1); got != 1 {
		t.Errorf("%d requests saw their client leave, want 1: the cancel never reached the stream, so this run did not test the window", got)
	}
}

// The clock's cut has the same hole: the finish chunk arrived, the budget ran
// out before "[DONE]", and the stream stayed a failed one with the cut the
// clock made not counted. FAIL-first: with keepFinished out of markCut the
// single stream is every stream failed.
func TestClockCutBetweenTheFinishWordAndDoneKeepsTheAnswer(t *testing.T) {
	hold := &finishThenHold{}
	// past the clock's floor, so the budget alone decides the cut
	srv := scripted(t, hold.handle(tape.MinCutTokens+6))
	opts := clockOptions(t, srv)
	opts.For = 800 * time.Millisecond

	tp, err := recorder.Record(context.Background(), opts)

	if err != nil || tp == nil {
		t.Fatalf("tape %v, err %v: a stream with the server's word was counted failed by the clock's cut", tp != nil, err)
	}
	if len(tp.Requests) != 1 {
		t.Fatalf("the tape holds %d streams, want 1", len(tp.Requests))
	}
	if r := tp.Requests[0]; len(r.Tokens) != tape.MinCutTokens+6 || r.Prompt.FinishReason != "stop" || r.Prompt.Cut || r.Error != "" {
		t.Errorf("stream: %d tokens, finish %q, cut %v, error %q; want every token, the server's word, whole, no error",
			len(r.Tokens), r.Prompt.FinishReason, r.Prompt.Cut, r.Error)
	}
	if tp.Summary.Limit.CutAt != 0 {
		t.Errorf("the clock's cut time is %s: it cut no stream, the server had finished it", tp.Summary.Limit.CutAt)
	}
	if got := hold.goneWithin(1); got != 1 {
		t.Errorf("%d requests saw their client leave, want 1: the clock never cancelled the stream", got)
	}
}

// A stream that died on its own stays failed when a later signal stops the
// run: the stop is the stop of the streams it ended. One stream drops its
// connection after 3 tokens, the other is stopped at its 8th; the tape says
// "8 tokens on 1 of 2 streams", the dead one keeps its Error and is not marked
// cut.
//
// FAIL-first: with `st.stopped[i] = st.caller != nil` in state.hooks's OnEnd, the
// dead stream reads as stopped, is marked cut with its 3 tokens, and the
// marker says "11 tokens on 2 streams".
func TestAStreamThatDiedOnItsOwnStaysFailedWhenALaterSignalStopsTheRun(t *testing.T) {
	srv := scripted(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n == 1 {
			for k := 0; k < 3; k++ {
				sendToken(w, k, "")
			}
			// the server dies: the connection closes in the middle of the answer
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		for k := 0; k < 8; k++ {
			sendToken(w, k, "")
			time.Sleep(20 * time.Millisecond)
		}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	opts := stoppedOptions(t, srv)
	opts.Concurrency = 2
	var mu sync.Mutex
	seen := map[int]int{}
	opts.Progress = func(ev recorder.Event) {
		if ev.Kind != recorder.EventToken {
			return
		}
		mu.Lock()
		seen[ev.Stream]++
		reached := seen[ev.Stream] == 8
		mu.Unlock()
		if reached {
			cancel(&interrupt.Signal{Sig: syscall.SIGTERM})
		}
	}

	tp, err := recorder.Record(ctx, opts)

	var stop *recorder.Interrupted
	if !errors.As(err, &stop) || tp == nil {
		t.Fatalf("tape %v, err %v; want a tape and *Interrupted", tp != nil, err)
	}
	if want := "stopped after 8 tokens on 1 of 2 streams: interrupted by SIGTERM"; !carriesWarning(tp, want) {
		t.Errorf("warnings %q lack %q", tp.Summary.Warnings, want)
	}
	if len(tp.Requests) != 2 {
		t.Fatalf("the tape holds %d streams, want 2", len(tp.Requests))
	}
	var dead, live *tape.RequestRecord
	for i := range tp.Requests {
		if len(tp.Requests[i].Tokens) == 3 {
			dead = &tp.Requests[i]
		} else {
			live = &tp.Requests[i]
		}
	}
	if dead == nil || live == nil {
		t.Fatalf("token counts %d and %d, want a stream of 3 and a stream of 8", len(tp.Requests[0].Tokens), len(tp.Requests[1].Tokens))
	}
	if dead.Error == "" || dead.Prompt.Cut {
		t.Errorf("the stream that died on its own: error %q, cut %v; want it failed, not cut", dead.Error, dead.Prompt.Cut)
	}
	if len(live.Tokens) != 8 || !live.Prompt.Cut || live.Error != "" {
		t.Errorf("the stopped stream: %d tokens, cut %v, error %q; want 8, cut, no error", len(live.Tokens), live.Prompt.Cut, live.Error)
	}
	if tp.Summary.Aggregate.StreamsFailed != 1 {
		t.Errorf("%d streams counted failed, want the 1 that died", tp.Summary.Aggregate.StreamsFailed)
	}
}
