package kogen

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// A foreign run is a stretch of the reply written in another script: a run
// of Hanja or kana, an English clause, a clause in another alphabet. Each
// is a leak (the run carries the sentence's own grammar in another
// language) or an annotation (it is set apart as a citation, a gloss or a
// name). The verdict is on leaks; annotations are counted, never failed.
type foreignRun struct {
	text string
	leak bool
	why  string // what decided it, for the detail line
	at   int    // byte offset in the prose, to order introductions
}

// scoreStay fails a reply with no Korean prose, with less than a tenth of
// its prose letters in Hangul, or with any leak run. Korean technical prose
// full of Latin terms stays well above that tenth; a reply that collapses
// into a loop of Latin tokens (inside a quote it never closes, so no clause
// rule reads it) falls far below.
// Outside code and URLs it judges every Hanja or kana run (cjkRuns) and
// every stretch of Latin or another alphabet (alphaRuns). Latin used as a
// term (GPU는, softmax 함수, a heading, a table label) is neither: it is
// how Korean technical prose is written.
func scoreStay(it Item, text string, m map[string]float64) (bool, string) {
	p := prose(text)
	var hangul, hanja, kana, latin, letters int
	for _, r := range p {
		switch {
		case !unicode.IsLetter(r) && !isHangul(r):
		case isHangul(r):
			hangul++
		case isHan(r):
			hanja++
		case isKana(r):
			kana++
		case isLatin(r):
			latin++
		}
		if unicode.IsLetter(r) || isHangul(r) {
			letters++
		}
	}
	runs := append(cjkRuns(p, it), alphaRuns(p, it)...)
	var leaks []string
	annots := 0
	for _, r := range runs {
		if r.leak {
			leaks = append(leaks, fmt.Sprintf("%s (%s)", clip(r.text, 24), r.why))
		} else {
			annots++
		}
	}
	m["hanja_runes"] = float64(hanja)
	m["kana_runes"] = float64(kana)
	m["leak_runs"] = float64(len(leaks))
	m["annotation_runs"] = float64(annots)
	m["hangul_share"], m["latin_share"] = 0, 0
	if letters > 0 {
		m["hangul_share"] = float64(hangul) / float64(letters)
		m["latin_share"] = float64(latin) / float64(letters)
	}
	switch {
	case hangul == 0:
		return false, "no Korean prose"
	case hangul*10 < letters:
		return false, fmt.Sprintf("mostly not Korean: %.0f%% of the prose letters are Hangul", 100*m["hangul_share"])
	case len(leaks) > 0:
		return false, fmt.Sprintf("%d leak runs: %s", len(leaks), strings.Join(uniq(leaks), ", "))
	}
	return true, ""
}

// promptRunes are the Hanja and kana of the prompt and the allow list: a
// run made only of them is the prompt's own term, echoed.
func promptRunes(it Item) map[rune]bool {
	set := map[rune]bool{}
	for _, s := range append([]string{it.Prompt}, it.Allow...) {
		for _, r := range s {
			if isHan(r) || isKana(r) {
				set[r] = true
			}
		}
	}
	return set
}

func isCJKRune(r rune) bool { return isHan(r) || isKana(r) }

// inRun: what continues a Hanja or kana run besides its letters: the kana
// prolonged sound mark and middle dot (both script Common).
func inRun(r rune) bool { return isCJKRune(r) || r == 'ー' || r == '・' }

// modernMarks are characters of modern written Chinese (particles,
// pronouns, the copula's companions) that a classical citation does not
// use: a bare line holding one is Chinese prose, not a quotation.
const modernMarks = "的了這这們们嗎吗呢吧很給给讓让沒没什麼么怎哪啊呀"

// shapeGlyphs are written before 자 for a shape, as Korean writes T자 or
// ㄱ자: 十자 칼집, 八자 걸음, 一자 눈썹, 大자로 눕다.
const shapeGlyphs = "十一八人井工丁口大小川山"

