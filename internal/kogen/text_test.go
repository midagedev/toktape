package kogen

import (
	"math"
	"strings"
	"testing"
)

// The final-consonant indices the register table reads, pinned against
// syllables whose finals are known.
func TestJong(t *testing.T) {
	for _, c := range []struct {
		r    rune
		want int
	}{{'가', jNone}, {'안', jN}, {'할', jL}, {'함', jM}, {'갑', jB}, {'했', jSS}, {'습', jB}, {'입', jB}, {'a', -1}} {
		if got := jong(c.r); got != c.want {
			t.Errorf("jong(%c) = %d, want %d", c.r, got, c.want)
		}
	}
}

func TestKSX1001(t *testing.T) {
	n := 0
	for r := rune(sBase); r < sBase+sCount; r++ {
		if inKSX1001(r) {
			n++
		}
	}
	if n != 2350 {
		t.Errorf("%d syllables in KS X 1001, want 2350", n)
	}
	for _, c := range []struct {
		r  rune
		in bool
	}{{'가', true}, {'없', true}, {'값', true}, {'읊', true}, {'똠', false}, {'햏', false}, {'뜽', false}, {'A', false}} {
		if inKSX1001(c.r) != c.in {
			t.Errorf("inKSX1001(%c) = %v", c.r, !c.in)
		}
	}
}

func TestProse(t *testing.T) {
	in := "설명입니다.\n```go\nfmt.Println(\"x\")\n```\n`code`를 보세요: https://example.com/a?b=1 끝.\n~~~\nunclosed"
	got := prose(in)
	for _, gone := range []string{"Println", "code", "example.com", "unclosed"} {
		if strings.Contains(got, gone) {
			t.Errorf("prose kept %q: %q", gone, got)
		}
	}
	if !strings.Contains(got, "설명입니다.") || !strings.Contains(got, "를 보세요:") || !strings.Contains(got, "끝.") {
		t.Errorf("prose lost text: %q", got)
	}
}

func TestSplitLine(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int
	}{
		{"매출은 3.5배입니다. 이익은 2.1배입니다.", 2},
		{"회의는 2026. 3. 2. 오전에 열립니다.", 1},
		{"그는 \"좋아. 가자.\"라고 했다. 나도 갔다.", 2},
		{"그는 “좋아. 가자.”라고 했다.", 1},
		{"그게... 사실은 몰라요.", 1},
		{"몰라요... 다시 볼게요.", 2},
		{"정말요?! 놀랍네요.", 2},
		{"좋네요 😊 또 와요.", 2},
		{"감사합니다 다음 순서입니다.", 2},
		{"필요 없어요.", 1},
		{"커피요, 아니면 차요?", 1},
		{"Don't stop. 계속해요.", 2},
		{"값은 (약 3. 5 정도) 입니다.", 1},
	} {
		if got := splitLine(c.in); len(got) != c.want {
			t.Errorf("splitLine(%q) = %d %q, want %d", c.in, len(got), got, c.want)
		}
	}
}

