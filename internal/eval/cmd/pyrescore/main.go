// Command pyrescore is the proof that toktape's eval scorers are modelbench's:
// it re-scores every stored reply of modelbench's results directory with the Go
// scorers (no server, no model) and prints the table summary.py prints for the
// same directory, so the two can be diffed.
//
//	pyrescore --data-dir <modelbench/data> [--code --python P] <results dir> [--paired TAG_A TAG_B]
//
// A multiple-choice reply is re-scored from its stored text and the item in
// the data file (the option count is not in the results). A HumanEval reply is
// re-extracted; with --code its base and plus tests are run again, under a
// macOS seatbelt profile that denies the network and every write outside a
// temp directory (this instrument only: toktape eval itself refuses the code
// suite on macOS without a container). Every disagreement with the stored
// verdict is listed on stderr and ends the run with exit code 1.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/eval"
)

// stored is a record of modelbench's results as the Go side reads it.
type stored struct {
	ID               string          `json:"id"`
	Error            *string         `json:"error"`
	Completion       string          `json:"completion"`
	Parsed           *string         `json:"parsed"`
	Correct          *bool           `json:"correct"`
	ParseFail        *bool           `json:"parse_fail"`
	CodeSource       string          `json:"code_source"`
	NoBlock          *bool           `json:"no_block"`
	PassedBase       *bool           `json:"passed_base"`
	PassedPlus       *bool           `json:"passed_plus"`
	BaseStatus       string          `json:"base_status"`
	PlusStatus       string          `json:"plus_status"`
	ThinkLeak        bool            `json:"think_leak"`
	CompletionTokens *int            `json:"completion_tokens"`
	Timings          json.RawMessage `json:"timings"`
}

// scored is a record after the Go scorers: what the table reads.
type scored struct {
	rec        stored
	errored    bool
	correct    bool // the table's verdict (plus tests for humaneval)
	base, plus bool
	parseFail  bool
	noBlock    bool
	timings    map[string]float64
}

type results map[string]map[string][]stored // tag -> task -> records, in id first-seen order

var tasks = []string{"kmmlu", "mmlupro", "humaneval"}

func load(dir string) (results, error) {
	out := results{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var tags []string
	for _, e := range entries {
		if e.IsDir() {
			tags = append(tags, e.Name())
		}
	}
	sort.Strings(tags)
	for _, tag := range tags {
		for _, task := range tasks {
			f, err := os.Open(filepath.Join(dir, tag, task+".jsonl"))
			if err != nil {
				continue
			}
			var recs []stored
			index := map[string]int{}
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 1<<20), 1<<26)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				var r stored
				if json.Unmarshal([]byte(line), &r) != nil {
					continue // summary.py skips an unparsable line too
				}
				if i, ok := index[r.ID]; ok {
					recs[i] = r // a later line for an id wins, in place
				} else {
					index[r.ID] = len(recs)
					recs = append(recs, r)
				}
			}
			f.Close()
			if out[tag] == nil {
				out[tag] = map[string][]stored{}
			}
			out[tag][task] = recs
		}
	}
	return out, nil
}

type rescorer struct {
	data       map[string]*eval.Dataset
	runCode    bool
	sandbox    eval.Sandbox
	mismatches []string
	testTO     time.Duration
}

func (rs *rescorer) mismatch(tag, task, id, format string, args ...any) {
	rs.mismatches = append(rs.mismatches, fmt.Sprintf("%s %s %s: %s", tag, task, id, fmt.Sprintf(format, args...)))
}

