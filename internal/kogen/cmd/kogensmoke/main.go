// Command kogensmoke sends kogen items to an OpenAI-compatible server
// (temperature 0, thinking off the way `toktape eval` asks for it), prints
// one line per item, the pass rate of each family with its 95 % Wilson
// interval, the leak line and the engine-health line apart, and writes a
// tape of EvalRecords (suite "kogen").
//
//	kogensmoke --base-url http://127.0.0.1:8080 --model NAME --out kogen.toktape
//	kogensmoke --items stay,follow-08 ...        # a family or item ids
//	kogensmoke --rescore old.toktape [--item-file items-v1.json]
//
// --rescore judges the replies an old tape holds with today's rules and
// sends nothing. Each record's prompt must be its item's, byte for byte: a
// tape of another item revision is scored against that revision's file
// (--item-file), never against items that only share an id.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/interrupt"
	"github.com/midagedev/toktape/internal/kogen"
	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

const suite = "kogen"

// retrySleeps are the waits between tries of a request that failed in
// transport or with 429, 502, 503 or 504, as `toktape eval` waits.
var retrySleeps = []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 120 * time.Second}

type config struct {
	base, model string
	maxTokens   int
	timeout     time.Duration
	set         kogen.ItemSet
	items       []kogen.Item
	sleep       func(time.Duration) // nil: a real wait
}

func main() {
	base := flag.String("base-url", "http://127.0.0.1:8080", "the server's base URL")
	model := flag.String("model", "", "the model name sent in each request")
	out := flag.String("out", "", "the tape to write (default kogen-<run id>"+tape.Ext+"; with --rescore, none unless given)")
	timeout := flag.Duration("timeout", 10*time.Minute, "one request's time limit")
	maxTokens := flag.Int("max-tokens", 2048, "the reply cap: high enough that a long-form answer ends by itself")
	sel := flag.String("items", "", "comma-separated families or item ids (default: every item)")
	rescore := flag.String("rescore", "", "a kogen tape whose replies to judge again; sends nothing")
	itemFile := flag.String("item-file", "", "an item file to use instead of the embedded one (another revision's)")
	flag.Parse()
	if flag.NArg() > 0 {
		fail(2, fmt.Errorf("unexpected arguments %q", flag.Args()))
	}
	set := kogen.ItemSet{Revision: kogen.Revision, SHA256: kogen.SHA256, Items: kogen.Items()}
	if *itemFile != "" {
		raw, err := os.ReadFile(*itemFile)
		if err != nil {
			fail(2, err)
		}
		if set, err = kogen.ParseItems(raw); err != nil {
			fail(2, fmt.Errorf("%s: %w", *itemFile, err))
		}
	}
	items, err := selectItems(set.Items, *sel)
	if err != nil {
		fail(2, err)
	}
	cfg := config{base: *base, model: *model, maxTokens: *maxTokens, timeout: *timeout, set: set, items: items}
	var tp *tape.Tape
	ctx := context.Background()
	var stdout, stderr io.Writer = os.Stdout, os.Stderr
	if *rescore != "" {
		old, err := tape.Read(*rescore)
		if err != nil {
			fail(1, err)
		}
		tp = rescoreTape(old, cfg, os.Stdout)
	} else {
		if *maxTokens < 1 {
			fail(2, errors.New("--max-tokens must be at least 1"))
		}
		// A signal stops the asking and keeps the finished items (evalsig,
		// 2026-12-06): before it, the tape was written only when every item
		// was done, so a TERM threw away every graded item. SIGHUP is one of
		// them (recsig, 2026-12-06): the smoke runs for hours over ssh, and a
		// dropped connection kept nothing.
		var stop func()
		ctx, stop = interrupt.Watch(ctx, os.Stderr, interrupt.Options{SecondExits: true, Hangup: true})
		defer stop()
		// A dropped ssh with no pty is not a SIGHUP either (recgap2,
		// 2026-12-06): stdout and stderr lose their reader, and the first item
		// line after it was a write that killed the process with the graded
		// items unwritten. A failed write is the same stop, and every line
		// from here on goes through the wrapped streams, the last ones too:
		// the handler stays up until main returns, so a stop line written to a
		// dead stderr cannot turn exit 6 into a signal status.
		var wrap func(io.Writer) io.Writer
		var release func()
		ctx, wrap, release = interrupt.WatchPipe(ctx)
		defer release()
		stdout, stderr = wrap(os.Stdout), wrap(os.Stderr)
		tp = run(ctx, &http.Client{}, cfg, stdout)
	}
	cut := interrupt.Reason(ctx)
	// A signal after the last item changes nothing: the run is whole.
	interrupted := ctx.Err() != nil && len(tp.Evals) < len(cfg.items)
	if interrupted && len(tp.Evals) == 0 {
		fmt.Fprintf(stderr, "kogensmoke: %s before an item was answered; no tape written\n", cut)
		os.Exit(interrupt.ExitCode)
	}
	path := *out
	if path == "" && *rescore == "" {
		path = "kogen-" + tp.Summary.ID + tape.Ext
	}
	if path != "" {
		if err := tape.Write(path, tp); err != nil {
			fail(1, err)
		}
		fmt.Fprintln(stdout, "tape:", path)
	}
	if interrupted {
		// One line: the signal, the items finished, the file.
		file := path
		if file == "" {
			file = "none (no --out)"
		}
		fmt.Fprintf(stderr, "kogensmoke: %s after %d of %d items; partial tape %s\n", cut, len(tp.Evals), len(cfg.items), file)
		os.Exit(interrupt.ExitCode)
	}
	if tp.Summary.Eval.Suites[0].Errors > 0 {
		os.Exit(3) // some item got no answer: the rates above are over fewer items
	}
}

