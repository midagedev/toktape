//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/card"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/tape"
)

// A recording the caller stops keeps its streams (recsig, 2026-12-06). Before
// it, a SIGTERM in the middle of a stream ended the run as "every stream
// failed": exit 3, no tape, and the hint that the server may have crashed.
// These tests send the process a real signal through runMain, the function
// main is, from a server that has streamed k tokens, so they cover the
// handler, the recorder's mark, the tape, the one line and the exit code
// together.

// stopServer is a llama.cpp-shaped server whose generations stream k paced
// tokens and then hold. Once every stream has delivered its k, it sends this
// process sig, and from then on says nothing: the tokens the tape can hold are
// exactly k per stream whatever the scheduling. A stream still open after the
// signal waits for its client to go away (gone counts those); one that is not
// cancelled within 5 s is finished with a stop word, so a run with a missing
// handler shows as a run that went on and not as a hang.
//
// With sig 0 it sends nothing and only closes delivered, for a test whose
// client is another process and stops for its own reason (recgap, 2026-12-06:
// the binary-level broken pipe test).
type stopServer struct {
	*httptest.Server
	asked     atomic.Int32  // generation requests that arrived
	gone      atomic.Int32  // of them, how many saw their client leave
	over      atomic.Int32  // of them, how many the server has finished with
	delivered chan struct{} // closed once every stream has sent its k tokens
}

func llamaRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "llama.cpp")
		_, _ = w.Write([]byte(cliProps))
	})
	mux.HandleFunc("/slots", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":0,"is_processing":true,"n_ctx":32768,"n_past":12}]`))
	})
	mux.HandleFunc("/apply-template", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"prompt": "<|user|>hi<|assistant|>"})
	})
}

// tokenChunk is one SSE content chunk with the server's own timings, as a
// llama-server sends under timings_per_token.
func tokenChunk(text string, n int, ms float64) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": text}}},
		"timings": map[string]any{
			"prompt_n": 12, "prompt_ms": 40.0, "prompt_per_second": 300.0,
			"predicted_n": n, "predicted_ms": ms, "predicted_per_second": float64(n) / (ms / 1000),
		},
	})
	return fmt.Sprintf("data: %s\n\n", b)
}

const stopWord = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

func newStopServer(t *testing.T, k int, sig syscall.Signal, streams int) *stopServer {
	t.Helper()
	return newStopServerFinishing(t, k, sig, streams, 5*time.Second)
}

// newStopServerFinishing is newStopServer for a test that wants the run to end
// on its own: a stream nobody cancelled is finished with a stop word after
// finish (recgap2, 2026-12-06: the stdout-only broken pipe test needs a whole
// run, and 5 s per case is long).
func newStopServerFinishing(t *testing.T, k int, sig syscall.Signal, streams int, finish time.Duration) *stopServer {
	t.Helper()
	s := &stopServer{delivered: make(chan struct{})}
	var once sync.Once
	var delivered atomic.Int32
	mux := http.NewServeMux()
	llamaRoutes(mux)
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // a Go server sees a gone client only after the body is read
		s.asked.Add(1)
		defer s.over.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for j := 0; j < k; j++ {
			if _, err := fmt.Fprint(w, tokenChunk(fmt.Sprintf(" t%d", j), j+1, float64(j+1)*15)); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(15 * time.Millisecond)
		}
		// Every stream has sent its tokens; the client gets a beat to read
		// them off the socket, and then the signal, once.
		if int(delivered.Add(1)) == streams {
			time.Sleep(100 * time.Millisecond)
			once.Do(func() {
				close(s.delivered)
				if sig == 0 {
					return
				}
				if err := syscall.Kill(os.Getpid(), sig); err != nil {
					t.Error(err)
				}
			})
		}
		select {
		case <-r.Context().Done():
			s.gone.Add(1)
		case <-time.After(finish):
			_, _ = fmt.Fprint(w, stopWord)
		}
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Server.Close)
	return s
}

