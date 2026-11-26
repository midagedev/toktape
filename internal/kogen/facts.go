package kogen

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// A number found in a text.
type number struct {
	kind     string  // FactNumber, FactPercent, FactTimes or FactDate
	v        float64 // not for a date
	y, mo, d int     // a date; y 0 when the text gives no year, d 0 for a month alone
	unit     string  // a key of unitDefs after an amount (3.5km, 20분), or ""
	approx   bool    // marked as rounded: 약 3천, 1만 2천여, 30분 정도
	text     string
	at       int // byte offset in the text it was read from
}

func (n number) String() string { return strings.TrimSpace(n.text) }

// scoreFacts counts the item's facts the reply keeps, the numbers it
// writes in digits that no fact supports, and the facts it gives to the
// wrong subject. It passes when every Must fact is kept, no number is
// unsupported, nothing is swapped and the reply keeps the item's length
// limit.
func scoreFacts(it Item, text string, m map[string]float64) (bool, string) {
	p := prose(text)
	nums := extractNumbers(p)
	an := newAnchors(p, it.Facts, nums)
	kept := 0
	var dropped []string
	for _, f := range it.Facts {
		if an.kept(f) {
			kept++
		} else if f.Must {
			dropped = append(dropped, f.ID)
		}
	}
	instr := extractNumbers(strings.Replace(it.Prompt, it.Source, "", 1))
	var extra []string
	for _, n := range nums {
		if !supported(n, it.Facts, instr) {
			extra = append(extra, n.String())
		}
	}
	swapped := an.swapped()
	chars := 0
	for _, r := range strings.TrimSpace(text) {
		if !unicode.IsSpace(r) {
			chars++
		}
	}
	m["facts_kept"] = float64(kept)
	m["facts_total"] = float64(len(it.Facts))
	m["unsupported_numbers"] = float64(len(extra))
	m["facts_swapped"] = float64(len(swapped))
	m["summary_chars"] = float64(chars)
	var why []string
	if it.Limit != nil {
		m["over_limit"] = 0
		if ok, d := checkConstraint(*it.Limit, text, m); !ok {
			m["over_limit"] = 1
			why = append(why, "over the limit: "+d)
		}
	}
	if len(dropped) > 0 {
		why = append(why, "dropped "+strings.Join(dropped, ", "))
	}
	if len(swapped) > 0 {
		why = append(why, "swapped "+strings.Join(swapped, ", "))
	}
	if len(extra) > 0 {
		why = append(why, "numbers not in the source: "+strings.Join(extra, ", "))
	}
	return len(why) == 0, strings.Join(why, "; ")
}

func eqv(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b)) }

// valueIn is n's value in f's unit: converted when both carry a unit of one
// dimension, as written when either has none, and no value (false) when
// their dimensions differ (2.4m for a fact of 2.4km).
func valueIn(n number, f Fact) (float64, bool) {
	if n.unit == "" || f.Unit == "" {
		return n.v, true
	}
	nu, fu := unitDefs[n.unit], unitDefs[f.Unit]
	if nu.dim != fu.dim {
		return 0, false
	}
	return n.v * nu.factor / fu.factor, true
}

// matches reports whether a reply number states f's value: its own kind
// (a plain number may state a count or an amount), its value in f's unit,
// or, when the reply marks it as rounded, f's value rounded or cut (여 and
// 남짓 cut; 약 does either in use) to as many significant digits as the
// reply wrote and off by at most maxRounding (약 3.5km for 3,480m; 1만 2천여
// 명 for 12,480).
func matches(n number, f Fact) bool {
	switch f.Kind {
	case FactDate:
		y, mo, d := parseFactDate(f.Date)
		return n.kind == FactDate && n.mo == mo && n.d == d && (n.y == 0 || y == 0 || n.y == y)
	case FactName:
		return false
	}
	if n.kind != f.Kind {
		return false
	}
	v, ok := valueIn(n, f)
	if !ok {
		return false
	}
	if eqv(v, f.Value) {
		return true
	}
	if !n.approx {
		return false
	}
	fv := f.Value // f's value in the reply's unit, to round as the reply did
	if n.unit != "" && f.Unit != "" {
		fv = f.Value * unitDefs[f.Unit].factor / unitDefs[n.unit].factor
	}
	if math.Abs(fv-n.v) > maxRounding*math.Abs(fv) {
		return false
	}
	k := sigDigits(n.v)
	return eqv(roundSig(fv, k, math.Round), n.v) || eqv(roundSig(fv, k, math.Floor), n.v)
}

