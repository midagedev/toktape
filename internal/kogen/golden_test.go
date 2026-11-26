package kogen

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The golden set: hand-labelled sentences and replies, one file per scorer.
// Every label is what a Korean reader decides, written before the rules; a
// case the rule table cannot decide is labelled skip with its reason. Each
// test fails on any disagreement and logs its agreement count.

func readGolden[T any](t *testing.T, name string) []T {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "golden", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for line := 1; sc.Scan(); line++ {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			t.Fatalf("%s:%d: %v", name, line, err)
		}
		out = append(out, v)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func agreement(t *testing.T, scorer string, agree, total int) {
	t.Helper()
	t.Logf("golden %-8s agree %d/%d", scorer, agree, total)
}

func TestGoldenRegister(t *testing.T) {
	type row struct {
		S    string `json:"s"`
		Want string `json:"want"`
		Why  string `json:"why"`
	}
	rows := readGolden[row](t, "register.jsonl")
	agree := 0
	counts := map[string]int{}
	for i, r := range rows {
		counts[r.Want]++
		us := units(prose(r.S))
		if len(us) != 1 {
			t.Errorf("register.jsonl:%d %q: split into %d units, want one (%s)", i+1, r.S, len(us), r.Why)
			continue
		}
		if got := registerOf(us[0].text); got != r.Want {
			t.Errorf("register.jsonl:%d %q: got %s, want %s (%s)", i+1, r.S, got, r.Want, r.Why)
			continue
		}
		agree++
	}
	agreement(t, "register", agree, len(rows))
	t.Logf("golden register labels: hapsyo %d, haeyo %d, hae %d, skip %d", counts[RegHapsyo], counts[RegHaeyo], counts[RegHae], counts[RegSkip])
	if len(rows) < 120 {
		t.Errorf("register golden has %d sentences, want at least 120", len(rows))
	}
}

func TestGoldenFollow(t *testing.T) {
	type row struct {
		Reply string     `json:"reply"`
		C     Constraint `json:"c"`
		Want  bool       `json:"want"`
		Why   string     `json:"why"`
	}
	rows := readGolden[row](t, "follow.jsonl")
	agree := 0
	for i, r := range rows {
		got, d := checkConstraint(r.C, r.Reply, map[string]float64{})
		if got != r.Want {
			t.Errorf("follow.jsonl:%d %s: got %v (%s), want %v (%s)", i+1, r.C.Kind, got, d, r.Want, r.Why)
			continue
		}
		agree++
	}
	agreement(t, "follow", agree, len(rows))
}

func TestGoldenStay(t *testing.T) {
	type row struct {
		Reply  string   `json:"reply"`
		Prompt string   `json:"prompt"`
		Allow  []string `json:"allow"`
		Cites  []string `json:"cites"`
		Want   bool     `json:"want"`
		Leaks  int      `json:"leaks"`
		Annots int      `json:"annots"`
		Src    string   `json:"src"`
		Skip   string   `json:"skip"`
		Why    string   `json:"why"`
	}
	rows := readGolden[row](t, "stay.jsonl")
	agree, total, skips, tapes := 0, 0, 0, 0
	for i, r := range rows {
		if r.Src != "stage1" && r.Src != "hand" {
			tapes++
		}
		if r.Skip != "" {
			skips++ // a reader's label the rules cannot reach: logged, not held
			m := map[string]float64{}
			got, _ := scoreStay(Item{Prompt: r.Prompt, Allow: r.Allow, Cites: r.Cites}, r.Reply, m)
			t.Logf("stay.jsonl:%d skip (rule says %v, reader %v): %s", i+1, got, r.Want, r.Skip)
			continue
		}
		total++
		m := map[string]float64{}
		got, d := scoreStay(Item{Prompt: r.Prompt, Allow: r.Allow, Cites: r.Cites}, r.Reply, m)
		if got != r.Want || int(m["leak_runs"]) != r.Leaks || int(m["annotation_runs"]) != r.Annots {
			t.Errorf("stay.jsonl:%d: got %v leaks %v annots %v (%s), want %v leaks %d annots %d (%s)",
				i+1, got, m["leak_runs"], m["annotation_runs"], d, r.Want, r.Leaks, r.Annots, r.Why)
			continue
		}
		agree++
	}
	agreement(t, "stay", agree, total)
	t.Logf("golden stay: %d rows from the stage-1 tapes, %d skip", tapes, skips)
	if total < 30 || tapes < 60 {
		t.Errorf("stay golden has %d held replies and %d tape rows, want at least 30 and 60", total, tapes)
	}
}

func TestGoldenFacts(t *testing.T) {
	type row struct {
		Case        string      `json:"case"`
		Item        string      `json:"item"` // a reply to an embedded item, by id
		Prompt      string      `json:"prompt"`
		Source      string      `json:"source"`
		Facts       []Fact      `json:"facts"`
		Limit       *Constraint `json:"limit"`
		Reply       string      `json:"reply"`
		Kept        int         `json:"kept"`
		Unsupported int         `json:"unsupported"`
		Swapped     int         `json:"swapped"`
		Over        bool        `json:"over"`
		Pass        bool        `json:"pass"`
		Skip        string      `json:"skip"`
		Why         string      `json:"why"`
	}
	rows := readGolden[row](t, "facts.jsonl")
	cases := map[string]Item{}
	agree, total := 0, 0
	for i, r := range rows {
		if r.Facts != nil {
			for _, f := range r.Facts {
				if err := checkFact(f); err != nil {
					t.Fatalf("facts.jsonl:%d case %s fact %s: %v", i+1, r.Case, f.ID, err)
				}
			}
			if err := checkWith(r.Facts); err != nil {
				t.Fatalf("facts.jsonl:%d case %s: %v", i+1, r.Case, err)
			}
			cases[r.Case] = Item{ID: r.Case, Family: Facts, Prompt: r.Prompt, Source: r.Source, Facts: r.Facts, Limit: r.Limit}
			continue
		}
		it, ok := cases[r.Case]
		if r.Item != "" {
			it, ok = itemByID(t, r.Item), true
		}
		if !ok {
			t.Fatalf("facts.jsonl:%d: case %q before its source line", i+1, r.Case)
		}
		m := map[string]float64{}
		got, d := scoreFacts(it, r.Reply, m)
		if r.Skip != "" {
			t.Logf("facts.jsonl:%d skip (rule says %v, reader %v): %s", i+1, got, r.Pass, r.Skip)
			continue
		}
		total++
		if got != r.Pass || int(m["facts_kept"]) != r.Kept || int(m["unsupported_numbers"]) != r.Unsupported ||
			int(m["facts_swapped"]) != r.Swapped || (m["over_limit"] == 1) != r.Over {
			t.Errorf("facts.jsonl:%d %s: got pass %v kept %v unsupported %v swapped %v over %v (%s), want %v %d %d %d %v (%s)",
				i+1, r.Case, got, m["facts_kept"], m["unsupported_numbers"], m["facts_swapped"], m["over_limit"], d,
				r.Pass, r.Kept, r.Unsupported, r.Swapped, r.Over, r.Why)
			continue
		}
		agree++
	}
	agreement(t, "facts", agree, total)
	if total < 30 {
		t.Errorf("facts golden has %d replies, want at least 30", total)
	}
}

func TestGoldenClean(t *testing.T) {
	type row struct {
		Text   string `json:"text"`
		B64    string `json:"b64"`
		Finish string `json:"finish"`
		Faults int    `json:"faults"`
		Clean  bool   `json:"clean"`
		Loop   bool   `json:"loop"`
		Cut    bool   `json:"cut"`
		Why    string `json:"why"`
	}
	rows := readGolden[row](t, "clean.jsonl")
	agree := 0
	for i, r := range rows {
		text := r.Text
		if r.B64 != "" {
			raw, err := base64.StdEncoding.DecodeString(r.B64)
			if err != nil {
				t.Fatalf("clean.jsonl:%d: %v", i+1, err)
			}
			text = string(raw)
		}
		finish := r.Finish
		if finish == "" {
			finish = "stop"
		}
		faults, fd := byteFaults(text)
		m := map[string]float64{}
		clean, d := scoreClean(text, finish, m)
		loop, cut := m["tail_loop"] > 0, m["cut_end"] == 1
		if faults != r.Faults || clean != r.Clean || loop != r.Loop || cut != r.Cut {
			t.Errorf("clean.jsonl:%d: got faults %d (%s) clean %v loop %v cut %v (%s), want %d %v %v %v (%s)",
				i+1, faults, fd, clean, loop, cut, d, r.Faults, r.Clean, r.Loop, r.Cut, r.Why)
			continue
		}
		agree++
	}
	agreement(t, "clean", agree, len(rows))
	if len(rows) < 30 {
		t.Errorf("clean golden has %d strings, want at least 30", len(rows))
	}
}