// Left is how many requests saw their client leave. It waits until the server
// has finished with every request it was asked, then counts: a run that stopped
// returns before the server notices the closed connection, and reading the
// count at once was red on CI now and then (2026-12-06 to 12-29; evalsig's
// Cancelled waits for the same reason). A client that stays is still counted
// as staying: its handler ends by the finish timer and adds nothing.
func (s *stopServer) Left(t *testing.T) int32 {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); s.over.Load() < s.asked.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the server finished with %d of %d requests", s.over.Load(), s.asked.Load())
		}
	}
	return s.gone.Load()
}

// stopLine is the one stderr line a stopped recording ends with.
func stopLine(stderr string) []string {
	var lines []string
	for _, l := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(l, "toktape: interrupted") {
			lines = append(lines, l)
		}
	}
	return lines
}

func TestRecordSignalKeepsTheStreams(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sig     syscall.Signal
		reason  string
		streams int
		detail  string
	}{
		{"SIGTERM", syscall.SIGTERM, "interrupted by SIGTERM", 1, "after 8 tokens on 1 stream"},
		{"SIGINT", syscall.SIGINT, "interrupted by SIGINT", 1, "after 8 tokens on 1 stream"},
		{"SIGHUP", syscall.SIGHUP, "interrupted by SIGHUP", 1, "after 8 tokens on 1 stream"},
		{"two streams", syscall.SIGTERM, "interrupted by SIGTERM", 2, "after 16 tokens on 2 streams"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hermetic(t)
			survivingSignals(t)
			srv := newStopServer(t, 8, tc.sig, tc.streams)
			out := t.TempDir()

			var stdout, stderr bytes.Buffer
			code := runMain(&stdout, &stderr, []string{"--url", srv.URL, "--out", out, "--sessions", fmt.Sprint(tc.streams)})

			if code != 6 { // the number is the contract (wantExitCodes), not the constant
				t.Fatalf("exit %d, want 6 (interrupted)\nstderr:\n%s", code, stderr.String())
			}
			tp, path := firstTape(t, out)
			if len(tp.Requests) != tc.streams {
				t.Fatalf("the tape holds %d streams, want %d", len(tp.Requests), tc.streams)
			}
			for i, r := range tp.Requests {
				if len(r.Tokens) != 8 || !r.Prompt.Cut || r.Error != "" || r.Prompt.FinishReason != "" {
					t.Errorf("stream %d: %d tokens, cut %v, error %q, finish %q; want the 8 that arrived, marked cut, no error, no finish word",
						i, len(r.Tokens), r.Prompt.Cut, r.Error, r.Prompt.FinishReason)
				}
			}
			if tp.Summary.Aggregate.StreamsFailed != 0 {
				t.Errorf("%d streams counted failed, want 0", tp.Summary.Aggregate.StreamsFailed)
			}
			// the marker, in the file itself: a reader of the tape alone sees a partial run
			marker := "stopped " + tc.detail + ": " + tc.reason
			if !hasWarning(tp, marker) {
				t.Errorf("the tape's warnings %q lack %q", tp.Summary.Warnings, marker)
			}
			// the card is printed as for any run, and its caveat line names the
			// stop by its code, run_interrupted (recgap, 2026-12-06; it used to
			// fold into "recorded ×N"); -o json carries the warnings whole
			// (TestRecordSignalUnderJSONPrintsOneObject)
			if !strings.Contains(stdout.String(), tp.Summary.ID[:15]) {
				t.Errorf("no card on stdout:\n%s", stdout.String())
			}
			if !strings.Contains(stdout.String(), card.CodeRunInterrupted) || !card.Interrupted(&tp.Summary) {
				t.Errorf("the card does not carry %s for a stopped run:\n%s", card.CodeRunInterrupted, stdout.String())
			}
			// the one line: signal, tokens, file
			want := "toktape: " + tc.reason + " " + tc.detail + "; partial tape "
			if lines := stopLine(stderr.String()); len(lines) != 1 || !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], filepath.Base(path)) {
				t.Errorf("the stop line(s) %q, want one starting %q and ending in the tape's name", lines, want)
			}
			// a stopped run is not blamed on the server and offers no share block,
			// and the stop is said once: the marker rides in the tape, not as a
			// live "!" line above the one the exit prints
			for _, bad := range []string{"may have crashed", "all streams failed", "✓ Card", "→ Markdown", "! stopped"} {
				if strings.Contains(stderr.String(), bad) {
					t.Errorf("stderr says %q for a run the caller stopped:\n%s", bad, stderr.String())
				}
			}
			if images, _ := filepath.Glob(filepath.Join(out, "*.card.png")); len(images) != 0 {
				t.Errorf("a partial run made an image card to post: %v", images)
			}
			if got := srv.Left(t); int(got) != tc.streams {
				t.Errorf("%d of %d requests saw their client leave", got, tc.streams)
			}
		})
	}
}

