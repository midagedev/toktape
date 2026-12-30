package eval

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// parallelDir is n KMMLU items q0..., all answered "A".
func parallelDir(t *testing.T, n int) string {
	t.Helper()
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `{"id": "kmmlu/x/%d", "subject": "x", "question": "q%d", "options": ["w", "x", "y", "z"], "answer": "A"}`+"\n", i, i)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kmmlu.jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// gateServer hands every chat request to answer with the item number its
// question names. live and most count the requests held at once.
type gateServer struct {
	*httptest.Server
	live, most, asked atomic.Int32
}

func newGateServer(t *testing.T, props string, answer func(w http.ResponseWriter, r *http.Request, q int)) *gateServer {
	t.Helper()
	g := &gateServer{}
	question := regexp.MustCompile(`q(\d+)\\n`)
	mux := http.NewServeMux()
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, props) })
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"stub-model.gguf"}]}`) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		// Read to the end: a Go server notices a client that went away only then.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		m := question.FindStringSubmatch(string(body))
		if m == nil {
			t.Errorf("no question in %s", body)
			return
		}
		var q int
		fmt.Sscan(m[1], &q)
		g.asked.Add(1)
		n := g.live.Add(1)
		defer g.live.Add(-1)
		for {
			most := g.most.Load()
			if n <= most || g.most.CompareAndSwap(most, n) {
				break
			}
		}
		answer(w, r, q)
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

// together waits until every request the group counts has arrived; false after
// 5 s, so a loop that asks fewer at once fails and does not hang.
func together(here *sync.WaitGroup) bool {
	all := make(chan struct{})
	go func() { here.Wait(); close(all) }()
	select {
	case <-all:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

func parallelOpts(t *testing.T, g *gateServer, dir string, n int) Options {
	opts := baseOpts(t, &stub{srv: g.Server}, dir)
	opts.Parallel = n
	return opts
}

func itemIDs(tp *tape.Tape) string {
	var ids []string
	for _, r := range tp.Evals {
		ids = append(ids, strings.TrimPrefix(r.ItemID, "kmmlu/x/"))
	}
	return strings.Join(ids, ",")
}

// Four items are held at once: the server answers none of the first four until
// all four are there, so a loop that asks one at a time never gets past the
// first. Item 0 is answered only once the run has counted another one, so the
// replies come out of order.
func TestParallelHoldsNItemsAndKeepsTheItemOrder(t *testing.T) {
	const n, width = 11, 4
	var here sync.WaitGroup
	here.Add(width)
	counted := make(chan struct{})
	g := newGateServer(t, `{"thinking_off":"both"}`, func(w http.ResponseWriter, r *http.Request, q int) {
		if q < width {
			here.Done()
			if !together(&here) {
				t.Errorf("item %d waited 5 s and %d items were never in flight together", q, width)
			}
			if q == 0 {
				select {
				case <-counted:
				case <-time.After(5 * time.Second):
				}
			}
		}
		fmt.Fprint(w, reply1("A"))
	})
	opts := parallelOpts(t, g, parallelDir(t, n), width)
	var seen []string // unguarded on purpose: Progress is never called twice at once
	var last Progress
	opts.Progress = func(p Progress) {
		if len(seen) == 0 {
			close(counted)
		}
		seen, last = append(seen, p.ItemID), p
	}
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if g.most.Load() != width {
		t.Errorf("%d items in flight at most, want %d", g.most.Load(), width)
	}
	if got := itemIDs(tp); got != "0,1,2,3,4,5,6,7,8,9,10" {
		t.Errorf("records in order %s, want the item order", got)
	}
	for i, r := range tp.Evals {
		if r.Index != i {
			t.Errorf("record %d has index %d", i, r.Index)
		}
	}
	if seen[0] == "kmmlu/x/0" {
		t.Error("item 0 finished first: the replies did not come out of order, so the test shows nothing")
	}
	if last.Done != n || last.Total != n || last.Correct != n || last.ETA != 0 {
		t.Errorf("last progress %+v", last)
	}
	if tp.Summary.Concurrency != width {
		t.Errorf("the tape records %d in flight, want %d", tp.Summary.Concurrency, width)
	}
}

// Eight items in flight reuse eight connections over the suite. The default
// transport keeps two idle ones, and reopened most of the others (eval090,
// 2026-12-30).
func TestParallelReusesItsConnections(t *testing.T) {
	const n, width = 40, 8
	var opened atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"thinking_off":"both"}`) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Millisecond) // long enough for the lanes to overlap
		fmt.Fprint(w, reply1("A"))
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	opts := baseOpts(t, &stub{srv: srv}, parallelDir(t, n))
	opts.Parallel = width
	tp, err := Run(context.Background(), opts)
	if err != nil || len(tp.Evals) != n {
		t.Fatalf("err %v", err)
	}
	// A dial that lost the race to a connection just freed is still counted, so
	// a few above the width are the pool at work; one a request is not.
	got := opened.Load()
	t.Logf("%d items, %d in flight: %d connections", n, width, got)
	if got < width || got > width+4 {
		t.Errorf("%d connections for %d items with %d in flight, want about %d", got, n, width, width)
	}
}

