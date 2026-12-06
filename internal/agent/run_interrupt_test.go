package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// TestRunStoppedMidEpisodeKeepsTheFinishedOnes (evalsig, 2026-12-06): a run
// whose context ends while an episode is in its request returns the episodes
// that finished, and not the one cut off. Before, that episode stayed in the
// records as an "env" outcome with an "interrupted" error, which reads in the
// tape as the sandbox or the server failing, and a run could not tell its
// finished episodes from its stopped one.
func TestRunStoppedMidEpisodeKeepsTheFinishedOnes(t *testing.T) {
	first, second := instance(t, "tool-io-1"), instance(t, "tool-io-2")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cause := errors.New("the signal")
	// episode 1 passes on the reference steps; episode 2's first request ends
	// the run's context, and the server answers it a moment later
	replies := steps(first)
	replies = append(replies, func(w http.ResponseWriter) {
		cancel(cause)
		time.Sleep(200 * time.Millisecond)
	})
	f := newFake(t, replies...)
	cfg := toolCfg(t, f)

	var tasks []*Task
	all, err := Tasks()
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range all {
		if tk.ID == first.Task.ID || tk.ID == second.Task.ID {
			tasks = append(tasks, tk)
		}
	}
	if len(tasks) != 2 {
		t.Fatalf("%d of the two tasks found", len(tasks))
	}
	res, err := cfg.RunBudgeted(ctx, RunOptions{Tasks: tasks, Trials: 2})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want the context's", err)
	}
	if len(res.Records) != 1 || res.Records[0].Outcome != tape.OutcomePass || res.Records[0].ItemID != first.Task.ID {
		var got []string
		for _, r := range res.Records {
			got = append(got, r.ItemID+" "+r.Outcome+" "+r.Error)
		}
		t.Fatalf("%d records %q, want the one finished episode, passed", len(res.Records), got)
	}
	// the cut-off episode and the two after it were not run
	if len(res.Skipped) != 3 || res.BudgetHit {
		t.Errorf("skipped %v, budget hit %v, want 3 skipped and no budget", res.Skipped, res.BudgetHit)
	}
}

// stubTransport is a transport written as a function: the test decides what the
// connection says and when the context ends.
type stubTransport func(*http.Request) (*http.Response, error)

