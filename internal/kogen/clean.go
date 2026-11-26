package kogen

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// byteFaults counts what no healthy engine emits, however weak its model:
//   - a U+FFFD, an invalid byte run, or an incomplete UTF-8 sequence at the
//     end (a token boundary cut a multi-byte character and nothing held it);
//   - a run of conjoining jamo (a syllable left decomposed);
//   - a compatibility jamo that is not ㅋㅋ/ㅎㅎ/ㅠㅠ-type writing or a
//     letter named on its own (see badJamoRun);
//   - mojibake: UTF-8 read as Latin-1 or CP1252 (one fault per broken
//     syllable), or as CP949 (one per word holding a Hanja and a syllable
//     outside KS X 1001);
//   - a control character other than tab, newline and carriage return.
func byteFaults(s string) (int, string) {
	kinds := map[string]int{}
	// invalid UTF-8 first; the rest reads the decoded runes
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if !utf8.FullRuneInString(s[i:]) {
				kinds["incomplete UTF-8 at the end"]++
				break
			}
			kinds["invalid UTF-8"]++
			for i < len(s) {
				r, size = utf8.DecodeRuneInString(s[i:])
				if r != utf8.RuneError || size != 1 || !utf8.FullRuneInString(s[i:]) {
					break
				}
				i++
			}
			continue
		}
		i += size
	}
	rs := []rune(strings.ToValidUTF8(s, ""))
	moji := map[int]bool{}
	for i := 0; i+2 < len(rs); i++ {
		if rs[i] >= 0xE0 && rs[i] <= 0xEF && isCP1252Cont(rs[i+1]) && isCP1252Cont(rs[i+2]) {
			kinds["mojibake (UTF-8 read as Latin-1/CP1252)"]++
			moji[i], moji[i+1], moji[i+2] = true, true, true
			i += 2
		}
	}
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == utf8.RuneError:
			kinds["U+FFFD"]++
		case isConjJamo(r):
			kinds["conjoining jamo"]++
			for i+1 < len(rs) && isConjJamo(rs[i+1]) {
				i++
			}
		case isCompatJamo(r):
			j := i
			for j+1 < len(rs) && isCompatJamo(rs[j+1]) {
				j++
			}
			if badJamoRun(rs, i, j) {
				kinds["stray jamo"]++
			}
			i = j
		case moji[i]:
		case unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r':
			kinds["control character"]++
		}
	}
	for _, w := range strings.Fields(string(rs)) {
		han, outside := false, false
		for _, r := range w {
			han = han || isHan(r)
			outside = outside || (isSyllable(r) && !inKSX1001(r))
		}
		if han && outside {
			kinds["mojibake (UTF-8 read as CP949)"]++
		}
	}
	n := 0
	var parts []string
	for _, k := range []string{"U+FFFD", "invalid UTF-8", "incomplete UTF-8 at the end", "conjoining jamo", "stray jamo",
		"mojibake (UTF-8 read as Latin-1/CP1252)", "mojibake (UTF-8 read as CP949)", "control character"} {
		if kinds[k] > 0 {
			n += kinds[k]
			parts = append(parts, fmt.Sprintf("%s %d", k, kinds[k]))
		}
	}
	return n, strings.Join(parts, ", ")
}

// isCP1252Cont: a rune a UTF-8 continuation byte (0x80–0xBF) decodes to
// under Latin-1 or CP1252.
func isCP1252Cont(r rune) bool {
	if r >= 0x80 && r <= 0xBF {
		return true
	}
	return strings.ContainsRune("€‚ƒ„…†‡ˆ‰Š‹ŒŽ‘’“”•–—˜™š›œžŸ", r)
}

// Jamo runs that are writing, not a broken syllable.
var (
	laughJamo = "ㅋㅎㅠㅜㄷㅉㅇㄱㄴㅂㅃㅡ" // ㅋㅋ ㅎㅎ ㅠㅠ ㄷㄷ ㅇㅇ ㄴㄴ ㅃㅃ, one letter repeated
	jamoAbbr  = map[string]bool{"ㅇㅋ": true, "ㅊㅋ": true, "ㄱㅅ": true, "ㅈㅅ": true, "ㅅㄱ": true, "ㅎㅇ": true, "ㅂㅂ": true, "ㄹㅇ": true, "ㅇㅈ": true, "ㄴㄴ": true, "ㄱㄱ": true, "ㅠㅜ": true, "ㅜㅠ": true}
)

