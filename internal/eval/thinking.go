package eval

import (
	"context"
	"fmt"
	"strings"
)

// --thinking: the mode a run asks for. The default sends no switch at all, so
// the run measures the model as the server serves it; off sends the off
// switches; a level sends reasoning_effort after the server listed it.
const (
	ThinkingDefaultMode = "default"
	ThinkingOffMode     = "off"
	ThinkingMaxMode     = "max"
)

// levelOrder ranks the reasoning_effort names servers use, lowest first. A
// list whose names are not all known keeps the server's own order, and
// "max" is then its last entry.
var levelOrder = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// ThinkingLevelError is a --thinking level the server does not list (or a
// server whose levels could not be read).
type ThinkingLevelError struct {
	Requested string
	Listed    []string
	Reason    string // set when the levels are unknown
}

func (e *ThinkingLevelError) Error() string {
	switch {
	case e.Reason != "":
		return fmt.Sprintf("--thinking %s: the server's reasoning_effort levels could not be read (%s)", e.Requested, e.Reason)
	case len(e.Listed) == 0:
		return fmt.Sprintf("--thinking %s: the server lists no reasoning_effort_levels in /props, so it has no level to send", e.Requested)
	}
	return fmt.Sprintf("--thinking %s: the server lists reasoning_effort_levels %s, not %q", e.Requested, strings.Join(e.Listed, ", "), e.Requested)
}

// ValidThinkingMode reports whether a --thinking value has the shape of a
// mode: default, off, max or a level name. Whether the server lists a level
// is checked at run time.
func ValidThinkingMode(m string) bool {
	if m == "" {
		return false
	}
	return !strings.ContainsAny(m, " \t\n,")
}

// highestLevel is the highest of the listed levels.
func highestLevel(levels []string) string {
	rank := func(l string) int {
		for i, n := range levelOrder {
			if n == l {
				return i
			}
		}
		return -1
	}
	best := -1
	known := true
	for _, l := range levels {
		r := rank(l)
		if r < 0 {
			known = false
			break
		}
		best = max(best, r)
	}
	if known && best >= 0 {
		return levelOrder[best]
	}
	return levels[len(levels)-1]
}

// reasoningLevels reads /props' reasoning_effort_levels.
func reasoningLevels(props map[string]any) []string {
	raw, _ := props["reasoning_effort_levels"].([]any)
	var out []string
	for _, v := range raw {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// resolveThinking turns --thinking into the plan every request carries, the
// EvalSummary.Thinking value and the notes the tape keeps.
func resolveThinking(ctx context.Context, opts Options, base string) (ThinkingPlan, string, []string, error) {
	mode := opts.Thinking
	if mode == "" {
		mode = ThinkingDefaultMode
	}
	switch mode {
	case ThinkingDefaultMode:
		return ThinkingPlan{}, ThinkingDefaultMode, nil, nil
	case ThinkingOffMode:
		word, warns, err := checkThinking(ctx, opts, base)
		return ThinkingOffPlan, word, warns, err
	}
	props, err := getJSON(ctx, opts.HTTP, strings.TrimRight(base, "/")+"/props")
	if err != nil {
		return ThinkingPlan{}, "", nil, &ThinkingLevelError{Requested: mode, Reason: "/props unreadable: " + err.Error()}
	}
	levels := reasoningLevels(props)
	level := mode
	var warns []string
	if mode == ThinkingMaxMode && len(levels) > 0 {
		level = highestLevel(levels)
		warns = append(warns, fmt.Sprintf("--thinking max sent the server's highest listed level, %s (listed: %s)", level, strings.Join(levels, ", ")))
	}
	for _, l := range levels {
		if l == level {
			return ThinkingPlan{kind: thinkLevel, Level: level}, level, warns, nil
		}
	}
	return ThinkingPlan{}, "", nil, &ThinkingLevelError{Requested: mode, Listed: levels}
}