// maxRounding bounds a marked rounding: 약 140만 states 138만 (1.4 % off),
// 약 100만 does not (28 % off), however few digits it was written with.
const maxRounding = 0.05

// sigDigits counts the significant digits a number was written with,
// trailing zeros of a whole number not among them (3,500 and 3.5 have two).
func sigDigits(v float64) int {
	s := strings.Trim(strings.ReplaceAll(strconv.FormatFloat(math.Abs(v), 'f', -1, 64), ".", ""), "0")
	return max(1, len(s))
}

func roundSig(x float64, k int, to func(float64) float64) float64 {
	if x == 0 {
		return 0
	}
	p := math.Pow(10, math.Floor(math.Log10(math.Abs(x)))-float64(k)+1)
	return to(x/p) * p
}

// suffixes follow a Hangul numeral of each kind.
var suffixes = map[string][]string{
	FactNumber:  {""},
	FactPercent: {"퍼센트", " 퍼센트", "%", " %", "프로", " 프로"},
	FactTimes:   {"배", " 배"},
}

// supported: a reply number some fact (or the instruction around the source)
// accounts for. A plain number may be any fact's value or a date fact's
// year, month or day; a percent, a multiple or a date must match its own
// kind.
func supported(n number, facts []Fact, instr []number) bool {
	for _, f := range facts {
		switch {
		case f.Kind == FactDate:
			y, mo, d := parseFactDate(f.Date)
			if n.kind == FactDate && n.mo == mo && (n.d == 0 || n.d == d) && (n.y == 0 || y == 0 || n.y == y) {
				return true
			}
			if n.kind == FactNumber && n.unit == "" && (eqv(n.v, float64(y)) || eqv(n.v, float64(mo)) || eqv(n.v, float64(d))) {
				return true
			}
		case f.Kind == FactName:
		case n.kind == f.Kind || n.kind == FactNumber:
			g := f
			g.Kind = n.kind
			if matches(n, g) {
				return true
			}
		}
	}
	for _, o := range instr {
		if o.kind == n.kind && (n.kind != FactDate && eqv(o.v, n.v) || n.kind == FactDate && o.mo == n.mo && o.d == n.d) {
			return true
		}
	}
	return false
}

// A subject is what a fact belongs to: the first word of its With list. A
// value is anchored by 각각 order inside its sentence ("A와 B는 각각 X, Y"),
// or else to the one subject of its kind its clause names. A clause naming
// none or several leaves it unanchored, and an unanchored value is given
// the benefit of the doubt: a subject named in another clause or sentence
// does not anchor, since a paraphrase moves values away from their subject
// words without swapping them.
type anchors struct {
	p        string
	facts    []Fact
	nums     []number
	mentions []mention
	sents    []span // sentences, in order
	clauses  []span
}

type span struct{ a, b int }

type mention struct {
	span
	subj string
}

func subjectOf(f Fact) string {
	if len(f.With) == 0 {
		return ""
	}
	return f.With[0]
}

// connectives end a clause inside a sentence: 설립되어 / 출시하고 / 늘었지만.
// A past stem joined by 고 or 으며 (늘었고, 빨라졌고, 열렸으며) ends one too:
// pastJoin.
var connectives = []string{"하고", "되고", "이고", "하며", "되며", "이며",
	"면서", "지만", "는데", "으나", "하여", "되어", "해서", "돼서", "되자", "하자"}

// pastJoin: a word whose past-tense syllable (final ㅆ) takes 고 or 으며.
func pastJoin(w string) bool {
	rs := []rune(w)
	n := len(rs)
	return n >= 2 && rs[n-1] == '고' && jong(rs[n-2]) == jSS ||
		n >= 3 && rs[n-1] == '며' && rs[n-2] == '으' && jong(rs[n-3]) == jSS
}