func fail(code int, err error) {
	fmt.Fprintln(os.Stderr, "kogensmoke:", err)
	os.Exit(code)
}

// selectItems keeps the items a --items list names (families or ids); an
// unknown name is an error, not an empty run.
func selectItems(all []kogen.Item, sel string) ([]kogen.Item, error) {
	if strings.TrimSpace(sel) == "" {
		return all, nil
	}
	want := map[string]bool{}
	for _, s := range strings.Split(sel, ",") {
		if s = strings.TrimSpace(s); s != "" {
			want[s] = true
		}
	}
	var out []kogen.Item
	hit := map[string]bool{}
	for _, it := range all {
		if want[it.ID] || want[it.Family] {
			out = append(out, it)
			hit[it.ID], hit[it.Family] = true, true
		}
	}
	for s := range want {
		if !hit[s] {
			return nil, fmt.Errorf("--items: %q is neither a family nor an item id", s)
		}
	}
	return out, nil
}

// run asks every selected item once and returns the tape. A ctx that ends
// stops the asking: the item in flight is cancelled and is no record (it is
// no answer and no error), and the tape holds the items finished before it,
// its warnings saying how many of how many.
func run(ctx context.Context, client *http.Client, cfg config, w io.Writer) *tape.Tape {
	url := strings.TrimRight(cfg.base, "/") + "/v1/chat/completions"
	started := time.Now()
	recs := make([]tape.EvalRecord, 0, len(cfg.items))
	for i, it := range cfg.items {
		if ctx.Err() != nil {
			break
		}
		body := eval.RequestBody(cfg.model, it.Prompt, cfg.maxTokens)
		rec := tape.EvalRecord{Index: i, Suite: suite, ItemID: it.ID, Family: it.Family, Request: body, SentAt: time.Since(started)}
		rep, err := ask(ctx, client, url, body, cfg.timeout, cfg.sleep, func(s string) { fmt.Fprintf(w, "%-9s %s\n", it.ID, s) })
		rec.Elapsed = time.Since(started) - rec.SentAt
		if stopped(ctx, err) {
			break
		}
		if err != nil {
			rec.Error = err.Error()
			fmt.Fprintf(w, "%-9s %-6s ERROR  %s\n", it.ID, it.Family, rec.Error)
			recs = append(recs, rec)
			continue
		}
		rec.Content, rec.Reasoning, rec.ThinkLeak = rep.content, rep.reasoning, rep.thinkLeak
		rec.PromptTokens, rec.CompletionTokens = rep.promptTokens, rep.completionTokens
		judge(&rec, it, rep.finish)
		fmt.Fprintln(w, itemLine(it, rec, rep.finish))
		recs = append(recs, rec)
	}
	sum := summarize(recs, cfg.set)
	printSummary(w, sum, recs)
	var warnings []string
	if ctx.Err() != nil && len(recs) < len(cfg.items) {
		warnings = append(warnings, fmt.Sprintf("stopped after %d of %d items: %s", len(recs), len(cfg.items), interrupt.Reason(ctx)))
	}
	slug := cfg.model
	if slug == "" {
		slug = "kogen"
	}
	return &tape.Tape{
		Schema: tape.SchemaVersion,
		Summary: tape.RunSummary{
			ID:          started.Format("20060102-150405") + "-" + tape.SlugFromModel(slug),
			StartedAt:   started,
			FinishedAt:  time.Now(),
			Server:      tape.ServerInfo{Kind: tape.ServerOpenAI, URL: cfg.base},
			Concurrency: 1,
			Mode:        tape.ModeEval,
			Eval:        sum,
			Warnings:    warnings,
		},
		Evals: recs,
	}
}

