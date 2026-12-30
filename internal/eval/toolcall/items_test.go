package toolcall

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestItemsArePinned(t *testing.T) {
	items := Items()
	if got := Sum(items); got != SHA256 {
		t.Errorf("the generated items hash to %s, the pin is %s: a change to the items is a new Revision and a new pin", got, SHA256)
	}
	if string(Canonical(generate())) != string(Canonical(items)) {
		t.Error("two generations of the items differ")
	}
}

func TestItemsAreTheSuiteTheDocsDescribe(t *testing.T) {
	items := Items()
	families, korean, ids, prompts := map[string]int{}, 0, map[string]bool{}, map[string]bool{}
	for _, it := range items {
		families[it.Family]++
		if it.Lang == "ko" {
			korean++
		}
		text := it.Messages[0].Content
		if ids[it.ID] || prompts[text] {
			t.Errorf("%s: the id or the prompt is used twice", it.ID)
		}
		ids[it.ID], prompts[text] = true, true
		if hangul := strings.ContainsFunc(text, func(r rune) bool { return r >= 0xAC00 && r <= 0xD7A3 }); hangul != (it.Lang == "ko") {
			t.Errorf("%s is marked %s", it.ID, it.Lang)
		}
	}
	if len(items) != 60 || korean != 20 {
		t.Errorf("%d items, %d in Korean, want 60 and 20", len(items), korean)
	}
	for _, f := range Families {
		if families[f] != 10 {
			t.Errorf("family %s has %d items", f, families[f])
		}
	}
	// --limit takes the first N: six items hold every family, and twelve both
	// languages.
	first, both := map[string]bool{}, map[string]bool{}
	for i, it := range items[:12] {
		if i < len(Families) {
			first[it.Family] = true
		}
		both[it.Lang] = true
	}
	if len(first) != len(Families) || len(both) != 2 {
		t.Errorf("the first items hold families %v and languages %v", first, both)
	}
}

// fits checks a value against a tool's schema: the type, the enum, every
// property present and no other.
func fits(at string, s Schema, v any) error {
	switch s.Type {
	case "string":
		x, ok := v.(string)
		if !ok {
			return fmt.Errorf("%s: %T is not a string", at, v)
		}
		if len(s.Enum) > 0 && !slices.Contains(s.Enum, x) {
			return fmt.Errorf("%s: %q is not one of %v", at, x, s.Enum)
		}
	case "integer":
		if _, ok := v.(int); !ok {
			return fmt.Errorf("%s: %T is not an integer", at, v)
		}
	case "number":
		if x, ok := v.(float64); !ok || x == math.Trunc(x) {
			return fmt.Errorf("%s: %v (%T) is not a number with one spelling", at, v, v)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("%s: %T is not a boolean", at, v)
		}
	case "array":
		x, ok := v.([]any)
		if !ok {
			return fmt.Errorf("%s: %T is not an array", at, v)
		}
		for i, e := range x {
			if err := fits(fmt.Sprintf("%s[%d]", at, i), *s.Items, e); err != nil {
				return err
			}
		}
	case "object":
		x, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: %T is not an object", at, v)
		}
		if len(x) != len(s.Properties) || len(s.Required) != len(s.Properties) || s.AdditionalProperties == nil || *s.AdditionalProperties {
			return fmt.Errorf("%s: %d values for %d properties, %d of them required", at, len(x), len(s.Properties), len(s.Required))
		}
		for _, p := range s.Properties {
			e, has := x[p.Name]
			if !has {
				return fmt.Errorf("%s: no %s", at, p.Name)
			}
			if err := fits(at+"."+p.Name, p.Schema, e); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%s: schema type %q", at, s.Type)
	}
	return nil
}

func leaves(v any, visit func(any)) {
	switch x := v.(type) {
	case map[string]any:
		for _, e := range x {
			leaves(e, visit)
		}
	case []any:
		for _, e := range x {
			leaves(e, visit)
		}
	default:
		visit(v)
	}
}

