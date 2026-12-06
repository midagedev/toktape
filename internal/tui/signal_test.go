//go:build !windows && !js

package tui

import (
	"context"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// lockedBuffer is an io.Writer a test reads while bubbletea writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestTheScreensTakeNoSignalOfTheirOwn (recsig, 2026-12-06): a screen ends when
// its context ends, and the context is the caller's to end on a signal
// (internal/interrupt). bubbletea's own SIGINT/SIGTERM handler is a second
// listener for the same signal: with the context's cancel it raced, and when
// the cancel won, the handler's quit message had no reader and the screen never
// returned (noSignalHandler). Here a signal reaches the process while a screen
// is up and the screen must stay up; only the context closes it.
//
// Red with tea.WithoutSignalHandler removed: the screen takes the signal and
// returns by itself.
func TestTheScreensTakeNoSignalOfTheirOwn(t *testing.T) {
	screens := map[string]func(ctx context.Context, in io.Reader, out io.Writer) error{
		"live": func(ctx context.Context, in io.Reader, out io.Writer) error {
			events := make(chan Event)
			return Run(ctx, Options{Events: events, In: in, Out: out, Width: 120, Height: 36})
		},
		"chat": func(ctx context.Context, in io.Reader, out io.Writer) error {
			events := make(chan ChatEvent)
			return RunChat(ctx, ChatOptions{Events: events, In: in, Out: out, Width: 120, Height: 36})
		},
	}
	for name, run := range screens {
		for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
			t.Run(name+"/"+sig.String(), func(t *testing.T) {
				// Keeps the test binary alive: the signal is real.
				guard := make(chan os.Signal, 4)
				signal.Notify(guard, syscall.SIGINT, syscall.SIGTERM)
				t.Cleanup(func() { signal.Stop(guard) })

				keys, typist := io.Pipe()
				t.Cleanup(func() { _ = typist.Close() })
				out := &lockedBuffer{}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- run(ctx, keys, out) }()

				// The screen is up once it has entered the alternate screen.
				deadline := time.Now().Add(10 * time.Second)
				for !strings.Contains(out.String(), "\x1b[?1049h") {
					if time.Now().After(deadline) {
						t.Fatal("the screen never came up")
					}
					time.Sleep(10 * time.Millisecond)
				}
				if err := syscall.Kill(os.Getpid(), sig); err != nil {
					t.Fatal(err)
				}
				select {
				case <-guard:
				case <-time.After(5 * time.Second):
					t.Fatal("the signal never arrived")
				}
				select {
				case err := <-done:
					t.Fatalf("the screen ended on %s by itself (err %v)", sig, err)
				case <-time.After(500 * time.Millisecond):
				}

				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("closing on the context returned %v, want nil", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the screen did not close when its context ended")
				}
				if !strings.Contains(out.String(), "\x1b[?1049l") {
					t.Error("the screen closed without leaving the alternate screen")
				}
			})
		}
	}
}