// badJamoRun judges the compatibility jamo run rs[i..j]. Writing: a run of
// one laugh/cry letter (ㅋㅋㅋ, ㅠㅠ, ㄷㄷ), a lone ㅋ ㅎ ㅠ ㅜ after a word
// (했어ㅋ), a known two-letter abbreviation (ㅇㅋ), or one letter standing
// apart as a name or a label ('ㄹ', ㄱ, ㄴ, ㄷ). Broken: a lone jamo between
// two syllables (하ㅂ니다), one glued after a word that is not that writing
// (했습니ㄷ), or a longer run that is none of the above (ㅇㅏㄴ).
func badJamoRun(rs []rune, i, j int) bool {
	run := string(rs[i : j+1])
	n := j - i + 1
	gluedL := i > 0 && isSyllable(rs[i-1])
	gluedR := j+1 < len(rs) && isSyllable(rs[j+1])
	same := strings.Trim(run, string(rs[i])) == ""
	laugh := same && strings.ContainsRune(laughJamo, rs[i]) && (n >= 2 || strings.ContainsRune("ㅋㅎㅠㅜ", rs[i]))
	laugh = laugh || (n == 2 && jamoAbbr[run]) || strings.Trim(run, "ㅠㅜ") == ""
	switch {
	case gluedL && gluedR:
		return !laugh || n == 1
	case gluedL:
		return !laugh
	case n == 1:
		return false
	default:
		return !laugh
	}
}

// Text-layer thresholds.
const (
	// maxSeqRep4 is the most of a reply's word 4-grams that may repeat.
	// Prose with a recurring ending ("할 수 있습니다") stays under 0.1; one
	// paragraph said twice reaches 0.5.
	maxSeqRep4 = 0.3
	// A tail loop: the last words repeat a block of up to loopMaxPeriod
	// words at least loopMinRepeats times covering loopMinWords words, or
	// at least loopAnyRepeats times. Without spaces: the last runes repeat
	// a block of up to 20 runes covering loopMinRunes runes.
	loopMaxPeriod  = 40
	loopMinRepeats = 3
	loopMinWords   = 10
	loopAnyRepeats = 6
	loopMinRunes   = 40
)

// scoreClean is the text layer: repetition (seq-rep-4 over words, after
// Welleck et al.'s seq-rep-n), a looping tail, and an ending cut mid-sentence
// while the server says the model stopped on its own.
func scoreClean(text, finishReason string, m map[string]float64) (bool, string) {
	p := prose(text)
	ws := words(p) // list markers and bare numbers hold no letter: a numbered loop is still a loop
	rep := seqRep(ws, 4)
	loop := tailLoop(ws, p)
	cut := finishReason != "length" && !endsInCode(text) && cutEnd(p)
	m["seq_rep_4"] = rep
	m["tail_loop"] = float64(loop)
	m["cut_end"] = 0
	if cut {
		m["cut_end"] = 1
	}
	var why []string
	if rep > maxSeqRep4 {
		why = append(why, fmt.Sprintf("seq-rep-4 %.2f", rep))
	}
	if loop > 0 {
		why = append(why, fmt.Sprintf("the last %d runes loop", loop))
	}
	if cut {
		why = append(why, fmt.Sprintf("ends mid-sentence: %q", clip(lastLine(p), 40)))
	}
	return len(why) == 0, strings.Join(why, ", ")
}

func seqRep(ws []string, n int) float64 {
	total := len(ws) - n + 1
	if total <= 0 {
		return 0
	}
	seen := map[string]bool{}
	for i := 0; i < total; i++ {
		seen[strings.Join(ws[i:i+n], "\x00")] = true
	}
	return 1 - float64(len(seen))/float64(total)
}

