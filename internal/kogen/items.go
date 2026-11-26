package kogen

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// The items, embedded. They are original and CC0: every prompt, passage and
// fact was written for this suite, and every passage is fiction (invented
// people, firms, places and figures), so no fact can be answered from
// memory.
//
//go:embed items/items.json
var itemsFile []byte

// rulesRevision names the scorers' rules. It changes with any rule change
// that moves a verdict on the golden set, as the file's version changes
// with any item change; Revision carries both.
const rulesRevision = "rules.4"

var loaded = mustLoad(itemsFile)

// Revision identifies the items and the rules that judge them: two tapes
// compare only when both carry the same Revision and SHA256.
var Revision = loaded.version + "+" + rulesRevision

// SHA256 is the hex digest of the embedded item file.
var SHA256 = loaded.sha

// Items returns the suite's items in file order (a copy).
func Items() []Item {
	out := make([]Item, len(loaded.items))
	copy(out, loaded.items)
	return out
}

// ItemSet is an item file read and checked: the embedded one, or another
// revision's for re-scoring an old tape.
type ItemSet struct {
	// Revision is the file's version and the rules', as Revision is.
	Revision string
	SHA256   string
	Items    []Item
}

// ParseItems reads and checks an item file of the embedded file's format.
func ParseItems(raw []byte) (ItemSet, error) {
	s, err := load(raw)
	if err != nil {
		return ItemSet{}, err
	}
	return ItemSet{Revision: s.version + "+" + rulesRevision, SHA256: s.sha, Items: s.items}, nil
}

type itemSet struct {
	version string
	sha     string
	items   []Item
}

type itemFile struct {
	Version string `json:"version"`
	Items   []Item `json:"items"`
}

func mustLoad(raw []byte) itemSet {
	s, err := load(raw)
	if err != nil {
		panic("kogen: " + err.Error())
	}
	return s
}

var itemIDRe = regexp.MustCompile(`^(stay|follow|facts|clean)-\d{2}$`)

// load reads and checks an item file. It refuses an item a scorer could not
// judge, before any request is sent: an unknown family or kind, a count
// with no bound, a facts item whose source is not in its prompt.
func load(raw []byte) (itemSet, error) {
	var f itemFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return itemSet{}, fmt.Errorf("items: %w", err)
	}
	if strings.TrimSpace(f.Version) == "" {
		return itemSet{}, errors.New("items: no version")
	}
	seen := map[string]bool{}
	for _, it := range f.Items {
		if err := checkItem(it); err != nil {
			return itemSet{}, fmt.Errorf("items: %s: %w", it.ID, err)
		}
		if seen[it.ID] {
			return itemSet{}, fmt.Errorf("items: %s is written twice", it.ID)
		}
		seen[it.ID] = true
	}
	sum := sha256.Sum256(raw)
	return itemSet{version: f.Version, sha: hex.EncodeToString(sum[:]), items: f.Items}, nil
}

