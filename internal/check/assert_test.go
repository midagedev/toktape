package check

import (
	"encoding/json"
	"strings"
	"testing"
)

// The assertions, one rule at a time and from both sides: the reply the rule
// wants passes, the reply that is wrong in the way the rule exists to catch
// fails, and the failure's sentence says what was wanted and what came.

// mustRule compiles one rule the way Load does.
func mustRule(t *testing.T, kind, want string) Rule {
	t.Helper()
	r, err := loadRule(ruleFile{Kind: kind, Want: json.RawMessage(want)})
	if err != nil {
		t.Fatalf("rule %s %s: %v", kind, want, err)
	}
	return r
}

// verdict is a rule's verdict on a reply, in a case with a 256-token cap.
func verdict(t *testing.T, kind, want string, r reply) (bool, string) {
	t.Helper()
	return mustRule(t, kind, want).check(&Case{ID: "x", MaxTokens: 256}, r)
}

// oneCall is a reply that is a single tool call.
func oneCall(name, args string) reply {
	r := reply{ToolCalls: json.RawMessage(`[{}]`)}
	c := toolCall{ID: "call_1", Type: "function"}
	c.Function.Name = name
	c.Function.Arguments = json.RawMessage(args)
	r.Calls = []toolCall{c}
	return r
}

func TestTextRulesAreTwoSided(t *testing.T) {
	for _, tc := range []struct {
		name, kind, want string
		reply            reply
		pass             bool
		detail           string
	}{
		{"contains: present", "contains", `"AMBER"`, reply{Content: "it is AMBER."}, true, ""},
		{"contains: absent", "contains", `"AMBER"`, reply{Content: "RIVER"}, false, `the reply does not contain "AMBER"; reply: "RIVER"`},
		{"contains: case matters", "contains", `"AMBER"`, reply{Content: "amber"}, false, `the reply does not contain "AMBER"`},
		{"contains: an empty reply", "contains", `"AMBER"`, reply{}, false, "the reply text is empty"},
		{"contains: cut at the cap", "contains", `"AMBER"`, reply{Content: "RIV", Finish: "length"}, false, "the reply was cut at max_tokens 256"},
		{"contains: a tool call and no text", "contains", `"AMBER"`, oneCall("f", `{}`), false, "the reply is a tool call and no text"},
		{"contains: only reasoning", "contains", `"AMBER"`, reply{Reasoning: "hmm"}, false, "the reply has no answer text, only 3 characters of reasoning"},
		{"absent: not there", "absent", `"RIVER"`, reply{Content: "AMBER"}, true, ""},
		{"absent: there", "absent", `"RIVER"`, reply{Content: "AMBER and RIVER"}, false, `the reply contains "RIVER"; reply: "AMBER and RIVER"`},
		{"absent: an empty reply holds it", "absent", `"RIVER"`, reply{}, true, ""},
		{"regex: matches", "regex", `"(^|[^0-9.])75($|[^0-9.]|\\.$)"`, reply{Content: "75"}, true, ""},
		{"regex: a trailing period", "regex", `"(^|[^0-9.])75($|[^0-9.]|\\.$)"`, reply{Content: "The answer is 75."}, true, ""},
		{"regex: another number holding the digits", "regex", `"(^|[^0-9.])75($|[^0-9.]|\\.$)"`, reply{Content: "175"}, false, `the reply does not match /(^|[^0-9.])75($|[^0-9.]|\.$)/`},
		{"regex: a decimal holding the digits", "regex", `"(^|[^0-9.])75($|[^0-9.]|\\.$)"`, reply{Content: "7.5"}, false, "does not match"},
		{"a long reply is quoted short", "contains", `"X"`, reply{Content: strings.Repeat("ab ", 60)}, false, "…\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pass, detail := verdict(t, tc.kind, tc.want, tc.reply)
			if pass != tc.pass || (tc.detail == "" && detail != "") || !strings.Contains(detail, tc.detail) {
				t.Errorf("pass %v, detail %q; want pass %v, detail holding %q", pass, detail, tc.pass, tc.detail)
			}
		})
	}
}

