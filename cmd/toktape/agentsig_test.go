//go:build !windows

package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A real SIGTERM through runMain: the finished episodes are kept, the one in
// flight is cancelled and dropped, one line names the signal, the count and the
// file, and the code is 6.
func TestAgentSignalKeepsTheFinishedEpisodes(t *testing.T) {
	agentOnHost(t)
	survivingSignals(t)
	gone := make(chan bool, 1)
	srv, asked := agentServer(t, agentProps, solvesAll, func(n int32, w http.ResponseWriter, r *http.Request) bool {
		if n != 3 { // tool-io-2 is two turns: the third request is the second episode's first
			return false
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Error(err)
		}
		select {
		case <-r.Context().Done():
			gone <- true
		case <-time.After(5 * time.Second):
			gone <- false
		}
		return true
	})
	out := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := runMain(&stdout, &stderr, []string{"agent", "--url", srv.URL, "--tasks", "tool-io-2", "--trials", "3", "--out", out})
	if code != 6 {
		t.Fatalf("exit %d, want 6\n%s", code, stderr.String())
	}
	tp, path := firstTape(t, out)
	marker := "stopped after 1 of 3 episodes: interrupted by SIGTERM"
	if len(tp.Evals) != 1 || !hasWarning(tp, marker) || !strings.Contains(stdout.String(), marker) {
		t.Errorf("%d episodes, warnings %q\n%s", len(tp.Evals), tp.Summary.Warnings, stdout.String())
	}
	want := "toktape agent: interrupted by SIGTERM after 1 of 3 episodes; partial tape "
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, want) || !strings.HasSuffix(last, filepath.Base(path)) {
		t.Errorf("the last line is %q", last)
	}
	if !<-gone || asked.Load() != 3 {
		t.Errorf("the request in flight was not cancelled, or more went out (%d)", asked.Load())
	}
}