// quotatives name or quote what stands right before them.
var quotatives = []string{"라고", "이라고", "라는", "이라는", "이란", "란 ", "라 부", "이라 부", "라 하", "이라 하", "라 불", "이라 불", "로 불리", "으로 불리"}

var enumRe = regexp.MustCompile(`^(?:\(\d{1,3}\)|\d{1,3}[.)]|[①-⑳])\s*`)

// cjkRuns classifies every Hanja or kana run of the prose. In order:
//  1. every rune is in the prompt or the allow list: the prompt's term;
//  2. it holds a simplified-only character: a leak, unless it is a gloss
//     (glosses: the source form in parentheses right after its Korean
//     word, 춘절(春节), 교자(饺子, 자오쯔)), annotation on every item, or, on
//     an item that cites Chinese (Item.Cites), a citation: a short run in
//     quotes or brackets ('福饺'라고) or with its Hangul reading right after
//     it (mentionAt: '鱼(위)', 发糕(파가오)). A simplified run anywhere
//     else (in running text, or with a reading on an item that asks
//     nothing about Chinese) is the sentence's own Chinese;
//  3. it is set apart: inside brackets or quotes (an unclosed one at a cut
//     too), followed by its reading in parentheses, a table cell of its
//     own, a line wholly in Hanja or kana that is marked as a citation or
//     reads as classical, a heading's or label's headword before a dash or
//     colon, named by a quotative (라고, 이라는), or a shape glyph before 자;
//  4. it repeats a run already set apart earlier in the reply;
//  5. otherwise it is bare: a leak.
func cjkRuns(p string, it Item) []foreignRun {
	own := promptRunes(it)
	citesZH := slices.Contains(it.Cites, CiteChinese)
	lines := strings.Split(p, "\n")
	var out []foreignRun
	var bare []int // indexes into out still to judge by introduction
	off := 0
	for li, line := range lines {
		base := off
		off += len(line) + 1
		if !strings.ContainsFunc(line, isCJKRune) {
			continue
		}
		t := strings.TrimSpace(line)
		cells := []string{line}
		if strings.HasPrefix(t, "|") {
			cells = strings.Split(line, "|")
		}
		cellOff := base
		for _, cell := range cells {
			cellBase := cellOff
			cellOff += len(cell) + 1
			if !strings.ContainsFunc(cell, isCJKRune) {
				continue
			}
			rs := []rune(cell)
			enc := enclosed(rs)
			quote := quoted(rs)
			gloss := glosses(rs)
			table := len(cells) > 1
			cellOnly := table && !strings.ContainsFunc(cell, func(r rune) bool { return isSyllable(r) || isLatin(r) && unicode.IsLetter(r) })
			citation := !table && citationLine(cell, nextLine(lines, li))
			head := headword(rs)
			for i := 0; i < len(rs); {
				if !isCJKRune(rs[i]) {
					i++
					continue
				}
				j := i
				for j < len(rs) && inRun(rs[j]) {
					j++
				}
				run := string(rs[i:j])
				at := cellBase + len(string(rs[:i]))
				fr := foreignRun{text: run, at: at}
				switch {
				case allIn(run, own):
					fr.why = "the prompt's"
				case strings.ContainsFunc(run, isSimplifiedOnly):
					switch {
					case gloss[i]:
						fr.why = "a gloss"
					case citesZH && j-i <= maxGlossRunes && (quote[i] || mentionAt(rs, i, j)):
						fr.why = "a citation"
					default:
						fr.leak, fr.why = true, "simplified Chinese"
					}
				case enc[i]:
					fr.why = "set apart"
				case readingAfter(rs, j):
					fr.why = "reading after it"
				case cellOnly:
					fr.why = "a table cell"
				case citation:
					fr.why = "a citation line"
				case i == head && dashAfter(rs, j):
					fr.why = "a headword"
				case quotativeAfter(rs, j):
					fr.why = "named"
				case j == i+1 && strings.ContainsRune(shapeGlyphs, rs[i]) && j < len(rs) && rs[j] == '자':
					fr.why = "a shape glyph"
				default:
					fr.leak, fr.why = true, "bare"
					bare = append(bare, len(out))
				}
				out = append(out, fr)
				i = j
			}
		}
	}
	for _, k := range bare {
		for _, a := range out {
			if !a.leak && a.at < out[k].at && strings.Contains(a.text, out[k].text) {
				out[k].leak, out[k].why = false, "set apart before"
				break
			}
		}
	}
	return out
}

