package eval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/midagedev/toktape/internal/eval/toolcall"
	"github.com/midagedev/toktape/internal/kogen"
)

// The suites. A suite is a fixed list of items: the same file of items asked
// of two engines is what makes their tapes comparable item by item.
const (
	SuiteKMMLU     = "kmmlu"
	SuiteMMLUPro   = "mmlupro"
	SuiteHumanEval = "humaneval"
	// SuiteKogen is the Korean generation suite (internal/kogen): not in the
	// default set, asked for by name.
	SuiteKogen = "kogen"
	// SuiteTools is the tool-call suite (internal/eval/toolcall): asked for by
	// name too.
	SuiteTools = "tools"
)

// Suites lists the suites a run asks by default, in order.
var Suites = []string{SuiteKMMLU, SuiteMMLUPro, SuiteHumanEval}

// AllSuites lists every suite this build can run: the default set and the
// ones asked for by name.
var AllSuites = []string{SuiteKMMLU, SuiteMMLUPro, SuiteHumanEval, SuiteKogen, SuiteTools}

// KnownSuite reports whether name is a suite this build can run.
func KnownSuite(name string) bool {
	for _, s := range AllSuites {
		if s == name {
			return true
		}
	}
	return false
}

// MCItem is one multiple-choice question.
type MCItem struct {
	ID string
	// Group is the subject (KMMLU) or category (MMLU-Pro) the item was
	// sampled from; it is the "subject" or "category" key of the data file.
	Group    string
	Question string
	Options  []string
	Answer   string // the gold letter
}

// mcRow is MCItem as the data files write it.
type mcRow struct {
	ID       string   `json:"id"`
	Subject  string   `json:"subject"`
	Category string   `json:"category"`
	Question string   `json:"question"`
	Options  []string `json:"options"`
	Answer   string   `json:"answer"`
}

// HEItem is one HumanEval task with both test sets.
type HEItem struct {
	ID         string `json:"id"`
	Prompt     string `json:"prompt"`
	EntryPoint string `json:"entry_point"`
	Canonical  string `json:"canonical"`
	TestPlus   string `json:"test_plus"`
	TestBase   string `json:"test_base"`
}

// Dataset is one suite's items and what identifies them.
type Dataset struct {
	Suite string
	MC    []MCItem        // kmmlu, mmlupro
	HE    []HEItem        // humaneval
	KG    []kogen.Item    // kogen
	TC    []toolcall.Item // tools
	// Revision names the upstream datasets and their revisions the items
	// were sampled from, "" for a prepared directory without a manifest.
	Revision string
	// SHA256 is the hash of the suite's canonical JSONL (the file
	// fetch_data.py wrote): two tapes compare only when it is equal.
	SHA256 string
	// Origin says where the items came from: "fetched" or the directory.
	Origin string
}

// Len is the number of items.
func (d *Dataset) Len() int {
	switch d.Suite {
	case SuiteHumanEval:
		return len(d.HE)
	case SuiteKogen:
		return len(d.KG)
	case SuiteTools:
		return len(d.TC)
	}
	return len(d.MC)
}

// Limit keeps the first n items (a mixed subset: the files are a seeded
// shuffle of the sample); n <= 0 keeps all.
func (d *Dataset) Limit(n int) {
	if n <= 0 {
		return
	}
	if len(d.MC) > n {
		d.MC = d.MC[:n]
	}
	if len(d.HE) > n {
		d.HE = d.HE[:n]
	}
	if len(d.KG) > n {
		d.KG = d.KG[:n]
	}
	if len(d.TC) > n {
		d.TC = d.TC[:n]
	}
}

func groupKey(suite string) string {
	if suite == SuiteMMLUPro {
		return "category"
	}
	return "subject"
}

// CanonicalMC is the JSONL fetch_data.py writes for a multiple-choice suite:
// Python's json.dumps(row, ensure_ascii=False) per line, keys in the order
// id, subject|category, question, options, answer.
func CanonicalMC(suite string, items []MCItem) []byte {
	var b []byte
	for _, it := range items {
		b = append(b, `{"id": `...)
		b = appendPyString(b, it.ID)
		b = append(b, `, "`...)
		b = append(b, groupKey(suite)...)
		b = append(b, `": `...)
		b = appendPyString(b, it.Group)
		b = append(b, `, "question": `...)
		b = appendPyString(b, it.Question)
		b = append(b, `, "options": [`...)
		for i, o := range it.Options {
			if i > 0 {
				b = append(b, ", "...)
			}
			b = appendPyString(b, o)
		}
		b = append(b, `], "answer": `...)
		b = appendPyString(b, it.Answer)
		b = append(b, "}\n"...)
	}
	return b
}

