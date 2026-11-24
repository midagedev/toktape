package check

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/midagedev/toktape/internal/tape"
)

// caseSetHash is sha256 of the built-in case set's file, which is what every
// check tape records beside its version (tape.CheckSummary.SetSHA256).
//
// It exists to keep one promise the version makes: two tapes that carry
// cases@v1 ran the same cases, item by item. When this fails, the set
// changed. Decide which happened and do the matching thing:
//
//   - cases@v1 has shipped in a release: bump the version in the file, then
//     update this hash, because tapes carrying the old id are already out
//     there and two engines' tapes are compared item by item on it;
//   - it has not: update this hash alone.
//
// Updating the hash to make the test pass, without asking that question, is
// the one move this gate exists to prevent.
const caseSetHash = "7466d763b66c8ae034d3e1bb9122a67bc2bf78e39d0fcc11921fbcfc36ae50e6"

// TestDefaultSetMatchesItsVersion is the hash gate.
func TestDefaultSetMatchesItsVersion(t *testing.T) {
	sum := sha256.Sum256(defaultCases)
	if got := hex.EncodeToString(sum[:]); got != caseSetHash {
		t.Errorf("the built-in set hashes to %s, not %s: the cases changed.\n"+
			"%s is stamped on every tape this set records, so a reader is entitled to\n"+
			"assume two tapes carrying it ran the same cases. See caseSetHash above\n"+
			"for which of the two things to do.", got, caseSetHash, mustDefault(t).Version)
	}
	if s := mustDefault(t); s.SHA256 != caseSetHash || s.Version != "cases@v1" {
		t.Errorf("the set records %s %s, the gate pins cases@v1 %s", s.Version, s.SHA256, caseSetHash)
	}
}

// featureIDs is the set's nine features, in set order.
var featureIDs = []string{"system", "history", "tools", "tool_result", "reasoning_off", "reasoning_on", "json", "non_ascii", "stop"}

// TestDefaultSetIsNinePairs: the set's shape — nine features, each one plain
// case and one templated case, eighteen to send.
func TestDefaultSetIsNinePairs(t *testing.T) {
	s := mustDefault(t)
	var ids []string
	for _, p := range s.Pairs {
		ids = append(ids, p.ID)
		if p.Plain == nil || p.Templated == nil || p.Title == "" {
			t.Fatalf("pair %q: plain %v, templated %v, title %q", p.ID, p.Plain, p.Templated, p.Title)
		}
	}
	if !slices.Equal(ids, featureIDs) {
		t.Errorf("pairs = %v, want %v", ids, featureIDs)
	}
	if len(s.Cases) != 2*len(featureIDs) {
		t.Errorf("%d cases, want %d", len(s.Cases), 2*len(featureIDs))
	}
	// Send order is each pair's plain case, then its templated one, so the
	// tape reads as the pair it is.
	for i, c := range s.Cases {
		p := s.Pairs[i/2]
		wantVariant, wantFeature := tape.CheckPlain, ""
		if i%2 == 1 {
			wantVariant, wantFeature = tape.CheckTemplated, p.ID
		}
		if c.Pair != p.ID || c.Variant != wantVariant || c.Feature != wantFeature || c.ID != p.ID+"-"+wantVariant {
			t.Errorf("case %d = %s/%s/%s/%s, want %s/%s/%s", i, c.ID, c.Pair, c.Variant, c.Feature, p.ID, wantVariant, wantFeature)
		}
	}
}

// pairAnswers is the answer each pair asks for: what has to be expected of
// the reply in both halves, plainly or through the feature. non_ascii is the
// one pair not listed, because its two halves echo different text on
// purpose: the templated half's text is the non-ASCII itself.
var pairAnswers = map[string][]string{
	"system":      {"AMBER-FALCON-31"},
	"history":     {"CEDAR-COMET-77"},
	"tools":       {"Seoul"},
	"tool_result": {"STN-KITE-264"},
	// One step, so a model answers it with thinking off: a two-step sum made
	// a 27B model reply wrong without thinking, and that pair read as a
	// template suspect although the template was right.
	"reasoning_off": {"112"},
	"reasoning_on":  {"114"},
	"json":          {"capital", "population_millions"},
	"stop":          {"alpha", "bravo"},
}

