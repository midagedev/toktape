package eval

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// shortReply is the length (in characters) up to which a reply is read by
// ExtractLetter alone: the one-letter replies the prompts ask for, and a
// short sentence around one. Longer replies are what a model writes after
// reasoning, and there the first capital letter is as likely a word of the
// explanation as the answer.
const shortReply = 80

var (
	// An explicit statement of the answer: "answer is (B)", "Answer: **C**",
	// "final answer: D", "정답: B", "정답은 ③입니다", "답: A".
	answerPhraseRE = regexp.MustCompile(`(?i:final answer|correct answer|correct option|correct choice|best answer|best option|answer|정답|답)\s*(?:(?i:is|are)|:|：|은|는|=|→|->)?\s*(?:(?i:is)\s*)?[:：]?\s*[*_"'` + "`" + `]*\s*[(\[]?\s*([A-J]|[①②③④⑤⑥⑦⑧⑨⑩])(?:[^A-Za-z0-9]|$)`)
	boxedRE        = regexp.MustCompile(`\\boxed\{\s*\(?([A-J])\)?\s*\}`)
	// The last line is an option: "B", "(B)", "B. Paris", "**B**".
	lastLineRE = regexp.MustCompile(`^[*_"'` + "`" + `\s]*[(\[]?([A-J])(?:[)\].:*_"'` + "`" + `\s]|$)`)
	// The text ends with a letter after a colon, a bracket or a line break:
	// "Thus: C", "...is\n\nC".
	endLetterRE = regexp.MustCompile(`(?:[:：(\[*\n])\s*([A-J])[\s.)\]*]*$`)
)

var circled = map[string]string{
	"①": "A", "②": "B", "③": "C", "④": "D", "⑤": "E",
	"⑥": "F", "⑦": "G", "⑧": "H", "⑨": "I", "⑩": "J",
}

// ExtractAnswer is the answer letter of a reply that may have reasoned first.
// Reasoning is removed (StripThink). A short reply is ExtractLetter's. A long
// one is read for its explicit answer, the last one it states: "the answer is
// (B) because ...", "Answer: C", "정답: ②", \boxed{D}; else a closing line or
// ending that is only an option. It does not guess the first capital of a
// long text, so a reply that never says its answer is "" (no answer letter).
func ExtractAnswer(text string, nOptions int) string {
	letters := "ABCDEFGHIJ"[:nOptions]
	t := pyStrip(StripThink(text))
	if utf8.RuneCountInString(t) <= shortReply {
		return ExtractLetter(t, nOptions)
	}
	ok := func(l string) string {
		if l != "" && strings.Contains(letters, l) {
			return l
		}
		return ""
	}
	best, bestAt := "", -1
	for _, m := range answerPhraseRE.FindAllStringSubmatchIndex(t, -1) {
		l := t[m[2]:m[3]]
		if c, isCircled := circled[l]; isCircled {
			l = c
		}
		if (l == "A" || l == "I") && opensWords([]rune(t[m[3]:])) {
			continue // "the answer is I think..." opens words, it does not answer
		}
		if ok(l) != "" && m[2] > bestAt {
			best, bestAt = l, m[2]
		}
	}
	for _, m := range boxedRE.FindAllStringSubmatchIndex(t, -1) {
		if l := t[m[2]:m[3]]; ok(l) != "" && m[2] > bestAt {
			best, bestAt = l, m[2]
		}
	}
	if best != "" {
		return best
	}
	lines := strings.Split(t, "\n")
	if m := lastLineRE.FindStringSubmatch(lines[len(lines)-1]); m != nil {
		if l := ok(m[1]); l != "" {
			return l
		}
	}
	if m := endLetterRE.FindStringSubmatch(t); m != nil {
		return ok(m[1])
	}
	return ""
}