func checkItem(it Item) error {
	if !itemIDRe.MatchString(it.ID) || !strings.HasPrefix(it.ID, it.Family+"-") {
		return fmt.Errorf("id must be <family>-NN of its family %q", it.Family)
	}
	if strings.TrimSpace(it.Prompt) == "" {
		return errors.New("no prompt")
	}
	for i, c := range it.Cites {
		if c != CiteChinese && c != CiteJapanese || slices.Contains(it.Cites[:i], c) {
			return fmt.Errorf("cites %q: want %q or %q, each once", it.Cites, CiteChinese, CiteJapanese)
		}
	}
	switch it.Family {
	case Follow:
		if len(it.Follow) < 1 || len(it.Follow) > 3 {
			return fmt.Errorf("%d constraints, want 1 to 3", len(it.Follow))
		}
		for _, c := range it.Follow {
			if err := checkConstraintArgs(c); err != nil {
				return fmt.Errorf("%s: %w", c.Kind, err)
			}
		}
	case Facts:
		n := utf8.RuneCountInString(it.Source)
		if n < 150 || n > 1200 {
			return fmt.Errorf("source is %d characters, want 150 to 1200", n)
		}
		if !strings.Contains(it.Prompt, it.Source) {
			return errors.New("source is not in the prompt")
		}
		if len(it.Facts) < 4 || len(it.Facts) > 12 {
			return fmt.Errorf("%d facts, want 4 to 12", len(it.Facts))
		}
		for _, f := range it.Facts {
			if err := checkFact(f); err != nil {
				return fmt.Errorf("fact %s: %w", f.ID, err)
			}
		}
		if err := checkWith(it.Facts); err != nil {
			return err
		}
		if l := it.Limit; l != nil && ((l.Kind != KindChars && l.Kind != KindSentences) || l.Max < 1 || l.Min != 0) {
			return fmt.Errorf("limit %s 0..%d: want chars or sentences with a Max and no Min", l.Kind, l.Max)
		}
	case Stay, Clean:
	default:
		return fmt.Errorf("unknown family %q", it.Family)
	}
	if it.Family != Follow && len(it.Follow) > 0 || it.Family != Facts && (len(it.Facts) > 0 || it.Source != "" || it.Limit != nil) {
		return errors.New("arguments of another family")
	}
	return nil
}

func checkConstraintArgs(c Constraint) error {
	switch c.Kind {
	case KindSentences, KindChars, KindParagraphs, KindBullets, KindNumbered:
		if c.Min < 0 || c.Max < 0 || (c.Max > 0 && c.Max < c.Min) || (c.Min == 0 && c.Max == 0) {
			return fmt.Errorf("bounds %d..%d", c.Min, c.Max)
		}
	case KindInclude, KindExclude:
		if len(c.Words) == 0 {
			return errors.New("no words")
		}
	case KindStarts, KindEnds:
		if strings.TrimSpace(c.Phrase) == "" {
			return errors.New("no phrase")
		}
	case KindJSON:
		if len(c.Keys) == 0 {
			return errors.New("no keys")
		}
	case KindRegister:
		if c.Register != RegHapsyo && c.Register != RegHaeyo && c.Register != RegHae {
			return fmt.Errorf("register %q", c.Register)
		}
	default:
		return errors.New("unknown kind")
	}
	return nil
}

func checkFact(f Fact) error {
	switch f.Kind {
	case FactNumber, FactPercent, FactTimes:
		if f.Value <= 0 {
			return errors.New("no value")
		}
	case FactDate:
		_, mo, d := parseFactDate(f.Date)
		if mo < 1 || mo > 12 || d < 1 || d > 31 {
			return fmt.Errorf("date %q", f.Date)
		}
	case FactName:
		if len(f.Forms) == 0 {
			return errors.New("no forms")
		}
	default:
		return fmt.Errorf("unknown kind %q", f.Kind)
	}
	if f.ID == "" {
		return errors.New("no id")
	}
	if f.Unit != "" {
		if _, ok := unitDefs[f.Unit]; !ok || f.Kind != FactNumber {
			return fmt.Errorf("unit %q on a %s fact", f.Unit, f.Kind)
		}
	}
	for _, w := range f.With {
		if strings.TrimSpace(w) == "" {
			return errors.New("an empty subject form")
		}
	}
	return nil
}

// checkWith holds the subjects together: two facts naming one subject form
// name the same subject, so their With lists are equal.
func checkWith(facts []Fact) error {
	byForm := map[string][]string{}
	for _, f := range facts {
		for _, w := range f.With {
			if prev, ok := byForm[w]; ok && strings.Join(prev, "|") != strings.Join(f.With, "|") {
				return fmt.Errorf("fact %s: subject %q has the forms %q and %q", f.ID, w, prev, f.With)
			}
			byForm[w] = f.With
		}
	}
	return nil
}