// TestPairsAskForTheSameAnswer: a pair is one task asked twice. The plain
// case has to expect the answer the templated case expects, or a templated
// failure beside a plain pass would say nothing about the template.
func TestPairsAskForTheSameAnswer(t *testing.T) {
	for _, p := range mustDefault(t).Pairs {
		tokens, listed := pairAnswers[p.ID]
		if !listed {
			if p.ID != "non_ascii" {
				t.Errorf("pair %q is not in pairAnswers; say what answer its two halves expect", p.ID)
			}
			continue
		}
		if p.ID == "non_ascii" {
			t.Fatal("non_ascii is listed: its halves echo different text")
		}
		for _, token := range tokens {
			for _, c := range []*Case{p.Plain, p.Templated} {
				if !wants(c, token) {
					t.Errorf("pair %q, case %s: no rule expects %q (the rules want %s)",
						p.ID, c.ID, token, strings.Join(wantsOf(c), " | "))
				}
			}
		}
	}
}

// wants reports whether one of c's rules states token in its argument.
func wants(c *Case, token string) bool {
	for _, r := range c.Assertions {
		if strings.Contains(r.Want, token) {
			return true
		}
	}
	return false
}

func wantsOf(c *Case) []string {
	var out []string
	for _, r := range c.Assertions {
		out = append(out, r.Kind+" "+r.Want)
	}
	return out
}

// TestEveryCaseAsksForSomething: no case can be passed by an empty reply.
// Each states at least one rule that says what must be there.
func TestEveryCaseAsksForSomething(t *testing.T) {
	for _, c := range mustDefault(t).Cases {
		var presence []string
		for _, r := range c.Assertions {
			switch r.Kind {
			case kindContains, kindRegex, kindJSONSchema, kindToolCall:
				presence = append(presence, r.Kind)
			}
		}
		if len(presence) == 0 {
			t.Errorf("%s: no rule says what must be in the reply: %s", c.ID, strings.Join(wantsOf(c), " | "))
		}
	}
}

// TestBodyIsTheSameBytesEveryTime: a request is a record. The same case is
// the same bytes on every run, in the order the runner states, and a case
// carries only the features it names.
func TestBodyIsTheSameBytesEveryTime(t *testing.T) {
	// carries is which cases put a key on the wire, by key.
	carries := map[string]map[string]bool{
		`"tools":`:            {"tools-templated": true, "tool_result-templated": true},
		`"response_format":`:  {"json-templated": true},
		`"stop":`:             {"stop-templated": true},
		`"reasoning_effort":`: {},
	}
	for _, c := range mustDefault(t).Cases {
		carries[`"reasoning_effort":`][c.ID] = c.Thinking == thinkOff
	}
	for _, c := range mustDefault(t).Cases {
		body := c.body("m")
		if !bytes.Equal(body, c.body("m")) || !json.Valid(body) {
			t.Errorf("%s: the body is not the same valid JSON every time", c.ID)
			continue
		}
		keys := objectKeys(t, body)
		if keys[0] != "model" || keys[1] != "messages" {
			t.Errorf("%s: the body opens with %v", c.ID, keys[:2])
		}
		if tail := strings.Join(keys[len(keys)-3:], ","); tail != "temperature,max_tokens,stream" {
			t.Errorf("%s: the body ends with %s", c.ID, tail)
		}
		if len(keys) != len(slices.Compact(slices.Clone(keys))) {
			t.Errorf("%s: a key is written twice: %v", c.ID, keys)
		}
		if strings.Contains(string(c.body("")), `"model"`) {
			t.Errorf("%s: a body with no model to name carries one", c.ID)
		}
		// A case carries a feature only when it is the case of that feature.
		for key, cases := range carries {
			if has := strings.Contains(string(body), key); has != cases[c.ID] {
				t.Errorf("%s: carries %s = %v", c.ID, key, has)
			}
		}
	}
	for _, tc := range []struct{ id, want string }{
		{"tools-templated", `"chat_template_kwargs":{"enable_thinking":false},"temperature":0,"max_tokens":256,"stream":false}`},
		{"reasoning_on-templated", `"chat_template_kwargs":{"enable_thinking":true},"temperature":0,"max_tokens":2048,"stream":false}`},
		{"reasoning_off-templated", `"reasoning_effort":"none","chat_template_kwargs":{"enable_thinking":false},"temperature":0`},
		{"reasoning_off-plain", `],"temperature":0,"max_tokens":256,"stream":false}`},
		{"json-templated", `"response_format":{"type":"json_schema","json_schema":{"name":"capital","strict":true,`},
		{"stop-templated", `"stop":["STOP-MARKER-9"],"reasoning_effort":"none"`},
	} {
		if body := string(mustCase(t, tc.id).body("m")); !strings.Contains(body, tc.want) {
			t.Errorf("%s: the body lacks %s\nbody: %s", tc.id, tc.want, body)
		}
	}
}

