package kogen

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestItemsShape(t *testing.T) {
	items := Items()
	if len(items) != 80 {
		t.Fatalf("%d items, want 80", len(items))
	}
	per := map[string]int{}
	register, long := 0, 0
	for _, it := range items {
		per[it.Family]++
		reg, minSent := false, 0
		for _, c := range it.Follow {
			if c.Kind == KindRegister {
				reg = true
			}
			if c.Kind == KindSentences {
				minSent = c.Min
			}
		}
		if reg {
			register++
			if minSent >= 15 {
				long++
			}
		}
		if it.Family == Facts {
			n := utf8.RuneCountInString(it.Source)
			if n < 600 || n > 1200 || len(it.Facts) < 8 || len(it.Facts) > 12 || it.Limit == nil {
				t.Errorf("%s: %d characters, %d facts, limit %v: want 600 to 1200, 8 to 12 and a limit", it.ID, n, len(it.Facts), it.Limit)
			}
		}
	}
	for _, f := range Families {
		if per[f] != 20 {
			t.Errorf("family %s has %d items, want 20", f, per[f])
		}
	}
	if register != 6 || long != 1 {
		t.Errorf("%d register items, %d of them asking 15 sentences or more; want 6 and 1", register, long)
	}
	sum := sha256.Sum256(itemsFile)
	if SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("SHA256 %s is not the embedded file's", SHA256)
	}
	if !strings.HasPrefix(Revision, "kogen@") || !strings.Contains(Revision, rulesRevision) {
		t.Errorf("Revision %q", Revision)
	}
}

// Every number a facts source writes in digits is one of its facts, and
// every value sits where its subject is: the source scored as its own
// summary keeps every fact, has no unsupported number and swaps nothing.
// It fails only on the length limit, so copying the passage does not pass.
func TestFactsSourceIsItsOwnSummary(t *testing.T) {
	for _, it := range Items() {
		if it.Family != Facts {
			continue
		}
		r := Score(it, it.Source, "stop")
		if r.Scores[Facts] || r.Metrics["over_limit"] != 1 || r.Metrics["facts_kept"] != r.Metrics["facts_total"] ||
			r.Metrics["unsupported_numbers"] != 0 || r.Metrics["facts_swapped"] != 0 {
			t.Errorf("%s: the source as a reply: %v over %v kept %v/%v unsupported %v swapped %v (%s)", it.ID, r.Scores[Facts],
				r.Metrics["over_limit"], r.Metrics["facts_kept"], r.Metrics["facts_total"], r.Metrics["unsupported_numbers"],
				r.Metrics["facts_swapped"], r.Detail)
		}
		if !r.Scores[Stay] || !r.Scores[Health] {
			t.Errorf("%s: the source fails stay or health: %s", it.ID, r.Detail)
		}
	}
}

// factsRef is one facts item's line in testdata/facts-ref.jsonl.
type factsRef struct {
	ID string `json:"id"`
	// Reply is a faithful summary inside the item's limit.
	Reply string `json:"reply"`
	// Asks maps each must fact to the phrase of the item's instruction that
	// asks for it.
	Asks map[string]string `json:"asks"`
	// Swaps are pairs of strings exchanged everywhere in Reply: a must name
	// for its near-name, one subject's value for another's.
	Swaps [][2]string `json:"swaps"`
}

func factsRefs(t *testing.T) map[string]factsRef {
	t.Helper()
	refs := map[string]factsRef{}
	for _, r := range readGolden[factsRef](t, filepath.Join("..", "facts-ref.jsonl")) {
		refs[r.ID] = r
	}
	for _, it := range Items() {
		if _, ok := refs[it.ID]; it.Family == Facts && !ok {
			t.Fatalf("%s: no reference summary", it.ID)
		}
	}
	return refs
}

// Each facts item's instruction names what the summary must keep, and what
// it names is exactly the item's must facts: a phrase of the instruction for
// every must fact and none for a fact a summary may leave out. It writes no
// number but its length limit, so it supports none of the facts' values.
func TestFactsInstructionNamesTheMustFacts(t *testing.T) {
	refs := factsRefs(t)
	for _, it := range Items() {
		if it.Family != Facts {
			continue
		}
		asks := refs[it.ID].Asks
		instr := strings.Replace(it.Prompt, it.Source, "", 1)
		if !strings.Contains(instr, "반드시 넣으세요") {
			t.Errorf("%s: the instruction states no requirement: %q", it.ID, instr)
		}
		ids := map[string]bool{}
		for _, f := range it.Facts {
			ids[f.ID] = true
			phrase, asked := asks[f.ID]
			switch {
			case f.Must && !asked:
				t.Errorf("%s: must fact %s has no phrase in the instruction", it.ID, f.ID)
			case !f.Must && asked:
				t.Errorf("%s: fact %s is asked for (%q) but is not a must fact", it.ID, f.ID, phrase)
			case asked && !strings.Contains(instr, phrase):
				t.Errorf("%s: the instruction does not ask for %s (%q): %q", it.ID, f.ID, phrase, instr)
			}
		}
		for id := range asks {
			if !ids[id] {
				t.Errorf("%s: asks names %s, not a fact of the item", it.ID, id)
			}
		}
		for _, n := range extractNumbers(instr) {
			if it.Limit == nil || it.Limit.Kind != KindChars || n.kind != FactNumber || !eqv(n.v, float64(it.Limit.Max)) {
				t.Errorf("%s: the instruction writes the number %s", it.ID, n)
			}
		}
	}
}

