package eval

import "testing"

// The want strings are modelbench's kmmlu_prompt, mmlupro_prompt and
// code_prompt printed for these items.
func TestPromptsMatchModelbench(t *testing.T) {
	k := MCItem{Question: "대한민국의 수도는?", Options: []string{"부산", "서울", "대구", "인천"}}
	if got, want := KMMLUPrompt(k), "다음 객관식 문제를 읽고 정답을 고르세요.\n\n대한민국의 수도는?\n\nA. 부산\nB. 서울\nC. 대구\nD. 인천\n\n설명 없이 정답의 알파벳 한 글자만 답하세요."; got != want {
		t.Errorf("KMMLUPrompt:\n got %q\nwant %q", got, want)
	}
	p := MCItem{Group: "physics", Question: "What is 2+2?", Options: []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}}
	if got, want := MMLUProPrompt(p), "The following is a multiple-choice question about physics. Choose the single best answer.\n\nQuestion: What is 2+2?\n\nOptions:\nA. 1\nB. 2\nC. 3\nD. 4\nE. 5\nF. 6\nG. 7\nH. 8\nI. 9\nJ. 10\n\nAnswer with the letter of the correct option only, no explanation."; got != want {
		t.Errorf("MMLUProPrompt:\n got %q\nwant %q", got, want)
	}
	h := HEItem{Prompt: "\n\nimport math\n\ndef f(x):\n    \"\"\"d\"\"\"\n\n"}
	if got, want := CodePrompt(h), "Complete the following Python function. Reply with the complete function, with any imports it needs, in a single ```python code block and nothing else.\n\n```python\nimport math\n\ndef f(x):\n    \"\"\"d\"\"\"\n```"; got != want {
		t.Errorf("CodePrompt:\n got %q\nwant %q", got, want)
	}
}