// The same replies give the same tape, times apart, whatever N is.
func TestParallelTapeIsTheSerialTapeButForTheTimes(t *testing.T) {
	run := func(parallel int) *tape.Tape {
		s := newStub(t, `{"thinking_off":"both"}`, func(p string, _ int) (int, string) {
			switch {
			case strings.Contains(p, "q2"):
				return 400, "no"
			case strings.Contains(p, "def alpha"), strings.Contains(p, "def beta"):
				return 200, reply1("```python\ndef alpha(x):\n    return 'GOOD'\n```")
			}
			return 200, reply1("B")
		})
		opts := baseOpts(t, s, tinyDir(t))
		opts.Suites = []string{SuiteHumanEval, SuiteKMMLU, SuiteMMLUPro}
		opts.Parallel = parallel
		sb := &fakeSandbox{kind: SandboxContainer}
		sb.run = passesWhen("GOOD")
		opts.OpenSandbox = func(context.Context, SandboxConfig) (Sandbox, error) { return sb, nil }
		tp, err := Run(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		for i := range tp.Evals {
			tp.Evals[i].SentAt, tp.Evals[i].Elapsed = 0, 0
		}
		for _, row := range tp.Summary.Eval.Suites {
			delete(row.Metrics, MetricMedianWall)
		}
		return tp
	}
	one, many := run(1), run(3)
	if !reflect.DeepEqual(one.Evals, many.Evals) {
		t.Errorf("records differ:\n%+v\n%+v", one.Evals, many.Evals)
	}
	if !reflect.DeepEqual(one.Summary.Eval, many.Summary.Eval) {
		t.Errorf("summaries differ:\n%+v\n%+v", one.Summary.Eval, many.Summary.Eval)
	}
	if one.Summary.Concurrency != 1 || many.Summary.Concurrency != 3 {
		t.Errorf("concurrency %d and %d", one.Summary.Concurrency, many.Summary.Concurrency)
	}
}

// Item 0 is held for the whole run and item 1 is answered. The next five to
// finish are errors, so they are five in a row in completion order although
// item 0, before them in the file, never finished: the run stops, cancels item
// 0 and drops it.
func TestParallelStopsOnErrorsInCompletionOrderAndDropsWhatIsInFlight(t *testing.T) {
	cancelled := make(chan struct{})
	g := newGateServer(t, `{"thinking_off":"both"}`, func(w http.ResponseWriter, r *http.Request, q int) {
		switch q {
		case 0:
			select {
			case <-r.Context().Done():
				close(cancelled)
			case <-time.After(10 * time.Second):
				t.Error("the item in flight was not cancelled by the stop")
			}
		case 1:
			fmt.Fprint(w, reply1("A"))
		default:
			http.Error(w, "nope", 400)
		}
	})
	tp, err := Run(context.Background(), parallelOpts(t, g, parallelDir(t, 12), 2))
	var stopped *Stopped
	if !errors.As(err, &stopped) || tp == nil {
		t.Fatalf("tape %v err %v, want a Stopped with a partial tape", tp != nil, err)
	}
	if stopped.Done != 6 || stopped.Total != 12 || !strings.Contains(stopped.Reason, "5 errors in a row") {
		t.Errorf("stopped %+v", stopped)
	}
	if got := itemIDs(tp); got != "1,2,3,4,5,6" {
		t.Errorf("the tape holds items %s, want the six that finished", got)
	}
	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Error("the server never saw item 0's request go away")
	}
}

// An answer between errors starts the count again, in completion order: item 0
// is held to the end, and of the others four errors, an answer and four errors
// finish one after the other. Eight errors in all, never five in a row.
func TestParallelCountsErrorsFromTheLastAnswer(t *testing.T) {
	last := make(chan struct{})
	g := newGateServer(t, `{"thinking_off":"both"}`, func(w http.ResponseWriter, r *http.Request, q int) {
		switch q {
		case 0:
			select {
			case <-last:
			case <-time.After(5 * time.Second):
			}
			fmt.Fprint(w, reply1("A"))
		case 5:
			fmt.Fprint(w, reply1("A"))
		default:
			if q == 9 {
				close(last)
			}
			http.Error(w, "nope", 400)
		}
	})
	tp, err := Run(context.Background(), parallelOpts(t, g, parallelDir(t, 10), 2))
	if err != nil {
		t.Fatalf("the run stopped: %v", err)
	}
	if s := tp.Summary.Eval.Suites[0]; itemIDs(tp) != "0,1,2,3,4,5,6,7,8,9" || s.N != 2 || s.Errors != 8 {
		t.Errorf("items %s, suite %+v", itemIDs(tp), s)
	}
}

