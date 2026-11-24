package eval

import (
	"bufio"
	"encoding/json"
	"os"
	"testing"
)

// The testdata are replies stored in modelbench's py-results with what its
// Python extractors read from them: every distinct multiple-choice reply of
// the four runs (80) and ten HumanEval replies. They keep the Go scorer on the
// Python one's verdicts without the full table (internal/eval/cmd/pyrescore
// re-scores all 3,808).
func eachLine(t *testing.T, path string, each func(raw []byte)) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		each(append([]byte(nil), sc.Bytes()...))
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestExtractLetterOnStoredReplies(t *testing.T) {
	n := 0
	eachLine(t, "testdata/replies_mc.jsonl", func(raw []byte) {
		var r struct {
			Task       string  `json:"task"`
			Completion string  `json:"completion"`
			Parsed     *string `json:"parsed"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		opts := 4
		if r.Task == "mmlupro" {
			opts = 10
		}
		want := ""
		if r.Parsed != nil {
			want = *r.Parsed
		}
		if got := ExtractLetter(r.Completion, opts); got != want {
			t.Errorf("%s reply %q: got %q, modelbench read %q", r.Task, r.Completion, got, want)
		}
		n++
	})
	if n != 80 {
		t.Errorf("%d replies in the testdata, want 80", n)
	}
}

func TestExtractCodeOnStoredReplies(t *testing.T) {
	n := 0
	eachLine(t, "testdata/replies_code.jsonl", func(raw []byte) {
		var r struct {
			ID, EntryPoint, Completion, Code, Source string
		}
		var m map[string]string
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		r.ID, r.EntryPoint, r.Completion, r.Code, r.Source = m["id"], m["entry_point"], m["completion"], m["code"], m["source"]
		code, src := ExtractCode(r.Completion, r.EntryPoint)
		if code != r.Code || src != r.Source {
			t.Errorf("%s: got source %q and %d bytes, modelbench read %q and %d bytes", r.ID, src, len(code), r.Source, len(r.Code))
		}
		n++
	})
	if n != 10 {
		t.Errorf("%d replies in the testdata, want 10", n)
	}
}