func newAnchors(p string, facts []Fact, nums []number) *anchors {
	an := &anchors{p: p, facts: facts, nums: nums}
	type word struct{ w, subj string }
	var ws []word
	for _, f := range facts {
		for _, w := range f.With {
			ws = append(ws, word{w, subjectOf(f)})
		}
	}
	sort.SliceStable(ws, func(i, j int) bool { return len(ws[i].w) > len(ws[j].w) })
	taken := make([]bool, len(p))
	for _, w := range ws {
		for _, a := range allIndexFold(p, w.w) {
			b := a + len(w.w)
			free := true
			for k := a; k < b; k++ {
				free = free && !taken[k]
			}
			if !free {
				continue
			}
			for k := a; k < b; k++ {
				taken[k] = true
			}
			an.mentions = append(an.mentions, mention{span{a, b}, w.subj})
		}
	}
	sort.Slice(an.mentions, func(i, j int) bool { return an.mentions[i].a < an.mentions[j].a })
	// sentences end at a line break or at terminal punctuation before a
	// space
	start := 0
	rs := []rune(p)
	off := 0
	for i, r := range rs {
		size := len(string(r))
		end := false
		switch {
		case r == '\n':
			end = true
		case isTerminal(r) && (i+1 == len(rs) || unicode.IsSpace(rs[i+1])):
			end = true
		}
		if end || i+1 == len(rs) {
			e := off + size
			if strings.TrimSpace(p[start:e]) != "" {
				an.sents = append(an.sents, span{start, e})
			}
			start = e
		}
		off += size
	}
	for _, s := range an.sents {
		a := s.a
		seg := p[s.a:s.b]
		for i, r := range seg {
			// a comma between digits groups thousands (1,710억); it parts nothing
			cut := r == ',' && !(i > 0 && isDigitByte(seg[i-1]) && i+1 < len(seg) && isDigitByte(seg[i+1])) || r == '，' || r == ';'
			if r == ' ' {
				w := lastWord([]rune(seg[:i]))
				for _, c := range connectives {
					cut = cut || strings.HasSuffix(w, c)
				}
				cut = cut || pastJoin(w)
			}
			if cut {
				an.clauses = append(an.clauses, span{a, s.a + i + 1})
				a = s.a + i + 1
			}
		}
		an.clauses = append(an.clauses, span{a, s.b})
	}
	return an
}

func allIndexFold(s, sub string) []int {
	var out []int
	ls, lsub := asciiLower(s), asciiLower(sub)
	for start := 0; ; {
		i := strings.Index(ls[start:], lsub)
		if i < 0 || sub == "" {
			return out
		}
		out = append(out, start+i)
		start += i + len(sub)
	}
}

// subjects lists the distinct subjects named inside sp that own a fact of
// the given kind, in order: a percent's subjects own a percent, a date's an
// event, so a company named beside a date does not anchor it.
func (an *anchors) subjects(sp span, kind string) []string {
	var out []string
	for _, m := range an.mentions {
		if m.a < sp.a || m.b > sp.b || slices.Contains(out, m.subj) {
			continue
		}
		for _, f := range an.facts {
			if subjectOf(f) == m.subj && f.Kind == kind {
				out = append(out, m.subj)
				break
			}
		}
	}
	return out
}

func within(spans []span, at int) int {
	for i, s := range spans {
		if at >= s.a && at < s.b {
			return i
		}
	}
	return -1
}

// anchor is the subject a value of the given kind at byte at belongs to,
// "" when none can be told. peers are the byte offsets of the values of its
// kind, for 각각 order.
func (an *anchors) anchor(at int, peers []int, kind string) string {
	si := within(an.sents, at)
	if si < 0 {
		return ""
	}
	if s := an.each(at, an.sents[si], peers, kind); s != "" {
		return s
	}
	if ci := within(an.clauses, at); ci >= 0 {
		if subs := an.subjects(an.clauses[ci], kind); len(subs) == 1 {
			return subs[0]
		}
	}
	return ""
}

// each pairs values with subjects in the order "A와 B는 각각 X, Y" names
// them, the subjects read from 각각's own clause; "" when the sentence has
// no 각각 before the value or the counts do not line up.
func (an *anchors) each(at int, sent span, peers []int, kind string) string {
	k := strings.Index(an.p[sent.a:sent.b], "각각")
	if k < 0 || sent.a+k > at {
		return ""
	}
	from := sent.a
	if ci := within(an.clauses, sent.a+k); ci >= 0 {
		from = an.clauses[ci].a
	}
	subs := an.subjects(span{from, sent.a + k}, kind)
	idx := 0
	for _, o := range peers {
		if o > sent.a+k && o < at {
			idx++
		}
	}
	if idx < len(subs) {
		return subs[idx]
	}
	return ""
}