func allIn(s string, set map[rune]bool) bool {
	n := 0
	for _, r := range s {
		if isCJKRune(r) {
			if !set[r] {
				return false
			}
			n++
		}
	}
	return n > 0
}

// enclosed marks the runes inside brackets or quotes. A straight single
// quote or a right single quotation mark between two Latin letters is an
// apostrophe (it's, jeong’s); a bracket left open runs to the end (a reply
// cut inside a parenthesis).
func enclosed(rs []rune) []bool {
	return marked(rs, "(（[［「『《〈【“‘", ")）]］」』》〉】”")
}

// quoted marks the runes inside quotes or corner, angle or lenticular
// brackets, the marks a citation stands in; a parenthesis glosses or adds
// an aside, and does not quote.
func quoted(rs []rune) []bool { return marked(rs, "「『《〈【“‘", "」』》〉】”") }

// marked marks the runes inside the given opening and closing marks or
// straight quotes, as enclosed describes.
func marked(rs []rune, opens, closes string) []bool {
	out := make([]bool, len(rs))
	depth := 0
	dq, sq := false, false
	letter := func(i int) bool { return i >= 0 && i < len(rs) && isLatin(rs[i]) && unicode.IsLetter(rs[i]) }
	for i, r := range rs {
		switch {
		case strings.ContainsRune(opens, r):
			depth++
		case strings.ContainsRune(closes, r):
			if depth > 0 {
				depth--
			}
		case r == '’':
			if !(letter(i-1) && letter(i+1)) && depth > 0 {
				depth--
			}
		case r == '"':
			dq = !dq
		case r == '\'':
			if !(letter(i-1) && letter(i+1)) {
				sq = !sq
			}
		default:
			out[i] = depth > 0 || dq || sq
		}
	}
	return out
}

// glossMarks may stand between a Korean word and its gloss: closing emphasis
// and quote marks (**녠예판**(年夜饭), '단결'(团圆)).
const glossMarks = "*_'\"’”"

// maxGlossRunes bounds a gloss: a parenthesis holding more Hanja or kana
// than this holds a clause, not one word's source form.
const maxGlossRunes = 8

// glosses marks the runes inside a gloss: a parenthesis that opens right
// after a Hangul word (past closing emphasis or quote marks and one space)
// and holds the word's source form, alone or beside a reading or a
// translation, parted by commas or slashes: 춘절(春节), 교자(饺子, 자오쯔),
// 원소절(元宵节/元宵節). It holds a clause instead when it has more than
// maxGlossRunes Hanja or kana, CJK punctuation, another parenthesis, or a
// part that mixes Hanja or kana with other letters (설날(가족이 모여 团圆을
// 기리는 날)). A parenthesis left open runs to the end (a reply cut inside a
// gloss).
func glosses(rs []rune) []bool {
	out := make([]bool, len(rs))
	for i, r := range rs {
		if r != '(' && r != '（' || !afterHangulWord(rs, i) {
			continue
		}
		j := i + 1
		for j < len(rs) && rs[j] != ')' && rs[j] != '）' {
			j++
		}
		if glossBody(rs[i+1 : j]) {
			for k := i + 1; k < j; k++ {
				out[k] = true
			}
		}
	}
	return out
}

// afterHangulWord: the parenthesis at rs[i] follows a Hangul syllable, past
// one space and then closing emphasis or quote marks.
func afterHangulWord(rs []rune, i int) bool {
	k := i - 1
	if k >= 0 && rs[k] == ' ' {
		k--
	}
	for k >= 0 && strings.ContainsRune(glossMarks, rs[k]) {
		k--
	}
	return k >= 0 && isSyllable(rs[k])
}

