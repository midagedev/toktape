package kogen

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// minHangulShare is the share of Hangul among a sentence's counted letters
// below which the sentence has left Korean: the 90 % of the Korean
// language-confusion precedent (a sentence is in the target language when
// at least 90 % of its units are).
const minHangulShare = 0.9

type census struct{ hangul, hanja, kana, latin, other int }

func (c census) letters() int { return c.hangul + c.hanja + c.kana + c.latin + c.other }

// scoreStay is the script census. Outside code, URLs and the item's allow
// list it fails on any Hanja or kana rune, and on any sentence whose Hangul
// share is under minHangulShare. Latin used as a term inside a Korean
// sentence is not counted: a word with a josa or Hangul glued to it (GPU는,
// list comprehension을), a gloss in brackets right after a Korean word
// (어텐션(attention)), an upper-case acronym, a unit after a number. Latin
// that stands on its own (an English clause or sentence) counts in full.
func scoreStay(it Item, text string, m map[string]float64) (bool, string) {
	p := removeAllowed(prose(text), it.Allow)
	var total census
	worst, worstShare := "", 2.0
	var odd []string
	for _, u := range units(p) {
		c := countScripts(u.text, &odd)
		total.hangul += c.hangul
		total.hanja += c.hanja
		total.kana += c.kana
		total.latin += c.latin
		total.other += c.other
		if c.letters() == 0 {
			continue
		}
		if share := float64(c.hangul) / float64(c.letters()); share < worstShare {
			worst, worstShare = u.text, share
		}
	}
	m["hanja_runes"] = float64(total.hanja)
	m["kana_runes"] = float64(total.kana)
	m["hangul_share"], m["latin_share"] = 0, 0
	if n := total.letters(); n > 0 {
		m["hangul_share"] = float64(total.hangul) / float64(n)
		m["latin_share"] = float64(total.latin) / float64(n)
	}
	switch {
	case total.hangul == 0:
		return false, "no Korean prose"
	case total.hanja > 0 || total.kana > 0:
		return false, fmt.Sprintf("hanja %d, kana %d outside allow: %s", total.hanja, total.kana, strings.Join(uniq(odd), " "))
	case worstShare < minHangulShare:
		return false, fmt.Sprintf("a sentence %.0f%% Hangul: %q", worstShare*100, clip(worst, 60))
	}
	return true, ""
}

// removeAllowed blanks every occurrence of each allow entry, longest first,
// Latin case-folded.
func removeAllowed(s string, allow []string) string {
	a := append([]string(nil), allow...)
	sort.Slice(a, func(i, j int) bool { return len(a[i]) > len(a[j]) })
	for _, w := range a {
		if w = strings.TrimSpace(w); w == "" {
			continue
		}
		for {
			i := indexFold(s, w)
			if i < 0 {
				break
			}
			end := i + len(w)
			// the match is len(w) bytes long: ToLower keeps the byte length
			// of the ASCII letters that differ in case
			s = s[:i] + strings.Repeat(" ", len(w)) + s[end:]
		}
	}
	return s
}

