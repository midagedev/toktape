//go:build !windows

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// A screen is not drawn into /dev/null (recgap6, 2026-12-06). record --tui and
// play asked isTTY, the character-device bit, which /dev/null has: `toktape
// play x.tape > /dev/null` entered the alternate screen for no one, and
// `toktape --tui > /dev/null` did the same around a recording. They ask
// isTerminalFile now, as chat does: play refuses by name and a recording falls
// back to progress lines and says so. Run in process, stdout the null device.
//
// FAIL-first: with play.go and record.go back on isTTY, play starts its screen
// (no refusal) and the recording does not say it fell back.
func TestScreensAreNotDrawnIntoTheNullDevice(t *testing.T) {
	hermetic(t)
	null := nullStandIn(t)

	t.Run("play", func(t *testing.T) {
		tapePath := writeTape(t, t.TempDir(), &tape.RunSummary{ID: "20260913-101500-qwen3"})
		var stderr syncBuffer
		code := Run(context.Background(), null, &stderr, []string{"play", tapePath})
		if code != exitUsage || !strings.Contains(stderr.String(), "toktape play: needs a terminal") {
			t.Fatalf("exit %d, want %d and the refusal\nstderr:\n%s", code, exitUsage, stderr.String())
		}
	})
	t.Run("record --tui", func(t *testing.T) {
		srv := cliServer(t)
		dir := t.TempDir()
		var stderr syncBuffer
		code := Run(context.Background(), null, &stderr, []string{"--url", srv.URL, "--out", dir, "--tui", "--n-predict", "64"})
		if code != exitOK {
			t.Fatalf("exit %d\nstderr:\n%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "--tui needs a terminal on stdout; using progress lines instead") {
			t.Errorf("no fallback note on stderr:\n%s", stderr.String())
		}
		if tapes, _ := filepath.Glob(filepath.Join(dir, "*"+tape.Ext)); len(tapes) != 1 {
			t.Errorf("tapes written: %v, want one", tapes)
		}
	})
}
