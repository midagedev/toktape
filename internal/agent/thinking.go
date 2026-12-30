package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/midagedev/toktape/internal/tape"
)

// Thinking is the reasoning mode a run asks for (thinking standard 1 to 3).
// The zero value is the default mode: no switch is sent, so the model runs as
// the server serves it.
type Thinking struct {
	// Mode is what the run is named by: tape.ThinkingDefault, tape.ThinkingOff
	// or a level name the server listed.
	Mode string
	// Requested is what the user typed when it differs from Mode: "max",
	// which Resolve turned into the server's highest listed level.
	Requested string
}

// templateKwargs is llama-server's spelling of the thinking switch.
type templateKwargs struct {
	EnableThinking bool `json:"enable_thinking"`
}

// Name is the mode as a row prints it.
func (t Thinking) Name() string {
	if t.Mode == "" {
		return tape.ThinkingDefault
	}
	return t.Mode
}

// apply puts the mode's switches on a request. Off sends what internal/eval's
// requests send (`reasoning_effort: "none"` and
// `chat_template_kwargs.enable_thinking: false`: a server reads the one it
// knows and ignores the other); a level sends reasoning_effort; the default
// mode sends nothing.
func (t Thinking) apply(req *chatRequest) {
	switch t.Mode {
	case "", tape.ThinkingDefault:
	case tape.ThinkingOff:
		req.ReasoningEffort = "none"
		req.ChatTemplateKwargs = &templateKwargs{EnableThinking: false}
	default:
		req.ReasoningEffort = t.Mode
	}
}

// effortRank orders the level names servers use, lowest first; a name this
// table does not know ranks above every name it does, in list order.
var effortRank = map[string]int{"none": 0, "minimal": 1, "low": 2, "medium": 3, "high": 4, "xhigh": 5, "max": 6}

// ParseLevels reads the levels a /props body lists: an array of names under
// chat_template_caps.reasoning_effort_levels, or under a top-level
// reasoning_effort_levels, the spelling `toktape eval` reads. A server that
// has both is read by the first.
func ParseLevels(props []byte) []string {
	var p struct {
		Caps struct {
			Levels []string `json:"reasoning_effort_levels"`
		} `json:"chat_template_caps"`
		Levels []string `json:"reasoning_effort_levels"`
	}
	if json.Unmarshal(props, &p) != nil {
		return nil
	}
	if len(p.Caps.Levels) > 0 {
		return p.Caps.Levels
	}
	return p.Levels
}

// HighestLevel is the highest of the listed levels by effortRank.
func HighestLevel(levels []string) string {
	best, bestRank := "", -1
	for _, l := range levels {
		r, ok := effortRank[strings.ToLower(l)]
		if !ok {
			r = len(effortRank) // unknown names outrank known ones; the later wins a tie
		}
		if r >= bestRank {
			best, bestRank = l, r
		}
	}
	return best
}

// ResolveThinking turns a --thinking value into a mode. "default" and "off"
// need no server; a level (and "max") is read from the server's /props and
// refused by name when the server lists none or lists other levels.
func ResolveThinking(ctx context.Context, client *http.Client, baseURL, value string) (Thinking, error) {
	value = strings.TrimSpace(value)
	switch strings.ToLower(value) {
	case "", tape.ThinkingDefault:
		return Thinking{Mode: tape.ThinkingDefault}, nil
	case tape.ThinkingOff:
		return Thinking{Mode: tape.ThinkingOff}, nil
	}
	levels, err := fetchLevels(ctx, client, baseURL)
	if err != nil {
		return Thinking{}, fmt.Errorf("--thinking %s: cannot read the server's levels: %v", value, err)
	}
	if len(levels) == 0 {
		return Thinking{}, fmt.Errorf("--thinking %s refused: the server lists no reasoning_effort levels (/props chat_template_caps.reasoning_effort_levels is empty or missing); only default and off can be asked of it", value)
	}
	if strings.EqualFold(value, "max") {
		top := HighestLevel(levels)
		return Thinking{Mode: top, Requested: "max"}, nil
	}
	for _, l := range levels {
		if strings.EqualFold(l, value) {
			return Thinking{Mode: l}, nil
		}
	}
	return Thinking{}, fmt.Errorf("--thinking %s refused: the server lists the levels %s", value, strings.Join(levels, ", "))
}

// checkOff reads /props' thinking_off before a run asks thinking off, by the
// rule `toktape eval` has: "neither" and "low_effort" are refused, and a server
// that does not say leaves a warning, because then the reasoning that came
// back is the only evidence.
func checkOff(ctx context.Context, client *http.Client, baseURL string) (warning string, err error) {
	body, err := fetchProps(ctx, client, baseURL)
	if err != nil {
		return fmt.Sprintf("/props unreadable (%v): whether thinking can be turned off was not checked; the reasoning seen in the replies is the only evidence", err), nil
	}
	var p struct {
		Off string `json:"thinking_off"`
	}
	_ = json.Unmarshal(body, &p) // a body that is no object says nothing, as an empty word does
	switch p.Off {
	case "":
		return "the server's /props does not say whether its chat template can turn thinking off; the reasoning seen in the replies is the only evidence", nil
	case "neither", "low_effort":
		return "", fmt.Errorf("--thinking off refused: the server's /props says thinking_off is %q, so a request cannot turn thinking off here", p.Off)
	}
	return "", nil
}

// fetchLevels reads the reasoning levels /props lists.
func fetchLevels(ctx context.Context, client *http.Client, baseURL string) ([]string, error) {
	b, err := fetchProps(ctx, client, baseURL)
	if err != nil {
		return nil, err
	}
	return ParseLevels(b), nil
}

// fetchProps asks /props, which lives at the server's root, not under /v1. A
// nil client is the default one.
func fetchProps(ctx context.Context, client *http.Client, baseURL string) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return nil, err
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1") + "/props"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("/props answered HTTP %d", resp.StatusCode)
	}
	return b, nil
}

// HasReasoning reports whether a turn carried reasoning: a reasoning field, or
// a think block in its content.
func HasReasoning(t tape.AgentTurn) bool {
	return strings.TrimSpace(t.Reasoning) != "" || strings.Contains(t.Content, "<think>")
}

// answerText is a turn's content without its think blocks.
func answerText(t tape.AgentTurn) string {
	c := thinkBlock.ReplaceAllString(t.Content, "")
	c = thinkOpen.ReplaceAllString(c, "")
	return strings.TrimSpace(c)
}

// NoAnswerTurn reports whether a turn is a no-answer turn: no call and no
// answer text, with reasoning in its place or a cap that ended it. A turn that
// ended an episode this way is why the episode has nothing to score.
func NoAnswerTurn(t tape.AgentTurn) bool {
	return len(t.Calls) == 0 && answerText(t) == "" && (HasReasoning(t) || t.FinishReason == "length")
}

// CutCallMessage is the tool message of a call the token cap cut in the
// middle: the cap's doing, not a malformed call, and the way out is told.
func CutCallMessage(tool string) string {
	return fmt.Sprintf("error: your reply hit the max_tokens cap in the middle of this %s call, so its arguments were cut off and nothing ran. Send less per call: write a long file in parts (write_file the first part, then append the next parts with shell `cat >> file`), and think less before writing.", tool)
}