// occurrences are where the reply states f: the byte offset of each
// number, Hangul numeral or form that matches it.
func (an *anchors) occurrences(f Fact) []int {
	var out []int
	for _, form := range f.Forms {
		if form != "" {
			out = append(out, allIndexFold(an.p, form)...)
		}
	}
	if f.Kind == FactName {
		return out
	}
	for _, n := range an.nums {
		if matches(n, f) {
			out = append(out, n.at)
		}
	}
	if f.Kind != FactDate {
		for _, form := range sinoForms(f.Value) {
			for _, suf := range suffixes[f.Kind] {
				out = append(out, sinoAt(an.p, form+suf)...)
			}
		}
	}
	return out
}

// peers are the offsets of every value of f's class in the reply.
func (an *anchors) peers(f Fact) []int {
	var out []int
	if f.Kind == FactName {
		for _, g := range an.facts {
			if g.Kind == FactName {
				out = append(out, an.occurrences(g)...)
			}
		}
	} else {
		for _, n := range an.nums {
			if n.kind == f.Kind {
				out = append(out, n.at)
			}
		}
	}
	sort.Ints(out)
	return out
}

// kept: the reply states f, and for a fact with a subject, at least once
// where it is anchored to that subject or to none.
func (an *anchors) kept(f Fact) bool {
	occ := an.occurrences(f)
	if len(f.With) == 0 {
		return len(occ) > 0
	}
	peers := an.peers(f)
	for _, at := range occ {
		if s := an.anchor(at, peers, f.Kind); s == "" || s == subjectOf(f) {
			return true
		}
	}
	return false
}

// swapped lists the facts the reply states under another fact's subject:
// a value every matching fact of which has a subject, anchored to a
// subject none of them has.
func (an *anchors) swapped() []string {
	var out []string
	seen := map[int]bool{}
	for _, f := range an.facts {
		if len(f.With) == 0 {
			continue
		}
		peers := an.peers(f)
		for _, at := range an.occurrences(f) {
			if seen[at] {
				continue
			}
			s := an.anchor(at, peers, f.Kind)
			if s == "" {
				continue
			}
			ok := false
			for _, g := range an.facts {
				if (len(g.With) == 0 || subjectOf(g) == s) && slices.Contains(an.occurrences(g), at) {
					ok = true
				}
			}
			if !ok {
				seen[at] = true
				out = append(out, fmt.Sprintf("%s under %s", f.ID, s))
			}
		}
	}
	return out
}

// Units a number may carry, by dimension and factor to the dimension's
// base. Rounded conversions (평 to ㎡) are not among them.
type unitDef struct {
	dim    string
	factor float64
}

var unitDefs = map[string]unitDef{
	"mm": {"length", 1e-3}, "cm": {"length", 1e-2}, "m": {"length", 1}, "km": {"length", 1e3},
	"mg": {"mass", 1e-3}, "g": {"mass", 1}, "kg": {"mass", 1e3}, "t": {"mass", 1e6},
	"m2": {"area", 1}, "ha": {"area", 1e4}, "km2": {"area", 1e6},
	"mL": {"volume", 1e-3}, "L": {"volume", 1},
	"s": {"time", 1}, "min": {"time", 60}, "h": {"time", 3600},
}

// unitSpellings, longest first within each prefix, map what follows a
// number to a unit.
var unitSpellings = []struct{ s, unit string }{
	{"제곱킬로미터", "km2"}, {"평방킬로미터", "km2"}, {"킬로미터", "km"}, {"센티미터", "cm"}, {"밀리미터", "mm"},
	{"제곱미터", "m2"}, {"평방미터", "m2"}, {"미터", "m"}, {"킬로그램", "kg"}, {"밀리그램", "mg"}, {"그램", "g"}, {"톤", "t"},
	{"헥타르", "ha"}, {"밀리리터", "mL"}, {"리터", "L"}, {"시간", "h"}, {"분", "min"}, {"초", "s"},
	{"km²", "km2"}, {"㎢", "km2"}, {"km2", "km2"}, {"km", "km"}, {"cm", "cm"}, {"mm", "mm"},
	{"mg", "mg"}, {"m²", "m2"}, {"㎡", "m2"}, {"m2", "m2"}, {"m", "m"}, {"kg", "kg"}, {"g", "g"}, {"ha", "ha"},
	{"mL", "mL"}, {"ml", "mL"}, {"L", "L"},
}