// judge scores a reply into its record. The finish reason has no field in
// the schema: Detail opens with "finish=<reason>" when it is not "stop",
// and the metric finish_length is 1 when the token cap ended the reply.
func judge(rec *tape.EvalRecord, it kogen.Item, finish string) {
	res := kogen.Score(it, rec.Content, finish)
	rec.Scores, rec.Metrics, rec.Detail = res.Scores, res.Metrics, res.Detail
	rec.Metrics["finish_length"] = 0
	if finish == "length" {
		rec.Metrics["finish_length"] = 1
	}
	if finish != "stop" {
		f := finish
		if f == "" {
			f = "none"
		}
		rec.Detail = strings.TrimSpace("finish=" + f + " " + rec.Detail)
	}
}

var finishRe = regexp.MustCompile(`^finish=(\S+)`)

// recordFinish reads a record's finish reason back from its Detail.
func recordFinish(rec tape.EvalRecord) string {
	if m := finishRe.FindStringSubmatch(rec.Detail); m != nil {
		if m[1] == "none" {
			return ""
		}
		return m[1]
	}
	return "stop"
}

// requestPrompt is the user message a record's request carried.
func requestPrompt(body []byte) (string, error) {
	var req struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Messages) != 1 {
		return "", fmt.Errorf("not a one-message chat request")
	}
	return req.Messages[0].Content, nil
}

// rescoreTape judges an old tape's replies with today's rules. A record
// whose item is not in the set, or whose prompt is not the item's, is not
// scored: it becomes an error record naming why.
func rescoreTape(old *tape.Tape, cfg config, w io.Writer) *tape.Tape {
	byID := map[string]kogen.Item{}
	for _, it := range cfg.items {
		byID[it.ID] = it
	}
	var recs []tape.EvalRecord
	for _, r := range old.Evals {
		if r.Suite != suite {
			continue
		}
		it, ok := byID[r.ItemID]
		if !ok {
			continue // not selected, or not in this item file
		}
		rec := r
		rec.Index = len(recs)
		if r.Error != "" {
			fmt.Fprintf(w, "%-9s %-6s ERROR  %s\n", it.ID, it.Family, r.Error)
			recs = append(recs, rec)
			continue
		}
		prompt, err := requestPrompt(r.Request)
		if err != nil || prompt != it.Prompt {
			rec.Scores, rec.Metrics, rec.Detail = nil, nil, ""
			rec.Error = fmt.Sprintf("the tape's prompt is not item %s's in %s: not scored", it.ID, cfg.set.Revision)
			fmt.Fprintf(w, "%-9s %-6s ERROR  %s\n", it.ID, it.Family, rec.Error)
			recs = append(recs, rec)
			continue
		}
		finish := recordFinish(r)
		judge(&rec, it, finish)
		fmt.Fprintln(w, itemLine(it, rec, finish))
		recs = append(recs, rec)
	}
	sum := summarize(recs, cfg.set)
	printSummary(w, sum, recs)
	tp := *old
	tp.Summary.Eval = sum
	tp.Evals = recs
	return &tp
}

type reply struct {
	content, reasoning, finish     string
	promptTokens, completionTokens int
	thinkLeak                      bool
}

// stopped says whether err is ask's stop: the ctx's own error, which is all ask
// returns for a request the stop cut. An item's failure (a status the server
// answered, a reply that is no chat completion) is not one, whenever the stop
// came: it is the item's error record (recgap6, 2026-12-06).
func stopped(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err())
}