// CanonicalHE is the JSONL fetch_data.py writes for HumanEval.
func CanonicalHE(items []HEItem) []byte {
	var b []byte
	for _, it := range items {
		for i, kv := range [][2]string{{"id", it.ID}, {"prompt", it.Prompt}, {"entry_point", it.EntryPoint},
			{"canonical", it.Canonical}, {"test_plus", it.TestPlus}, {"test_base", it.TestBase}} {
			if i == 0 {
				b = append(b, '{')
			} else {
				b = append(b, ", "...)
			}
			b = append(b, '"')
			b = append(b, kv[0]...)
			b = append(b, `": `...)
			b = appendPyString(b, kv[1])
		}
		b = append(b, "}\n"...)
	}
	return b
}

// appendPyString appends s as Python's json.dumps(ensure_ascii=False) writes
// a str: quote, backslash and the five short control escapes, \u00xx for the
// other control characters, everything else (non-ASCII, DEL, U+2028) raw.
func appendPyString(b []byte, s string) []byte {
	const digits = "0123456789abcdef"
	b = append(b, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			b = append(b, '\\', '"')
		case c == '\\':
			b = append(b, '\\', '\\')
		case c == '\n':
			b = append(b, '\\', 'n')
		case c == '\r':
			b = append(b, '\\', 'r')
		case c == '\t':
			b = append(b, '\\', 't')
		case c == '\b':
			b = append(b, '\\', 'b')
		case c == '\f':
			b = append(b, '\\', 'f')
		case c < 0x20:
			b = append(b, '\\', 'u', '0', '0', digits[c>>4], digits[c&15])
		default:
			b = append(b, c)
		}
	}
	return append(b, '"')
}

// SumHex is the lowercase hex SHA-256 of b.
func SumHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// parseMC reads a multiple-choice JSONL file.
func parseMC(suite string, raw []byte) ([]MCItem, error) {
	var items []MCItem
	for n, line := range bytes.Split(raw, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r mcRow
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("%s.jsonl line %d: %w", suite, n+1, err)
		}
		group := r.Subject
		if group == "" {
			group = r.Category
		}
		if r.ID == "" || len(r.Options) < 2 || len(r.Options) > 10 || r.Answer == "" {
			return nil, fmt.Errorf("%s.jsonl line %d: an item needs an id, 2 to 10 options and an answer", suite, n+1)
		}
		items = append(items, MCItem{ID: r.ID, Group: group, Question: r.Question, Options: r.Options, Answer: r.Answer})
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%s.jsonl holds no items", suite)
	}
	return items, nil
}

// parseHE reads the HumanEval JSONL file.
func parseHE(raw []byte) ([]HEItem, error) {
	var items []HEItem
	for n, line := range bytes.Split(raw, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r HEItem
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("humaneval.jsonl line %d: %w", n+1, err)
		}
		if r.ID == "" || r.Prompt == "" || r.EntryPoint == "" || r.TestBase == "" || r.TestPlus == "" {
			return nil, fmt.Errorf("humaneval.jsonl line %d: a task needs an id, prompt, entry_point and both tests", n+1)
		}
		items = append(items, r)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("humaneval.jsonl holds no items")
	}
	return items, nil
}

// LoadDir reads a prepared directory (what fetch_data.py writes): <suite>.jsonl
// and, when present, MANIFEST.json for the revisions. The dataset's SHA256 is
// the hash of the file as it is, so a tape from the fetched data and a tape
// from a copy of it compare.
func LoadDir(dir, suite string) (*Dataset, error) {
	if !KnownSuite(suite) {
		return nil, fmt.Errorf("unknown suite %q (suites: %s)", suite, strings.Join(Suites, ", "))
	}
	path := filepath.Join(dir, suite+".jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("--data-dir: %w", err)
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%s is not UTF-8", path)
	}
	d := &Dataset{Suite: suite, SHA256: SumHex(raw), Origin: dir, Revision: manifestRevision(dir, suite)}
	if suite == SuiteHumanEval {
		d.HE, err = parseHE(raw)
	} else {
		d.MC, err = parseMC(suite, raw)
	}
	if err != nil {
		return nil, err
	}
	return d, nil
}

// manifestRevision reads the revisions MANIFEST.json records for a suite, ""
// when there is no manifest or it does not name the suite.
func manifestRevision(dir, suite string) string {
	raw, err := os.ReadFile(filepath.Join(dir, "MANIFEST.json"))
	if err != nil {
		return ""
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m[suite] == nil {
		return ""
	}
	var e struct {
		Dataset      string `json:"dataset"`
		Revision     string `json:"revision"`
		Plus         string `json:"plus"`
		PlusRevision string `json:"plus_revision"`
		Base         string `json:"base"`
		BaseRevision string `json:"base_revision"`
	}
	if json.Unmarshal(m[suite], &e) != nil {
		return ""
	}
	if suite == SuiteHumanEval {
		if e.Plus == "" || e.Base == "" {
			return ""
		}
		return e.Plus + "@" + e.PlusRevision + " + " + e.Base + "@" + e.BaseRevision
	}
	if e.Dataset == "" {
		return ""
	}
	return e.Dataset + "@" + e.Revision
}