// tailLoop is the number of runes in the reply's looping tail, 0 when the
// tail does not loop.
func tailLoop(ws []string, p string) int {
	for period := 1; period <= loopMaxPeriod && period <= len(ws)/2; period++ {
		r := repeats(len(ws), period, func(a, b int) bool { return ws[a] == ws[b] })
		if (r >= loopMinRepeats && r*period >= loopMinWords) || r >= loopAnyRepeats {
			n := 0
			for _, w := range ws[len(ws)-r*period:] {
				n += utf8.RuneCountInString(w)
			}
			return n
		}
	}
	rs := []rune(strings.Join(strings.Fields(p), ""))
	for period := 1; period <= 20 && period <= len(rs)/2; period++ {
		r := repeats(len(rs), period, func(a, b int) bool { return rs[a] == rs[b] })
		if r*period >= loopMinRunes && r >= 4 {
			return r * period
		}
	}
	return 0
}

// repeats counts how many times the last period elements repeat back to
// back at the end of a sequence of length n.
func repeats(n, period int, eq func(a, b int) bool) int {
	r := 1
	for start := n - 2*period; start >= 0; start -= period {
		for k := 0; k < period; k++ {
			if !eq(start+k, n-period+k) {
				return r
			}
		}
		r++
	}
	return r
}

func lastLine(p string) string {
	lines := strings.Split(strings.TrimRight(p, " \t\n"), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// endsInCode reports whether the reply's last line is code: a fenced
// block (closed or not) or a line ending in an inline code span. prose()
// blanks code, so without this the line before a block, or a label before
// its span ("**연결 키워드**: `A → B`"), would read as the reply's end.
func endsInCode(text string) bool {
	fence, last, lastFenced := "", "", false
	for _, ln := range strings.Split(text, "\n") {
		t := strings.TrimSpace(ln)
		if fence != "" {
			if strings.HasPrefix(t, fence) && strings.TrimSpace(strings.TrimLeft(t, fence[:1])) == "" {
				fence = ""
			}
			if t != "" {
				last, lastFenced = t, true
			}
			continue
		}
		if f := fenceOf(t); f != "" {
			fence, last, lastFenced = f, t, true
			continue
		}
		if t != "" {
			last, lastFenced = t, false
		}
	}
	return lastFenced || strings.HasSuffix(last, "`")
}

// cutMarks end a word that cannot end a sentence: object and source
// markers, connective endings, conjunctions and adnominal forms.
var cutMarks = []string{"을", "를", "에서", "으로", "에게", "께서", "하고", "며", "하여", "해서", "지만", "면서", "그리고", "하지만", "그러나", "그래서", "및", "또는", "혹은", "적인", "하는", "되는", "있는", "없는", "같은", "의한", "대한", "위한", "통한", "따른"}

// eulNouns are nouns whose last syllable is the object marker.
var eulNouns = []string{"마을", "가을", "고을", "노을"}

// cutEnd reports whether the prose ends mid-sentence. A last line that is
// a list item, heading or table row ends nothing; one that ends on a comma,
// an opening bracket, a dash or a colon is cut; one with terminal
// punctuation, a closing bracket or an emoji is not; one with none of
// those is cut only when its last word ends in a cutMarks form and is not
// in a register.
func cutEnd(p string) bool {
	t := lastLine(p)
	if t == "" {
		return false
	}
	if _, heading, list := lineBody(t); heading || list || strings.HasPrefix(t, "|") {
		return false
	}
	rs := []rune(t)
	last := rs[len(rs)-1]
	switch {
	case strings.ContainsRune(",，、([{“‘「『-–—:", last):
		return true
	case isTerminal(last) || isCloseQuote(last) || last == '"' || last == '\'' || last == '~' || isTrailDecor(last):
		return false
	}
	if registerOf(t) != RegSkip {
		return false
	}
	f := strings.Fields(t)
	w := f[len(f)-1]
	if endsWithAny(w, eulNouns) {
		return false
	}
	return endsWithAny(w, cutMarks)
}