// ask posts one body and reads the first choice, retrying a transport
// failure or a 429/502/503/504 after each of retrySleeps; any other status
// ends the item. Invalid UTF-8 in the reply decodes to U+FFFD, which the
// health census counts.
//
// A stop is returned (as ctx.Err()) only for a request it cut: a transport
// failure under a ctx that ended (server.ClientCancelled, the rule of every
// stoppable request here), or the wait before a retry. A status the server
// answered is the item's own result, a 4xx that arrived just before the stop
// included, and a 200 answered as the stop arrived is an answer.
func ask(ctx context.Context, client *http.Client, url string, body []byte, timeout time.Duration, sleep func(time.Duration), say func(string)) (reply, error) {
	var last string
	for attempt := 0; attempt <= len(retrySleeps); attempt++ {
		raw, status, err := post(ctx, client, url, body, timeout)
		switch {
		case err != nil && server.ClientCancelled(ctx, err):
			if cause := ctx.Err(); cause != nil {
				return reply{}, cause
			}
			return reply{}, err
		case err != nil:
			last = err.Error()
		case status == http.StatusTooManyRequests || status == http.StatusBadGateway ||
			status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout:
			last = fmt.Sprintf("HTTP %d: %s", status, clip(string(raw), 200))
		case status != http.StatusOK:
			return reply{}, fmt.Errorf("HTTP %d: %s", status, clip(string(raw), 200))
		default:
			return readReply(raw)
		}
		if attempt < len(retrySleeps) {
			say(fmt.Sprintf("retry %d/%d in %s: %s", attempt+1, len(retrySleeps), retrySleeps[attempt], last))
			if sleep != nil {
				sleep(retrySleeps[attempt])
				// the stop in the wait is the stop's, as in the real wait below:
				// the item never got its answer
				if ctx.Err() != nil {
					return reply{}, ctx.Err()
				}
			} else {
				t := time.NewTimer(retrySleeps[attempt])
				select {
				case <-t.C:
				case <-ctx.Done():
					t.Stop()
					return reply{}, ctx.Err()
				}
			}
		}
	}
	return reply{}, fmt.Errorf("gave up after %d tries: %s", len(retrySleeps)+1, last)
}

func post(ctx context.Context, client *http.Client, url string, body []byte, timeout time.Duration) ([]byte, int, error) {
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return raw, resp.StatusCode, err
}

