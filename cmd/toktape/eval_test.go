package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/ledger"
	"github.com/midagedev/toktape/internal/publish"
	"github.com/midagedev/toktape/internal/tape"
)

const evalKMMLU = `{"id": "kmmlu/a/1", "subject": "a", "question": "q1", "options": ["w", "x", "y", "z"], "answer": "B"}
{"id": "kmmlu/a/2", "subject": "a", "question": "q2", "options": ["w", "x", "y", "z"], "answer": "C"}
{"id": "kmmlu/b/3", "subject": "b", "question": "q3", "options": ["w", "x", "y", "z"], "answer": "D"}
`

// evalData is a prepared data directory of three KMMLU items.
func evalData(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kmmlu.jsonl"), []byte(evalKMMLU), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// evalData12 is a prepared data directory of twelve KMMLU items, all "A".
func evalData12(t *testing.T) string {
	t.Helper()
	var rows strings.Builder
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&rows, `{"id": "kmmlu/x/%d", "subject": "x", "question": "q%d", "options": ["w", "x", "y", "z"], "answer": "A"}`+"\n", i, i)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kmmlu.jsonl"), []byte(rows.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// evalServer answers the routes an eval run touches: reply is the letter it
// sends for the nth request, props the /props body.
func evalServer(t *testing.T, props string, reply func(n int32) (int, string)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, props) })
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"stub.gguf"}]}`) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		st, body := reply(n.Add(1))
		w.WriteHeader(st)
		fmt.Fprint(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &n
}

func letter(l string) (int, string) {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": l}}}, "usage": map[string]int{"prompt_tokens": 30, "completion_tokens": 1}})
	return 200, string(b)
}

// answers B, C, D in turn: every item right.
func rightAnswers(n int32) (int, string) { return letter(string("BCD"[(n-1)%3])) }

const bothProps = `{"model_path":"/m/stub.gguf","quant":"Q4_K_M","thinking_off":"both"}`

func firstTape(t *testing.T, dir string) (*tape.Tape, string) {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(dir, "*"+tape.Ext))
	if len(paths) != 1 {
		t.Fatalf("tapes in %s: %v", dir, paths)
	}
	tp, err := tape.Read(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	return tp, paths[0]
}

func TestEvalRecordsAnEvalTapeAndPrintsTheCard(t *testing.T) {
	hermetic(t)
	srv, n := evalServer(t, bothProps, rightAnswers)
	out := t.TempDir()
	code, stdout, stderr := exec(t, "eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", evalData(t), "--out", out, "--tag", "run-a", "--note", "n1")
	if code != exitOK {
		t.Fatalf("exit %d\nstderr:\n%s", code, stderr)
	}
	tp, path := firstTape(t, out)
	if !tp.Summary.IsEval() || tp.Summary.HasTokenStream() || len(tp.Evals) != 3 || len(tp.Requests) != 0 || n.Load() != 3 {
		t.Fatalf("mode %q, %d eval records, %d requests, %d asked", tp.Summary.Mode, len(tp.Evals), len(tp.Requests), n.Load())
	}
	if tp.Summary.Tag != "run-a" || tp.Summary.Note != "n1" || tp.Summary.ToktapeVersion != version || tp.Summary.Model.FileName != "stub.gguf" {
		t.Errorf("labels %q %q version %q model %q", tp.Summary.Tag, tp.Summary.Note, tp.Summary.ToktapeVersion, tp.Summary.Model.FileName)
	}
	if row := tp.Summary.Eval.Suites[0]; row.N != 3 || row.Correct != 3 {
		t.Errorf("row %+v", row)
	}
	// 2026-12-07: the default cap is auto, and this server reports no context,
	// so it is the ceiling (it was a fixed 16,384).
	for _, want := range []string{"kmmlu", "100.0 % [43.9, 100.0] n=3", "thinking default", "Observed      reasoning on 0 of 3 items", "Cap           65,536 tokens", filepath.Base(path)} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "kmmlu 3/3 correct=3 capped=0 no_answer=0 timed_out=0 elapsed_s=") || !strings.Contains(stderr, "eta_s=") {
		t.Errorf("the progress line:\n%s", stderr)
	}
	// the ledger is not touched: an eval run is no token run
	if _, err := os.Stat(filepath.Join(out, ledger.FileName)); err == nil {
		t.Error("an eval run wrote a ledger row")
	}
}

func TestEvalHelpIsTheVerbsOwn(t *testing.T) {
	for _, args := range [][]string{{"eval", "--help"}, {"help", "eval"}} {
		code, out, _ := exec(t, args...)
		if code != exitOK || !strings.Contains(out, "toktape eval — ask a model fixed task suites") || !strings.Contains(out, "--allow-no-switch") {
			t.Errorf("%v: exit %d\n%s", args, code, out)
		}
	}
}

func TestEvalRefusals(t *testing.T) {
	hermetic(t)
	for name, args := range map[string][]string{
		"unknown suite":   {"eval", "--suite", "gsm8k"},
		"no suite":        {"eval", "--suite", ","},
		"negative limit":  {"eval", "--limit", "-1"},
		"zero timeout":    {"eval", "--request-timeout", "0s"},
		"zero test limit": {"eval", "--test-timeout", "0s"},
		"bad sandbox":     {"eval", "--sandbox", "bare"},
		"stray argument":  {"eval", "extra"},
		"unknown flag":    {"eval", "--sessions", "2"},
		"paired no files": {"eval", "--paired"},
		"paired one file": {"eval", "--paired", "a.toktape"},
		"paired missing":  {"eval", "--paired", "a.toktape", "b.toktape"},
	} {
		if code, _, stderr := exec(t, args...); code != exitUsage {
			t.Errorf("%s: exit %d, want %d\n%s", name, code, exitUsage, stderr)
		}
	}
}

func TestEvalExitCodes(t *testing.T) {
	hermetic(t)
	data := evalData(t)

	srv, _ := evalServer(t, bothProps, rightAnswers)
	url := srv.URL
	srv.Close()
	if code, _, stderr := exec(t, "eval", "--url", url, "--suite", "kmmlu", "--data-dir", data, "--out", t.TempDir()); code != exitUnreachable || !strings.Contains(stderr, "--url") {
		t.Errorf("unreachable: exit %d\n%s", code, stderr)
	}

	srv, _ = evalServer(t, bothProps, func(int32) (int, string) { return 400, "no" })
	if code, _, stderr := exec(t, "eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", data, "--out", t.TempDir()); code != exitStreams || !strings.Contains(stderr, "answered no item") {
		t.Errorf("no item answered: exit %d\n%s", code, stderr)
	}

	srv, n := evalServer(t, `{"thinking_off":"neither"}`, rightAnswers)
	out := t.TempDir()
	code, _, stderr := exec(t, "eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", data, "--out", out, "--thinking", "off")
	if code != exitUsage || !strings.Contains(stderr, `thinking_off is "neither"`) || !strings.Contains(stderr, "--allow-no-switch") || n.Load() != 0 {
		t.Errorf("a template that cannot turn thinking off: exit %d, %d items asked\n%s", code, n.Load(), stderr)
	}
	if code, _, stderr = exec(t, "eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", data, "--out", out, "--thinking", "off", "--allow-no-switch"); code != exitOK {
		t.Errorf("--allow-no-switch: exit %d\n%s", code, stderr)
	}
	if tp, _ := firstTape(t, out); tp.Summary.Eval.Thinking != "neither" {
		t.Errorf("thinking %q", tp.Summary.Eval.Thinking)
	}

	// the code suite without a sandbox: refused before the first item, by name
	prev := evalOpenSandbox
	evalOpenSandbox = func(context.Context, eval.SandboxConfig) (eval.Sandbox, error) {
		return nil, fmt.Errorf("%w: darwin has no network namespace", eval.ErrNoSandbox)
	}
	t.Cleanup(func() { evalOpenSandbox = prev })
	srv, n = evalServer(t, bothProps, rightAnswers)
	he := filepath.Join(data, "humaneval.jsonl")
	os.WriteFile(he, []byte(`{"id":"HumanEval/0","prompt":"def f(x):\n    pass\n","entry_point":"f","canonical":"pass","test_plus":"def check(c): pass","test_base":"def check(c): pass"}`+"\n"), 0o644)
	code, _, stderr = exec(t, "eval", "--url", srv.URL, "--suite", "kmmlu,humaneval", "--data-dir", data, "--out", t.TempDir())
	if code != exitUnavailable || !strings.Contains(stderr, "no sandbox for model-written code") || !strings.Contains(stderr, "--suites kmmlu,mmlupro") || n.Load() != 0 {
		t.Errorf("no sandbox: exit %d, %d items asked\n%s", code, n.Load(), stderr)
	}
}

func TestEvalStoppedRunKeepsItsTape(t *testing.T) {
	hermetic(t)
	var rows strings.Builder
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&rows, `{"id": "kmmlu/x/%d", "subject": "x", "question": "q%d", "options": ["w", "x", "y", "z"], "answer": "A"}`+"\n", i, i)
	}
	data := t.TempDir()
	os.WriteFile(filepath.Join(data, "kmmlu.jsonl"), []byte(rows.String()), 0o644)
	srv, _ := evalServer(t, bothProps, func(n int32) (int, string) {
		if n <= 3 {
			return letter("A")
		}
		return 400, "nope"
	})
	out := t.TempDir()
	code, stdout, stderr := exec(t, "eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", data, "--out", out)
	if code != exitStreams || !strings.Contains(stderr, "stopped after 8 of 12 items") || !strings.Contains(stderr, "5 errors in a row") || !strings.Contains(stderr, "rerun to ask them all") {
		t.Errorf("exit %d\n%s", code, stderr)
	}
	tp, _ := firstTape(t, out)
	if len(tp.Evals) != 8 || tp.Summary.Eval.Suites[0].N != 3 || !strings.Contains(stdout, "n=3") {
		t.Errorf("the partial tape: %d records, row %+v\n%s", len(tp.Evals), tp.Summary.Eval.Suites[0], stdout)
	}
}

// two eval tapes of the same items, the first answering all right and the
// second getting the first two wrong.
func twoEvalTapes(t *testing.T) (a, b string) {
	t.Helper()
	hermetic(t)
	data := evalData(t)
	run := func(reply func(int32) (int, string), tag string) string {
		srv, _ := evalServer(t, bothProps, reply)
		out := t.TempDir()
		if code, _, stderr := exec(t, "eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", data, "--out", out, "--tag", tag); code != exitOK {
			t.Fatalf("%s: exit %d\n%s", tag, code, stderr)
		}
		_, p := firstTape(t, out)
		return p
	}
	a = run(rightAnswers, "engine-a")
	b = run(func(n int32) (int, string) {
		if n <= 2 {
			return letter("A")
		}
		return letter("D")
	}, "engine-b")
	return a, b
}

func TestEvalPairedPrintsMcNemarPerSuite(t *testing.T) {
	a, b := twoEvalTapes(t)
	code, stdout, stderr := exec(t, "eval", "--paired", a, b)
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	for _, want := range []string{
		"Paired, engine-a (A) against engine-b (B), items both answered; McNemar exact two-sided p.",
		"| kmmlu | 3 | 1 | 2 | 0 | 0 | 100.0 % | 33.3 % | +66.7 | 0.500 |",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the table lacks %q:\n%s", want, stdout)
		}
	}
}

func TestEvalPairedRefusesDifferentItemsAndNonEvalTapes(t *testing.T) {
	a, b := twoEvalTapes(t)
	// the second tape's items hash differently
	tpb, err := tape.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	tpb.Summary.Eval.Suites[0].DataSHA256 = strings.Repeat("0", 64)
	if err := tape.Write(b, tpb); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := exec(t, "eval", "--paired", a, b)
	if code != exitUsage || !strings.Contains(stderr, "kmmlu suite was asked of different items") || !strings.Contains(stderr, "data sha256") {
		t.Errorf("different items: exit %d\n%s", code, stderr)
	}
	plain := writeTape(t, t.TempDir(), &tape.RunSummary{ID: "20261124-100000-x", Concurrency: 1})
	code, _, stderr = exec(t, "eval", "--paired", a, plain)
	if code != exitUsage || !strings.Contains(stderr, "is not an eval tape") {
		t.Errorf("a benchmark tape: exit %d\n%s", code, stderr)
	}
}

// What reads tokens refuses an eval tape by name, through HasTokenStream.
func TestTokenReadersRefuseAnEvalTape(t *testing.T) {
	hermetic(t)
	t.Setenv("HOME", t.TempDir())
	srv, _ := evalServer(t, bothProps, rightAnswers)
	dir := t.TempDir()
	if code, _, stderr := exec(t, "eval", "--url", srv.URL, "--suite", "kmmlu", "--data-dir", evalData(t), "--out", dir); code != exitOK {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	_, path := firstTape(t, dir)
	other := writeTape(t, t.TempDir(), &tape.RunSummary{ID: "20261124-090000-x", Concurrency: 1})

	// the verbs that name the refusal
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"card", "-o", "csv", path}, "eval tapes have no ledger row"},
		{[]string{"card", "-o", "png", path}, "eval tapes have no PNG card"},
		{[]string{"compare", path, other}, "eval tapes have no token stream to compare"},
		{[]string{"compare", other, path}, "eval tapes have no token stream to compare"},
		{[]string{"render", path}, "eval tapes have no clip"},
		{[]string{"play", path}, "eval tapes have no stream to replay"},
		{[]string{"publish", path}, "eval tapes have no hub row yet"},
	} {
		code, _, stderr := exec(t, c.args...)
		if code != exitUsage || !strings.Contains(stderr, c.want) {
			t.Errorf("%v: exit %d, want %d with %q\n%s", c.args, code, exitUsage, c.want, stderr)
		}
	}

	// the verbs that have a view of it
	code, stdout, _ := exec(t, "card", path)
	if code != exitOK || !strings.Contains(stdout, "kmmlu") || strings.Contains(stdout, "Decode") {
		t.Errorf("card: exit %d\n%s", code, stdout)
	}
	code, stdout, _ = exec(t, "card", "-o", "json", path)
	if code != exitOK || !strings.Contains(stdout, `"mode": "eval"`) {
		t.Errorf("card -o json: exit %d\n%s", code, stdout)
	}
	code, stdout, _ = exec(t, "ls", "--out", dir)
	if code != exitOK || !strings.Contains(stdout, "  eval  ") || !strings.Contains(stdout, "stub") {
		t.Errorf("ls: exit %d\n%s", code, stdout)
	}

	// share steps over it by name, and the ledger never holds it
	picks, chats, unreadable, noRow, err := sharePicks(dir, 5)
	if err != nil || len(picks) != 0 || chats != 0 || unreadable != 0 || noRow != 1 {
		t.Errorf("sharePicks = %d picks, %d chats, %d unreadable, %d noRow, %v", len(picks), chats, unreadable, noRow, err)
	}
	tp, _ := tape.Read(path)
	if ledger.Holds(tp) {
		t.Error("the ledger holds an eval tape")
	}
	if publish.HasHubRow(tp) {
		t.Error("the hub has a row for an eval tape")
	}
}

// previousTape is the run `record` compares with: never an eval run.
func TestPreviousTapeSkipsAnEvalTape(t *testing.T) {
	dir := t.TempDir()
	model := tape.ModelInfo{FileName: "m.gguf"}
	older := writeTape(t, dir, &tape.RunSummary{ID: "20261124-080000-m", Model: model, Concurrency: 1})
	writeTape(t, dir, &tape.RunSummary{ID: "20261124-090000-m", Model: model, Mode: tape.ModeEval, Concurrency: 1, Eval: &tape.EvalSummary{}})
	current := &tape.Tape{Summary: tape.RunSummary{ID: "20261124-100000-m", Model: model, Concurrency: 1}}
	if got := previousTape(dir, current); got != older {
		t.Errorf("previousTape = %q, want the benchmark run %q", got, older)
	}
}
