// Command kogensmoke sends every kogen item once to an OpenAI-compatible
// server (temperature 0, thinking off the way `toktape eval` asks for it),
// prints one line per item, the pass rate of each family with its 95 %
// Wilson interval and the engine-health line apart, and writes a tape of
// EvalRecords (suite "kogen").
//
//	kogensmoke --base-url http://127.0.0.1:8080 --model NAME --out kogen.toktape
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
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/kogen"
	"github.com/midagedev/toktape/internal/tape"
)

// maxTokens is the reply cap: high enough that a long-form answer ends by
// itself and not on the cap.
const maxTokens = 2048

const suite = "kogen"

func main() {
	base := flag.String("base-url", "http://127.0.0.1:8080", "the server's base URL")
	model := flag.String("model", "", "the model name sent in each request")
	out := flag.String("out", "", "the tape to write (default kogen-<run id>"+tape.Ext+")")
	timeout := flag.Duration("timeout", 10*time.Minute, "one request's time limit")
	flag.Parse()
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "kogensmoke: unexpected arguments %q\n", flag.Args())
		os.Exit(2)
	}
	tp, err := run(context.Background(), &http.Client{}, *base, *model, *timeout, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kogensmoke:", err)
		os.Exit(1)
	}
	path := *out
	if path == "" {
		path = "kogen-" + tp.Summary.ID + tape.Ext
	}
	if err := tape.Write(path, tp); err != nil {
		fmt.Fprintln(os.Stderr, "kogensmoke:", err)
		os.Exit(1)
	}
	fmt.Fprintln(os.Stdout, "tape:", path)
	if tp.Summary.Eval.Suites[0].Errors > 0 {
		os.Exit(3) // some item got no answer: the rates above are over fewer items
	}
}

// run asks every item and returns the tape; err is a run that could not start.
func run(ctx context.Context, client *http.Client, base, model string, timeout time.Duration, w io.Writer) (*tape.Tape, error) {
	url := strings.TrimRight(base, "/") + "/v1/chat/completions"
	items := kogen.Items()
	started := time.Now()
	recs := make([]tape.EvalRecord, 0, len(items))
	for i, it := range items {
		body := eval.RequestBody(model, it.Prompt, maxTokens)
		rec := tape.EvalRecord{Index: i, Suite: suite, ItemID: it.ID, Family: it.Family, Request: body, SentAt: time.Since(started)}
		rep, err := ask(ctx, client, url, body, timeout)
		rec.Elapsed = time.Since(started) - rec.SentAt
		if err != nil {
			rec.Error = err.Error()
			fmt.Fprintf(w, "%-9s %-6s ERROR  %s\n", it.ID, it.Family, rec.Error)
			recs = append(recs, rec)
			continue
		}
		res := kogen.Score(it, rep.content, rep.finish)
		rec.Content, rec.Reasoning, rec.ThinkLeak = rep.content, rep.reasoning, rep.thinkLeak
		rec.PromptTokens, rec.CompletionTokens = rep.promptTokens, rep.completionTokens
		rec.Scores, rec.Metrics, rec.Detail = res.Scores, res.Metrics, res.Detail
		if rep.finish != "stop" && rep.finish != "" {
			rec.Detail = strings.TrimSpace("finish=" + rep.finish + " " + rec.Detail)
		}
		fmt.Fprintln(w, itemLine(it, res, rep.finish))
		recs = append(recs, rec)
	}
	sum := summarize(recs)
	printSummary(w, sum)
	slug := model
	if slug == "" {
		slug = "kogen"
	}
	return &tape.Tape{
		Schema: tape.SchemaVersion,
		Summary: tape.RunSummary{
			ID:          started.Format("20060102-150405") + "-" + tape.SlugFromModel(slug),
			StartedAt:   started,
			FinishedAt:  time.Now(),
			Server:      tape.ServerInfo{Kind: tape.ServerOpenAI, URL: base},
			Concurrency: 1,
			Mode:        tape.ModeEval,
			Eval:        sum,
		},
		Evals: recs,
	}, nil
}

type reply struct {
	content, reasoning, finish     string
	promptTokens, completionTokens int
	thinkLeak                      bool
}

// ask posts one body and reads the first choice. Invalid UTF-8 in the
// reply decodes to U+FFFD, which the health census counts.
func ask(ctx context.Context, client *http.Client, url string, body []byte, timeout time.Duration) (reply, error) {
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return reply{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return reply{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, clip(string(raw), 200))
	}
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
	kogen.Stay:   {"hangul_share", "hanja_runes", "kana_runes"},
	kogen.Follow: {"instruction_share", "register_share"},
	kogen.Facts:  {"facts_kept", "facts_total", "unsupported_numbers"},
	kogen.Clean:  {"seq_rep_4", "tail_loop", "cut_end"},
}

func itemLine(it kogen.Item, r kogen.Result, finish string) string {
	var b strings.Builder
	verdict := "FAIL"
	if r.Pass {
		verdict = "pass"
	}
	fmt.Fprintf(&b, "%-9s %-6s %s ", it.ID, it.Family, verdict)
	names := []string{kogen.Stay, kogen.Follow, kogen.Facts, kogen.Clean, kogen.Health}
	for _, n := range names {
		if ok, has := r.Scores[n]; has {
			fmt.Fprintf(&b, " %s=%s", n, map[bool]string{true: "ok", false: "x"}[ok])
		}
	}
	b.WriteString(" |")
	for _, k := range append(keyMetrics[it.Family], "byte_faults") {
		if v, ok := r.Metrics[k]; ok {
			fmt.Fprintf(&b, " %s=%s", k, num(v))
		}
	}
	if finish != "stop" && finish != "" {
		fmt.Fprintf(&b, " finish=%s", finish)
	}
	if r.Detail != "" {
		b.WriteString(" | " + clip(r.Detail, 160))
	}
	return b.String()
}

// summarize makes the suite's rows: one per family (its items, its own
// verdict), then the verdicts every reply gets (stay, clean, health) over
// all answered items as variant rows.
func summarize(recs []tape.EvalRecord) *tape.EvalSummary {
	row := func(family, variant string, pick func(tape.EvalRecord) (bool, bool)) tape.EvalSuiteSummary {
		s := tape.EvalSuiteSummary{Suite: suite, Variant: variant, Family: family, DataRevision: kogen.Revision, DataSHA256: kogen.SHA256}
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
		v := v
		sum.Suites = append(sum.Suites, row("", v, func(r tape.EvalRecord) (bool, bool) { ok, has := r.Scores[v]; return ok, has }))
	}
	return sum
}

func printSummary(w io.Writer, sum *tape.EvalSummary) {
	fmt.Fprintln(w)
	for _, s := range sum.Suites {
		name := s.Family
		switch {
		case s.Family == "" && s.Variant == "":
			name = "all"
		case s.Variant != "":
			name = s.Variant + "@all"
		}
		if s.Variant == kogen.Health {
			continue
		}
		fmt.Fprintf(w, "%-11s %2d/%-2d  %5.1f%%  [%5.1f, %5.1f]%s\n", name, s.Correct, s.N, pct(s.Correct, s.N),
			math.Max(s.WilsonLo*100, 0), s.WilsonHi*100, errNote(s.Errors))
	}
	for _, s := range sum.Suites {
		if s.Variant != kogen.Health {
			continue
		}
		faults := s.Metrics["byte_faults"] * float64(s.N)
		fmt.Fprintf(w, "engine health: byte_faults %s over %d replies, %d replies clean%s\n", num(faults), s.N, s.Correct, errNote(s.Errors))
	}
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