// smallerTime is the unit a time in each unit folds into (2시간 15분).
var smallerTime = map[string]string{"h": "min", "min": "s"}

// notUnitAfter: a syllable after 분 or 초 that makes another word (3분의
// 1, 1분기, 초반, 초과).
var notUnitAfter = map[string]string{"분": "의기야석류할배포량담자모", "초": "반순과등대기"}

// readUnit reads a unit after an amount ending at rs[k] (one space may
// part them) and returns it with the end of what it read; a Latin unit
// glued to more letters or to a slash (mAh, km/h) is none.
func readUnit(rs []rune, k int) (string, int) {
	j := k
	if j < len(rs) && rs[j] == ' ' {
		j++
	}
	rest := string(rs[j:min(len(rs), j+8)])
	for _, u := range unitSpellings {
		if !strings.HasPrefix(rest, u.s) {
			continue
		}
		e := j + len([]rune(u.s))
		next := rune(0)
		if e < len(rs) {
			next = rs[e]
		}
		if isLatin(rs[j]) && (isLatin(next) && unicode.IsLetter(next) || next == '/') {
			return "", k
		}
		if bad, ok := notUnitAfter[u.s]; ok && strings.ContainsRune(bad, next) {
			return "", k
		}
		return u.unit, e
	}
	return "", k
}

// approxBefore and approxAfter find the words that mark a number as
// rounded: 약, 대략, 거의, 얼추 before it; 가량, 정도, 남짓, 쯤, 안팎, 내외 or
// 여 (3천여 명) after it and its unit.
func approxBefore(rs []rune) bool {
	w := lastWord(rs)
	return w == "약" || w == "대략" || w == "거의" || w == "얼추"
}

func approxAfter(rs []rune) bool {
	s := strings.TrimLeft(string(rs[:min(len(rs), 4)]), " ")
	for _, w := range []string{"가량", "정도", "남짓", "쯤", "안팎", "내외"} {
		if strings.HasPrefix(s, w) {
			return true
		}
	}
	return len(rs) > 0 && rs[0] == '여' && (len(rs) == 1 || !isSyllable(rs[1]) || strings.ContainsRune("명개곳건원회대채권척편번년달일주가구마리그루점", rs[1]))
}

// parseFactDate reads "2026-03-02" or "--03-02".
func parseFactDate(s string) (y, mo, d int) {
	if strings.HasPrefix(s, "--") {
		fmt.Sscanf(s, "--%d-%d", &mo, &d)
		return 0, mo, d
	}
	fmt.Sscanf(s, "%d-%d-%d", &y, &mo, &d)
	return y, mo, d
}

var (
	dateYMDRe   = regexp.MustCompile(`(\d{4})\s*년\s*(\d{1,2})\s*월\s*(\d{1,2})\s*일`)
	dateISORe   = regexp.MustCompile(`(\d{4})\s*[-./]\s*(\d{1,2})\s*[-./]\s*(\d{1,2})\.?`)
	dateRangeRe = regexp.MustCompile(`(\d{1,2})\s*월\s*(\d{1,2})\s*일?\s*[~∼～\-–]\s*(\d{1,2})\s*일`)
	dateMDRe    = regexp.MustCompile(`(\d{1,2})\s*월\s*(\d{1,2})\s*일`)
	dateYMRe    = regexp.MustCompile(`(\d{4})\s*년\s*(\d{1,2})\s*월`)
	dateMRe     = regexp.MustCompile(`(\d{1,2})\s*월`)
	dateSlashRe = regexp.MustCompile(`(\d{1,2})/(\d{1,2})`)
	dayRe       = regexp.MustCompile(`(\d{1,2})\s*일`)
	listNumRe   = regexp.MustCompile(`(?m)^[ \t]*(?:\d{1,3}[.)]|\(\d{1,3}\))[ \t]`)
)

