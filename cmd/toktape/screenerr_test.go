//go:build !windows

package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/recorder"
	"github.com/midagedev/toktape/internal/tui"
)

// screenErrRows are the stops a screen can end its own error under (recgap6,
// 2026-12-06). The screen reads and draws on the terminal; a hangup is why its
// last read fails (bubbletea says so as "tui: program was killed: read
// /dev/pts/N: input/output error", or, when the hangup came before the screen
// was up, as the start-up's own error), and the stop's line already says it. A
// broken stdout is the same for SIGPIPE, and only for a broken pipe. A stop that
// leaves the terminal alive (SIGINT, SIGTERM) and no stop at all do not explain
// the error: it is news, and it is printed beside the stop's line.
var screenErrRows = []struct {
	name    string
	stop    *interrupt.Signal // nil: nobody stopped the run
	err     error
	printed bool // the screen's own error is on stderr
}{
	{"SIGHUP and the terminal's read failing", &interrupt.Signal{Sig: syscall.SIGHUP}, syscall.EIO, false},
	{"SIGPIPE and a broken pipe", &interrupt.Signal{Sig: syscall.SIGPIPE}, syscall.EPIPE, false},
	{"SIGPIPE and an error that is no broken pipe", &interrupt.Signal{Sig: syscall.SIGPIPE}, syscall.EIO, true},
	{"SIGTERM, which leaves the terminal alive", &interrupt.Signal{Sig: syscall.SIGTERM}, syscall.EIO, true},
	{"SIGINT, which leaves the terminal alive", &interrupt.Signal{Sig: syscall.SIGINT}, syscall.EIO, true},
}

func screenFailure(err error) error {
	return fmt.Errorf("tui: %w", &os.PathError{Op: "read", Path: "/dev/tty", Err: err})
}

func nonEmpty(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// A chat whose screen fails after the stop says what the stop explains once
// (recgap6, 2026-12-06). The screen is the test's: it returns its error once
// the context has ended with the row's stop as the cause, which is the order a
// hangup that came before the screen was up leaves (tui.RunChat keeps the error
// when it is not bubbletea's "killed" one).
//
// FAIL-first: with chat printing screenErr whatever stopped the session
// (`if screenErr != nil` as it was) the first two rows hold the screen's line
// as well as the stop's.
func TestChatScreenErrorAfterAStopTheTerminalExplainsIsNotSaidTwice(t *testing.T) {
	for _, tc := range screenErrRows {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancelCause(context.Background())
			defer stop(nil)
			fake := &fakeChat{script: []fakeTurn{{tokens: []string{"Hello", ",", " there"}}}}
			prevOpen, prevScreen := openChat, runChatScreen
			openChat = func(ctx context.Context, opts recorder.Options) (chatSession, error) {
				fake.progress = opts.Progress
				sum := tui.ExampleTapeN(1).Summary
				opts.Progress(recorder.Event{Kind: recorder.EventAttached, Stream: -1, Summary: &sum})
				return fake, nil
			}
			runChatScreen = func(ctx context.Context, opts tui.ChatOptions) error {
				for ev := range opts.Events {
					if ev.Kind == tui.ChatOpened {
						break
					}
				}
				opts.Send("hi")
				for {
					if sent, returned, _, _ := fake.counts(); len(sent) == 1 && returned == 1 {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				stop(tc.stop)
				<-ctx.Done()
				return screenFailure(tc.err)
			}
			t.Cleanup(func() { openChat, runChatScreen = prevOpen, prevScreen })
			var stdout, stderr syncBuffer
			code := chatTUI(ctx, &cli{stdout: &stdout, stderr: &stderr}, recorder.Options{}, recordConfig{outDir: t.TempDir(), card: true})

			if code != 6 {
				t.Fatalf("exit %d, want 6\nstderr:\n%s", code, stderr.String())
			}
			lines := nonEmpty(stderr.String())
			stopsLine := "toktape chat: " + tc.stop.Error() + " after "
			if last := lines[len(lines)-1]; !strings.HasPrefix(last, stopsLine) {
				t.Errorf("the last line %q is not the stop's (%q)", last, stopsLine)
			}
			printed := false
			for _, l := range lines {
				printed = printed || strings.HasPrefix(l, "toktape: tui: ")
			}
			if printed != tc.printed || len(lines) != map[bool]int{false: 1, true: 2}[tc.printed] {
				t.Errorf("screen error printed = %v with %d lines, want %v\nstderr:\n%s", printed, len(lines), tc.printed, stderr.String())
			}
		})
	}
}

// The same for a recording on the live screen (recgap6, 2026-12-06): recordTUI
// printed the screen's error whatever stopped the run, as chat did.
//
// FAIL-first: with recordTUI printing screenErr whatever stopped the run
// (`if screenErr != nil` as it was) the first two rows hold the screen's line as
// well as the stop's.
func TestRecordScreenErrorAfterAStopTheTerminalExplainsIsNotSaidTwice(t *testing.T) {
	for _, tc := range screenErrRows {
		t.Run(tc.name, func(t *testing.T) {
			hermetic(t)
			survivingSignals(t)
			srv := newStopServer(t, 8, 0, 1)
			out := t.TempDir()
			ctx, stop := context.WithCancelCause(context.Background())
			defer stop(nil)
			prev := runScreen
			runScreen = func(ctx context.Context, opts tui.Options) error {
				<-srv.delivered // the stream has its tokens: the stop keeps them
				stop(tc.stop)
				<-ctx.Done()
				return screenFailure(tc.err)
			}
			t.Cleanup(func() { runScreen = prev })
			var stdout, stderr syncBuffer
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
				t.Fatal("the recording did not end on the stop")
			}

			lines := nonEmpty(stderr.String())
			stopsLine := "toktape: " + tc.stop.Error() + " after 8 tokens on 1 stream; partial tape "
			if last := lines[len(lines)-1]; !strings.HasPrefix(last, stopsLine) {
				t.Errorf("the last line %q is not the stop's (%q)", last, stopsLine)
			}
			printed := false
			for _, l := range lines {
				printed = printed || strings.HasPrefix(l, "toktape: tui: ")
			}
			if printed != tc.printed || len(lines) != map[bool]int{false: 1, true: 2}[tc.printed] {
				t.Errorf("screen error printed = %v with %d lines, want %v\nstderr:\n%s", printed, len(lines), tc.printed, stderr.String())
			}
		})
	}
}

// stopTookScreenErr is the rule on its own, so the two verbs cannot drift from
// it: with nobody stopping the run (nil: /exit, q) the screen's own error is the
// user's to see, and a signal explains it only as stopExplains does for the card
// (recgap6, 2026-12-06).
func TestStopTookScreenErr(t *testing.T) {
	if stopTookScreenErr(nil, screenFailure(syscall.EIO)) {
		t.Error("a screen error with no stop is explained")
	}
	for _, tc := range screenErrRows {
		if got := stopTookScreenErr(tc.stop, screenFailure(tc.err)); got == tc.printed {
			t.Errorf("%s: explained = %v, want %v", tc.name, got, !tc.printed)
		}
	}
}