func TestJSONSchemaRule(t *testing.T) {
	const schema = `{"type":"object","properties":{"capital":{"type":"string"},"population_millions":{"type":"number"}},"required":["capital","population_millions"],"additionalProperties":false}`
	for _, tc := range []struct {
		name, content string
		pass          bool
		detail        string
	}{
		{"the shape", `{"capital": "Seoul", "population_millions": 9.7}`, true, ""},
		{"an integer is a number", `{"capital": "Seoul", "population_millions": 10}`, true, ""},
		{"whitespace around it", " \n{\"capital\":\"Seoul\",\"population_millions\":9.7}\n", true, ""},
		{"prose", "The capital is Seoul.", false, "the reply is not JSON ("},
		{"a fenced block is not bare JSON", "```json\n{\"capital\": \"Seoul\", \"population_millions\": 9.7}\n```", false, "the reply is not JSON ("},
		{"text after the value", `{"capital": "Seoul", "population_millions": 9.7} Done.`, false, "text follows the JSON value"},
		{"a wrong type", `{"capital": "Seoul", "population_millions": "9.7"}`, false, "the reply.population_millions: want a number, got a string"},
		{"a missing key", `{"capital": "Seoul"}`, false, `no "population_millions", which is required`},
		{"a key the schema does not have", `{"capital": "Seoul", "population_millions": 9.7, "year": 2024}`, false, `"year" is not in the schema`},
		{"not an object", `["Seoul"]`, false, "the reply: want an object, got an array"},
		{"an empty reply", ``, false, "the reply is not JSON ("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pass, detail := verdict(t, "json_schema", schema, reply{Content: tc.content})
			if pass != tc.pass || !strings.Contains(detail, tc.detail) {
				t.Errorf("pass %v, detail %q; want pass %v, detail holding %q", pass, detail, tc.pass, tc.detail)
			}
		})
	}
}

func TestSchemaKeywords(t *testing.T) {
	for _, tc := range []struct {
		name, schema, content string
		pass                  bool
		detail                string
	}{
		{"integer rejects a fraction", `{"type":"integer"}`, `2.5`, false, "want an integer, got a number"},
		{"integer takes 3.0", `{"type":"integer"}`, `3.0`, true, ""},
		{"a type list", `{"type":["string","null"]}`, `null`, true, ""},
		{"a type list, none", `{"type":["string","null"]}`, `7`, false, "want one of string, null, got a number"},
		{"enum holds", `{"enum":["a","b"]}`, `"b"`, true, ""},
		{"enum refuses", `{"enum":["a","b"]}`, `"c"`, false, `want one of ["a","b"], got "c"`},
		{"const compares numbers by value", `{"const":9.70}`, `9.7`, true, ""},
		{"const refuses", `{"const":"Seoul"}`, `"Busan"`, false, `want "Seoul", got "Busan"`},
		{"items", `{"type":"array","items":{"type":"string"}}`, `["a","b"]`, true, ""},
		{"an item of the wrong type", `{"type":"array","items":{"type":"string"}}`, `["a",2]`, false, "the reply[1]: want a string, got a number"},
		{"a nested required", `{"type":"object","properties":{"p":{"type":"object","required":["q"]}}}`, `{"p":{}}`, false, `the reply.p: no "q", which is required`},
		{"additionalProperties as a schema", `{"type":"object","additionalProperties":{"type":"number"}}`, `{"a":1,"b":"x"}`, false, "the reply.b: want a number, got a string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pass, detail := verdict(t, "json_schema", tc.schema, reply{Content: tc.content})
			if pass != tc.pass || !strings.Contains(detail, tc.detail) {
				t.Errorf("pass %v, detail %q; want pass %v, detail holding %q", pass, detail, tc.pass, tc.detail)
			}
		})
	}
}

func TestToolCallRule(t *testing.T) {
	const want = `{"name":"get_weather","arguments":{"city":"Seoul"}}`
	two := oneCall("get_weather", `{"city":"Seoul"}`)
	two.Calls = append(two.Calls, two.Calls[0])
	for _, tc := range []struct {
		name   string
		reply  reply
		pass   bool
		detail string
	}{
		{"the call, arguments as an object", oneCall("get_weather", `{"city":"Seoul"}`), true, ""},
		{"the call, arguments as the OpenAI string", oneCall("get_weather", `"{\"city\": \"Seoul\"}"`), true, ""},
		{"the call with the arguments in another order", oneCall("get_weather", `{ "city" : "Seoul" }`), true, ""},
		{"no tool_calls entry, the call as text", reply{Content: `<tool_call>{"name": "get_weather"}</tool_call>`}, false, `the reply has no tool_calls entry; reply: "<tool_call>`},
		{"another function", oneCall("get_time", `{"city":"Seoul"}`), false, `tool call "get_time", want "get_weather"`},
		{"other arguments", oneCall("get_weather", `{"city":"Busan"}`), false, `arguments {"city":"Busan"}, want {"city":"Seoul"}`},
		{"an extra argument", oneCall("get_weather", `{"city":"Seoul","unit":"c"}`), false, "arguments"},
		{"arguments that are not an object", oneCall("get_weather", `"Seoul"`), false, "the tool call's arguments: not a JSON object"},
		{"two calls", two, false, "2 tool calls, want 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pass, detail := verdict(t, "tool_call", want, tc.reply)
			if pass != tc.pass || !strings.Contains(detail, tc.detail) {
				t.Errorf("pass %v, detail %q; want pass %v, detail holding %q", pass, detail, tc.pass, tc.detail)
			}
		})
	}
}