func (f stubTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func stubStatus(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

// failingBody is a response whose body read fails with err.
type failingBody struct{ err error }

func (b failingBody) Read([]byte) (int, error) { return 0, b.err }
func (b failingBody) Close() error             { return nil }

func stubConfig(t *testing.T, rt stubTransport) *Config {
	t.Helper()
	return &Config{BaseURL: "http://stub.invalid", Model: "m", Env: UnsandboxedEnv(), WorkRoot: t.TempDir(),
		HTTP: &http.Client{Transport: rt}}
}

// An episode is interrupted only when the run's context is done AND the request
// failed because of it (recgap5, 2026-12-06). It used to be interrupted by the
// context alone, so an HTTP 500 the server had answered, with the stop arriving
// a moment after it, became "interrupted" and the run dropped the episode
// (run.go) instead of recording the failure the server made. The rule is the
// one the server package asks of a transport failure (server.ClientCancelled):
// the connection, or its body, failing under a context that ended is the stop's,
// whatever words the transport used for it, and a status the server answered is
// the server's whenever the stop came. A transient status whose retry the stop
// prevented is still the stop's: the episode never got its answer.
//
// FAIL-first: with the episode back to `ctx.Err() != nil` alone the 500 rows
// are interrupted; with post not marking a transport failure as cut, the
// transport rows are env failures.
func TestEpisodeIsInterruptedOnlyByARequestTheStopCut(t *testing.T) {
	reset := errors.New("read tcp 127.0.0.1:50000->127.0.0.1:8080: use of closed network connection")
	for _, tc := range []struct {
		name        string
		stopped     bool // the run's context ends inside the transport, as it answers
		retries     []time.Duration
		answer      func() (*http.Response, error)
		interrupted bool
		errHas      string // what a failure's Error holds
	}{
		{"closed connection under a stop", true, nil,
			func() (*http.Response, error) { return nil, reset }, true, ""},
		{"context canceled under a stop", true, nil,
			func() (*http.Response, error) { return nil, context.Canceled }, true, ""},
		{"body read cut under a stop", true, nil,
			func() (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: failingBody{reset}, Header: http.Header{}}, nil
			}, true, ""},
		{"transient 503 whose retry the stop prevented", true, []time.Duration{time.Hour},
			func() (*http.Response, error) { return stubStatus(503, "busy"), nil }, true, ""},
		{"HTTP 500 answered as the stop arrived", true, nil,
			func() (*http.Response, error) { return stubStatus(500, "boom"), nil }, false, "request: HTTP 500: boom"},
		{"503 with no retry left as the stop arrived", true, nil,
			func() (*http.Response, error) { return stubStatus(503, "busy"), nil }, false, "request: HTTP 503: busy"},
		{"closed connection, no stop", false, nil,
			func() (*http.Response, error) { return nil, reset }, false, "request: "},
		{"HTTP 500, no stop", false, nil,
			func() (*http.Response, error) { return stubStatus(500, "boom"), nil }, false, "request: HTTP 500: boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := stubConfig(t, func(*http.Request) (*http.Response, error) {
				if tc.stopped {
					cancel()
				}
				return tc.answer()
			})
			cfg.Retries = tc.retries
			rec := cfg.RunEpisode(ctx, instance(t, "tool-io-1"), 0, 0)

			if rec.Outcome != tape.OutcomeEnv {
				t.Fatalf("outcome %q error %q, want env", rec.Outcome, rec.Error)
			}
			if got := strings.HasPrefix(rec.Error, interruptedPrefix); got != tc.interrupted {
				t.Fatalf("Error %q: interrupted = %v, want %v", rec.Error, got, tc.interrupted)
			}
			if !tc.interrupted && !strings.Contains(rec.Error, tc.errHas) {
				t.Errorf("Error %q lacks %q", rec.Error, tc.errHas)
			}
		})
	}
}

// A run keeps the episode a server failure ended even when the stop came a
// moment later, and drops one the stop cut (recgap5, 2026-12-06): the failure
// is in the tape as env, the stop's error comes back, and the episodes after it
// are skipped.
//
// FAIL-first: with the episode classed by the context alone the 500 episode is
// dropped, and the run has no record of the failure.
func TestRunKeepsAServerFailureThatOverlappedAStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := stubConfig(t, func(*http.Request) (*http.Response, error) {
		cancel()
		return stubStatus(500, "boom"), nil
	})
	tasks, err := Tasks()
	if err != nil {
		t.Fatal(err)
	}
	res, err := cfg.RunBudgeted(ctx, RunOptions{Tasks: tasks[:2], Trials: 1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want the context's", err)
	}
	if len(res.Records) != 1 || res.Records[0].Outcome != tape.OutcomeEnv || !strings.Contains(res.Records[0].Error, "HTTP 500") {
		t.Fatalf("records %+v, want the one env failure the server made", res.Records)
	}
	if len(res.Skipped) != 1 {
		t.Errorf("skipped %v, want the second task", res.Skipped)
	}
}

// The wall cap reads the same way (recgap5, 2026-12-06): an episode's own
// clock ending a request in flight is the cap's, and a 500 the server answered
// as the clock ran out is a failure, not a capped episode.
//
// FAIL-first: with the wall case classed by ectx alone the 500 row is budget.
func TestWallCapIsARequestTheClockCutNotAnAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func() (*http.Response, error)
		env    bool
	}{
		{"the request is cut by the clock", func() (*http.Response, error) { return nil, context.DeadlineExceeded }, false},
		{"a 500 is answered as the clock ends", func() (*http.Response, error) { return stubStatus(500, "boom"), nil }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := stubConfig(t, func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done() // the wall cap
				return tc.answer()
			})
			cfg.Wall = 30 * time.Millisecond
			rec := cfg.RunEpisode(context.Background(), instance(t, "tool-io-1"), 0, 0)
			if got := rec.Outcome == tape.OutcomeEnv; got != tc.env {
				t.Fatalf("outcome %q error %q, want env = %v", rec.Outcome, rec.Error, tc.env)
			}
			if tc.env && !strings.Contains(rec.Error, "HTTP 500") {
				t.Errorf("Error %q lacks the status", rec.Error)
			}
			if !tc.env && rec.Outcome != tape.OutcomeBudget {
				t.Errorf("outcome %q, want budget (the wall cap)", rec.Outcome)
			}
		})
	}
}