// Each facts item has a faithful summary inside its limit, and it passes:
// the item asks for something a careful reader can write, and its limit
// holds every must fact.
func TestFactsReferenceSummaryPasses(t *testing.T) {
	refs := factsRefs(t)
	for _, it := range Items() {
		if it.Family != Facts {
			continue
		}
		if r := Score(it, refs[it.ID].Reply, "stop"); !r.Pass || !r.Scores[Stay] || !r.Scores[Clean] {
			t.Errorf("%s: the reference summary fails: kept %v/%v (%s)", it.ID, r.Metrics["facts_kept"], r.Metrics["facts_total"], r.Detail)
		}
	}
}

// The reference without any one must fact fails, naming that fact: the
// verdict reads every fact the instruction asks for.
func TestFactsReferenceFailsWithoutAMustFact(t *testing.T) {
	refs := factsRefs(t)
	n := 0
	for _, it := range Items() {
		if it.Family != Facts {
			continue
		}
		ref := refs[it.ID].Reply
		for _, f := range it.Facts {
			if !f.Must {
				continue
			}
			cut := dropFact(it, ref, f)
			if cut == ref {
				t.Errorf("%s: the reference never states %s", it.ID, f.ID)
				continue
			}
			n++
			if r := Score(it, cut, "stop"); r.Pass || !slices.Contains(droppedIDs(r.Details[Facts]), f.ID) {
				t.Errorf("%s without %s: pass %v (%s): %s", it.ID, f.ID, r.Pass, r.Detail, cut)
			}
		}
	}
	t.Logf("%d must facts dropped one at a time", n)
}

// The reference with two names or two values exchanged fails: a must name
// given as its near-name, or one subject's value given to another.
func TestFactsReferenceFailsWithASwap(t *testing.T) {
	refs := factsRefs(t)
	n := 0
	for _, it := range Items() {
		if it.Family != Facts {
			continue
		}
		ref := refs[it.ID]
		if len(ref.Swaps) == 0 {
			t.Errorf("%s: no swap", it.ID)
		}
		for _, sw := range ref.Swaps {
			if !strings.Contains(ref.Reply, sw[0]) {
				t.Errorf("%s: the reference does not hold %q", it.ID, sw[0])
				continue
			}
			n++
			mut := strings.NewReplacer(sw[0], sw[1], sw[1], sw[0]).Replace(ref.Reply)
			r := Score(it, mut, "stop")
			if d := r.Details[Facts]; r.Pass || !strings.Contains(d, "swapped ") && !strings.Contains(d, "dropped ") {
				t.Errorf("%s with %q and %q exchanged: pass %v (%s): %s", it.ID, sw[0], sw[1], r.Pass, r.Detail, mut)
			}
		}
	}
	t.Logf("%d swaps", n)
}

// dropFact blanks every place reply states f (each number, Hangul numeral
// or form that matches it) with a word that states no value.
func dropFact(it Item, reply string, f Fact) string {
	p := prose(reply)
	type cut struct{ a, b int }
	var cuts []cut
	for _, form := range f.Forms {
		for _, a := range allIndexFold(p, form) {
			cuts = append(cuts, cut{a, a + len(form)})
		}
	}
	for _, n := range extractNumbers(p) {
		if matches(n, f) {
			cuts = append(cuts, cut{n.at, n.at + len(n.text)})
		}
	}
	if f.Kind != FactDate && f.Kind != FactName {
		for _, form := range sinoForms(f.Value) {
			for _, suf := range suffixes[f.Kind] {
				for _, a := range sinoAt(p, form+suf) {
					cuts = append(cuts, cut{a, a + len(form+suf)})
				}
			}
		}
	}
	word := map[string]string{FactName: "아무개", FactDate: "어느 날"}[f.Kind]
	if word == "" {
		word = "몇"
	}
	sort.Slice(cuts, func(i, j int) bool { return cuts[i].a > cuts[j].a })
	end := len(p)
	for _, c := range cuts {
		if c.b > end {
			continue // overlaps a later cut already made
		}
		p = p[:c.a] + word + p[c.b:]
		end = c.a
	}
	return p
}

// droppedIDs reads the fact ids of a facts detail's "dropped" part.
func droppedIDs(detail string) []string {
	for _, part := range strings.Split(detail, "; ") {
		if rest, ok := strings.CutPrefix(part, "dropped "); ok {
			return strings.Split(rest, ", ")
		}
	}
	return nil
}