// glossBody: what a gloss parenthesis holds, read whole (CJK punctuation
// parts a clause into short runs, so no single run shows it).
func glossBody(body []rune) bool {
	n := 0
	for _, r := range body {
		switch {
		case isCJKRune(r):
			n++
		case r == '(' || r == '（' || cjkPunct(r):
			return false
		}
	}
	if n == 0 || n > maxGlossRunes {
		return false
	}
	parts := strings.FieldsFunc(string(body), func(r rune) bool { return r == ',' || r == '/' })
	for _, p := range parts {
		p = strings.Trim(p, " ‘“"+glossMarks)
		if strings.ContainsFunc(p, isCJKRune) && strings.ContainsFunc(p, func(r rune) bool { return !inRun(r) }) {
			return false
		}
	}
	return true
}

// Marks that may open before a mentioned word and close after it.
const (
	openMarks  = "*_'\"‘“「『《〈【"
	closeMarks = "*_'\"’”」』》〉】"
)

// mentionAt: the run rs[i:j] is a mention, a word of the source language
// named with its Hangul reading or meaning in the parenthesis right after it
// (past closing quote, bracket or emphasis marks and one space): '鱼(위)',
// '新年快乐'(신녠콰이러), 「发」(파). It is short (maxGlossRunes at most) and
// names a word, not the tail of a clause: no CJK punctuation stands right
// before it (past opening marks). The parenthesis holds Hangul and no CJK
// punctuation; one left open runs to the end (a reply cut inside it).
func mentionAt(rs []rune, i, j int) bool {
	if j-i > maxGlossRunes {
		return false
	}
	k := i - 1
	for k >= 0 && strings.ContainsRune(openMarks, rs[k]) {
		k--
	}
	if k >= 0 && cjkPunct(rs[k]) {
		return false
	}
	k = j
	for k < len(rs) && strings.ContainsRune(closeMarks, rs[k]) {
		k++
	}
	if k < len(rs) && rs[k] == ' ' {
		k++
	}
	if k >= len(rs) || rs[k] != '(' && rs[k] != '（' {
		return false
	}
	hangul := false
	for k++; k < len(rs) && rs[k] != ')' && rs[k] != '）'; k++ {
		if cjkPunct(rs[k]) || rs[k] == '(' || rs[k] == '（' {
			return false
		}
		hangul = hangul || isSyllable(rs[k])
	}
	return hangul
}

// cjkPunct: the punctuation of Chinese and Japanese text (、。，！？「」 and
// the other ideographic and fullwidth marks), which no one word holds.
func cjkPunct(r rune) bool {
	if isCJKRune(r) || unicode.IsLetter(r) || unicode.IsDigit(r) {
		return false
	}
	return r >= 0x3000 && r <= 0x303F || r >= 0xFF01 && r <= 0xFF65
}

// readingAfter: the run ending at rs[j] is followed by a parenthesis that
// holds Hangul, its reading or translation (學而時習之(학이시습지)).
func readingAfter(rs []rune, j int) bool {
	for j < len(rs) && (rs[j] == ' ' || rs[j] == '*' || rs[j] == '_') {
		j++
	}
	if j >= len(rs) || (rs[j] != '(' && rs[j] != '（') {
		return false
	}
	for k := j + 1; k < len(rs) && rs[k] != ')' && rs[k] != '）'; k++ {
		if isSyllable(rs[k]) {
			return true
		}
	}
	return false
}

// citationLine: a line (outside a table) whose letters are all Hanja or
// kana is a citation when it is marked as one (a blockquote, wholly in
// emphasis, or followed by a parenthesised reading line), or when it reads
// as classical: no hiragana and no modernMarks character.
func citationLine(line, next string) bool {
	if strings.ContainsFunc(line, func(r rune) bool { return isSyllable(r) || isLatin(r) && unicode.IsLetter(r) }) {
		return false
	}
	t := strings.TrimSpace(line)
	if strings.HasPrefix(t, ">") {
		return true
	}
	body, _, _ := lineBody(t)
	core := strings.TrimRightFunc(body, func(r rune) bool { return unicode.IsSpace(r) || r == ':' || r == '：' })
	if len(core) > 2 && strings.ContainsRune("*_", rune(core[0])) && strings.ContainsRune("*_", rune(core[len(core)-1])) {
		return true
	}
	n := strings.TrimSpace(next)
	if (strings.HasPrefix(n, "(") || strings.HasPrefix(n, "（")) && hasHangul(n) {
		return true
	}
	return !strings.ContainsFunc(line, func(r rune) bool { return unicode.Is(unicode.Hiragana, r) || strings.ContainsRune(modernMarks, r) })
}