// The expected arguments follow from the prompt alone: every string and number
// an item expects stands in the messages as it is expected (in the request, or
// in the tool result of the result family). A boolean has no text of its own
// and is left to the reader of the items.
func TestExpectedArgumentsStandInTheMessages(t *testing.T) {
	for _, it := range Items() {
		var text strings.Builder
		for _, m := range it.Messages {
			text.WriteString(m.Content + "\n")
		}
		offered := map[string]Schema{}
		for _, tl := range it.Tools {
			if _, twice := offered[tl.Function.Name]; twice {
				t.Errorf("%s offers %s twice", it.ID, tl.Function.Name)
			}
			offered[tl.Function.Name] = tl.Function.Parameters
		}
		for _, w := range it.Want {
			s, ok := offered[w.Name]
			if !ok {
				t.Errorf("%s expects %s, which it does not offer", it.ID, w.Name)
				continue
			}
			if err := fits(w.Name, s, w.Args); err != nil {
				t.Errorf("%s: %v", it.ID, err)
			}
			leaves(w.Args, func(v any) {
				var want string
				switch x := v.(type) {
				case string:
					want = x
				case int:
					want = strconv.Itoa(x)
				case float64:
					want = strconv.FormatFloat(x, 'f', -1, 64)
				default:
					return
				}
				if !strings.Contains(text.String(), want) {
					t.Errorf("%s: %q is expected and is not in the messages", it.ID, want)
				}
			})
		}
		if want := map[string]int{None: 0, Two: 2}; it.Family == None || it.Family == Two {
			if len(it.Want) != want[it.Family] {
				t.Errorf("%s expects %d calls", it.ID, len(it.Want))
			}
		} else if len(it.Want) != 1 {
			t.Errorf("%s expects %d calls", it.ID, len(it.Want))
		}
	}
}

func TestFamiliesOfferWhatTheyAreAbout(t *testing.T) {
	for _, it := range Items() {
		switch it.Family {
		case Args, Escape:
			if len(it.Tools) != 1 {
				t.Errorf("%s offers %d tools, want one", it.ID, len(it.Tools))
			}
		case Pick, Two, None:
			if len(it.Tools) < 3 {
				t.Errorf("%s offers %d tools, want several", it.ID, len(it.Tools))
			}
		case Result:
			if len(it.Messages) != 3 || it.Messages[1].ToolCalls[0].ID != it.Messages[2].ToolCallID {
				t.Fatalf("%s: messages %+v", it.ID, it.Messages)
			}
			c := it.Messages[1].ToolCalls[0].Function
			if c.Name == it.Want[0].Name || !json.Valid([]byte(c.Arguments)) || !json.Valid([]byte(it.Messages[2].Content)) {
				t.Errorf("%s: the call before is %+v and its result %s", it.ID, c, it.Messages[2].Content)
			}
			// the next call needs something only the result holds
			fromResult := false
			leaves(it.Want[0].Args, func(v any) {
				if s := strings.Trim(encode(v), `"`); !strings.Contains(it.Messages[0].Content, s) && strings.Contains(it.Messages[2].Content, s) {
					fromResult = true
				}
			})
			if !fromResult {
				t.Errorf("%s: the next call uses nothing of the result", it.ID)
			}
		}
	}
	// what the escape family is for
	var all strings.Builder
	for _, it := range Items() {
		if it.Family == Escape {
			leaves(it.Want[0].Args, func(v any) { all.WriteString(v.(string) + "\x00") })
		}
	}
	for _, hard := range []string{`"`, `'`, "\n", "\t", `\n`, `C:\Users\`, "</tool_call>", "</function>", "</parameter>", "}}", `{"`, "봄이", "def show", `\"`} {
		if !strings.Contains(all.String(), hard) {
			t.Errorf("no escape item holds %q", hard)
		}
	}
}

// A tool's JSON keeps its arguments in the declared order and is what an
// OpenAI-compatible server reads.
func TestToolJSON(t *testing.T) {
	got := encode(tool("f", "Does f.", str("b", "<B>"), integer("a", "A"), list("c", "C", Schema{Type: "string"})))
	want := `{"type":"function","function":{"name":"f","description":"Does f.","parameters":{"type":"object","properties":{"b":{"type":"string","description":"<B>"},"a":{"type":"integer","description":"A"},"c":{"type":"array","description":"C","items":{"type":"string"}}},"required":["b","a","c"],"additionalProperties":false}}}`
	if got != want {
		t.Errorf("tool JSON\n got %s\nwant %s", got, want)
	}
}