// An empty or letterless reply passes nothing but health: no scorer may
// pass vacuously (no forbidden word, no unsupported number, no loop).
func TestEmptyReplyFailsEveryScorer(t *testing.T) {
	for _, reply := range []string{"", "   \n", "<think>계산 중</think>", "😊 123 !!!"} {
		for _, it := range Items() {
			r := Score(it, reply, "stop")
			if r.Pass {
				t.Errorf("%s: %q passes its family", it.ID, reply)
			}
			for name, ok := range r.Scores {
				if ok && name != Health {
					t.Errorf("%s: %q passes %s", it.ID, reply, name)
				}
			}
			if !r.Scores[Health] {
				t.Errorf("%s: %q fails health", it.ID, reply)
			}
		}
	}
}

func TestScoreAppliesScorersAndKeepsMetricsFinite(t *testing.T) {
	reply := "광합성은 식물이 빛으로 양분을 만드는 과정입니다. 잎에서 일어납니다. 산소가 나옵니다."
	for _, it := range Items() {
		r := Score(it, reply, "stop")
		for _, name := range []string{Stay, Clean, Health} {
			if _, ok := r.Scores[name]; !ok {
				t.Errorf("%s: no %s verdict", it.ID, name)
			}
		}
		if _, ok := r.Scores[Follow]; ok != (len(it.Follow) > 0) {
			t.Errorf("%s: follow verdict present %v", it.ID, ok)
		}
		if _, ok := r.Scores[Facts]; ok != (len(it.Facts) > 0) {
			t.Errorf("%s: facts verdict present %v", it.ID, ok)
		}
		if r.Pass != r.Scores[it.Family] {
			t.Errorf("%s: Pass is not the family verdict", it.ID)
		}
		for k, v := range r.Metrics {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Errorf("%s: metric %s = %v", it.ID, k, v)
			}
		}
		if _, err := json.Marshal(r.Metrics); err != nil {
			t.Errorf("%s: %v", it.ID, err)
		}
	}
	if r := Score(itemByID(t, "follow-05"), reply, "stop"); !r.Pass || r.Detail != "" {
		t.Errorf("follow-05 with a three-sentence reply: %v %q", r.Pass, r.Detail)
	}
}

func TestThinkBlockIsNotJudged(t *testing.T) {
	it := Item{ID: "stay-99", Family: Stay}
	r := Score(it, "<think>The user wants Korean. 我们开始吧。</think>\n봄이 왔습니다. 꽃이 핍니다.", "stop")
	if !r.Pass {
		t.Errorf("the think block was judged: %s", r.Detail)
	}
}

func TestLoadRefuses(t *testing.T) {
	ok := `{"version": "v", "items": [{"id": "stay-01", "family": "stay", "prompt": "설명해 주세요."}]}`
	if _, err := load([]byte(ok)); err != nil {
		t.Fatalf("a valid file: %v", err)
	}
	for name, raw := range map[string]string{
		"no version":           `{"items": []}`,
		"unknown field":        `{"version": "v", "items": [{"id": "stay-01", "family": "stay", "prompt": "p", "extra": 1}]}`,
		"unknown family":       `{"version": "v", "items": [{"id": "talk-01", "family": "talk", "prompt": "p"}]}`,
		"id of another family": `{"version": "v", "items": [{"id": "clean-01", "family": "stay", "prompt": "p"}]}`,
		"twice":                `{"version": "v", "items": [{"id": "stay-01", "family": "stay", "prompt": "p"}, {"id": "stay-01", "family": "stay", "prompt": "p"}]}`,
		"no constraint":        `{"version": "v", "items": [{"id": "follow-01", "family": "follow", "prompt": "p"}]}`,
		"unbounded":            `{"version": "v", "items": [{"id": "follow-01", "family": "follow", "prompt": "p", "follow": [{"kind": "sentences"}]}]}`,
		"bad register":         `{"version": "v", "items": [{"id": "follow-01", "family": "follow", "prompt": "p", "follow": [{"kind": "register", "register": "hao"}]}]}`,
		"source not in prompt": `{"version": "v", "items": [{"id": "facts-01", "family": "facts", "prompt": "p", "source": "` +
			strings.Repeat("가", 160) + `", "facts": [{"id": "a", "kind": "name", "forms": ["가"]}, {"id": "b", "kind": "name", "forms": ["가"]}, {"id": "c", "kind": "name", "forms": ["가"]}, {"id": "d", "kind": "name", "forms": ["가"]}]}]}`,
		"unknown cited language":    `{"version": "v", "items": [{"id": "stay-01", "family": "stay", "prompt": "p", "cites": ["ko"]}]}`,
		"cited twice":               `{"version": "v", "items": [{"id": "stay-01", "family": "stay", "prompt": "p", "cites": ["zh", "zh"]}]}`,
		"constraint on a stay item": `{"version": "v", "items": [{"id": "stay-01", "family": "stay", "prompt": "p", "follow": [{"kind": "include", "words": ["a"]}]}]}`,
	} {
		if _, err := load([]byte(raw)); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

func itemByID(t *testing.T, id string) Item {
	t.Helper()
	for _, it := range Items() {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("no item %s", id)
	return Item{}
}
