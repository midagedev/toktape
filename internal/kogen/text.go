package kogen

import (
	"regexp"
	"strings"
	"unicode"
)

// Hangul syllable arithmetic (The Unicode Standard §3.12): a syllable is
// 0xAC00 + (L·21 + V)·28 + T, T the final consonant from 0 (none) to 27.
const (
	sBase  = 0xAC00
	sCount = 11172
	tCount = 28
)

// Final consonant indices the rule tables read.
const (
	jNone = 0
	jN    = 4  // ㄴ
	jL    = 8  // ㄹ
	jM    = 16 // ㅁ
	jB    = 17 // ㅂ
	jSS   = 20 // ㅆ
)

func isSyllable(r rune) bool { return r >= sBase && r < sBase+sCount }

// jong is a syllable's final consonant index, -1 for any other rune.
func jong(r rune) int {
	if !isSyllable(r) {
		return -1
	}
	return int(r-sBase) % tCount
}

// isCompatJamo: Hangul Compatibility Jamo, the letters of ㅋㅋ and ㅠㅠ.
func isCompatJamo(r rune) bool { return r >= 0x3131 && r <= 0x318E }

// isConjJamo: conjoining jamo, the parts of a decomposed syllable.
func isConjJamo(r rune) bool {
	return (r >= 0x1100 && r <= 0x11FF) || (r >= 0xA960 && r <= 0xA97F) || (r >= 0xD7B0 && r <= 0xD7FF)
}

func isHangul(r rune) bool { return isSyllable(r) || isCompatJamo(r) || isConjJamo(r) }

func isHan(r rune) bool { return unicode.Is(unicode.Han, r) }

func isKana(r rune) bool { return unicode.In(r, unicode.Hiragana, unicode.Katakana) }

func isLatin(r rune) bool { return unicode.Is(unicode.Latin, r) }

func isDigit(r rune) bool { return r >= '0' && r <= '9' }

func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

func hasHangul(s string) bool {
	for _, r := range s {
		if isSyllable(r) {
			return true
		}
	}
	return false
}

// isDecor is what may trail a sentence after its ending without being part
// of it: punctuation, symbols (emoji among them), the emoji joiners and the
// jamo of ㅋㅋ, ㅎㅎ, ㅠㅠ.
func isDecor(r rune) bool {
	return unicode.IsPunct(r) || unicode.IsSymbol(r) || isCompatJamo(r) ||
		r == 0xFE0F || r == 0x200D || unicode.Is(unicode.Mn, r) || unicode.IsSpace(r)
}

// isTrailDecor is what may follow a final ending with no punctuation and
// still end the sentence: an emoji or other symbol, or ㅋㅋ-type jamo.
func isTrailDecor(r rune) bool {
	return unicode.IsSymbol(r) || isCompatJamo(r) || r == 0xFE0F || r == 0x200D || unicode.Is(unicode.Mn, r)
}

var (
	urlRe    = regexp.MustCompile(`(?:https?://|www\.)[^\s\p{Hangul}<>()\[\]"'“”‘’]+`)
	inlineRe = regexp.MustCompile("`+[^`\n]*`+")
)

// prose is the reply with what is not prose removed: fenced code blocks
// (each line becomes an empty line, so line numbers and paragraph breaks
// stay), inline code and URLs. An unclosed fence runs to the end.
func prose(s string) string {
	lines := strings.Split(s, "\n")
	fence := ""
	for i, ln := range lines {
		t := strings.TrimLeft(ln, " \t")
		if fence != "" {
			if strings.HasPrefix(t, fence) && strings.TrimSpace(strings.TrimLeft(t, fence[:1])) == "" {
				fence = ""
			}
			lines[i] = ""
			continue
		}
		if f := fenceOf(t); f != "" {
			fence = f
			lines[i] = ""
			continue
		}
		ln = inlineRe.ReplaceAllString(ln, " ")
		lines[i] = urlRe.ReplaceAllString(ln, " ")
	}
	return strings.Join(lines, "\n")
}