func (rs *rescorer) rescore(ctx context.Context, tag, task string, recs []stored) ([]scored, error) {
	d := rs.data[task]
	mc := map[string]eval.MCItem{}
	he := map[string]eval.HEItem{}
	for _, it := range d.MC {
		mc[it.ID] = it
	}
	for _, it := range d.HE {
		he[it.ID] = it
	}
	out := make([]scored, 0, len(recs))
	for _, r := range recs {
		s := scored{rec: r}
		if r.Error != nil {
			s.errored = true
			out = append(out, s)
			continue
		}
		s.timings = timingsOf(r.Timings)
		switch task {
		case "humaneval":
			it, ok := he[r.ID]
			if !ok {
				return nil, fmt.Errorf("%s humaneval %s is not in the data directory", tag, r.ID)
			}
			code, source := eval.ExtractCode(r.Completion, it.EntryPoint)
			s.noBlock = source == eval.CodeWholeText
			if source != r.CodeSource || (r.NoBlock != nil && s.noBlock != *r.NoBlock) {
				rs.mismatch(tag, task, r.ID, "code source %s, stored %s", source, r.CodeSource)
			}
			s.base, s.plus = r.PassedBase != nil && *r.PassedBase, r.PassedPlus != nil && *r.PassedPlus
			if rs.runCode {
				for _, w := range []struct {
					name   string
					test   string
					into   *bool
					want   *bool
					status string
				}{{"base", it.TestBase, &s.base, r.PassedBase, r.BaseStatus}, {"plus", it.TestPlus, &s.plus, r.PassedPlus, r.PlusStatus}} {
					marker := eval.NewMarker()
					res, err := rs.sandbox.Run(ctx, eval.BuildProgram(it, code, w.test, marker), rs.testTO)
					if err != nil {
						return nil, err
					}
					out := eval.OutcomeOf(res, marker)
					*w.into = out.Pass
					if w.want != nil && out.Pass != *w.want {
						rs.mismatch(tag, task, r.ID, "%s tests %v (%s), stored %v (%s)", w.name, out.Pass, out.Status, *w.want, w.status)
					}
				}
			}
			s.correct = s.plus
		default:
			it, ok := mc[r.ID]
			if !ok {
				return nil, fmt.Errorf("%s %s %s is not in the data directory", tag, task, r.ID)
			}
			letter := eval.ExtractLetter(r.Completion, len(it.Options))
			s.parseFail, s.correct = letter == "", letter == it.Answer
			storedLetter := ""
			if r.Parsed != nil {
				storedLetter = *r.Parsed
			}
			if letter != storedLetter {
				rs.mismatch(tag, task, r.ID, "letter %q, stored %q (reply %q)", letter, storedLetter, r.Completion)
			}
			if r.Correct != nil && *r.Correct != s.correct {
				rs.mismatch(tag, task, r.ID, "correct %v, stored %v", s.correct, *r.Correct)
			}
			if r.ParseFail != nil && *r.ParseFail != s.parseFail {
				rs.mismatch(tag, task, r.ID, "parse_fail %v, stored %v", s.parseFail, *r.ParseFail)
			}
		}
		out = append(out, s)
	}
	return out, nil
}

func timingsOf(raw json.RawMessage) map[string]float64 {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	out := map[string]float64{}
	for k, v := range m {
		if f, ok := v.(float64); ok {
			out[k] = f
		}
	}
	return out
}

// speed is summary.py _speed: token-weighted tok/s over the records that have
// both the count and the time.
func speed(recs []scored, nKey, msKey string) string {
	var n, ms float64
	for _, r := range recs {
		t := r.timings
		if t[nKey] > 0 && t[msKey] > 0 {
			n += t[nKey]
			ms += t[msKey]
		}
	}
	if ms == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", n/ms*1000)
}

var header = []string{"model", "task", "n", "acc", "95 % CI (Wilson)", "parse_fail", "err", "think_leak",
	"mean compl tok", "decode tok/s", "prefill tok/s"}

func row(tag, label string, good []scored, errs, k, fail int) []string {
	n := len(good)
	lo, hi := eval.Wilson(k, n)
	acc, ci := "-", "-"
	if n > 0 {
		acc = fmt.Sprintf("%.1f %%", 100*float64(k)/float64(n))
		ci = fmt.Sprintf("[%.1f, %.1f]", 100*lo, 100*hi)
	}
	var toks, nt int
	leaks := 0
	for _, r := range good {
		if r.rec.CompletionTokens != nil {
			toks += *r.rec.CompletionTokens
			nt++
		}
		if r.rec.ThinkLeak {
			leaks++
		}
	}
	mean := "-"
	if nt > 0 {
		mean = fmt.Sprintf("%.1f", float64(toks)/float64(nt))
	}
	return []string{tag, label, fmt.Sprint(n), acc, ci, fmt.Sprint(fail), fmt.Sprint(errs), fmt.Sprint(leaks), mean,
		speed(good, "predicted_n", "predicted_ms"), speed(good, "prompt_n", "prompt_ms")}
}

