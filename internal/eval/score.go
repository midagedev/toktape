package eval

import (
	"math"
	"math/big"
	"regexp"
	"strings"
	"unicode"
)

// The scorers are modelbench's, rule for rule (rig-log tools/modelbench/
// modelbench.py extract_letter and extract_code, summary.py wilson and
// mcnemar_p). Python's regular expressions use lookarounds and Unicode
// classes Go's do not have, so the letter rule is written out by hand; the
// proof that it is the same rule is a re-score of every stored reply of two
// models (internal/eval/cmd/pyrescore).

// pySpace is str.isspace() for one character: Go's unicode.IsSpace plus the
// four ASCII separators \x1c to \x1f that Python counts as white space.
func pySpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// pyStrip is str.strip() with no argument.
func pyStrip(s string) string {
	return strings.TrimFunc(s, pySpace)
}

func asciiAlnum(r rune) bool {
	return (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}

// loneLetter is the match of _LONE.fullmatch: an optional run of ( [ " ' ` *
// and white space, one letter A-J or a-j, an optional run of ) ] . : " ' ` *
// and white space, and nothing else. The letter belongs to neither run, so the
// runs are maximal and there is one way to match.
func loneLetter(t []rune) (rune, bool) {
	i := 0
	for i < len(t) {
		switch r := t[i]; {
		case r == '(' || r == '[' || r == '*' || r == '"' || r == '\'' || r == '`' || pySpace(r):
			i++
			continue
		}
		break
	}
	if i >= len(t) || !((t[i] >= 'A' && t[i] <= 'J') || (t[i] >= 'a' && t[i] <= 'j')) {
		return 0, false
	}
	letter := t[i]
	i++
	for i < len(t) {
		switch r := t[i]; {
		case r == ')' || r == ']' || r == '.' || r == ':' || r == '*' || r == '"' || r == '\'' || r == '`' || pySpace(r):
			i++
			continue
		}
		break
	}
	return letter, i == len(t)
}

// ExtractLetter is the answer letter of a reply, or "" when there is none. A
// reply that is one letter (any case, with the punctuation _LONE allows) is
// that letter; otherwise it is the first standalone capital from A to the last
// option, skipping an "A" or "I" that opens a run of English words ("A
// good...", "I think..."). Korean particles after a letter ("D입니다") do not
// hide it: only ASCII letters and digits do.
func ExtractLetter(text string, nOptions int) string {
	letters := "ABCDEFGHIJ"[:nOptions]
	t := []rune(pyStrip(text))
	if m, ok := loneLetter(t); ok {
		if u := string(unicode.ToUpper(m)); strings.Contains(letters, u) {
			return u
		}
	}
	for i, r := range t {
		if r < 'A' || r > 'J' {
			continue
		}
		if i > 0 && asciiAlnum(t[i-1]) {
			continue
		}
		if i+1 < len(t) && asciiAlnum(t[i+1]) {
			continue
		}
		if !strings.ContainsRune(letters, r) {
			continue
		}
		if (r == 'A' || r == 'I') && opensWords(t[i+1:]) {
			continue
		}
		return string(r)
	}
	return ""
}

// opensWords is re.match(r"\s+[a-z]", rest): white space, then a lower-case
// ASCII letter.
func opensWords(rest []rune) bool {
	i := 0
	for i < len(rest) && pySpace(rest[i]) {
		i++
	}
	return i > 0 && i < len(rest) && rest[i] >= 'a' && rest[i] <= 'z'
}

var fenceRE = regexp.MustCompile("(?s)```[ \\t]*([A-Za-z0-9_+-]*)[ \\t]*\\r?\\n(.*?)(?:```|\\z)")

// Code sources of ExtractCode.
const (
	CodeFence     = "fence"
	CodeWholeText = "whole_text"
)

// ExtractCode is the code of a reply and where it came from: the python block
// that defines the entry point, else the first python block holding a def,
// else the first python block, else any block; a reply with no block at all
// is run whole (source CodeWholeText).
func ExtractCode(text, entryPoint string) (code, source string) {
	type block struct{ lang, body string }
	var blocks []block
	for _, m := range fenceRE.FindAllStringSubmatch(text, -1) {
		blocks = append(blocks, block{strings.ToLower(m[1]), m[2]})
	}
	var py, all []string
	for _, b := range blocks {
		all = append(all, b.body)
		switch b.lang {
		case "python", "py", "python3", "":
			py = append(py, b.body)
		}
	}
	for _, try := range []struct {
		pool []string
		want string
	}{{py, "def " + entryPoint}, {py, "def "}, {py, ""}, {all, ""}} {
		for _, b := range try.pool {
			if strings.Contains(b, try.want) {
				return b, CodeFence
			}
		}
	}
	return text, CodeWholeText
}

// Wilson is the 95 % Wilson score interval of k successes in n trials, the
// whole interval for n = 0.
func Wilson(k, n int) (lo, hi float64) {
	if n == 0 {
		return 0, 1
	}
	z := 1.959964 // a variable: z*z is a float64 product as in Python, not an exact constant
	nf := float64(n)
	p := float64(k) / nf
	// The float64() conversions forbid fused multiply-add, which arm64 does
	// and amd64 does not, so a tape's interval is the same bits on both.
	d := 1 + float64(z*z/nf)
	c := p + float64(z*z/(2*nf))
	h := float64(z * math.Sqrt(float64(p*(1-p)/nf)+float64(z*z/(4*nf*nf))))
	return (c - h) / d, (c + h) / d
}

// McNemarExact is the two-sided exact McNemar p-value for b items only the
// first arm got right and c items only the second did: twice the binomial
// tail of min(b, c) at n = b + c, p = 1/2, capped at 1. It is computed in
// integers, so the float it ends in is the correctly rounded value.
func McNemarExact(b, c int) float64 {
	n := b + c
	if n == 0 {
		return 1
	}
	sum := new(big.Int)
	term := big.NewInt(1) // C(n, 0)
	for i := 0; i <= min(b, c); i++ {
		sum.Add(sum, term)
		// C(n, i+1) = C(n, i) * (n - i) / (i + 1)
		term.Mul(term, big.NewInt(int64(n-i)))
		term.Div(term, big.NewInt(int64(i+1)))
	}
	den := new(big.Int).Lsh(big.NewInt(1), uint(n))
	tail, _ := new(big.Rat).SetFrac(sum, den).Float64()
	return math.Min(1, 2*tail)
}