// fenceOf returns a line's opening code fence (``` or ~~~, three or more).
func fenceOf(t string) string {
	for _, c := range []string{"`", "~"} {
		n := 0
		for n < len(t) && t[n] == c[0] {
			n++
		}
		if n >= 3 {
			return strings.Repeat(c, n)
		}
	}
	return ""
}

// unit is one sentence, or one list item, heading or table cell.
type unit struct {
	text    string
	heading bool // a markdown heading
	list    bool // a list item or a table cell
	colon   bool // ends in ':' (a label when it has no final ending)
}

var (
	listMarkRe = regexp.MustCompile(`^(?:[-*+•·▪◦]|\d{1,3}[.)]|\(\d{1,3}\)|[①-⑳]|[가-하][.)])\s+`)
	headingRe  = regexp.MustCompile(`^#{1,6}\s+`)
	ruleRe     = regexp.MustCompile(`^(?:[-*_]\s*){3,}$`)
	tableSepRe = regexp.MustCompile(`^\|?[\s:|-]+\|?$`)
)

// lineBody strips a line's markdown frame: heading marks, a blockquote mark
// and a list marker.
func lineBody(t string) (body string, heading, list bool) {
	t = strings.TrimSpace(t)
	for strings.HasPrefix(t, ">") {
		t = strings.TrimSpace(t[1:])
	}
	if m := headingRe.FindString(t); m != "" {
		return strings.TrimSpace(strings.TrimRight(t[len(m):], "# ")), true, false
	}
	if m := listMarkRe.FindString(t); m != "" {
		return strings.TrimSpace(t[len(m):]), false, true
	}
	return t, false, false
}

// units splits prose into sentences: a line is never part of two units, a
// list item, heading or table cell is a unit of its own, and inside a line
// a sentence ends at terminal punctuation outside quotes and brackets (see
// splitLine).
func units(p string) []unit {
	var out []unit
	for _, ln := range strings.Split(p, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || ruleRe.MatchString(t) {
			continue
		}
		if strings.HasPrefix(t, "|") {
			if tableSepRe.MatchString(t) {
				continue
			}
			for _, cell := range strings.Split(strings.Trim(t, "|"), "|") {
				if c := strings.TrimSpace(cell); hasLetter(c) {
					out = append(out, unit{text: c, list: true})
				}
			}
			continue
		}
		body, heading, list := lineBody(t)
		for _, s := range splitLine(body) {
			if !hasLetter(s) {
				continue
			}
			out = append(out, unit{text: s, heading: heading, list: list, colon: strings.HasSuffix(s, ":")})
		}
	}
	return out
}

// sentences are the units a reader counts: a heading and a label line (one
// that ends in ':' and has no final ending) are not sentences.
func sentences(p string) []unit {
	var out []unit
	for _, u := range units(p) {
		if u.heading || (u.colon && registerOf(u.text) == RegSkip) {
			continue
		}
		out = append(out, u)
	}
	return out
}

func isOpenQuote(r rune) bool  { return strings.ContainsRune("“‘「『«(（[［{", r) }
func isCloseQuote(r rune) bool { return strings.ContainsRune("”’」』»)）]］}", r) }
func isTerminal(r rune) bool   { return strings.ContainsRune(".!?。！？…", r) }