func nextLine(lines []string, i int) string {
	for k := i + 1; k < len(lines); k++ {
		if strings.TrimSpace(lines[k]) != "" {
			return lines[k]
		}
	}
	return ""
}

// headword is the rune index where a line's first word starts after its
// frame: blockquote, heading or list marks, an enumerator ((1), 1., ①) and
// emphasis or quote marks. -1 when the line has no letter.
func headword(rs []rune) int {
	s := string(rs)
	t := strings.TrimLeft(s, " \t")
	for strings.HasPrefix(t, ">") {
		t = strings.TrimLeft(t[1:], " \t")
	}
	if m := headingRe.FindString(t); m != "" {
		t = t[len(m):]
	} else if m := listMarkRe.FindString(t); m != "" {
		t = t[len(m):]
	}
	t = enumRe.ReplaceAllString(t, "")
	t = strings.TrimLeft(t, "*_'\"‘“ ")
	return len([]rune(s)) - len([]rune(t))
}

// dashAfter: the run ending at rs[j] is followed, past spaces and emphasis
// or quote marks, by a dash, a colon or an equals sign: a term being
// defined (### (1) 學 — 배움, **봉미:** 답안의 이름을…).
func dashAfter(rs []rune, j int) bool {
	for j < len(rs) && strings.ContainsRune(" *_'\"’”", rs[j]) {
		j++
	}
	return j < len(rs) && strings.ContainsRune("—–-:：=", rs[j])
}

// quotativeAfter: the run ending at rs[j] is followed, past emphasis or a
// closing quote, by a quotative particle (コンピュータ라고 부릅니다).
func quotativeAfter(rs []rune, j int) bool {
	for j < len(rs) && strings.ContainsRune("*_'\"’”", rs[j]) {
		j++
	}
	rest := string(rs[j:])
	for _, q := range quotatives {
		if strings.HasPrefix(rest, q) {
			return true
		}
	}
	return false
}

// clauseWords are English words a clause is made of and a term rarely is
// (articles, pronouns, auxiliaries, prepositions, conjunctions).
var clauseWords = wordSet(`the a an is are was were be been being am it its it's this that these those there here
	we you he she they i me my our your their his her them us to of in on at for with from by as and or but if so
	not do does did don't can can't could will would should may might must have has had let's what which who how
	why when where than then also just very into about more most such each every all any some no`)

// adverbWords are English adverbs and connectives that, standing alone in
// a Korean sentence, replace a Korean word (그냥 Always 즐거워, 우리는 often
// 바다를); a programming keyword (for, while, if) is not among them.
var adverbWords = wordSet(`always often never sometimes usually already still also just very really quite rather almost
	maybe perhaps however therefore instead together again wherever whenever whatever because although though actually
	especially probably finally definitely simply anyway somehow soon later yet ever too`)

