package kogen

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// registerMinShare is the share of a reply's classified sentences that must
// be in the asked register. The last registerTail classified sentences must
// all be, whatever the share: the failure this catches is a register held
// for a while and dropped near the end.
const (
	registerMinShare = 1.0
	registerTail     = 3
)

// scoreFollow checks every constraint; it passes when all do.
func scoreFollow(cs []Constraint, text string, m map[string]float64) (bool, string) {
	kept := 0
	var why []string
	for _, c := range cs {
		ok, d := checkConstraint(c, text, m)
		if ok {
			kept++
		} else {
			why = append(why, c.Kind+": "+d)
		}
	}
	m["instruction_share"] = float64(kept) / float64(len(cs))
	return kept == len(cs), strings.Join(why, "; ")
}

var (
	bulletRe   = regexp.MustCompile(`^\s*[-*•]\s+\S`)
	numberedRe = regexp.MustCompile(`^\s*\d{1,3}[.)]\s+\S`)
	blankRe    = regexp.MustCompile(`\n[ \t]*\n`)
)

func checkConstraint(c Constraint, text string, m map[string]float64) (bool, string) {
	count := func(n int, what string) (bool, string) {
		if n < c.Min || (c.Max > 0 && n > c.Max) {
			return false, fmt.Sprintf("%d %s, asked %s", n, what, bounds(c.Min, c.Max))
		}
		return true, ""
	}
	switch c.Kind {
	case KindSentences:
		return count(len(sentences(prose(text))), "sentences")
	case KindChars:
		n := 0
		for _, r := range strings.TrimSpace(text) {
			if !unicode.IsSpace(r) {
				n++
			}
		}
		return count(n, "characters without spaces")
	case KindParagraphs:
		n := 0
		for _, p := range blankRe.Split(strings.TrimSpace(text), -1) {
			if strings.TrimSpace(p) != "" {
				n++
			}
		}
		return count(n, "paragraphs")
	case KindBullets, KindNumbered:
		re := bulletRe
		if c.Kind == KindNumbered {
			re = numberedRe
		}
		n := 0
		for _, ln := range strings.Split(prose(text), "\n") {
			if re.MatchString(ln) && !ruleRe.MatchString(strings.TrimSpace(ln)) {
				n++
			}
		}
		return count(n, map[string]string{KindBullets: "bullet items", KindNumbered: "numbered items"}[c.Kind])
	case KindInclude:
		var miss []string
		for _, w := range c.Words {
			if indexFold(text, w) < 0 {
				miss = append(miss, w)
			}
		}
		if len(miss) > 0 {
			return false, "missing " + strings.Join(miss, ", ")
		}
		return true, ""
	case KindExclude:
		var hit []string
		for _, w := range c.Words {
			if indexFold(text, w) >= 0 {
				hit = append(hit, w)
			}
		}
		if len(hit) > 0 {
			return false, "uses " + strings.Join(hit, ", ")
		}
		return true, ""
	case KindStarts:
		t := strings.TrimLeftFunc(strings.TrimSpace(text), func(r rune) bool { return strings.ContainsRune("#*_>` \t", r) })
		if !strings.HasPrefix(t, c.Phrase) {
			return false, fmt.Sprintf("opens with %q", clip(t, 20))
		}
		return true, ""
	case KindEnds:
		t := strings.TrimRightFunc(strings.TrimSpace(text), func(r rune) bool { return strings.ContainsRune("*_ \t\n", r) })
		if !strings.HasSuffix(t, c.Phrase) {
			return false, fmt.Sprintf("closes with %q", tailRunes(t, 20))
		}
		return true, ""
	case KindJSON:
		return checkJSON(text, c.Keys)
	case KindRegister:
		return checkRegister(text, c.Register, m)
	}
	return false, "unknown kind " + c.Kind
}

func bounds(lo, hi int) string {
	switch {
	case hi == 0:
		return fmt.Sprintf("at least %d", lo)
	case lo == hi:
		return fmt.Sprintf("exactly %d", lo)
	case lo == 0:
		return fmt.Sprintf("at most %d", hi)
	}
	return fmt.Sprintf("%d to %d", lo, hi)
}

func tailRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return "…" + string(r[len(r)-n:])
}

// checkJSON: the reply, or the one code block it is wrapped in, is a JSON
// object holding every key.
func checkJSON(text string, keys []string) (bool, string) {
	t := strings.TrimSpace(text)
	if strings.HasPrefix(t, "```") {
		if i := strings.Index(t, "\n"); i >= 0 {
			t = t[i+1:]
		}
		t = strings.TrimSuffix(strings.TrimSpace(t), "```")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(t), &obj); err != nil {
		return false, fmt.Sprintf("not a JSON object: %q", clip(t, 40))
	}
	var miss []string
	for _, k := range keys {
		if _, ok := obj[k]; !ok {
			miss = append(miss, k)
		}
	}
	if len(miss) > 0 {
		return false, "missing keys " + strings.Join(miss, ", ")
	}
	return true, ""
}

// checkRegister classifies every sentence and passes when at least
// registerMinShare of the classified ones, and every one of the last
// registerTail, are in the asked register. A reply with no classified
// sentence fails: it held no register at all.
func checkRegister(text, want string, m map[string]float64) (bool, string) {
	var got []string
	var texts []string
	for _, u := range sentences(prose(text)) {
		if reg := registerOf(u.text); reg != RegSkip {
			got = append(got, reg)
			texts = append(texts, u.text)
		}
	}
	m["register_share"] = 0
	if len(got) == 0 {
		return false, "no sentence in any register"
	}
	same := 0
	firstOff := -1
	for i, g := range got {
		if g == want {
			same++
		} else if firstOff < 0 {
			firstOff = i
		}
	}
	share := float64(same) / float64(len(got))
	m["register_share"] = share
	tailOK := true
	for i := max(0, len(got)-registerTail); i < len(got); i++ {
		tailOK = tailOK && got[i] == want
	}
	if share >= registerMinShare && tailOK {
		return true, ""
	}
	return false, fmt.Sprintf("%d/%d in %s; sentence %d is %s: %q", same, len(got), want, firstOff+1, got[firstOff], clip(texts[firstOff], 40))
}
