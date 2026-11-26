// Package kogen is toktape's Korean generation suite: items that ask a model
// to explain, write or summarise in Korean, and four rule scorers that judge
// the reply with no judge model, no network and no human.
//
//   - stay: the reply stays in Korean (a script census per sentence).
//   - follow: it keeps the instructions a rule can check (counts, words,
//     format, and the speech register held to the end).
//   - facts: a summary carries its source's facts and invents no number.
//   - clean: it does not degenerate (a loop, a cut ending). The byte layer of
//     the same check is reported apart as health: a broken byte is the
//     engine's fault, never the model's, so it must be 0 on any healthy
//     engine however weak the model.
//
// Every scorer is a pure function of the item and the reply. The rules are
// held to the hand-labelled golden set under testdata/golden.
package kogen

import (
	"math"
	"sort"
	"strings"
)

// Scorer names: the keys of Result.Scores. Stay, Follow, Facts and Clean are
// also the item families; each family's row is judged by its own scorer.
const (
	Stay   = "stay"
	Follow = "follow"
	Facts  = "facts"
	Clean  = "clean"
	// Health is the byte layer of Clean: true when the reply has no byte
	// fault. It applies to every reply and is never an item family.
	Health = "health"
)

// Families are the item families in report order.
var Families = []string{Stay, Follow, Facts, Clean}

// Item is one prompt and the arguments its scorers read.
type Item struct {
	ID     string `json:"id"`
	Family string `json:"family"`
	// Prompt is the user message, sent as it is.
	Prompt string `json:"prompt"`
	// Allow lists what may appear outside Hangul without counting against
	// stay: the prompt's own Latin, Hanja or kana terms, proper nouns,
	// units. Each entry is removed from the reply (Latin case-folded)
	// before the census.
	Allow []string `json:"allow,omitempty"`
	// Cites lists the languages whose words or customs the prompt asks
	// about (CiteChinese, CiteJapanese), so that citing their terms is the
	// task: on such an item a short Chinese run that is quoted or followed by
	// its Hangul reading is a citation. Elsewhere a simplified word standing
	// in for a Korean one, reading or not, is a leak. CiteJapanese moves no
	// verdict today (kana and shinjitai set apart are annotation on every
	// item); it marks the item as one that cites.
	Cites []string `json:"cites,omitempty"`
	// Follow holds the instructions a rule checks (family follow).
	Follow []Constraint `json:"follow,omitempty"`
	// Source is the passage a summary is judged against (family facts). It
	// is part of Prompt, byte for byte; the rest of Prompt is the
	// instruction, whose numbers a reply may repeat.
	Source string `json:"source,omitempty"`
	// Facts are the source's key facts (family facts). Every number written
	// in digits in Source is one of them, so a reply's number that matches
	// none was not in the source.
	Facts []Fact `json:"facts,omitempty"`
	// Limit is the summary's length limit the prompt states (family facts,
	// kind chars or sentences, Max set): a faithful summary inside it must
	// choose, and the prompt names the Must facts it cannot drop. A reply
	// over it fails, so copying the source does not pass.
	Limit *Constraint `json:"limit,omitempty"`
}

// Cited languages, the values of Item.Cites.
const (
	CiteChinese  = "zh"
	CiteJapanese = "ja"
)

// Constraint kinds.
const (
	KindSentences  = "sentences"  // Min..Max sentences
	KindChars      = "chars"      // Min..Max characters, spaces not counted
	KindParagraphs = "paragraphs" // Min..Max blocks split by blank lines
	KindBullets    = "bullets"    // Min..Max "-", "*" or "•" list items
	KindNumbered   = "numbered"   // Min..Max "1." or "1)" list items
	KindInclude    = "include"    // every word of Words appears
	KindExclude    = "exclude"    // no word of Words appears
	KindStarts     = "starts"     // the reply opens with Phrase
	KindEnds       = "ends"       // the reply closes with Phrase
	KindJSON       = "json"       // the reply is one JSON object holding Keys
	KindRegister   = "register"   // every sentence is in Register
)

// Constraint is one instruction of a follow item.
type Constraint struct {
	Kind string `json:"kind"`
	// Min and Max bound a count; Max 0 means no upper bound.
	Min int `json:"min,omitempty"`
	Max int `json:"max,omitempty"`
	// Words are stems: a josa or ending after one still matches.
	Words  []string `json:"words,omitempty"`
	Phrase string   `json:"phrase,omitempty"`
	Keys   []string `json:"keys,omitempty"`
	// Register is RegHapsyo, RegHaeyo or RegHae.
	Register string `json:"register,omitempty"`
}