// objectKeys reads a JSON object's keys in the order it wrote them.
func objectKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var keys []string
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not a JSON object: %v", err)
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, tok.(string))
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

// TestLoadRefusesABrokenSet: every way a case set can be wrong is a named
// error at load, before a request is sent. A pair that would silently
// measure nothing — a plain case with a feature in it, a templated case
// without its own, a case an empty reply passes — is the failure this table
// exists to prevent.
func TestLoadRefusesABrokenSet(t *testing.T) {
	type mutation struct {
		name string
		do   func(v map[string]any)
		want string
	}
	for _, m := range []mutation{
		{"a key nobody knows", func(v map[string]any) { caseOf(v, "system", 0)["assertion"] = "x" },
			`json: unknown field "assertion"`},
		{"no version", func(v map[string]any) { delete(v, "version") }, "case set: no version"},
		{"no pairs", func(v map[string]any) { v["pairs"] = []any{} }, "case set: no pairs"},
		{"not JSON", nil, "case set: "},
		{"a pair written twice", func(v map[string]any) { pairOf(v, "history")["id"] = "system" }, `pair "system" is written twice`},
		{"a pair id the card could not print", func(v map[string]any) { pairOf(v, "system")["id"] = "System Turn" },
			`pair id "System Turn": use lower-case letters, digits and _`},
		{"a pair with no title", func(v map[string]any) { pairOf(v, "system")["title"] = " " }, `pair "system": no title`},
		{"a feature nobody defined", func(v map[string]any) {
			plain, templated := caseOf(v, "system", 0), caseOf(v, "system", 1)
			pairOf(v, "system")["id"] = "systemprompt"
			plain["id"], templated["id"] = "systemprompt-plain", "systemprompt-templated"
		}, `pair "systemprompt": unknown feature`},
		{"two plain cases", func(v map[string]any) {
			c := caseOf(v, "system", 1)
			c["variant"], c["id"] = tape.CheckPlain, "system-plain"
		}, `pair "system" has two plain cases`},
		{"two templated cases", func(v map[string]any) {
			c := caseOf(v, "system", 0)
			c["variant"], c["id"] = tape.CheckTemplated, "system-templated"
		}, `pair "system" has two templated cases`},
		{"no templated case", func(v map[string]any) {
			pairOf(v, "system")["cases"] = []any{caseOf(v, "system", 0)}
		}, `pair "system" needs one plain and one templated case`},
		{"a case named against its pair", func(v map[string]any) { caseOf(v, "system", 0)["id"] = "sys-plain" },
			`case "sys-plain": a plain case of pair "system" is named "system-plain"`},
		{"a variant nobody knows", func(v map[string]any) { caseOf(v, "system", 0)["variant"] = "control" },
			`case "system-plain": variant "control": use plain or templated`},
		{"a thinking mode nobody knows", func(v map[string]any) { caseOf(v, "system", 0)["thinking"] = "maybe" },
			`case "system-plain": thinking "maybe": use off, on or server`},
		{"a negative token cap", func(v map[string]any) { caseOf(v, "system", 0)["max_tokens"] = -5 },
			`case "system-plain": max_tokens -5: a token count`},
		{"no assertions", func(v map[string]any) { caseOf(v, "system", 0)["assertions"] = []any{} },
			`case "system-plain": no assertions`},
		{"an assertion kind nobody knows", func(v map[string]any) { ruleOf(v, "system", 0, 0)["kind"] = "yells" },
			`case "system-plain": assertion 0: kind "yells": use contains, absent, regex, json_schema, tool_call, stop, reasoning`},
		{"a rule with no argument", func(v map[string]any) { delete(ruleOf(v, "system", 0, 0), "want") },
			`case "system-plain": assertion 0: no want`},
		{"a contains of nothing", func(v map[string]any) { ruleOf(v, "system", 0, 0)["want"] = "" }, `assertion 0: want is empty`},
		{"a regular expression that does not compile", func(v map[string]any) { ruleOf(v, "reasoning_off", 0, 0)["want"] = "([" },
			`assertion 0: want is not a regular expression`},
		{"a stop rule for a sequence the case does not send", func(v map[string]any) { ruleOf(v, "stop", 1, 2)["want"] = "OTHER-9" },
			`assertion 2 (stop): want "OTHER-9": the case's stop sequences are STOP-MARKER-9`},
		{"a reasoning rule other than none or present", func(v map[string]any) { ruleOf(v, "reasoning_off", 1, 1)["want"] = "some" },
			`assertion 1 (reasoning): want "some": use none or present`},
		{"a reasoning_off pair that does not hold the reply to no reasoning", func(v map[string]any) {
			ruleOf(v, "reasoning_off", 1, 1)["want"] = "present"
		}, `pair reasoning_off: the templated case holds its reply to a reasoning rule, want none`},
		{"a reasoning_on pair that does not hold the reply to some reasoning", func(v map[string]any) {
			ruleOf(v, "reasoning_on", 1, 1)["want"] = "none"
		}, `pair reasoning_on: the templated case holds its reply to a reasoning rule, want present`},
		{"a schema with a keyword toktape does not check", func(v map[string]any) {
			ruleOf(v, "json", 1, 0)["want"].(map[string]any)["capital"] = "Seoul"
		}, `assertion 0: want: the schema: keyword "capital" is not one toktape checks`},
		{"a schema that checks nothing", func(v map[string]any) {
			ruleOf(v, "json", 1, 0)["want"] = map[string]any{"title": "capital"}
		}, `assertion 0: want: the schema: none of type, const, enum`},
		{"a schema property that is not a schema", func(v map[string]any) {
			ruleOf(v, "json", 1, 0)["want"].(map[string]any)["properties"] = map[string]any{"capital": 7}
		}, `assertion 0: want: the schema.capital: a schema is a JSON object`},
		{"a tool call with no name", func(v map[string]any) {
			delete(ruleOf(v, "tools", 1, 0)["want"].(map[string]any), "name")
		}, `assertion 0: want: want {"name": ..., "arguments": {...}}`},
		{"a tool call whose arguments are not an object", func(v map[string]any) {
			ruleOf(v, "tools", 1, 0)["want"].(map[string]any)["arguments"] = []any{"Seoul"}
		}, `assertion 0: want: arguments: not a JSON object`},
		{"only rules an empty reply satisfies", func(v map[string]any) {
			caseOf(v, "non_ascii", 0)["assertions"] = []any{map[string]any{"kind": "absent", "want": "nowhere"}}
		}, `case "non_ascii-plain": no contains, regex, json_schema or tool_call assertion, so an empty reply would pass`},
		{"a plain case that is not one user turn", func(v map[string]any) {
			caseOf(v, "system", 0)["messages"] = []any{
				map[string]any{"role": "system", "content": "x"}, map[string]any{"role": "user", "content": "y"}}
		}, `case "system-plain": a plain case is one user turn, not 2 messages`},
		{"a plain case that offers tools", func(v map[string]any) {
			caseOf(v, "tools", 0)["tools"] = caseOf(v, "tools", 1)["tools"]
		}, `case "tools-plain": a plain case offers no tools, no response_format and no stop sequence`},
		{"a plain case that asks for reasoning", func(v map[string]any) { caseOf(v, "reasoning_on", 0)["thinking"] = "on" },
			`case "reasoning_on-plain": a plain case does not ask for reasoning`},
		{"a system pair without a system turn", func(v map[string]any) {
			caseOf(v, "system", 1)["messages"] = caseOf(v, "system", 0)["messages"]
		}, `pair system: the templated case opens with a system turn`},
		{"a history pair without an assistant turn", func(v map[string]any) {
			caseOf(v, "history", 1)["messages"] = []any{map[string]any{"role": "user", "content": "a"}, map[string]any{"role": "user", "content": "b"}}
		}, `pair history: the templated case needs at least three turns`},
		{"a tools pair that offers nothing", func(v map[string]any) { delete(caseOf(v, "tools", 1), "tools") },
			`pair tools: the templated case offers tools`},
		{"a tool-result pair without the tool's result", func(v map[string]any) {
			c := caseOf(v, "tool_result", 1)
			m := c["messages"].([]any)
			c["messages"] = []any{m[0], m[1], m[3]}
		}, `pair tool_result: the templated case offers the tool, replays its call and carries a tool turn`},
		{"a reasoning_off pair whose plain case sends the switch", func(v map[string]any) {
			caseOf(v, "reasoning_off", 0)["thinking"] = "off"
		}, `pair reasoning_off: the plain case sends no thinking switch`},
		{"a reasoning_on pair that does not switch thinking on", func(v map[string]any) {
			delete(caseOf(v, "reasoning_on", 1), "thinking")
		}, `pair reasoning_on: the plain case asks for thinking off and the templated case for thinking on`},
		{"a json pair with no response_format", func(v map[string]any) { delete(caseOf(v, "json", 1), "response_format") },
			`pair json: the templated case states a response_format`},
		{"a response_format that is not the JSON-schema shape", func(v map[string]any) {
			caseOf(v, "json", 1)["response_format"] = map[string]any{"type": "json_object"}
		}, `case "json-templated": response_format: want {"type": "json_schema"`},
		{"a json pair held to another schema than it sends", func(v map[string]any) {
			schema := ruleOf(v, "json", 1, 0)["want"].(map[string]any)
			delete(schema["properties"].(map[string]any), "population_millions")
		}, `pair json: the templated case holds its reply to the schema it sends`},
		{"a non-ASCII pair with no non-ASCII text", func(v map[string]any) {
			caseOf(v, "non_ascii", 1)["messages"] = caseOf(v, "non_ascii", 0)["messages"]
		}, `pair non_ascii: only the templated case sends non-ASCII text`},
		{"a stop pair that sends no stop sequence", func(v map[string]any) {
			c := caseOf(v, "stop", 1)
			delete(c, "stop")
			rules := c["assertions"].([]any)
			c["assertions"] = append(rules[:2:2], rules[3:]...)
		}, `pair stop: the templated case sends a stop sequence and the plain case none`},
		{"a stop rule in a case that sends no stop sequence", func(v map[string]any) { delete(caseOf(v, "stop", 1), "stop") },
			`assertion 2 (stop): want "STOP-MARKER-9": the case sends no stop sequence`},
		{"an empty stop array", func(v map[string]any) { caseOf(v, "stop", 1)["stop"] = []any{} }, `case "stop-templated": stop holds only non-empty sequences`},
		{"no messages", func(v map[string]any) { caseOf(v, "system", 0)["messages"] = []any{} }, `case "system-plain": messages: no messages`},
		{"messages that are not an array", func(v map[string]any) { caseOf(v, "system", 0)["messages"] = "hi" },
			`case "system-plain": messages:`},
		{"a turn that does not end with the user", func(v map[string]any) {
			caseOf(v, "system", 1)["messages"] = []any{map[string]any{"role": "user", "content": "a"}, map[string]any{"role": "system", "content": "b"}}
		}, `case "system-templated": the last message is a system turn, not the user's`},
		{"a role nobody takes", func(v map[string]any) {
			caseOf(v, "system", 0)["messages"] = []any{map[string]any{"role": "robot", "content": "x"}}
		},
			`case "system-plain": message 0: role "robot": use system, user, assistant or tool`},
		{"a turn with no text", func(v map[string]any) {
			caseOf(v, "system", 0)["messages"] = []any{map[string]any{"role": "user", "content": ""}}
		},
			`case "system-plain": message 0: no content`},
		{"a tool turn without its call id", func(v map[string]any) {
			caseOf(v, "tool_result", 1)["messages"].([]any)[2].(map[string]any)["tool_call_id"] = ""
		}, `message 2: a tool turn needs a tool_call_id`},
	} {
		t.Run(m.name, func(t *testing.T) {
			var err error
			if m.do == nil {
				_, err = Load([]byte("<not json>"))
			} else {
				err = loadMutated(t, m.do)
			}
			if err == nil || !strings.Contains(err.Error(), m.want) {
				t.Fatalf("Load error = %v, want it to hold %s", err, m.want)
			}
		})
	}
}