// A stop keeps what finished and drops the items in flight.
func TestParallelInterruptedKeepsTheFinishedItems(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var held atomic.Int32
	g := newGateServer(t, `{"thinking_off":"both"}`, func(w http.ResponseWriter, r *http.Request, q int) {
		if q < 2 {
			fmt.Fprint(w, reply1("A"))
			return
		}
		if held.Add(1) == 3 {
			cancel() // items 2, 3 and 4 are in flight
		}
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Errorf("item %d waited 5 s and three items were never in flight together", q)
		}
	})
	tp, err := Run(ctx, parallelOpts(t, g, parallelDir(t, 9), 3))
	var stopped *Stopped
	if !errors.As(err, &stopped) || !errors.Is(err, context.Canceled) || tp == nil {
		t.Fatalf("tape %v err %v", tp != nil, err)
	}
	if itemIDs(tp) != "0,1" || stopped.Done != 2 || stopped.Total != 9 || stopped.Reason != "interrupted" {
		t.Errorf("items %s stopped %+v", itemIDs(tp), stopped)
	}
	if g.asked.Load() != 5 {
		t.Errorf("%d requests went out, want 5: none after the stop", g.asked.Load())
	}
}

// The budget ends the starting and cancels nothing.
func TestParallelBudgetLetsTheItemsInFlightFinish(t *testing.T) {
	const wall = 100 * time.Millisecond
	g := newGateServer(t, `{"thinking_off":"both"}`, func(w http.ResponseWriter, r *http.Request, q int) {
		time.Sleep(2 * wall)
		fmt.Fprint(w, reply1("A"))
	})
	opts := parallelOpts(t, g, parallelDir(t, 8), 3)
	opts.Budget = wall
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if itemIDs(tp) != "0,1,2" || g.asked.Load() != 3 {
		t.Errorf("items %s of %d asked, want the three that were in flight when the budget ended", itemIDs(tp), g.asked.Load())
	}
	if !strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), "5 of 8 items not run") {
		t.Errorf("warnings %v", tp.Summary.Warnings)
	}
}

// The requests of the code suite overlap and its programs do not: a verdict
// that depends on a wall limit must not depend on N.
func TestParallelRunsOneProgramAtATime(t *testing.T) {
	var here sync.WaitGroup
	here.Add(3)
	s := newStub(t, `{"thinking_off":"both"}`, func(string, int) (int, string) {
		here.Done()
		if !together(&here) { // before one is answered
			t.Error("three requests were never in flight together")
		}
		return 200, reply1("```python\ndef alpha(x):\n    return 1\n```")
	})
	var live, most atomic.Int32
	sb := &fakeSandbox{kind: SandboxContainer}
	sb.run = func(p string) (RunResult, error) {
		n := live.Add(1)
		defer live.Add(-1)
		if n > most.Load() {
			most.Store(n)
		}
		time.Sleep(10 * time.Millisecond)
		return passesWhen()(p)
	}
	opts := baseOpts(t, s, tinyDir(t))
	opts.Suites = []string{SuiteHumanEval}
	opts.Parallel = 3
	opts.OpenSandbox = func(context.Context, SandboxConfig) (Sandbox, error) { return sb, nil }
	tp, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if s.maxLive != 3 || most.Load() != 1 || len(sb.runs) != 6 {
		t.Errorf("%d requests and %d programs at once over %d programs, want 3, 1 and 6", s.maxLive, most.Load(), len(sb.runs))
	}
	if row := tp.Summary.Eval.Suites[1]; row.Correct != 3 {
		t.Errorf("plus row %+v", row)
	}
}

func TestParallelAboveTheServersSlotsIsSaid(t *testing.T) {
	for _, c := range []struct {
		slots, parallel int
		want            bool
	}{{2, 4, true}, {4, 4, false}, {0, 4, false}, {1, 1, false}} {
		s := newStub(t, fmt.Sprintf(`{"thinking_off":"both","total_slots":%d}`, c.slots), byQuestion(map[string]string{}))
		opts := baseOpts(t, s, tinyDir(t))
		opts.Parallel = c.parallel
		tp, err := Run(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(tp.Summary.Warnings, "\n"), "wait in its queue"); got != c.want {
			t.Errorf("%d slots, %d in flight: warned %v, want %v (%v)", c.slots, c.parallel, got, c.want, tp.Summary.Warnings)
		}
	}
}

func TestParallelRefusesANegativeNumber(t *testing.T) {
	s := newStub(t, `{"thinking_off":"both"}`, byQuestion(map[string]string{}))
	opts := baseOpts(t, s, tinyDir(t))
	opts.Parallel = -1
	if _, err := Run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "parallel -1") {
		t.Errorf("err = %v", err)
	}
}