func TestExtractNumbers(t *testing.T) {
	type want struct {
		kind     string
		v        float64
		y, mo, d int
	}
	for _, c := range []struct {
		in   string
		want []want
	}{
		{"3만 5천 권", []want{{FactNumber, 35000, 0, 0, 0}}},
		{"1억 2천만 원", []want{{FactNumber, 1.2e8, 0, 0, 0}}},
		{"2천만 원", []want{{FactNumber, 2e7, 0, 0, 0}}},
		{"1천2백 명", []want{{FactNumber, 1200, 0, 0, 0}}},
		{"3.5만 명", []want{{FactNumber, 35000, 0, 0, 0}}},
		{"35,000명", []want{{FactNumber, 35000, 0, 0, 0}}},
		{"62,000,000,000원", []want{{FactNumber, 6.2e10, 0, 0, 0}}},
		{"4조 1천억 원", []want{{FactNumber, 4.1e12, 0, 0, 0}}},
		{"3만 5000명", []want{{FactNumber, 35000, 0, 0, 0}}},
		{"12% 늘었다", []want{{FactPercent, 12, 0, 0, 0}}},
		{"12 퍼센트", []want{{FactPercent, 12, 0, 0, 0}}},
		{"12프로의", []want{{FactPercent, 12, 0, 0, 0}}},
		{"3프로그램", []want{{FactNumber, 3, 0, 0, 0}}},
		{"1.5배였다", []want{{FactTimes, 1.5, 0, 0, 0}}},
		{"5배터리", []want{{FactNumber, 5, 0, 0, 0}}},
		{"2번째 이유", nil},
		{"H100과 GPT-4", nil},
		{"1. 사과\n2) 배", nil},
		{"3/2에", []want{{FactDate, 0, 0, 3, 2}}},
		{"2027-10-07부터", []want{{FactDate, 0, 2027, 10, 7}}},
		{"2026년 3월 2일", []want{{FactDate, 0, 2026, 3, 2}}},
		{"10월 7~13일", []want{{FactDate, 0, 0, 10, 7}, {FactDate, 0, 0, 10, 13}}},
		{"10월 7일부터 13일까지", []want{{FactDate, 0, 0, 10, 7}, {FactDate, 0, 0, 10, 13}}},
		{"10월 7일이다. 13일에", []want{{FactDate, 0, 0, 10, 7}, {FactNumber, 13, 0, 0, 0}}},
		{"14개월 만에", []want{{FactNumber, 14, 0, 0, 0}}},
		{"11,200명", []want{{FactNumber, 11200, 0, 0, 0}}},
	} {
		got := extractNumbers(c.in)
		if len(got) != len(c.want) {
			t.Errorf("extractNumbers(%q) = %+v, want %+v", c.in, got, c.want)
			continue
		}
		for i, w := range c.want {
			g := got[i]
			if g.kind != w.kind || math.Abs(g.v-w.v) > 1e-6 || g.y != w.y || g.mo != w.mo || g.d != w.d {
				t.Errorf("extractNumbers(%q)[%d] = %+v, want %+v", c.in, i, g, w)
			}
		}
	}
}

func TestSinoForms(t *testing.T) {
	for _, c := range []struct {
		v    float64
		want string
	}{
		{35000, "삼만 오천"}, {35000, "삼만오천"}, {1200, "천이백"}, {4.8e9, "사십팔억"},
		{1.2e8, "일억 이천만"}, {1380000, "백삼십팔만"}, {10000, "만"}, {10000, "일만"},
		{82.5, "팔십이 점 오"}, {1050, "천오십"}, {4.1e12, "사조 천억"},
	} {
		found := false
		for _, f := range sinoForms(c.v) {
			found = found || f == c.want
		}
		if !found {
			t.Errorf("sinoForms(%v) = %q, want %q among them", c.v, sinoForms(c.v), c.want)
		}
	}
	if f := sinoForms(3); f != nil {
		t.Errorf("sinoForms(3) = %q: a lone digit is a word first", f)
	}
	if len(sinoAt("삼백사십 명", "사십")) != 0 || len(sinoAt("삼백사십 명", "삼백사십")) != 1 {
		t.Error("sinoAt matched inside a longer numeral")
	}
}

// TestSimplifiedOnly pins the table's size and its edges: simplified-only
// characters in, the traditional forms, the Japanese shinjitai and the
// characters both scripts share out.
func TestSimplifiedOnly(t *testing.T) {
	n := 0
	for r := rune(0x4E00); r < 0xA000; r++ {
		if isSimplifiedOnly(r) {
			n++
		}
	}
	if n != simplifiedOnlyCount {
		t.Errorf("%d simplified-only characters, want %d", n, simplifiedOnlyCount)
	}
	for _, r := range "频运时举夹驾驶间动为们这说" {
		if !isSimplifiedOnly(r) {
			t.Errorf("%c is simplified-only", r)
		}
	}
	for _, r := range "頻運時舉夾駕駛間動為們這說会号点栄繁行科站全新的正常一方學" {
		if isSimplifiedOnly(r) {
			t.Errorf("%c is not simplified-only", r)
		}
	}
}

// TestReadUnit: units after a number, and the words that only look like one.
func TestReadUnit(t *testing.T) {
	for _, c := range []struct {
		s, unit string
	}{
		{"3.5km 구간", "km"}, {"3,500미터", "m"}, {"12 ha", "ha"}, {"4만 2천 제곱미터", "m2"}, {"30분 동안", "min"},
		{"2시간", "h"}, {"5,000mAh", ""}, {"120km/h", ""}, {"3분의 1", ""}, {"1분기", ""}, {"7명", ""},
	} {
		ns := extractNumbers(c.s)
		if len(ns) == 0 || ns[0].unit != c.unit {
			t.Errorf("%q: numbers %+v, want unit %q", c.s, ns, c.unit)
		}
	}
}