// loadMutated loads the built-in set with do applied to it as a JSON document.
func loadMutated(t *testing.T, do func(v map[string]any)) error {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(defaultCases, &v); err != nil {
		t.Fatal(err)
	}
	do(v)
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Load(raw)
	return err
}

// pairOf is the pair with that id, as the document holds it.
func pairOf(v map[string]any, id string) map[string]any {
	for _, p := range v["pairs"].([]any) {
		if p.(map[string]any)["id"] == id {
			return p.(map[string]any)
		}
	}
	panic("no pair " + id)
}

// caseOf is a pair's case by send position: 0 the plain one, 1 the templated.
func caseOf(v map[string]any, pair string, i int) map[string]any {
	return pairOf(v, pair)["cases"].([]any)[i].(map[string]any)
}

func ruleOf(v map[string]any, pair string, i, j int) map[string]any {
	return caseOf(v, pair, i)["assertions"].([]any)[j].(map[string]any)
}

// TestLoadReadsAWantAsAWordOrAValue: a rule's argument is a JSON string or
// any JSON value, and the tape carries it as the case stated it. What a case
// leaves out gets the runner's defaults.
func TestLoadReadsAWantAsAWordOrAValue(t *testing.T) {
	set, err := Load([]byte(`{
	  "version": "t@1",
	  "pairs": [{
	    "id": "stop",
	    "title": "a stop sequence",
	    "cases": [
	      {"id": "stop-plain", "variant": "plain",
	       "messages": [{"role": "user", "content": "Copy: a STOP-1 b"}],
	       "assertions": [{"kind": "contains", "want": "a"}]},
	      {"id": "stop-templated", "variant": "templated", "stop": ["STOP-1"],
	       "messages": [{"role": "user", "content": "Copy: a STOP-1 b"}],
	       "assertions": [{"kind": "contains", "want": "a"}, {"kind": "stop", "want": "STOP-1"}]}
	    ]
	  }]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	p := set.Pairs[0]
	c := p.Templated
	if c.Assertions[0].Want != "a" || c.Assertions[1].Want != "STOP-1" {
		t.Errorf("wants %q %q", c.Assertions[0].Want, c.Assertions[1].Want)
	}
	if c.MaxTokens != DefaultMaxTokens || c.Thinking != thinkOff || c.Feature != "stop" || p.Plain.Feature != "" {
		t.Errorf("defaults: max_tokens %d, thinking %q, feature %q / %q", c.MaxTokens, c.Thinking, c.Feature, p.Plain.Feature)
	}
	if want := mustCase(t, "tools-templated").Assertions[0].Want; want != `{"name":"get_weather","arguments":{"city":"Seoul"}}` {
		t.Errorf("a tool_call want is the JSON the case wrote, compacted: %s", want)
	}
}

// TestTheHashIsOfTheFile: the set's hash is of the file's bytes, so one
// changed character is a changed set.
func TestTheHashIsOfTheFile(t *testing.T) {
	one := mustDefault(t)
	other, err := Load(bytes.Replace(defaultCases, []byte("cases@v1"), []byte("cases@v2"), 1))
	if err != nil {
		t.Fatal(err)
	}
	if one.SHA256 == other.SHA256 || one.Version == other.Version {
		t.Error("two different files record the same set")
	}
}