// One outage is one class, whenever the wall cap ends (recgap6, 2026-12-06). A
// 503 that exhausted its retries was an env end, and the same 503 with the
// episode's clock ending in the wait before its retry (or as the status
// arrived) was a capped episode, which is in N as a budget failure: the class
// depended on where the wall fell. The rule now: the wall is the episode's
// budget only for a request in flight when it ended, whose answer it cut; a
// request that had already failed on its own account (a transient status, or a
// connection that failed with the context still live) and whose retry the wall
// prevented is the server's, an env end that names the failure. The stop's
// reading is unchanged: it drops the episode (interrupted), whichever way it
// fell (TestEpisodeIsInterruptedOnlyByARequestTheStopCut).
//
// FAIL-first: with RunEpisode back to `ectx.Err() != nil && isRequestCut(err)`
// the three failed-first rows are budget; the in-flight rows stay budget either
// way.
func TestWallCapAfterAFailureIsTheServersNotTheBudget(t *testing.T) {
	refused := errors.New("dial tcp 127.0.0.1:8080: connect: connection refused")
	for _, tc := range []struct {
		name    string
		retries []time.Duration
		// try is the transport's answer; waitWall holds it until the wall ends
		try      func(n int) (*http.Response, error)
		waitWall bool
		env      string // the failure's words in the env error; empty: the episode is capped
	}{
		{"503, the wall ends in the wait before the retry", []time.Duration{time.Hour},
			func(int) (*http.Response, error) { return stubStatus(503, "busy"), nil }, false, "HTTP 503: busy"},
		{"503 answered as the wall ends", []time.Duration{time.Hour},
			func(int) (*http.Response, error) { return stubStatus(503, "busy"), nil }, true, "HTTP 503: busy"},
		{"connection refused, the wall ends in the wait before the retry", []time.Duration{time.Hour},
			func(int) (*http.Response, error) { return nil, refused }, false, refused.Error()},
		{"503 with no retry left", nil,
			func(int) (*http.Response, error) { return stubStatus(503, "busy"), nil }, false, "HTTP 503: busy"},
		{"a request in flight when the wall ends", []time.Duration{time.Hour},
			func(int) (*http.Response, error) { return nil, context.DeadlineExceeded }, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := stubConfig(t, func(r *http.Request) (*http.Response, error) {
				if tc.waitWall {
					<-r.Context().Done()
				}
				return tc.try(0)
			})
			cfg.Retries = tc.retries
			cfg.Wall = 40 * time.Millisecond
			start := time.Now()
			rec := cfg.RunEpisode(context.Background(), instance(t, "tool-io-1"), 0, 0)
			if d := time.Since(start); d > 10*time.Second {
				t.Fatalf("the wall did not end the wait: the episode took %s", d)
			}
			if tc.env == "" {
				if rec.Outcome != tape.OutcomeBudget || rec.Error != "" {
					t.Fatalf("outcome %q error %q, want budget (the wall cut a request in flight)", rec.Outcome, rec.Error)
				}
				return
			}
			if rec.Outcome != tape.OutcomeEnv || !strings.HasPrefix(rec.Error, "request: ") || !strings.Contains(rec.Error, tc.env) {
				t.Fatalf("outcome %q error %q, want env naming %q", rec.Outcome, rec.Error, tc.env)
			}
			if got := rec.Turns[len(rec.Turns)-1].Error; !strings.Contains(got, tc.env) {
				t.Errorf("the turn's Error %q lacks the failure's words", got)
			}
		})
	}
}