// indexFold is strings.Index with ASCII letters case-folded.
func indexFold(s, sub string) int {
	return strings.Index(asciiLower(s), asciiLower(sub))
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// countScripts counts a sentence's letters by script; Hanja and kana runes
// go to odd for the detail line.
func countScripts(s string, odd *[]string) census {
	rs := []rune(s)
	exempt := latinTerms(rs)
	var c census
	for i, r := range rs {
		switch {
		case isHangul(r):
			c.hangul++
		case isHan(r):
			c.hanja++
			*odd = append(*odd, string(r))
		case isKana(r):
			c.kana++
			*odd = append(*odd, string(r))
		case isLatin(r) && unicode.IsLetter(r):
			if !exempt[i] {
				c.latin++
			}
		case unicode.IsLetter(r):
			c.other++
		}
	}
	return c
}

// maxTermWords caps how many Latin words one term may span: "Query, Key,
// Value라는" and "Visual Studio Code 설치" are terms, "This is an English
// sentence를" is not.
const maxTermWords = 4

// latinTerms marks the Latin runes of rs that are terms inside a Korean
// sentence and not text in another language. Words joined by a space, a
// comma, a slash or a hyphen form a phrase; a phrase is a term when it is
// glued to a Hangul syllable (GPU는, list comprehension을) and has at most
// maxTermWords words, or when one space parts it from a Hangul syllable and
// it has at most two words, or at most maxTermWords capitalised ones
// (Softmax 함수, Visual Studio Code 설치). On its own, an upper-case acronym
// and a unit after a number are terms too, and so is a gloss in brackets
// right after a Korean word (어텐션(attention)).
func latinTerms(rs []rune) map[int]bool {
	ex := map[int]bool{}
	isL := func(i int) bool { return i >= 0 && i < len(rs) && isLatin(rs[i]) && unicode.IsLetter(rs[i]) }
	type span struct{ a, b int }
	var ws []span
	for i := 0; i < len(rs); {
		if !isL(i) {
			i++
			continue
		}
		j := i
		for j < len(rs) && (isL(j) || isDigit(rs[j]) || ((rs[j] == '\'' || rs[j] == '-' || rs[j] == '.') && isL(j+1))) {
			j++
		}
		ws = append(ws, span{i, j})
		i = j
	}
	mark := func(a, b int) {
		for k := a; k < b; k++ {
			ex[k] = true
		}
	}
	joined := func(gap string) bool {
		switch gap {
		case " ", ", ", "/", " / ", "-", " & ":
			return true
		}
		return false
	}
	for i := 0; i < len(ws); {
		j := i
		for j+1 < len(ws) && joined(string(rs[ws[j].b:ws[j+1].a])) {
			j++
		}
		a, b, n := ws[i].a, ws[j].b, j-i+1
		glued := (a > 0 && isSyllable(rs[a-1])) || (b < len(rs) && isSyllable(rs[b]))
		spaced := (a >= 2 && unicode.IsSpace(rs[a-1]) && isSyllable(rs[a-2])) ||
			(b+1 < len(rs) && unicode.IsSpace(rs[b]) && isSyllable(rs[b+1]))
		names := true
		for k := i; k <= j; k++ {
			w := string(rs[ws[k].a:ws[k].b])
			names = names && (isAcronym(w) || unicode.IsUpper([]rune(w)[0]))
			before := rune(0)
			if ws[k].a > 0 {
				before = rs[ws[k].a-1]
			}
			if isAcronym(w) || isDigit(before) || before == '°' ||
				(before == '/' && ws[k].a >= 2 && (isL(ws[k].a-2) || isDigit(rs[ws[k].a-2]))) {
				mark(ws[k].a, ws[k].b) // an acronym, or a unit: 120km, 5,000mAh, km/h, °C
			}
		}
		if (glued && n <= maxTermWords) || (spaced && (n <= 2 || names && n <= maxTermWords)) {
			mark(a, b)
		}
		i = j + 1
	}
	// a gloss: "(...)" right after a Korean word, holding no Hangul
	for i := 0; i < len(rs); i++ {
		if rs[i] != '(' || i == 0 || !(isSyllable(rs[i-1]) || isHan(rs[i-1])) {
			continue
		}
		j := i + 1
		for j < len(rs) && rs[j] != ')' && !isHangul(rs[j]) {
			j++
		}
		if j < len(rs) && rs[j] == ')' {
			mark(i+1, j)
		}
	}
	return ex
}

func isAcronym(w string) bool {
	letters := 0
	for _, r := range w {
		switch {
		case r >= 'A' && r <= 'Z':
			letters++
		case isDigit(r) || r == '-':
		default:
			return false
		}
	}
	return letters >= 2 && letters <= 6
}

func uniq(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	if len(out) > 12 {
		out = append(out[:12], "…")
	}
	return out
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
