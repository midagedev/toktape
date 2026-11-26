package kogen

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// A number found in a text.
type number struct {
	kind     string  // FactNumber, FactPercent, FactTimes or FactDate
	v        float64 // not for a date
	y, mo, d int     // a date; y 0 when the text gives no year, d 0 for a month alone
	text     string
}

func (n number) String() string { return strings.TrimSpace(n.text) }

// scoreFacts counts the item's facts the reply keeps, and the numbers the
// reply writes in digits that no fact supports. It passes when every Must
// fact is kept and no number is unsupported.
func scoreFacts(it Item, text string, m map[string]float64) (bool, string) {
	p := prose(text)
	nums := extractNumbers(p)
	kept := 0
	var dropped []string
	for _, f := range it.Facts {
		if factKept(f, p, nums) {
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
	m["facts_kept"] = float64(kept)
	m["facts_total"] = float64(len(it.Facts))
	m["unsupported_numbers"] = float64(len(extra))
	var why []string
	if len(dropped) > 0 {
		why = append(why, "dropped "+strings.Join(dropped, ", "))
	}
	if len(extra) > 0 {
		why = append(why, "numbers not in the source: "+strings.Join(extra, ", "))
	}
	return len(why) == 0, strings.Join(why, "; ")
}

func eqv(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b)) }

func factKept(f Fact, p string, nums []number) bool {
	for _, form := range f.Forms {
		if form != "" && indexFold(p, form) >= 0 {
			return true
		}
	}
	switch f.Kind {
	case FactName:
		return false
	case FactDate:
		y, mo, d := parseFactDate(f.Date)
		for _, n := range nums {
			if n.kind == FactDate && n.mo == mo && n.d == d && (n.y == 0 || y == 0 || n.y == y) {
				return true
			}
		}
		return false
	}
	for _, n := range nums {
		if n.kind == f.Kind && eqv(n.v, f.Value) {
			return true
		}
	}
	for _, form := range sinoForms(f.Value) {
		for _, suf := range suffixes[f.Kind] {
			if hasSino(p, form+suf) {
				return true
			}
		}
	}
	return false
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
			if n.kind == FactNumber && (eqv(n.v, float64(y)) || eqv(n.v, float64(mo)) || eqv(n.v, float64(d))) {
				return true
			}
		case f.Kind == FactName:
		case n.kind == f.Kind || n.kind == FactNumber:
			if eqv(n.v, f.Value) {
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
				n.text = s[a:b]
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
		dates = append(dates, placed{number{kind: FactDate, y: prev.n.y, mo: prev.n.mo, d: d, text: s[a:b]}, b})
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
		out = append(out, number{kind: kind, v: v, text: string(rs[i:k])})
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

// hasSino finds a Hangul numeral that is not part of a longer one.
func hasSino(p, form string) bool {
	for start := 0; ; {
		i := strings.Index(p[start:], form)
		if i < 0 {
			return false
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
			return true
		}
		start = a + len(string(lastF[0]))
	}
}
