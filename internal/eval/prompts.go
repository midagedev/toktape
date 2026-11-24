package eval

import "strings"

// The prompts are modelbench's, word for word: one user message each, with no
// system turn and no few-shot examples, so the same item reads the same to
// every model and every engine.

func lettered(options []string, letters string) string {
	var b strings.Builder
	for i, o := range options {
		if i >= len(letters) {
			break
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteByte(letters[i])
		b.WriteString(". ")
		b.WriteString(o)
	}
	return b.String()
}

// KMMLUPrompt is a KMMLU item's message, in Korean.
func KMMLUPrompt(it MCItem) string {
	return "다음 객관식 문제를 읽고 정답을 고르세요.\n\n" + it.Question + "\n\n" + lettered(it.Options, "ABCD") +
		"\n\n설명 없이 정답의 알파벳 한 글자만 답하세요."
}

// MMLUProPrompt is an MMLU-Pro item's message.
func MMLUProPrompt(it MCItem) string {
	return "The following is a multiple-choice question about " + it.Group + ". Choose the single best answer.\n\nQuestion: " +
		it.Question + "\n\nOptions:\n" + lettered(it.Options, "ABCDEFGHIJ") +
		"\n\nAnswer with the letter of the correct option only, no explanation."
}

// CodePrompt is a HumanEval task's message.
func CodePrompt(it HEItem) string {
	return "Complete the following Python function. Reply with the complete function, with any imports it needs, " +
		"in a single ```python code block and nothing else.\n\n```python\n" + strings.Trim(it.Prompt, "\n") + "\n```"
}