// TestRecordSignalUnderJSONPrintsOneObject: stdout carries exactly one JSON
// object whether the run succeeded or failed (agents.md), so a stopped run's
// one object is its summary, with the marker in its warnings, and the line
// that names the signal goes to stderr only.
func TestRecordSignalUnderJSONPrintsOneObject(t *testing.T) {
	hermetic(t)
	survivingSignals(t)
	srv := newStopServer(t, 8, syscall.SIGTERM, 1)

	var stdout, stderr bytes.Buffer
	code := runMain(&stdout, &stderr, []string{"--url", srv.URL, "--out", t.TempDir(), "-o", "json", "--quiet"})
	if code != 6 {
		t.Fatalf("exit %d, want 6\nstderr:\n%s", code, stderr.String())
	}
	dec := json.NewDecoder(&stdout)
	var got struct {
		ID       string   `json:"id"`
		Warnings []string `json:"warnings"`
		Error    any      `json:"error"`
	}
	if err := dec.Decode(&got); err != nil {
		t.Fatalf("stdout is not a JSON object: %v", err)
	}
	if dec.More() {
		t.Errorf("stdout holds more than one JSON object")
	}
	if got.ID == "" || got.Error != nil {
		t.Errorf("the object is not the run summary: %+v", got)
	}
	found := false
	for _, w := range got.Warnings {
		found = found || w == "stopped after 8 tokens on 1 stream: interrupted by SIGTERM"
	}
	if !found {
		t.Errorf("warnings %q lack the marker", got.Warnings)
	}
	if lines := stopLine(stderr.String()); len(lines) != 1 {
		t.Errorf("stderr stop lines %q, want one", lines)
	}
}

// A stop before any token has nothing to keep: no tape, and the words say the
// run was stopped, not that the server failed.
func TestRecordSignalBeforeAnyTokenWritesNoTape(t *testing.T) {
	for _, jsonOut := range []bool{false, true} {
		name := "text"
		if jsonOut {
			name = "json"
		}
		t.Run(name, func(t *testing.T) {
			hermetic(t)
			survivingSignals(t)
			srv := newStopServer(t, 0, syscall.SIGTERM, 1)
			out := t.TempDir()
			args := []string{"--url", srv.URL, "--out", out}
			if jsonOut {
				args = append(args, "-o", "json")
			}

			var stdout, stderr bytes.Buffer
			code := runMain(&stdout, &stderr, args)

			if code != 6 {
				t.Fatalf("exit %d, want 6\nstderr:\n%s", code, stderr.String())
			}
			if paths, _ := filepath.Glob(filepath.Join(out, "*"+tape.Ext)); len(paths) != 0 {
				t.Errorf("a run with no token wrote %v", paths)
			}
			want := "toktape: interrupted by SIGTERM before a stream answered; no tape written"
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr lacks %q:\n%s", want, stderr.String())
			}
			for _, bad := range []string{"may have crashed", "all streams failed"} {
				if strings.Contains(stderr.String(), bad) {
					t.Errorf("stderr says %q for a run the caller stopped:\n%s", bad, stderr.String())
				}
			}
			if jsonOut {
				var got struct {
					Error struct {
						Code string `json:"code"`
						Exit int    `json:"exit"`
					} `json:"error"`
				}
				if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || got.Error.Code != "interrupted" || got.Error.Exit != 6 {
					t.Errorf("stdout %q: want one error object, code interrupted, exit 6 (%v)", stdout.String(), err)
				}
			}
		})
	}
}

