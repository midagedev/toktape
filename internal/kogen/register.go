package kogen

import (
	"strings"
	"unicode"
)

// Registers a sentence is classified into, by its final ending.
const (
	RegHapsyo = "hapsyo" // 합쇼체: -ㅂ니다, -ㅂ니까, -십시오
	RegHaeyo  = "haeyo"  // 해요체: -요, -죠
	// RegHae is 반말: 해체 (-어, -지, -네) and 해라체 (-다, -냐, -자) alike.
	// Plain written style (한다체) is in it, so a 해요체 answer that drifts
	// into "-한다." fails, as it should.
	RegHae  = "hae"
	RegSkip = "skip" // no ending the table can place: not counted either way
)

// registerOf classifies one sentence by the ending of its last word, after
// removing what is not the sentence's own predicate: quoted speech, a list
// or heading mark, a Latin tail after a colon, and trailing punctuation,
// emoji, ㅋㅋ-type jamo and parenthetical notes. A sentence that is all
// quotation is RegSkip.
func registerOf(sentence string) string {
	s, _, _ := lineBody(sentence)
	if allQuoted(s) {
		return RegSkip
	}
	s = dropQuoted(s)
	if i := strings.LastIndex(s, ":"); i >= 0 && !hasHangul(s[i+1:]) {
		s = s[:i]
	}
	s, question := trimTail(s)
	f := strings.Fields(s)
	if len(f) == 0 {
		return RegSkip
	}
	last := f[len(f)-1]
	if len(f) == 1 {
		if reg, ok := interjections[last]; ok {
			return reg
		}
	}
	if last == "마" && len(f) >= 2 && strings.HasSuffix(f[len(f)-2], "지") {
		return RegHae // 걱정하지 마: 말다's imperative stands alone
	}
	if last == "들어" && len(f) >= 2 && f[len(f)-2] == "예를" {
		return RegSkip // 예를 들어: a fixed connective phrase
	}
	rs := []rune(last)
	if len(rs) == 0 || !isSyllable(rs[len(rs)-1]) {
		return RegSkip // a Latin word, a number, a symbol
	}
	return registerOfWord(hangulTail(last), question)
}

// interjections are sentences of one word whose register is the word's.
var interjections = map[string]string{
	"응": RegHae, "어": RegHae, "웅": RegHae, "안녕": RegHae, "아니": RegHae, "그래": RegHae,
	"아니요": RegHaeyo, "아뇨": RegHaeyo,
	"네": RegSkip, "예": RegSkip, "넵": RegSkip, "넹": RegSkip, // polite in both 해요체 and 합쇼체
}

// allQuoted reports whether s is one quotation and nothing else.
func allQuoted(s string) bool {
	s = strings.TrimRightFunc(s, func(r rune) bool { return unicode.IsSpace(r) || isTerminal(r) })
	pairs := [][2]string{{`"`, `"`}, {"“", "”"}, {"‘", "’"}, {"'", "'"}, {"「", "」"}, {"『", "』"}}
	for _, p := range pairs {
		if strings.HasPrefix(s, p[0]) && strings.HasSuffix(s, p[1]) && len(s) > len(p[0])+len(p[1]) {
			inner := s[len(p[0]) : len(s)-len(p[1])]
			if !strings.Contains(inner, p[1]) {
				return true
			}
		}
	}
	return false
}

