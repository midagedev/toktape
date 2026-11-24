package eval

import (
	"math"
	"testing"
)

// The cases are modelbench's self-test (modelbench.py self_test), the values
// its functions print.
func TestExtractLetterMatchesModelbench(t *testing.T) {
	for _, c := range []struct {
		text string
		n    int
		want string
	}{
		{"B", 4, "B"}, {" b. ", 4, "B"}, {"정답은 D입니다.", 4, "D"}, {"**C**", 4, "C"},
		{"I think the answer is C.", 10, "C"}, {"A good guess is B", 4, "B"},
		{"The answer is (J)", 10, "J"}, {"E", 4, ""}, {"잘 모르겠습니다", 4, ""},
		{"A) first option", 4, "A"}, {"I.", 10, "I"}, {"", 4, ""},
		// a letter inside a word or next to a digit is not an answer
		{"Cat", 4, ""}, {"B2", 4, ""}, {"x b", 4, ""},
	} {
		if got := ExtractLetter(c.text, c.n); got != c.want {
			t.Errorf("ExtractLetter(%q, %d) = %q, want %q", c.text, c.n, got, c.want)
		}
	}
}

func TestExtractCodeMatchesModelbench(t *testing.T) {
	code, src := ExtractCode("x\n```python\ndef f(): pass\n```\nthen\n```python\ndef g(): pass\n```", "g")
	if code != "def g(): pass\n" || src != CodeFence {
		t.Errorf("the block that defines the entry point: got %q, %q", code, src)
	}
	code, src = ExtractCode("def f(): pass", "f")
	if code != "def f(): pass" || src != CodeWholeText {
		t.Errorf("whole-text fallback: got %q, %q", code, src)
	}
	code, _ = ExtractCode("```python\ndef f():\n    return 1", "f")
	if code != "def f():\n    return 1" {
		t.Errorf("an unclosed fence is taken: got %q", code)
	}
	// a block in another language is the last resort, and a python block with a def wins over one without
	code, src = ExtractCode("```bash\nls\n```", "f")
	if code != "ls\n" || src != CodeFence {
		t.Errorf("any block as the last resort: got %q, %q", code, src)
	}
	code, _ = ExtractCode("```python\nx = 1\n```\n```py\ndef other(): pass\n```", "f")
	if code != "def other(): pass\n" {
		t.Errorf("the first python block holding a def: got %q", code)
	}
}

// The want values are summary.py's wilson() printed at full precision.
func TestWilsonMatchesSummaryPy(t *testing.T) {
	for _, c := range []struct {
		k, n   int
		lo, hi float64
	}{
		{50, 100, 0.40383152963549296, 0.596168470364507},
		{0, 0, 0, 1},
		{0, 10, 0, 0.2775328030260577},
		{10, 10, 0.7224671969739421, 0.9999999999999999},
		{1, 450, 0.00039238454930415583, 0.012478759694976657},
		{327, 450, 0.6837007638628425, 0.7657954115259225},
		{313, 420, 0.7014737512007398, 0.7845570409348964},
		{158, 164, 0.9224898674196531, 0.9831266650694995},
		{1, 3, 0.061491944020930805, 0.7923404011921757},
	} {
		lo, hi := Wilson(c.k, c.n)
		if lo != c.lo || hi != c.hi {
			t.Errorf("Wilson(%d, %d) = (%v, %v), summary.py gives (%v, %v)", c.k, c.n, lo, hi, c.lo, c.hi)
		}
	}
}

// The want values are summary.py's mcnemar_p() printed at full precision.
func TestMcNemarExactMatchesSummaryPy(t *testing.T) {
	for _, c := range []struct {
		b, c int
		want float64
	}{
		{10, 7, 0.629058837890625},
		{15, 10, 0.42435622215270996},
		{0, 0, 1},
		{0, 9, 0.00390625},
		{9, 0, 0.00390625},
		{5, 5, 1},
		{1, 0, 1},
		{30, 2, 2.4633482098579407e-07},
		{100, 80, 0.1565314695781511},
	} {
		if got := McNemarExact(c.b, c.c); math.Abs(got-c.want) > 1e-15*math.Max(1, c.want) && got != c.want {
			t.Errorf("McNemarExact(%d, %d) = %v, summary.py gives %v", c.b, c.c, got, c.want)
		}
	}
}
