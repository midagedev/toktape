package eval

import (
	"context"
	"fmt"
	"math"
	"sort"

	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// The default cap fits the model (2026-12-07). A fixed 16,384 was a number
// with no owner: too small for a model that reasons past it, and larger than
// a small server's context could hold. `--max-tokens auto`, the default, is
// the server's context minus the longest prompt of the run and the chat
// template's margin, held under CapCeiling. `--max-tokens N` overrides it.
//
// One run sends one shape (the recorder's rule for its slot cap): the cap is
// one number for every request, so the tape's MaxTokens and the budget
// curve's last point mean one thing. The time budget stays the real bound on
// what a long reasoner costs: `--budget` ends the run's asking, and
// `--request-timeout` (30 minutes by default) bounds one item.
const (
	// MaxTokensAuto is the --max-tokens word that fits the cap to the server.
	MaxTokensAuto = "auto"

	// CapCeiling is the most tokens auto asks for, reasoning and answer
	// together. 65,536 is the highest default a reasoning model's own
	// publisher gives for an ordinary request: DeepSeek's API gives a
	// thinking-mode request 64K when max_tokens is unset (api-docs.deepseek.com,
	// create-chat-completion). The recommendations below it are the same order
	// or lower: Qwen3-Thinking-2507 "32,768 tokens for most queries", the
	// DeepSeek-R1 evaluation at 32,768, OpenAI's "at least 25,000" to reserve,
	// Anthropic's "16,000 tokens or more" to start. The ones above it are for
	// the hardest benchmarks and agent work (81,920 for competition math and
	// code, 96k to 128k budgets for Kimi K2 Thinking, Qwen4's 262,144), which
	// are not these suites. The context of most local servers binds first.
	CapCeiling = 65536

	// capTemplateTokens is what the chat template adds around the one user
	// message: the server counts the templated text and /tokenize counts
	// only the content. 192 is the recorder's margin for its slot cap
	// (slotCtxTemplateTokens), measured there against the GLM and Qwen
	// templates.
	capTemplateTokens = 192
	// capBytesPerToken prices a prompt in tokens when the server has no
	// /tokenize: the recorder's fallback (planFallbackBytesPerToken), the
	// floor of its measured 2.43 to 3.70 band, so the price errs toward more
	// tokens and a shorter answer, never a refused request.
	capBytesPerToken = 2.4
	// capTokenizeSample is how many of the longest prompts (by bytes) the
	// server's tokenizer counts: bytes per token vary between prompts, so the
	// longest by bytes is not always the longest in tokens.
	capTokenizeSample = 8
)

// Cap bounds named in a CapPlan.
const (
	CapBoundByCeiling = "ceiling" // the server's context left more than CapCeiling
	CapBoundByContext = "context" // the server's context was the limit
	CapContextUnknown = "unknown" // the server reported no context: the ceiling is used
)

// CapPlan is how auto chose the run's cap.
type CapPlan struct {
	Cap int
	// Ctx is the server's context in tokens, 0 when it reported none.
	Ctx int
	// Prompt is the longest prompt of the run in tokens, the template's
	// margin not included; Counted says the server's tokenizer counted it
	// and not the price.
	Prompt  int
	Counted bool
	// Growth is the room the conversation grows into past its first request
	// (an agent episode's tool results and replies), held back from the cap;
	// 0 for a suite of single requests.
	Growth int
	Bound  string // CapBound* / CapContextUnknown
}

// Say is the line a run prints for its cap.
func (p CapPlan) Say() string {
	switch p.Bound {
	case CapBoundByContext:
		return fmt.Sprintf("max_tokens auto: %d (the server's context %d, less the longest prompt, ~%d tokens%s%s, and the template's %d)",
			p.Cap, p.Ctx, p.Prompt, p.how(), p.growth(), capTemplateTokens)
	case CapContextUnknown:
		return fmt.Sprintf("max_tokens auto: %d (the ceiling; the server reported no context, so none could lower it)", p.Cap)
	}
	return fmt.Sprintf("max_tokens auto: %d (the ceiling; the server's context %d leaves room for it after the longest prompt, ~%d tokens%s%s)",
		p.Cap, p.Ctx, p.Prompt, p.how(), p.growth())
}

// Warning is the note the tape keeps when auto gave less than the ceiling: a
// reader of the card has to know the cap was lowered, and by what. "" when
// the cap is the ceiling and the server's context was known.
func (p CapPlan) Warning() string {
	switch p.Bound {
	case CapBoundByContext:
		return fmt.Sprintf("max_tokens auto set %d, below the %d ceiling: the server's context is %d and the longest prompt ~%d tokens%s%s", p.Cap, CapCeiling, p.Ctx, p.Prompt, p.how(), p.growth())
	case CapContextUnknown:
		return fmt.Sprintf("max_tokens auto set the %d ceiling: the server reported no context to fit it to", p.Cap)
	}
	return ""
}

// growth names the room held back for a conversation's growth, "" for none.
func (p CapPlan) growth() string {
	if p.Growth <= 0 {
		return ""
	}
	return fmt.Sprintf(" plus %d tokens of conversation growth", p.Growth)
}

func (p CapPlan) how() string {
	if p.Counted {
		return " (counted by the server)"
	}
	return fmt.Sprintf(" (priced at %.1f bytes per token)", capBytesPerToken)
}

// ContextTooSmallError is a server whose context leaves no room to answer.
type ContextTooSmallError struct {
	Ctx, Prompt int
	// Growth is the conversation's growth held back (0 for single requests).
	Growth  int
	Counted bool
}

func (e *ContextTooSmallError) Error() string {
	how := fmt.Sprintf("priced at %.1f bytes per token", capBytesPerToken)
	if e.Counted {
		how = "counted by the server"
	}
	room := fmt.Sprintf("the template's %d", capTemplateTokens)
	if e.Growth > 0 {
		room = fmt.Sprintf("%d tokens of conversation growth and the template's %d", e.Growth, capTemplateTokens)
	}
	return fmt.Sprintf("the server's context is %d tokens and the longest prompt of this run is ~%d (%s) with %s: less than %d tokens are left to answer; raise the server's context (llama-server's -c, vLLM's --max-model-len), pick a shorter suite or --limit, or name the cap with --max-tokens N",
		e.Ctx, e.Prompt, how, room, tape.MinCutTokens)
}

// Prompts are the messages the suite's items are sent as, the tools an item
// offers with them.
func (d *Dataset) Prompts() []string {
	var out []string
	switch d.Suite {
	case SuiteHumanEval:
		for _, it := range d.HE {
			out = append(out, CodePrompt(it))
		}
	case SuiteKogen:
		for _, it := range d.KG {
			out = append(out, it.Prompt)
		}
	case SuiteTools:
		for _, it := range d.TC {
			out = append(out, toolsText(it))
		}
	case SuiteMMLUPro:
		for _, it := range d.MC {
			out = append(out, MMLUProPrompt(it))
		}
	default:
		for _, it := range d.MC {
			out = append(out, KMMLUPrompt(it))
		}
	}
	return out
}

// serverContext reads the context one request may use: /props'
// default_generation_settings.n_ctx of a llama-server, else the model's
// max_model_len of an OpenAI-style listing. 0 is unknown, never a limit.
// llama says the answer came from /props, so the server has /tokenize.
func serverContext(ctx context.Context, c *server.Client, model string) (n int, llama bool) {
	if p, err := c.Props(ctx); err == nil && p.CtxSize() > 0 {
		return p.CtxSize(), true
	}
	if m, err := c.Models(ctx); err == nil {
		if n := m.MaxLenOf(model); n > 0 {
			return n, false
		}
	}
	return 0, false
}

// AutoCap is the cap for a run of the datasets on the server c: the server's
// context less the longest prompt and the template's margin, at most
// CapCeiling.
func AutoCap(ctx context.Context, c *server.Client, model string, data []*Dataset) (CapPlan, error) {
	var prompts []string
	for _, d := range data {
		prompts = append(prompts, d.Prompts()...)
	}
	return AutoCapFor(ctx, c, model, prompts, 0)
}

// AutoCapFor is AutoCap for requests that are not a dataset's items: the
// prompts a run sends (the longest of them is what fits), and growth, the
// tokens a conversation grows by past its first request, held back from the
// cap as well (an agent episode; 0 for a suite of single requests). The agent
// suite reads its cap here, so there is one rule for it.
func AutoCapFor(ctx context.Context, c *server.Client, model string, prompts []string, growth int) (CapPlan, error) {
	n, llama := serverContext(ctx, c, model)
	plan := CapPlan{Ctx: n, Cap: CapCeiling, Growth: growth, Bound: CapBoundByCeiling}
	if n <= 0 {
		plan.Bound = CapContextUnknown
		return plan, nil
	}
	plan.Prompt, plan.Counted = longestPromptTokens(ctx, c, llama, prompts)
	allowed := n - plan.Prompt - growth - capTemplateTokens
	if allowed < tape.MinCutTokens {
		return plan, &ContextTooSmallError{Ctx: n, Prompt: plan.Prompt, Growth: growth, Counted: plan.Counted}
	}
	if allowed < CapCeiling {
		plan.Cap, plan.Bound = allowed, CapBoundByContext
	}
	return plan, nil
}

// longestPromptTokens is the longest prompt of the run in tokens: the
// server's own count for the longest few by bytes when it has /tokenize and
// answers every one, else the byte price of the longest.
func longestPromptTokens(ctx context.Context, c *server.Client, tokenize bool, prompts []string) (tokens int, counted bool) {
	all := append([]string(nil), prompts...)
	if len(all) == 0 {
		return 0, false
	}
	sort.SliceStable(all, func(i, j int) bool { return len(all[i]) > len(all[j]) })
	priced := int(math.Ceil(float64(len(all[0])) / capBytesPerToken))
	if !tokenize {
		return priced, false
	}
	counted = true
	for _, p := range all[:min(capTokenizeSample, len(all))] {
		n, err := c.Tokenize(ctx, p)
		if err != nil {
			return priced, false // a tokenizer that answers some and not all is no ruler
		}
		tokens = max(tokens, n)
	}
	return tokens, counted
}