// A signal while the run still waits for the server (--wait, the attach, the
// probes) is the signal's doing: the step it cut short fails with
// "unreachable", whose hint sends the reader to the server.
func TestRecordSignalWhileWaitingIsNotUnreachable(t *testing.T) {
	hermetic(t)
	survivingSignals(t)
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) == 1 {
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"Loading model","type":"unavailable_error","code":503}}`))
	}))
	t.Cleanup(srv.Close)

	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runMain(&stdout, &stderr, []string{"--url", srv.URL, "--wait", "30s", "--out", t.TempDir()})
	}()
	select {
	case code := <-done:
		if code != 6 {
			t.Errorf("exit %d, want 6\nstderr:\n%s", code, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the signal did not end the wait")
	}
	if want := "toktape: interrupted by SIGTERM before a stream answered; no tape written"; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr lacks %q:\n%s", want, stderr.String())
	}
	if strings.Contains(stderr.String(), "--wait 30m") || strings.Contains(stderr.String(), "check the host") {
		t.Errorf("a signal got the server's hint:\n%s", stderr.String())
	}
}

// A recording of several rounds (--prompts) stopped in round 2 keeps round 1
// whole and the tokens round 2 had, and says where it stopped.
func TestRecordSignalInARoundKeepsTheRoundsSoFar(t *testing.T) {
	hermetic(t)
	survivingSignals(t)
	// Round 1 is a request that finishes on its own; the second one streams
	// its tokens and then the server signals.
	var rounds atomic.Int32
	var once sync.Once
	mux := http.NewServeMux()
	llamaRoutes(mux)
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		round := rounds.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for j := 0; j < 6; j++ {
			_, _ = fmt.Fprint(w, tokenChunk(fmt.Sprintf(" r%dt%d", round, j), j+1, float64(j+1)*15))
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(15 * time.Millisecond)
		}
		if round == 1 {
			_, _ = fmt.Fprint(w, stopWord)
			return
		}
		time.Sleep(100 * time.Millisecond)
		once.Do(func() { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) })
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			_, _ = fmt.Fprint(w, stopWord)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	promptsFile := filepath.Join(t.TempDir(), "p.jsonl")
	if err := os.WriteFile(promptsFile, []byte(`{"name":"a","prompt":"one"}`+"\n"+`{"name":"b","prompt":"two"}`+"\n"+`{"name":"c","prompt":"three"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()

	var stdout, stderr bytes.Buffer
	code := runMain(&stdout, &stderr, []string{"--url", srv.URL, "--out", out, "--prompts", promptsFile})

	if code != 6 {
		t.Fatalf("exit %d, want 6\nstderr:\n%s", code, stderr.String())
	}
	tp, _ := firstTape(t, out)
	if len(tp.Requests) != 2 {
		t.Fatalf("the tape holds %d streams, want the 2 of the rounds that ran", len(tp.Requests))
	}
	if first := tp.Requests[0]; len(first.Tokens) != 6 || first.Prompt.Cut || first.Prompt.FinishReason != "stop" {
		t.Errorf("round 1: %d tokens, cut %v, finish %q; want 6, whole, stop", len(first.Tokens), first.Prompt.Cut, first.Prompt.FinishReason)
	}
	if second := tp.Requests[1]; len(second.Tokens) != 6 || !second.Prompt.Cut || second.Error != "" {
		t.Errorf("round 2: %d tokens, cut %v, error %q; want the 6 that arrived, cut, no error", len(second.Tokens), second.Prompt.Cut, second.Error)
	}
	marker := "stopped after 12 tokens on 2 streams in round 2 of 3: interrupted by SIGTERM"
	if !hasWarning(tp, marker) {
		t.Errorf("warnings %q lack %q", tp.Summary.Warnings, marker)
	}
	if !card.Interrupted(&tp.Summary) {
		t.Errorf("the card does not read the rounds marker %q as a stop", marker)
	}
	if rounds.Load() != 2 {
		t.Errorf("%d generation requests reached the server, want 2 (round 3 is never sent)", rounds.Load())
	}
}