func table(tags []string, all map[string]map[string][]scored) string {
	var rows [][]string
	for _, tag := range tags {
		for _, task := range tasks {
			recs, ok := all[tag][task]
			if !ok {
				continue
			}
			var good []scored
			for _, r := range recs {
				if !r.errored {
					good = append(good, r)
				}
			}
			errs := len(recs) - len(good)
			if task == "humaneval" {
				base, plus, fail := 0, 0, 0
				for _, r := range good {
					if r.base {
						base++
					}
					if r.plus {
						plus++
					}
					if r.noBlock {
						fail++
					}
				}
				rows = append(rows, row(tag, "humaneval (base)", good, errs, base, fail), row(tag, "humaneval+ (plus)", good, errs, plus, fail))
				continue
			}
			k, fail := 0, 0
			for _, r := range good {
				if r.correct {
					k++
				}
				if r.parseFail {
					fail++
				}
			}
			rows = append(rows, row(tag, task, good, errs, k, fail))
		}
	}
	var b strings.Builder
	b.WriteString("| " + strings.Join(header, " | ") + " |\n|")
	for range header {
		b.WriteString("---|")
	}
	b.WriteString("\n")
	b.WriteString(strings.TrimSuffix(joinRows(rows), "\n"))
	return b.String()
}

func joinRows(rows [][]string) string {
	lines := make([]string, len(rows))
	for i, r := range rows {
		lines[i] = "| " + strings.Join(r, " | ") + " |"
	}
	return strings.Join(lines, "\n")
}

func verdicts(recs []scored) map[string]bool {
	out := map[string]bool{}
	for _, r := range recs {
		if !r.errored {
			out[r.rec.ID] = r.correct
		}
	}
	return out
}

func main() {
	dataDir := flag.String("data-dir", "", "modelbench's data directory (kmmlu.jsonl, mmlupro.jsonl, humaneval.jsonl)")
	code := flag.Bool("code", false, "run HumanEval's tests again (macOS seatbelt, no network, writes only in a temp dir)")
	python := flag.String("python", "python3", "interpreter for --code (it needs numpy)")
	testTimeout := flag.Duration("test-timeout", 20*time.Second, "per test run")
	pairedA := flag.String("paired-a", "", "paired comparison: tag A")
	pairedB := flag.String("paired-b", "", "paired comparison: tag B")
	flag.Parse()
	if flag.NArg() != 1 || *dataDir == "" {
		fmt.Fprintln(os.Stderr, "usage: pyrescore --data-dir DIR [--code --python P] [--paired-a A --paired-b B] RESULTS_DIR")
		os.Exit(64)
	}
	ctx := context.Background()
	loaded, err := load(flag.Arg(0))
	if err != nil {
		fatal(err)
	}
	rs := &rescorer{data: map[string]*eval.Dataset{}, runCode: *code, testTO: *testTimeout}
	for _, task := range tasks {
		d, err := eval.LoadDir(*dataDir, task)
		if err != nil {
			fatal(err)
		}
		rs.data[task] = d
	}
	if *code {
		sb, err := newSeatbelt(*python)
		if err != nil {
			fatal(err)
		}
		rs.sandbox = sb
	}
	var tags []string
	for t := range loaded {
		tags = append(tags, t)
	}
	sort.Strings(tags)
	all := map[string]map[string][]scored{}
	total := 0
	for _, tag := range tags {
		all[tag] = map[string][]scored{}
		for _, task := range tasks {
			recs, ok := loaded[tag][task]
			if !ok {
				continue
			}
			sc, err := rs.rescore(ctx, tag, task, recs)
			if err != nil {
				fatal(err)
			}
			all[tag][task] = sc
			total += len(sc)
			fmt.Fprintf(os.Stderr, "pyrescore: %s %s: %d replies re-scored\n", tag, task, len(sc))
		}
	}
	fmt.Println(table(tags, all))
	if *pairedA != "" || *pairedB != "" {
		a, b := *pairedA, *pairedB
		for _, t := range []string{a, b} {
			if all[t] == nil {
				fatal(fmt.Errorf("no results for tag %q", t))
			}
		}
		var prs []eval.PairedRow
		for _, task := range tasks {
			ra, oka := all[a][task]
			rb, okb := all[b][task]
			if !oka || !okb {
				continue
			}
			if r, ok := eval.PairedRowOf(task, verdicts(ra), verdicts(rb)); ok {
				prs = append(prs, r)
			}
		}
		fmt.Println()
		fmt.Println(eval.PairedTable(a, b, prs))
	}
	fmt.Fprintf(os.Stderr, "pyrescore: %d replies re-scored, %d disagree with the stored verdict\n", total, len(rs.mismatches))
	for _, m := range rs.mismatches {
		fmt.Fprintln(os.Stderr, "  MISMATCH "+m)
	}
	if len(rs.mismatches) > 0 {
		os.Exit(1)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "pyrescore:", err)
	os.Exit(1)
}
