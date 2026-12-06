//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// The agent suite's per-turn cap follows the same auto cap as the other
// suites (2026-12-07): the server's context less the first prompt, the room
// the conversation grows into, and the template's margin, at most 65,536.
// Before, every turn carried a fixed 16,384 whatever the server held.

type capServer struct {
	srv  *httptest.Server
	mu   sync.Mutex
	caps []float64
}

// newCapServer is a server reporting n_ctx in /props, counting every prompt as
// tokens when tokens > 0 (no /tokenize route otherwise), and answering each
// turn with a final reply.
func newCapServer(t *testing.T, props string, tokens int) *capServer {
	t.Helper()
	s := &capServer{}
	mux := http.NewServeMux()
	if props != "" {
		mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(props)) })
	}
	if tokens > 0 {
		mux.HandleFunc("/tokenize", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"tokens": make([]int, tokens)})
		})
	}
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.caps = append(s.caps, body["max_tokens"].(float64))
		s.mu.Unlock()
		reply(w)
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

// runChild runs the command as a child process against the server with extra
// flags, one task, and returns its stdout, stderr, the exit error and the tape.
func (s *capServer) runChild(t *testing.T, extra ...string) (stdout, stderr string, exit error, tp *tape.Tape) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a"+tape.Ext)
	args := append([]string{"--base-url", s.srv.URL, "--model", "m", "--out", path, "--tasks", "tool-io-1", "--work-root", t.TempDir()}, extra...)
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "AGENTSMOKE_AS_MAIN=1")
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill := time.AfterFunc(60*time.Second, func() { _ = cmd.Process.Kill() })
	exit = cmd.Wait()
	kill.Stop()
	if exit == nil {
		var err error
		if tp, err = tape.Read(path); err != nil {
			t.Fatalf("no tape: %v\nstderr:\n%s", err, e.String())
		}
	}
	return o.String(), e.String(), exit, tp
}

// FAIL-first: the default was a fixed 16,384, so a server with a large context
// got a quarter of the ceiling.
func TestTheAgentCapIsTheCeilingWhenTheContextIsLarge(t *testing.T) {
	s := newCapServer(t, `{"default_generation_settings":{"n_ctx":262144}}`, 0)
	stdout, stderr, exit, tp := s.runChild(t)
	if exit != nil {
		t.Fatalf("exit %v\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
	}
	if len(s.caps) == 0 || s.caps[0] != 65536 {
		t.Fatalf("a turn carried max_tokens %v, want the ceiling 65536", s.caps)
	}
	if tp.Summary.Eval.MaxTokens != 65536 {
		t.Errorf("the tape records cap %d, want 65536", tp.Summary.Eval.MaxTokens)
	}
	if !strings.Contains(stdout, "max_tokens auto: 65536") {
		t.Errorf("the run does not say how it chose the cap:\n%s", stdout)
	}
}

// A server with a smaller context lowers the cap by the first prompt (counted
// by /tokenize), the conversation's growth and the template's margin, and the
// tape says it did. Every turn of the run carries the one cap.
func TestTheAgentCapFitsTheContext(t *testing.T) {
	s := newCapServer(t, `{"default_generation_settings":{"n_ctx":49152}}`, 1000)
	stdout, stderr, exit, tp := s.runChild(t)
	if exit != nil {
		t.Fatalf("exit %v\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
	}
	want := 49152 - 1000 - 20480 - 192
	for _, c := range s.caps {
		if c != float64(want) {
			t.Errorf("a turn carried max_tokens %v, want %d", c, want)
		}
	}
	if tp.Summary.Eval.MaxTokens != want {
		t.Errorf("the tape records cap %d, want %d", tp.Summary.Eval.MaxTokens, want)
	}
	if w := strings.Join(tp.Summary.Warnings, "\n"); !strings.Contains(w, "max_tokens auto set 27480, below the 65536 ceiling") {
		t.Errorf("the lowered cap is not in the tape's warnings: %q", tp.Summary.Warnings)
	}
}

// A server that reports no context gets the ceiling, and the tape says so.
func TestTheAgentCapIsTheCeilingWhenTheServerReportsNoContext(t *testing.T) {
	s := newCapServer(t, "", 0)
	stdout, stderr, exit, tp := s.runChild(t)
	if exit != nil {
		t.Fatalf("exit %v\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
	}
	if len(s.caps) == 0 || s.caps[0] != 65536 {
		t.Fatalf("a turn carried max_tokens %v, want 65536", s.caps)
	}
	if w := strings.Join(tp.Summary.Warnings, "\n"); !strings.Contains(w, "the server reported no context") {
		t.Errorf("warnings %q", tp.Summary.Warnings)
	}
}

// A context with no room is refused by name before any episode, and an
// explicit --max-tokens is used as given, whatever the server holds.
func TestTheAgentCapRefusesAContextWithNoRoomAndAnExplicitCapWins(t *testing.T) {
	s := newCapServer(t, `{"default_generation_settings":{"n_ctx":16384}}`, 1000)
	_, stderr, exit, _ := s.runChild(t)
	if exit == nil || !strings.Contains(stderr, "the server's context is 16384 tokens") || !strings.Contains(stderr, "growth") {
		t.Errorf("exit %v, stderr:\n%s", exit, stderr)
	}
	if len(s.caps) != 0 {
		t.Errorf("a request went out before the refusal: %v", s.caps)
	}
	stdout, stderr, exit, tp := s.runChild(t, "--max-tokens", "5000")
	if exit != nil {
		t.Fatalf("exit %v\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
	}
	if len(s.caps) == 0 || s.caps[0] != 5000 || tp.Summary.Eval.MaxTokens != 5000 {
		t.Errorf("caps %v, tape cap %d, want 5000", s.caps, tp.Summary.Eval.MaxTokens)
	}
	if strings.Contains(stdout, "max_tokens auto") {
		t.Errorf("an explicit cap was announced as auto:\n%s", stdout)
	}
}