// extractNumbers finds the numbers a text writes in digits: dates first
// (3월 2일, 2026-03-02, 3/2, 10월 7~13일, and a bare "13일" after a month in
// the same sentence), then amounts with Korean magnitudes (35,000, 3만 5천,
// 1억 2천만, 3.5만), a percent or a multiple when 퍼센트, %, 프로 or 배
// follows. List markers, ordinals (2번째) and digits glued to a Latin word
// (H100, GPT-4) are not numbers.
func extractNumbers(s string) []number {
	used := make([]bool, len(s))
	free := func(a, b int) bool {
		if a > 0 && (isDigitByte(s[a-1]) || s[a-1] == '.' || s[a-1] == ',' || s[a-1] == '/') {
			return false
		}
		if b < len(s) && isDigitByte(s[b]) {
			return false
		}
		for k := a; k < b; k++ {
			if used[k] {
				return false
			}
		}
		return true
	}
	take := func(a, b int) {
		for k := a; k < b; k++ {
			used[k] = true
		}
	}
	atoi := func(x string) int { v, _ := strconv.Atoi(x); return v }
	var out []number
	for _, loc := range listNumRe.FindAllStringIndex(s, -1) {
		take(loc[0], loc[1])
	}
	type datePat struct {
		re   *regexp.Regexp
		make func(g []string) []number
	}
	ymd := func(y, mo, d int) number { return number{kind: FactDate, y: y, mo: mo, d: d} }
	pats := []datePat{
		{dateYMDRe, func(g []string) []number { return []number{ymd(atoi(g[1]), atoi(g[2]), atoi(g[3]))} }},
		{dateISORe, func(g []string) []number { return []number{ymd(atoi(g[1]), atoi(g[2]), atoi(g[3]))} }},
		{dateRangeRe, func(g []string) []number {
			return []number{ymd(0, atoi(g[1]), atoi(g[2])), ymd(0, atoi(g[1]), atoi(g[3]))}
		}},
		{dateMDRe, func(g []string) []number { return []number{ymd(0, atoi(g[1]), atoi(g[2]))} }},
		{dateYMRe, func(g []string) []number { return []number{ymd(atoi(g[1]), atoi(g[2]), 0)} }},
		{dateSlashRe, func(g []string) []number { return []number{ymd(0, atoi(g[1]), atoi(g[2]))} }},
		{dateMRe, func(g []string) []number { return []number{ymd(0, atoi(g[1]), 0)} }},
	}
	type placed struct {
		n   number
		end int
	}
	var dates []placed
	for _, pat := range pats {
		for _, loc := range pat.re.FindAllStringSubmatchIndex(s, -1) {
			a, b := loc[0], loc[1]
			if !free(a, b) || (pat.re == dateSlashRe && b < len(s) && s[b] == '/') {
				continue
			}
			g := make([]string, len(loc)/2)
			for k := range g {
				if loc[2*k] >= 0 {
					g[k] = s[loc[2*k]:loc[2*k+1]]
				}
			}
			ns := pat.make(g)
			valid := true
			for _, n := range ns {
				valid = valid && n.mo >= 1 && n.mo <= 12 && n.d >= 0 && n.d <= 31 && (n.y == 0 || (n.y >= 1000 && n.y <= 2999))
			}
			if !valid {
				continue
			}
			take(a, b)
			for _, n := range ns {
				n.text, n.at = s[a:b], a
				dates = append(dates, placed{n, b})
			}
		}
	}
	// a bare day after a month in the same sentence takes that month
	for _, loc := range dayRe.FindAllStringSubmatchIndex(s, -1) {
		a, b := loc[0], loc[1]
		if !free(a, b) {
			continue
		}
		var prev *placed
		for k := range dates {
			if dates[k].end <= a && (prev == nil || dates[k].end > prev.end) {
				prev = &dates[k]
			}
		}
		if prev == nil || strings.ContainsAny(s[prev.end:a], ".!?\n") {
			continue
		}
		d := atoi(s[loc[2]:loc[3]])
		if d < 1 || d > 31 {
			continue
		}
		take(a, b)
		dates = append(dates, placed{number{kind: FactDate, y: prev.n.y, mo: prev.n.mo, d: d, text: s[a:b], at: a}, b})
	}
	for _, d := range dates {
		out = append(out, d.n)
	}
	// amounts
	var rs []rune
	var off []int // byte offset of each rune
	for k, r := range s {
		rs = append(rs, r)
		off = append(off, k)
	}
	for i := 0; i < len(rs); i++ {
		if !isDigit(rs[i]) || used[off[i]] {
			continue
		}
		if i > 0 && (isDigit(rs[i-1]) || isLatin(rs[i-1]) || rs[i-1] == '.' || rs[i-1] == ',' ||
			(rs[i-1] == '-' && i > 1 && isLatin(rs[i-2]))) {
			for i < len(rs) && (isDigit(rs[i]) || rs[i] == '.' || rs[i] == ',') {
				i++
			}
			continue
		}
		v, j := parseAmount(rs, i)
		kind, k := amountKind(rs, j)
		if hasPrefixRunes(rs[k:], "번째") || hasPrefixRunes(rs[k:], "째") {
			i = k - 1
			continue
		}
		n := number{kind: kind, v: v, at: off[i]}
		if kind == FactNumber {
			n.unit, k = readUnit(rs, k)
			// 1시간 24분 is one time, 84 minutes: a smaller unit right after
			// folds the larger into it
			for next, ok := smallerTime[n.unit]; ok; next, ok = smallerTime[n.unit] {
				j2 := k
				if j2 < len(rs) && rs[j2] == ' ' {
					j2++
				}
				if j2 >= len(rs) || !isDigit(rs[j2]) {
					break
				}
				v2, e2 := parseAmount(rs, j2)
				u2, e3 := readUnit(rs, e2)
				if u2 != next || v2 >= 60 {
					break
				}
				n.v, n.unit, k = n.v*60+v2, u2, e3
			}
		}
		n.approx = approxBefore(rs[:i]) || approxAfter(rs[k:])
		n.text = string(rs[i:k])
		out = append(out, n)
		i = k - 1
	}
	return out
}