// The live screen restores the terminal first, then the run's result lands
// behind it as for any run, and the exit is 6. The screen is bubbletea's, fed
// from a pipe, and the signal is real: the screen takes no signal of its own
// (tea.WithoutSignalHandler, internal/tui/run.go), so the run's context ends
// from interrupt.Watch's handler alone and the screen closes on that. Both
// signals must end in the same place.
func TestRecordTUISignalRestoresTheScreenThenKeepsTheStreams(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(interrupt.Name(sig), func(t *testing.T) {
			hermetic(t)
			survivingSignals(t)
			srv := newStopServer(t, 8, sig, 1)
			out := t.TempDir()

			keys, typist := io.Pipe()
			prev := tuiInput
			tuiInput = keys
			t.Cleanup(func() { tuiInput = prev; _ = typist.Close() })

			var stdout, stderr syncBuffer
			ctx, stop := interrupt.Watch(context.Background(), &stderr, interrupt.Options{})
			defer stop()
			opts := pinCollectors(recorder.Options{BaseURL: srv.URL, Version: version})
			done := make(chan int, 1)
			go func() {
				done <- recordTUI(ctx, &cli{stdout: &stdout, stderr: &stderr}, opts, recordConfig{outDir: out, card: true})
			}()
			select {
			case code := <-done:
				if code != 6 {
					t.Fatalf("exit %d, want 6\nstderr:\n%s", code, stderr.String())
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the screen did not close on the signal")
			}

			tp, path := firstTape(t, out)
			if len(tp.Requests) != 1 || len(tp.Requests[0].Tokens) != 8 || !tp.Requests[0].Prompt.Cut {
				t.Fatalf("the tape holds %d streams; want 1 with the 8 tokens, cut", len(tp.Requests))
			}
			marker := "stopped after 8 tokens on 1 stream: interrupted by " + interrupt.Name(sig)
			if !hasWarning(tp, marker) {
				t.Errorf("warnings %q lack %q", tp.Summary.Warnings, marker)
			}
			// The screen's own teardown ran: the alternate screen was left
			// before the card was written behind it.
			screen := stdout.String()
			leave := strings.LastIndex(screen, "\x1b[?1049l")
			if leave < 0 {
				t.Fatalf("the alternate screen was never left; stdout holds %d bytes", len(screen))
			}
			if !strings.Contains(screen[leave:], "┌") || !strings.Contains(screen[leave:], tp.Summary.ID[:15]) {
				t.Errorf("no card after the screen was restored (at %d):\n%q", leave, screen[leave:])
			}
			if lines := stopLine(stderr.String()); len(lines) != 1 || !strings.HasSuffix(lines[0], filepath.Base(path)) {
				t.Errorf("stop lines %q, want one ending in the tape's name\nstderr:\n%s", lines, stderr.String())
			}
			if strings.Contains(stderr.String(), "tui:") {
				t.Errorf("the screen's own teardown was reported as an error:\n%s", stderr.String())
			}
		})
	}
}