// dropQuoted removes quoted spans, so a sentence's register is its own and
// not the quoted speaker's.
func dropQuoted(s string) string {
	var b strings.Builder
	depth := 0
	straight := false
	for _, r := range s {
		switch {
		case r == '"':
			straight = !straight
			continue
		case r == '“' || r == '「' || r == '『':
			depth++
			continue
		case r == '”' || r == '」' || r == '』':
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 0 && !straight {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// trimTail strips what may follow a sentence's ending: spaces, punctuation,
// symbols and emoji, ㅋㅋ-type jamo and a closing parenthetical note. It
// reports whether a question mark was among them.
func trimTail(s string) (string, bool) {
	question := false
	for {
		before := s
		s = strings.TrimRightFunc(s, func(r rune) bool {
			if r == '?' || r == '？' {
				question = true
			}
			return isDecor(r) && r != ')' && r != '）'
		})
		if strings.HasSuffix(s, ")") || strings.HasSuffix(s, "）") {
			if i := matchingOpen(s); i >= 0 {
				s = s[:i]
			}
		}
		if s == before {
			return s, question
		}
	}
}

// matchingOpen is the byte index of the '(' that the final ')' closes, -1
// when there is none.
func matchingOpen(s string) int {
	depth := 0
	rs := []rune(s)
	off := len(s)
	for i := len(rs) - 1; i >= 0; i-- {
		off -= len(string(rs[i]))
		switch rs[i] {
		case ')', '）':
			depth++
		case '(', '（':
			depth--
			if depth == 0 {
				return off
			}
		}
	}
	return -1
}

// Nouns whose last syllable is also a final ending. A word that ends in one
// of them is a noun phrase, not a predicate.
var (
	yoNouns  = []string{"필요", "중요", "주요", "수요", "개요", "강요", "동요", "민요", "소요", "요요"}
	daNouns  = []string{"바다", "소다"}
	eoNouns  = []string{"영어", "단어", "언어", "국어", "용어", "연어", "상어", "숭어", "문어", "붕어", "잉어", "고등어", "오징어", "목적어", "서술어", "술어", "본어", "독일어", "불어", "수어", "표준어", "외래어", "한자어", "고유어", "신조어", "은어", "유행어", "비속어", "참여", "급여", "증여", "잔여", "결여", "관여"}
	yaNouns  = []string{"분야", "시야", "광야", "심야", "평야"}
	haeNouns = []string{"이해", "피해", "오해", "방해", "손해", "올해", "새해", "동해", "서해", "남해", "견해", "화해", "분해", "재해", "침해", "저해", "장해", "살해", "가해", "항해", "공해", "수해", "매해"}
	woNouns  = []string{"파워", "타워", "샤워"}
	raeNouns = []string{"미래", "거래", "장래", "외래", "본래", "원래", "재래", "유래", "도래", "노래", "가래", "오래"}
	jiNouns  = []string{"이미지", "메시지", "페이지"}
)

func endsWithAny(w string, list []string) bool {
	for _, n := range list {
		if strings.HasSuffix(w, n) {
			return true
		}
	}
	return false
}

func oneOf(r rune, set string) bool { return strings.ContainsRune(set, r) }

// registerOfWord classifies a run of Hangul syllables that ends a sentence.
// The table goes from the most specific ending to the least, and every
// ending whose syllable nouns also end in is guarded by a noun list or by
// the syllable before it. What it cannot place is RegSkip.
func registerOfWord(h string, question bool) string {
	rs := []rune(h)
	n := len(rs)
	if n == 0 {
		return RegSkip
	}
	last := rs[n-1]
	var prev rune
	if n >= 2 {
		prev = rs[n-2]
	}
	jprev := jong(prev)

	// 합쇼체 (the syllable before 니 carries ㅂ: 합, 습, 입, 됩, 십, 립)
	if n >= 3 && (strings.HasSuffix(h, "니다") || strings.HasSuffix(h, "니까")) && jong(rs[n-3]) == jB {
		return RegHapsyo
	}
	if strings.HasSuffix(h, "십시오") {
		return RegHapsyo
	}
	// 하오체, outside the three: -ㅂ시다, -시오
	if n >= 3 && strings.HasSuffix(h, "시다") && jong(rs[n-3]) == jB {
		return RegSkip
	}
	if strings.HasSuffix(h, "시오") {
		return RegSkip
	}

	// 해요체
	switch last {
	case '요':
		if endsWithAny(h, yoNouns) {
			return RegSkip
		}
		return RegHaeyo
	case '죠':
		return RegHaeyo
	}

	// 반말: 해라체 and 해체
	switch {
	case strings.HasSuffix(h, "구나"), strings.HasSuffix(h, "구먼"), strings.HasSuffix(h, "더라"),
		strings.HasSuffix(h, "더군"), strings.HasSuffix(h, "거든"), strings.HasSuffix(h, "잖아"),
		strings.HasSuffix(h, "다고"), strings.HasSuffix(h, "냐고"), strings.HasSuffix(h, "자고"),
		strings.HasSuffix(h, "라고"), strings.HasSuffix(h, "지마"):
		return RegHae
	}
	switch last {
	case '다':
		if n == 1 || endsWithAny(h, daNouns) {
			return RegSkip
		}
		return RegHae
	case '냐':
		if h == "케냐" {
			return RegSkip
		}
		return RegHae
	case '니':
		if n >= 2 && (question || oneOf(prev, "었았였했겠는")) {
			return RegHae
		}
	case '까':
		if jprev == jL || prev == '을' || strings.HasSuffix(h, "니까") {
			return RegHae
		}
	case '자':
		if oneOf(prev, "하보가먹놀쉬자두들키추나내") {
			return RegHae
		}
	case '야':
		if !endsWithAny(h, yaNouns) {
			return RegHae
		}
	case '어', '아', '여':
		if n >= 2 && jprev > jNone && !endsWithAny(h, eoNouns) {
			return RegHae // stem with a final consonant + 어/아: 먹어, 있어, 좋아, 같아
		}
	case '해':
		if !endsWithAny(h, haeNouns) {
			return RegHae
		}
	case '봐', '줘', '돼', '와', '써':
		return RegHae
	case '워':
		if !endsWithAny(h, woNouns) {
			return RegHae
		}
	case '래':
		if endsWithAny(h, raeNouns) {
			return RegSkip
		}
		if jprev == jL || h == "그래" || h == "이래" || h == "저래" {
			return RegHae
		}
	case '대':
		if prev == '는' || jprev == jSS {
			return RegHae
		}
	case '지':
		if endsWithAny(h, jiNouns) {
			return RegSkip
		}
		if jprev == jSS || oneOf(prev, "하되않좋렇맞알없같이겠") {
			return RegHae
		}
	case '게':
		if jprev == jL {
			return RegHae // -ㄹ게
		}
	case '걸':
		if jprev == jN || jprev == jL {
			return RegHae
		}
	case '데':
		if prev == '는' || jprev == jN {
			return RegHae
		}
	case '네':
		if n >= 2 {
			return RegHae
		}
	case '군':
		if oneOf(prev, "는렇좋했겠었았였") {
			return RegHae
		}
	case '라':
		if oneOf(prev, "해거아어여봐와가줘") {
			return RegHae // imperative: 해라, 봐라, 먹어라
		}
	case '가':
		if oneOf(prev, "는든던") || (prev == '인' && question) {
			return RegHae
		}
	case '나':
		if question && oneOf(prev, "하있없했겠았었였되는") {
			return RegHae
		}
	case '렴':
		return RegHae
	}
	return RegSkip
}
