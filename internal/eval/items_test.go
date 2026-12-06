package eval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDirHashesTheFileAsItIs(t *testing.T) {
	dir := tinyDir(t)
	os.WriteFile(filepath.Join(dir, "MANIFEST.json"), []byte(`{"seed":0,"kmmlu":{"dataset":"HAERAE-HUB/KMMLU","revision":"abc"},"humaneval":{"plus":"p/p","plus_revision":"1","base":"b/b","base_revision":"2"}}`), 0o644)
	d, err := LoadDir(dir, SuiteKMMLU)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "kmmlu.jsonl"))
	if d.Len() != 4 || d.SHA256 != SumHex(raw) || d.Revision != "HAERAE-HUB/KMMLU@abc" || d.MC[0].Group != "a" || d.MC[1].Answer != "C" {
		t.Errorf("dataset %+v", d)
	}
	if d, err = LoadDir(dir, SuiteHumanEval); err != nil || d.Len() != 3 || d.Revision != "p/p@1 + b/b@2" {
		t.Errorf("humaneval %v %v", d, err)
	}
	// a suite the manifest does not name has no revision, and a suite with no manifest entry is still loaded
	if d, err = LoadDir(dir, SuiteMMLUPro); err != nil || d.Revision != "" || d.Len() != 2 || d.MC[0].Group != "math" {
		t.Errorf("mmlupro %+v %v", d, err)
	}
}

func TestLoadDirNamesWhatIsWrong(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) { os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644) }
	for _, c := range []struct {
		suite, file, body, want string
	}{
		{SuiteKMMLU, "", "", "--data-dir"},
		{SuiteKMMLU, "kmmlu.jsonl", "\n\n", "holds no items"},
		{SuiteKMMLU, "kmmlu.jsonl", "{not json}\n", "kmmlu.jsonl line 1"},
		{SuiteKMMLU, "kmmlu.jsonl", `{"id":"x","options":["a"],"answer":"A"}` + "\n", "an item needs an id, 2 to 10 options and an answer"},
		{SuiteKMMLU, "kmmlu.jsonl", `{"id":"x","options":["a","b"]}` + "\n", "an item needs an id"},
		{SuiteKMMLU, "kmmlu.jsonl", "{\"id\":\"x\",\"options\":[\"a\",\"b\"],\"answer\":\"A\",\"question\":\"\xff\"}\n", "is not UTF-8"},
		{SuiteHumanEval, "humaneval.jsonl", `{"id":"h","prompt":"p"}` + "\n", "a task needs an id, prompt, entry_point and both tests"},
		{"gsm8k", "", "", `unknown suite "gsm8k"`},
	} {
		if c.file != "" {
			write(c.file, c.body)
		}
		_, err := LoadDir(dir, c.suite)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %q: err = %v, want %q", c.suite, c.body, err, c.want)
		}
		if c.file != "" {
			os.Remove(filepath.Join(dir, c.file))
		}
	}
}

func TestDatasetLimitKeepsTheFirstItems(t *testing.T) {
	d, err := LoadDir(tinyDir(t), SuiteKMMLU)
	if err != nil {
		t.Fatal(err)
	}
	d.Limit(0)
	if d.Len() != 4 {
		t.Errorf("limit 0 keeps all, got %d", d.Len())
	}
	d.Limit(2)
	if d.Len() != 2 || d.MC[1].ID != "kmmlu/a/2" {
		t.Errorf("limit 2: %d items, second %s", d.Len(), d.MC[1].ID)
	}
	d.Limit(9)
	if d.Len() != 2 {
		t.Errorf("a limit over the size keeps all, got %d", d.Len())
	}
}

func TestSummariseHasNoRowForASuiteThatWasNotReached(t *testing.T) {
	d := &Dataset{Suite: SuiteHumanEval}
	if rows := summarise(d, nil, 0); rows != nil {
		t.Errorf("rows %+v", rows)
	}
}