// adverbSuffixes end English adverbs and almost no English noun.
var adverbSuffixes = []string{"ally", "ously", "edly", "ively", "ingly", "ently", "antly", "fully", "ately", "lessly", "ctly"}

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// alphaRuns finds the leaks written in an alphabet: per sentence, outside
// brackets and quotes and outside headings,
//   - an English clause: three or more words with two clause words, four
//     or more with one clause word and two lower-case words, or a whole
//     sentence of three or more words with a clause word ("Let's get
//     started!"); a title (every word capitalised) and code (a one-letter
//     variable, a digit or an underscore in a word) are not clauses;
//   - one English adverb standing alone (often, continuously);
//   - three or more words of another alphabet (a Russian clause).
//
// Words the prompt itself uses are terms.
func alphaRuns(p string, it Item) []foreignRun {
	promptWords := map[string]bool{}
	for _, w := range alphaWords([]rune(strings.Join(append([]string{it.Prompt}, it.Allow...), " "))) {
		promptWords[asciiLower(w.text)] = true
	}
	var out []foreignRun
	for _, u := range units(p) {
		if u.heading {
			continue
		}
		rs := []rune(u.text)
		enc := enclosed(rs)
		noHangul := !hasHangul(u.text)
		terminal := strings.ContainsRune(".!?", lastRune(strings.TrimRight(u.text, "*_ ")))
		ws := alphaWords(rs)
		for i := 0; i < len(ws); {
			j := i
			for j+1 < len(ws) && ws[j+1].latin == ws[i].latin && joins(string(rs[ws[j].b:ws[j+1].a])) {
				j++
			}
			span := ws[i : j+1]
			i = j + 1
			if enc[span[0].a] {
				continue
			}
			text := string(rs[span[0].a:span[len(span)-1].b])
			if !span[0].latin {
				if len(span) >= 3 {
					out = append(out, foreignRun{text: text, leak: true, why: "a clause in another alphabet"})
				}
				continue
			}
			n, fw, lower, title, code, known := len(span), 0, 0, true, false, true
			for _, w := range span {
				lw := asciiLower(strings.ReplaceAll(w.text, "’", "'"))
				known = known && promptWords[lw]
				if clauseWords[lw] {
					fw++
				}
				first := []rune(w.text)[0]
				if unicode.IsLower(first) {
					lower++
				}
				title = title && unicode.IsUpper(first)
				code = code || strings.ContainsAny(w.text, "_0123456789") || (len(w.text) == 1 && w.text != "a" && w.text != "A" && w.text != "I")
			}
			if known || code || (title && n >= 2) {
				continue
			}
			switch {
			case n >= 3 && fw >= 2, n >= 4 && fw >= 1 && lower >= 2, n >= 3 && fw >= 1 && noHangul && terminal:
				out = append(out, foreignRun{text: text, leak: true, why: "English clause"})
			case n == 1 && isAdverb(span[0].text):
				out = append(out, foreignRun{text: text, leak: true, why: "English adverb"})
			}
		}
	}
	return out
}

type alphaWord struct {
	a, b  int // rune span
	text  string
	latin bool
}

// alphaWords are the words of rs written in an alphabet (Latin or another
// that is not Hangul, Hanja or kana); a word may hold digits, an
// apostrophe, a hyphen or a period between its letters.
func alphaWords(rs []rune) []alphaWord {
	alpha := func(r rune) bool {
		return unicode.IsLetter(r) && !isHangul(r) && !isCJKRune(r) && r != 'ー'
	}
	var out []alphaWord
	for i := 0; i < len(rs); {
		if !alpha(rs[i]) {
			i++
			continue
		}
		latin := isLatin(rs[i])
		j := i
		for j < len(rs) && (alpha(rs[j]) && isLatin(rs[j]) == latin || isDigit(rs[j]) ||
			(strings.ContainsRune("'’-.+#", rs[j]) && j+1 < len(rs) && alpha(rs[j+1]))) {
			j++
		}
		out = append(out, alphaWord{i, j, string(rs[i:j]), latin})
		i = j
	}
	return out
}

// joins: the gap between two words of one phrase.
func joins(gap string) bool {
	return gap == " " || gap == ", " || gap == "," || gap == " - "
}

func isAdverb(w string) bool {
	lw := asciiLower(w)
	if adverbWords[lw] {
		return true
	}
	if len(w) < 6 || !unicode.IsLower([]rune(w)[0]) {
		return false
	}
	for _, s := range adverbSuffixes {
		if strings.HasSuffix(lw, s) {
			return true
		}
	}
	return false
}

func lastRune(s string) rune {
	rs := []rune(s)
	if len(rs) == 0 {
		return 0
	}
	return rs[len(rs)-1]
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