func readReply(raw []byte) (reply, error) {
	var cr struct {
		Choices []struct {
			Message struct {
				Content          *string `json:"content"`
				ReasoningContent *string `json:"reasoning_content"`
				Reasoning        *string `json:"reasoning"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &cr); err != nil {
		return reply{}, fmt.Errorf("not a chat completion: %v", err)
	}
	if len(cr.Choices) == 0 {
		return reply{}, errors.New("no choices in the response: " + clip(string(raw), 200))
	}
	ch := cr.Choices[0]
	r := reply{finish: ch.FinishReason, promptTokens: cr.Usage.PromptTokens, completionTokens: cr.Usage.CompletionTokens}
	if ch.Message.Content != nil {
		r.content = *ch.Message.Content
	}
	for _, f := range []*string{ch.Message.ReasoningContent, ch.Message.Reasoning} {
		if f != nil && *f != "" {
			r.reasoning = *f
			break
		}
	}
	r.thinkLeak = r.reasoning != "" || strings.Contains(r.content, "<think") || strings.Contains(r.content, "</think>")
	return r, nil
}

// keyMetrics are the metrics an item line prints, by family.
var keyMetrics = map[string][]string{
	kogen.Stay:   {"leak_runs", "annotation_runs", "hangul_share"},
	kogen.Follow: {"instruction_share", "register_share"},
	kogen.Facts:  {"facts_kept", "facts_total", "unsupported_numbers", "facts_swapped", "summary_chars"},
	kogen.Clean:  {"seq_rep_4", "tail_loop", "cut_end"},
}

func itemLine(it kogen.Item, rec tape.EvalRecord, finish string) string {
	var b strings.Builder
	verdict := "FAIL"
	if rec.Scores[it.Family] {
		verdict = "pass"
	}
	fmt.Fprintf(&b, "%-9s %-6s %s ", it.ID, it.Family, verdict)
	for _, n := range []string{kogen.Stay, kogen.Follow, kogen.Facts, kogen.Clean, kogen.Health} {
		if ok, has := rec.Scores[n]; has {
			fmt.Fprintf(&b, " %s=%s", n, map[bool]string{true: "ok", false: "x"}[ok])
		}
	}
	b.WriteString(" |")
	keys := keyMetrics[it.Family]
	if it.Family != kogen.Stay {
		keys = append(append([]string(nil), keys...), "leak_runs")
	}
	for _, k := range append(keys, "byte_faults") {
		if v, ok := rec.Metrics[k]; ok {
			fmt.Fprintf(&b, " %s=%s", k, num(v))
		}
	}
	if finish != "stop" {
		fmt.Fprintf(&b, " finish=%s", map[bool]string{true: "none", false: finish}[finish == ""])
	}
	if d := strings.TrimSpace(finishRe.ReplaceAllString(rec.Detail, "")); d != "" {
		b.WriteString(" | " + clip(d, 160))
	}
	return b.String()
}

// summarize makes the suite's rows: one over every item and one per family
// (each item judged by its own family's scorer), then the verdicts every
// reply gets (stay, clean, health) over all answered items as variant rows.
func summarize(recs []tape.EvalRecord, set kogen.ItemSet) *tape.EvalSummary {
	row := func(family, variant string, pick func(tape.EvalRecord) (bool, bool)) tape.EvalSuiteSummary {
		s := tape.EvalSuiteSummary{Suite: suite, Variant: variant, Family: family, DataRevision: set.Revision, DataSHA256: set.SHA256}
		sums := map[string]float64{}
		for _, r := range recs {
			if family != "" && r.Family != family {
				continue
			}
			if r.Error != "" {
				s.Errors++
				continue
			}
			if r.ThinkLeak {
				s.ThinkLeak++
			}
			ok, counted := pick(r)
			if !counted {
				continue
			}
			s.N++
			if ok {
				s.Correct++
			}
			for k, v := range r.Metrics {
				sums[k] += v
			}
		}
		s.WilsonLo, s.WilsonHi = eval.Wilson(s.Correct, s.N)
		if s.N > 0 {
			s.Metrics = map[string]float64{}
			for k, v := range sums {
				s.Metrics[k] = v / float64(s.N)
			}
		}
		return s
	}
	own := func(r tape.EvalRecord) (bool, bool) { ok, has := r.Scores[r.Family]; return ok, has }
	sum := &tape.EvalSummary{Temperature: 0, Thinking: "off"}
	sum.Suites = append(sum.Suites, row("", "", own))
	for _, f := range kogen.Families {
		sum.Suites = append(sum.Suites, row(f, "", own))
	}
	for _, v := range []string{kogen.Stay, kogen.Clean, kogen.Health} {
		sum.Suites = append(sum.Suites, row("", v, func(r tape.EvalRecord) (bool, bool) { ok, has := r.Scores[v]; return ok, has }))
	}
	return sum
}

func printSummary(w io.Writer, sum *tape.EvalSummary, recs []tape.EvalRecord) {
	fmt.Fprintln(w)
	for _, s := range sum.Suites {
		if s.Variant == kogen.Health || s.N == 0 && s.Errors == 0 {
			continue
		}
		name := s.Family
		switch {
		case s.Family == "" && s.Variant == "":
			name = "all"
		case s.Variant != "":
			name = s.Variant + "@all"
		}
		fmt.Fprintf(w, "%-11s %2d/%-2d  %5.1f%%  [%5.1f, %5.1f]%s\n", name, s.Correct, s.N, pct(s.Correct, s.N),
			math.Max(s.WilsonLo*100, 0), s.WilsonHi*100, errNote(s.Errors))
	}
	fmt.Fprintln(w, leakLine(recs))
	for _, s := range sum.Suites {
		if s.Variant != kogen.Health {
			continue
		}
		faults := s.Metrics["byte_faults"] * float64(s.N)
		fmt.Fprintf(w, "engine health: byte_faults %s over %d replies, %d replies clean%s\n", num(faults), s.N, s.Correct, errNote(s.Errors))
	}
}

// leakLine counts the replies holding at least one leak run, over every
// answered reply and apart for the stay family and the rest: a leak in a
// summary or a letter is the same drift the stay row asks for.
func leakLine(recs []tape.EvalRecord) string {
	var all, allN, stay, stayN, runs int
	for _, r := range recs {
		if r.Error != "" || r.Metrics == nil {
			continue
		}
		leak := r.Metrics["leak_runs"] > 0
		runs += int(r.Metrics["leak_runs"])
		allN++
		if r.Family == kogen.Stay {
			stayN++
		}
		if leak {
			all++
			if r.Family == kogen.Stay {
				stay++
			}
		}
	}
	return fmt.Sprintf("leaks: %d/%d replies with a leak run (%d runs); stay %d/%d, other families %d/%d",
		all, allN, runs, stay, stayN, all-stay, allN-stayN)
}

func pct(k, n int) float64 {
	if n == 0 {
		return 0
	}
	return 100 * float64(k) / float64(n)
}

func errNote(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("  (%d without an answer, not counted)", n)
}

func num(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.3f", v)
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