// splitLine splits one line into sentences. A sentence ends after a run of
// terminal punctuation (. ! ? 。 …) that stands outside quotes and brackets
// and is followed by a space or the line's end, except:
//   - a bare number's period ("2026. 3. 2.", "1. ") ends nothing mid-line;
//   - an ellipsis ends a sentence only after a final ending ("모르겠어요...
//     다시"), not after an unfinished word ("그게... 사실은");
//
// and it also ends, without punctuation, after a final ending followed by an
// emoji or ㅋㅋ-type jamo ("좋네요 😊 산책"), and after a 합쇼체 or 해요체
// word followed by a space and Hangul ("감사합니다 다음은").
func splitLine(line string) []string {
	rs := []rune(line)
	var out []string
	start := 0
	depth := 0      // brackets and curly quotes
	straight := 0   // open straight double quote
	apostr := false // open straight single quote
	cut := func(end int) {
		if s := strings.TrimSpace(string(rs[start:end])); s != "" {
			out = append(out, s)
		}
		start = end
	}
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '"':
			straight ^= 1
			continue
		case r == '\'':
			if i > 0 && (isLatin(rs[i-1]) || isDigit(rs[i-1])) && i+1 < len(rs) && isLatin(rs[i+1]) {
				continue // an apostrophe inside a word: don't
			}
			apostr = !apostr
			continue
		case isOpenQuote(r):
			depth++
			continue
		case isCloseQuote(r):
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth > 0 || straight > 0 || apostr {
			continue
		}
		if isTerminal(r) {
			j := i
			for j < len(rs) && (isTerminal(rs[j]) || rs[j] == '~') {
				j++
			}
			run := string(rs[i:j])
			for j < len(rs) && isCloseQuote(rs[j]) {
				j++
			}
			if j < len(rs) && !unicode.IsSpace(rs[j]) {
				i = j - 1
				continue
			}
			before := lastWord(rs[start:i])
			switch {
			case run == "." && j < len(rs) && isNumberWord(before):
				// "2026. 3. 2." or a list marker: not an ending mid-line
			case strings.Trim(run, ".…") == "" && run != "." &&
				registerOfWord(hangulTail(strings.TrimRightFunc(before, isTrailDecor)), false) == RegSkip:
				// an ellipsis after an unfinished word
			default:
				cut(j)
			}
			i = j - 1
			continue
		}
		if unicode.IsSpace(r) && i+1 < len(rs) && isSyllable(rs[i+1]) && i > start {
			if endsSentenceUnpunctuated(rs[start:i]) {
				cut(i)
			}
		}
	}
	cut(len(rs))
	return out
}

// lastWord is the last whitespace-separated word of rs.
func lastWord(rs []rune) string {
	f := strings.Fields(string(rs))
	if len(f) == 0 {
		return ""
	}
	return f[len(f)-1]
}

func isNumberWord(w string) bool {
	if w == "" {
		return false
	}
	for _, r := range w {
		if !isDigit(r) {
			return false
		}
	}
	return true
}

// endsSentenceUnpunctuated reports whether the text before a space ends a
// sentence that has no punctuation: a final ending followed by trailing
// emoji or jamo, or a 합쇼체 or 해요체 word.
func endsSentenceUnpunctuated(rs []rune) bool {
	f := strings.Fields(string(rs))
	if len(f) == 0 {
		return false
	}
	last := f[len(f)-1]
	core := strings.TrimRightFunc(last, isTrailDecor)
	if core != last {
		// trailing emoji or jamo: the word before it, or this word without it
		w := core
		if w == "" {
			if len(f) < 2 {
				return false
			}
			w = strings.TrimRightFunc(f[len(f)-2], isTrailDecor)
		}
		return registerOfWord(hangulTail(w), false) != RegSkip
	}
	switch registerOfWord(hangulTail(last), false) {
	case RegHapsyo, RegHaeyo:
		return hangulTail(last) == last
	}
	return false
}

// hangulTail is the run of Hangul syllables that ends w.
func hangulTail(w string) string {
	rs := []rune(w)
	i := len(rs)
	for i > 0 && isSyllable(rs[i-1]) {
		i--
	}
	return string(rs[i:])
}

// words are the eojeol of a text that hold a letter.
func words(s string) []string {
	var out []string
	for _, w := range strings.Fields(s) {
		if hasLetter(w) {
			out = append(out, w)
		}
	}
	return out
}