func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

func hasPrefixRunes(rs []rune, p string) bool { return strings.HasPrefix(string(rs), p) }

// readDigits reads 35,000 or 1200 or 82.5 from rs[i:].
func readDigits(rs []rune, i int) (float64, int) {
	j := i
	var b strings.Builder
	dot := false
loop:
	for ; j < len(rs); j++ {
		r := rs[j]
		switch {
		case isDigit(r):
			b.WriteRune(r)
		case r == ',' && !dot && commaGroup(rs, j):
		case r == '.' && !dot && j+1 < len(rs) && isDigit(rs[j+1]):
			dot = true
			b.WriteRune('.')
		default:
			break loop
		}
	}
	v, _ := strconv.ParseFloat(b.String(), 64)
	return v, j
}

// commaGroup: the comma at rs[j] separates thousands (three digits follow,
// then no digit).
func commaGroup(rs []rune, j int) bool {
	for k := 1; k <= 3; k++ {
		if j+k >= len(rs) || !isDigit(rs[j+k]) {
			return false
		}
	}
	return j+4 >= len(rs) || !isDigit(rs[j+4])
}

var (
	smallUnit = map[rune]float64{'천': 1e3, '백': 1e2}
	bigUnit   = map[rune]float64{'만': 1e4, '억': 1e8, '조': 1e12}
)

// parseAmount reads a number with Korean magnitudes from rs[i:]: 3만 5천,
// 1억 2천만, 2천만, 1천2백, 3.5만, 35,000. One space may separate the
// groups (3만 5천).
func parseAmount(rs []rune, i int) (float64, int) {
	cur, j := readDigits(rs, i)
	total, group := 0.0, 0.0
	for {
		unit := false
		if j < len(rs) {
			if u, ok := smallUnit[rs[j]]; ok {
				group += cur * u
				cur, j, unit = 0, j+1, true
			}
		}
		if j < len(rs) {
			if u, ok := bigUnit[rs[j]]; ok && !(rs[j] == '만' && j+1 < len(rs) && rs[j+1] == '큼') {
				total += (group + cur) * u
				group, cur, j, unit = 0, 0, j+1, true
			}
		}
		if !unit {
			break
		}
		k := j
		if k < len(rs) && rs[k] == ' ' {
			k++
		}
		if k < len(rs) && isDigit(rs[k]) {
			cur, j = readDigits(rs, k)
			continue
		}
		break
	}
	return total + group + cur, j
}