// terminalStandIn is a stdout the program reads as a terminal: the slave of a
// real pty, which both isTTY (a character device) and isTerminalFile (isatty)
// say yes to (recgap6, 2026-12-06). It was /dev/null, which only the first
// does, until the screens asked the second. A real pty and not an injected
// predicate, so that the test asks the same operating-system question the
// program does and nothing in the program is there for the test. Nothing reads
// or writes it: the decisions only ask what it is. A platform without ptys
// skips the test.
func terminalStandIn(t *testing.T) *os.File {
	t.Helper()
	_, slave := openPTY(t)
	if !isTerminalFile(slave) {
		t.Skip("this platform's pty slave is not a terminal")
	}
	return slave
}

// nullStandIn is a stdout that is a character device and no terminal: /dev/null,
// where a screen would be drawn for no one.
func nullStandIn(t *testing.T) *os.File {
	t.Helper()
	f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if !isTTY(f) || isTerminalFile(f) {
		t.Skip("this platform's null device is not a character device that is no terminal")
	}
	return f
}

func pipeStandIn(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	return w
}

// SIGHUP and a broken pipe are a stop (sessionStops decides both) for the
// verbs that keep their work, and for those alone: a recording or an eval, and
// chat, whose session is saved with the turn in flight cut (recgap4,
// 2026-12-06). A recording is one whatever mode it runs in (recgap5,
// 2026-12-06): plain, on the live screen, or --tui that fell back to progress
// lines because stdout is a pipe (recgap, 2026-12-06). The rows that were
// false changed with it: the live screen's streams are the tape a dropped ssh
// used to kill with the process, and the screen's restore on the terminal that
// went away is a write that fails and is ignored (sessionStops). What a mode
// still decides is the second signal (secondSignalExits). Only play, a screen
// with nothing to keep, and the verbs that write one result stay out.
func TestSessionStopsOnlyTheVerbsThatKeepTheirWork(t *testing.T) {
	for _, tc := range []struct {
		verb  string
		stops bool
	}{
		{"record", true}, // plain, --tui on a terminal (was false), --tui on a pipe
		{"eval", true},
		// chat joined the stops in recgap4: a hangup used to kill the screen
		// with the conversation unsaved
		{"chat", true},
		{"play", false},
		{"render", false},
		{"decide", false},
		{"check", false},
		{"ls", false},
	} {
		if got := sessionStops(tc.verb); got != tc.stops {
			t.Errorf("sessionStops(%q) = %v, want %v", tc.verb, got, tc.stops)
		}
	}
}

// SIGHUP stops an eval run the way SIGTERM does (the twin of
// TestEvalSignalKeepsTheFinishedItems).
func TestEvalHangupKeepsTheFinishedItems(t *testing.T) {
	hermetic(t)
	survivingSignals(t)
	const k = 3
	srv, asked, held := signalServerWith(t, k, syscall.SIGHUP)
	out := t.TempDir()

	var stdout, stderr bytes.Buffer
	code := runMain(&stdout, &stderr, []string{"eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", evalData12(t), "--out", out})

	if code != 6 {
		t.Fatalf("exit %d, want 6 (interrupted)\nstderr:\n%s", code, stderr.String())
	}
	tp, _ := firstTape(t, out)
	if len(tp.Evals) != k {
		t.Fatalf("the tape holds %d items, want exactly the %d finished", len(tp.Evals), k)
	}
	if marker := "stopped after 3 of 12 items: interrupted by SIGHUP"; !hasWarning(tp, marker) {
		t.Errorf("the tape's warnings %q lack %q", tp.Summary.Warnings, marker)
	}
	if !card.Interrupted(&tp.Summary) {
		t.Errorf("the card does not read the eval marker %q as a stop", tp.Summary.Warnings)
	}
	if got := asked.Load(); got != k+1 {
		t.Errorf("%d chat requests reached the server, want %d", got, k+1)
	}
	if !held.Cancelled(t) {
		t.Error("the request in flight was not cancelled")
	}
}
