package toolcall

import (
	"strings"
	"testing"
)

func item(want ...Want) Item { return Item{Family: Args, Want: want} }

func TestScoreValues(t *testing.T) {
	it := item(Want{Name: "f", Args: map[string]any{
		"s": `a "b" \n`, "i": 5, "n": 2.5, "b": true, "l": []any{"x", "y"}, "o": map[string]any{"k": "04524"},
	}})
	right := `{"s":"a \"b\" \\n","i":5,"n":2.5,"b":true,"l":["x","y"],"o":{"k":"04524"}}`
	for name, c := range map[string]struct{ args, code, detail string }{
		"right":              {right, "", ""},
		"other key order":    {`{"o":{"k":"04524"},"l":["x","y"],"b":true,"n":2.5,"i":5,"s":"a \"b\" \\n"}`, "", ""},
		"5.0 is 5":           {strings.Replace(right, `"i":5`, `"i":5.0`, 1), "", ""},
		"2.50 is 2.5":        {strings.Replace(right, "2.5", "2.50", 1), "", ""},
		"unicode escape":     {strings.Replace(right, `"x"`, `"\u0078"`, 1), "", ""},
		"space around":       {" \n" + right + "\n", "", ""},
		"number as text":     {strings.Replace(right, `"i":5`, `"i":"5"`, 1), WrongArgs, `i is "5", expected 5`},
		"text as number":     {strings.Replace(right, `"04524"`, `4524`, 1), WrongArgs, `o.k is 4524, expected "04524"`},
		"boolean as text":    {strings.Replace(right, `true`, `"true"`, 1), WrongArgs, `b is "true", expected true`},
		"newline for \\n":    {strings.Replace(right, `\\n`, `\n`, 1), WrongArgs, "s is"},
		"array order":        {strings.Replace(right, `"x","y"`, `"y","x"`, 1), WrongArgs, `l[0] is "y", expected "x"`},
		"array short":        {strings.Replace(right, `"x","y"`, `"x"`, 1), WrongArgs, "l has 1 values, expected 2"},
		"array long":         {strings.Replace(right, `"x","y"`, `"x","y","z"`, 1), WrongArgs, "l has 3 values, expected 2"},
		"array as text":      {strings.Replace(right, `["x","y"]`, `"x, y"`, 1), WrongArgs, "expected an array"},
		"object flattened":   {strings.Replace(right, `"o":{"k":"04524"}`, `"k":"04524"`, 1), WrongArgs, `arguments has no "o"`},
		"object as text":     {strings.Replace(right, `{"k":"04524"}`, `"{\"k\":\"04524\"}"`, 1), WrongArgs, "expected an object"},
		"null":               {strings.Replace(right, `true`, `null`, 1), WrongArgs, "b is null"},
		"one too many":       {strings.Replace(right, `{"s"`, `{"z":1,"s"`, 1), WrongArgs, `arguments has "z"`},
		"python":             {"{'s': 1}", BadJSON, "not JSON"},
		"raw newline":        {strings.Replace(right, `\\n`, "\n", 1), BadJSON, "not JSON"},
		"two objects":        {right + right, BadJSON, "text after"},
		"a brace too many":   {right + "}", BadJSON, "text after"},
		"an array":           {`[1]`, BadJSON, "not an object"},
		"empty":              {``, BadJSON, "not JSON"},
		"a huge number":      {strings.Replace(right, `"i":5`, `"i":1e999999999`, 1), WrongArgs, "i is 1e999999999"},
		"the JSON in quotes": {`"{}"`, BadJSON, "not an object"},
	} {
		v := Score(it, []Call{{Name: "f", Arguments: c.args}}, "")
		if v.Code != c.code || v.Pass != (c.code == "") || !strings.Contains(v.Detail, c.detail) || (v.Pass && v.Detail != "") {
			t.Errorf("%s: %+v, want code %q and %q in the detail", name, v, c.code, c.detail)
		}
	}
}

// Two calls of one tool are matched to the expected call they equal, and the
// one that equals neither is the one named.
func TestScoreMatchesCallsInAnyOrder(t *testing.T) {
	it := item(Want{Name: "w", Args: map[string]any{"city": "Oslo"}}, Want{Name: "w", Args: map[string]any{"city": "Lima"}})
	oslo, lima, rome := Call{"w", `{"city":"Oslo"}`}, Call{"w", `{"city":"Lima"}`}, Call{"w", `{"city":"Rome"}`}
	for _, c := range []struct {
		calls  []Call
		code   string
		detail string
	}{
		{[]Call{oslo, lima}, "", ""},
		{[]Call{lima, oslo}, "", ""},
		{[]Call{lima, lima}, WrongArgs, `city is "Lima", expected "Oslo"`},
		{[]Call{lima, rome}, WrongArgs, `city is "Rome", expected "Oslo"`},
		{[]Call{oslo}, NoCall, "called w; expected w, w"},
		{[]Call{oslo, lima, oslo}, ExtraCall, "3 calls"},
		{[]Call{oslo, {"x", "{}"}}, WrongTool, "called w, x"},
		{[]Call{oslo, lima, {"x", "{}"}}, ExtraCall, "3 calls"},
		{[]Call{{"x", "{}"}}, WrongTool, "called x"},
		// the tool comes before the arguments: a wrong tool's text is not read
		{[]Call{oslo, {"x", "{"}}, WrongTool, "called w, x"},
	} {
		if v := Score(it, c.calls, ""); v.Code != c.code || !strings.Contains(v.Detail, c.detail) {
			t.Errorf("%v: %+v, want %q and %q", c.calls, v, c.code, c.detail)
		}
	}
}

func TestScoreSaysWhenTheTextReadsAsACall(t *testing.T) {
	it := item(Want{Name: "w", Args: map[string]any{}})
	v := Score(it, nil, "<tool_call>\n{\"name\": \"w\", \"arguments\": {}}\n</tool_call>")
	if v.Code != NoCall || !strings.Contains(v.Detail, "reads as one") {
		t.Errorf("%+v", v)
	}
	if v := Score(it, nil, "I could use w for that."); v.Code != NoCall || strings.Contains(v.Detail, "reads as one") {
		t.Errorf("a mention is not a call: %+v", v)
	}
}
