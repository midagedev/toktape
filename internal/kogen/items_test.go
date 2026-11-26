package kogen

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestItemsShape(t *testing.T) {
	items := Items()
	if len(items) != 40 {
		t.Fatalf("%d items, want 40", len(items))
	}
	per := map[string]int{}
	register := 0
	for _, it := range items {
		per[it.Family]++
		for _, c := range it.Follow {
			if c.Kind == KindRegister {
				register++
			}
		}
	}
	for _, f := range Families {
		if per[f] != 10 {
			t.Errorf("family %s has %d items, want 10", f, per[f])
		}
	}
	if register != 4 {
		t.Errorf("%d register items, want 4", register)
	}
	sum := sha256.Sum256(itemsFile)
	if SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("SHA256 %s is not the embedded file's", SHA256)
	}
	if !strings.HasPrefix(Revision, "kogen@") || !strings.Contains(Revision, rulesRevision) {
		t.Errorf("Revision %q", Revision)
	}
}

// Every number a facts source writes in digits is one of its facts: the
// source scored as its own summary keeps every fact and has no unsupported
// number. A source with an unlisted number fails here.
func TestFactsSourceIsItsOwnSummary(t *testing.T) {
	for _, it := range Items() {
		if it.Family != Facts {
			continue
		}
		r := Score(it, it.Source, "stop")
		if !r.Scores[Facts] || r.Metrics["facts_kept"] != r.Metrics["facts_total"] || r.Metrics["unsupported_numbers"] != 0 {
			t.Errorf("%s: the source as a reply: %v kept %v/%v unsupported %v (%s)", it.ID, r.Scores[Facts],
				r.Metrics["facts_kept"], r.Metrics["facts_total"], r.Metrics["unsupported_numbers"], r.Detail)
		}
		if !r.Scores[Stay] || !r.Scores[Health] {
			t.Errorf("%s: the source fails stay or health: %s", it.ID, r.Detail)
		}
	}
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