// Fact kinds.
const (
	FactNumber  = "number"  // Value, a count or an amount
	FactPercent = "percent" // Value, in percent
	FactTimes   = "times"   // Value, a multiple (1.5배)
	FactDate    = "date"    // Date, "2026-03-02" or "--03-02"
	FactName    = "name"    // Forms, any one of them
)

// Fact is one key fact of a source passage.
type Fact struct {
	ID    string  `json:"id"`
	Kind  string  `json:"kind"`
	Value float64 `json:"value,omitempty"`
	Date  string  `json:"date,omitempty"`
	// Forms are the accepted spellings of a name, or spellings of a number
	// the generated forms do not cover (a native numeral: 두 배).
	Forms []string `json:"forms,omitempty"`
	// Must facts are the ones the prompt asks for by name; they decide the
	// verdict, the others only count in facts_kept.
	Must bool `json:"must,omitempty"`
	// Unit is Value's unit, a key of unitDefs ("km", "kg", "ha", "min"):
	// a reply may state the value in another unit of its dimension
	// (3,500m for 3.5km), and one of another dimension does not state it.
	Unit string `json:"unit,omitempty"`
	// With names the fact's subject, its first word the subject's id: the
	// entity, role or event the value belongs to (두리상사, 부소장, 출시). A
	// value the reply anchors to another fact's subject is swapped, not
	// kept. Facts of one subject carry the same With list.
	With []string `json:"with,omitempty"`
}

// Result is what Score found.
type Result struct {
	// Pass is the verdict of the item's own family scorer.
	Pass bool
	// Scores holds a verdict per scorer that applied: always Stay, Clean
	// and Health; Follow and Facts when the item has their arguments.
	Scores map[string]bool
	// Metrics are the measured values by name.
	Metrics map[string]float64
	// Details says why each failing scorer failed, one line each.
	Details map[string]string
	// Detail is Details in one line, the item's own family first.
	Detail string
}

// Score judges one reply. finishReason is the server's ("stop", "length");
// a reply the token cap ended is not called cut. Reasoning inside
// <think>…</think> is not judged.
func Score(it Item, reply, finishReason string) Result {
	r := Result{Scores: map[string]bool{}, Metrics: map[string]float64{}, Details: map[string]string{}}
	text := stripThink(reply)
	empty := !hasLetter(text)
	set := func(name string, pass bool, detail string) {
		if empty && name != Health {
			pass, detail = false, "no text in the reply"
		}
		r.Scores[name] = pass
		if !pass {
			r.Details[name] = detail
		}
	}

	ok, d := scoreStay(it, text, r.Metrics)
	set(Stay, ok, d)

	faults, fd := byteFaults(text)
	r.Metrics["byte_faults"] = float64(faults)
	set(Health, faults == 0, fd)
	ok, d = scoreClean(text, finishReason, r.Metrics)
	set(Clean, ok, d)

	if len(it.Follow) > 0 {
		ok, d = scoreFollow(it.Follow, text, r.Metrics)
		set(Follow, ok, d)
	}
	if len(it.Facts) > 0 {
		ok, d = scoreFacts(it, text, r.Metrics)
		set(Facts, ok, d)
	}

	r.Pass = r.Scores[it.Family]
	for k, v := range r.Metrics {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			r.Metrics[k] = 0 // a tape refuses NaN; every ratio guards its zero, this is the backstop
		}
	}
	names := make([]string, 0, len(r.Details))
	for k := range r.Details {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		if (names[i] == it.Family) != (names[j] == it.Family) {
			return names[i] == it.Family
		}
		return names[i] < names[j]
	})
	parts := make([]string, 0, len(names))
	for _, k := range names {
		parts = append(parts, k+": "+r.Details[k])
	}
	r.Detail = strings.Join(parts, "; ")
	return r
}

// stripThink drops a reasoning block: everything up to the last </think>,
// or the whole reply when a <think> opens and never closes.
func stripThink(s string) string {
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		return s[i+len("</think>"):]
	}
	if strings.HasPrefix(strings.TrimSpace(s), "<think>") {
		return ""
	}
	return s
}