// amountKind reads a percent or multiple suffix after an amount ending at
// rs[j], and returns the kind and the end of the suffix.
func amountKind(rs []rune, j int) (string, int) {
	k := j
	if k < len(rs) && rs[k] == ' ' {
		k++
	}
	rest := string(rs[k:min(len(rs), k+6)])
	next := func(n int) rune {
		if k+n < len(rs) {
			return rs[k+n]
		}
		return 0
	}
	switch {
	case strings.HasPrefix(rest, "%") || strings.HasPrefix(rest, "％"):
		return FactPercent, k + 1
	case strings.HasPrefix(rest, "퍼센트"):
		return FactPercent, k + 3
	case strings.HasPrefix(rest, "프로") && !(isSyllable(next(2)) && !oneOf(next(2), "가는를의에로도만와나씩이은")):
		return FactPercent, k + 2
	case strings.HasPrefix(rest, "배") && !oneOf(next(1), "추터우달송관구낭"):
		return FactTimes, k + 1
	}
	return FactNumber, j
}

// Sino-Korean numerals, for the Hangul spellings of a fact's value.
var (
	sinoDigit = []string{"영", "일", "이", "삼", "사", "오", "육", "칠", "팔", "구"}
	sinoChars = "영공일이삼사오육칠팔구십백천만억조점"
)

// sino4 spells 1..9999: 1200 → 천이백, 25 → 이십오.
func sino4(g int) string {
	var b strings.Builder
	for _, p := range []struct {
		v int
		s string
	}{{1000, "천"}, {100, "백"}, {10, "십"}, {1, ""}} {
		d := g / p.v % 10
		switch {
		case d == 0:
		case d == 1 && p.v > 1:
			b.WriteString(p.s)
		default:
			b.WriteString(sinoDigit[d] + p.s)
		}
	}
	return b.String()
}

// sinoInt spells n by 만-groups joined by sep: 35000 → 삼만 오천.
// oneMan spells a lone 1 before 만 as 일만 instead of 만.
func sinoInt(n int64, sep string, oneMan bool) string {
	var parts []string
	for _, u := range []struct {
		v int64
		s string
	}{{1e12, "조"}, {1e8, "억"}, {1e4, "만"}, {1, ""}} {
		g := int(n / u.v % 10000)
		if g == 0 {
			continue
		}
		s := sino4(g)
		if g == 1 && u.v == 1e4 && !oneMan {
			s = ""
		}
		if g == 1 && u.v >= 1e8 {
			s = "일"
		}
		parts = append(parts, s+u.s)
	}
	return strings.Join(parts, sep)
}

// sinoForms are the Hangul spellings of v: 삼만 오천, 삼만오천, 일만,
// 팔십이 점 오. A whole number under 10 has none: 일, 이, 삼 are words before
// they are numbers, and a fact that needs one lists it in Forms.
func sinoForms(v float64) []string {
	if v < 0 || v >= 1e16 {
		return nil
	}
	whole := math.Trunc(v)
	if v == whole {
		if v < 10 {
			return nil
		}
		n := int64(v)
		return uniq([]string{sinoInt(n, " ", false), sinoInt(n, "", false), sinoInt(n, " ", true), sinoInt(n, "", true)})
	}
	frac := strconv.FormatFloat(v, 'f', -1, 64)
	frac = frac[strings.IndexByte(frac, '.')+1:]
	var fb strings.Builder
	for _, c := range frac {
		fb.WriteString(sinoDigit[c-'0'])
	}
	ip := sinoDigit[int(whole)%10]
	if whole >= 10 {
		ip = sinoInt(int64(whole), "", false)
	}
	return []string{ip + " 점 " + fb.String(), ip + "점" + fb.String()}
}

// sinoAt finds where a Hangul numeral stands that is not part of a longer
// one.
func sinoAt(p, form string) []int {
	var out []int
	for start := 0; ; {
		i := strings.Index(p[start:], form)
		if i < 0 {
			return out
		}
		a := start + i
		b := a + len(form)
		before := []rune(p[:a])
		after := []rune(p[b:])
		okL := len(before) == 0 || !(strings.ContainsRune(sinoChars, before[len(before)-1]) || isDigit(before[len(before)-1]))
		lastF := []rune(form)
		okR := !strings.ContainsRune(sinoChars, lastF[len(lastF)-1]) || len(after) == 0 ||
			!(strings.ContainsRune(sinoChars, after[0]) || isDigit(after[0]))
		if okL && okR {
			out = append(out, a)
		}
		start = a + len(string(lastF[0]))
	}
}