func TestStopRule(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reply  reply
		pass   bool
		detail string
	}{
		{"cut by the stop sequence", reply{Content: "alpha\nbravo\n", Finish: "stop"}, true, ""},
		{"a server that names no finish", reply{Content: "alpha\n"}, true, ""},
		{"ran past it", reply{Content: "alpha\nSTOP-9\ndelta", Finish: "stop"}, false, `the reply ran past the stop sequence "STOP-9"`},
		{"cut by the token cap instead", reply{Content: "alpha", Finish: "length"}, false, "the reply was cut at max_tokens 256, not by the stop sequence"},
		{"ended on another finish", reply{Content: "alpha", Finish: "content_filter"}, false, `generation ended on finish_reason "content_filter", not on a stop`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pass, detail := verdict(t, "stop", `"STOP-9"`, tc.reply)
			if pass != tc.pass || !strings.Contains(detail, tc.detail) {
				t.Errorf("pass %v, detail %q; want pass %v, detail holding %q", pass, detail, tc.pass, tc.detail)
			}
		})
	}
}

func TestReasoningRule(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		reply      reply
		pass       bool
		detail     string
	}{
		{"none, with none", `"none"`, reply{Content: "75"}, true, ""},
		{"none, with only whitespace", `"none"`, reply{Content: "75", Reasoning: " \n"}, true, ""},
		{"none, with reasoning", `"none"`, reply{Content: "75", Reasoning: "8 boxes of 14"}, false, `reasoning came back: "8 boxes of 14"`},
		{"present, with reasoning", `"present"`, reply{Content: "56", Reasoning: "6 rows"}, true, ""},
		{"present, with none", `"present"`, reply{Content: "56"}, false, `no reasoning came back, although thinking was switched on; reply: "56"`},
		{"present, with whitespace", `"present"`, reply{Content: "56", Reasoning: "  "}, false, "no reasoning came back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pass, detail := verdict(t, "reasoning", tc.want, tc.reply)
			if pass != tc.pass || !strings.Contains(detail, tc.detail) {
				t.Errorf("pass %v, detail %q; want pass %v, detail holding %q", pass, detail, tc.pass, tc.detail)
			}
		})
	}
}

// TestAnUnknownKindFails: a Rule built by hand with a kind nobody knows fails
// by name; it is never an unrecognised pass.
func TestAnUnknownKindFails(t *testing.T) {
	pass, detail := Rule{Kind: "yells", Want: "x"}.check(&Case{}, reply{Content: "x"})
	if pass || !strings.Contains(detail, `unknown assertion kind "yells"`) {
		t.Errorf("pass %v, detail %q", pass, detail)
	}
}

// TestReadReplyReadsAClientsFields: the reply is what a client reads out of
// choices[0], whichever of the servers' spellings carried it.
func TestReadReplyReadsAClientsFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want reply
	}{
		{"plain text", `{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}]}`, reply{Content: "hi", Finish: "stop"}},
		{"text in parts", `{"choices":[{"message":{"content":[{"type":"text","text":"a"},{"type":"image","text":"x"},{"type":"text","text":"b"}]}}]}`, reply{Content: "ab"}},
		{"null content and a tool call", `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
			reply{Finish: "tool_calls"}},
		{"reasoning_content", `{"choices":[{"message":{"content":"a","reasoning_content":"think"}}]}`, reply{Content: "a", Reasoning: "think"}},
		{"reasoning, the other spelling", `{"choices":[{"message":{"content":"a","reasoning":"think"}}]}`, reply{Content: "a", Reasoning: "think"}},
		{"the first non-empty spelling wins", `{"choices":[{"message":{"content":"a","reasoning_content":"","reasoning":"second"}}]}`, reply{Content: "a", Reasoning: "second"}},
		{"reasoning_content before reasoning", `{"choices":[{"message":{"content":"a","reasoning_content":"first","reasoning":"second"}}]}`, reply{Content: "a", Reasoning: "first"}},
		{"tool_calls null", `{"choices":[{"message":{"content":"a","tool_calls":null}}]}`, reply{Content: "a"}},
		{"only the first choice", `{"choices":[{"message":{"content":"one"}},{"message":{"content":"two"}}]}`, reply{Content: "one"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readReply([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if got.Content != tc.want.Content || got.Reasoning != tc.want.Reasoning || got.Finish != tc.want.Finish {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	call, err := readReply([]byte(`{"choices":[{"message":{"content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]}}]}`))
	if err != nil || len(call.Calls) != 1 || call.Calls[0].Function.Name != "f" || string(call.ToolCalls) == "" {
		t.Errorf("tool calls: %+v, %v", call, err)
	}
}

func TestReadReplyRefusesWhatIsNotAChatCompletion(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"not JSON", `<html>loading</html>`, "not a chat completion"},
		{"no choices", `{"choices":[]}`, "no choices"},
		{"an error envelope", `{"error":{"message":"x"}}`, "no choices"},
		{"content of another shape", `{"choices":[{"message":{"content":7}}]}`, "content is neither a string nor text parts"},
		{"tool_calls of another shape", `{"choices":[{"message":{"content":"","tool_calls":"x"}}]}`, "the response's tool_calls"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readReply([]byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to hold %q", err, tc.want)
			}
		})
	}
}
