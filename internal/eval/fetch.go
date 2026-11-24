package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// HFBase is the Hugging Face hub.
const HFBase = "https://huggingface.co"

// Fetcher gets the suites' items from the hub at their pinned revisions and
// caches the raw files, so a second run reads the disk. Nothing is bundled
// with the binary or the repository.
type Fetcher struct {
	HTTP    *http.Client
	BaseURL string // HFBase when empty
	// CacheDir holds the raw upstream files by repo, revision and path.
	CacheDir string
	// Pins override the built-in pins (tests); nil uses Pins.
	Pins map[string]Pin
	// Sleep waits between retries; nil sleeps for real.
	Sleep    func(time.Duration)
	Progress func(string)
}

func (f *Fetcher) base() string {
	if f.BaseURL != "" {
		return strings.TrimRight(f.BaseURL, "/")
	}
	return HFBase
}

func (f *Fetcher) pin(suite string) (Pin, error) {
	pins := f.Pins
	if pins == nil {
		pins = Pins
	}
	p, ok := pins[suite]
	if !ok {
		return Pin{}, fmt.Errorf("unknown suite %q (suites: %s)", suite, strings.Join(Suites, ", "))
	}
	return p, nil
}

func (f *Fetcher) say(format string, args ...any) {
	if f.Progress != nil {
		f.Progress(fmt.Sprintf(format, args...))
	}
}

// get reads one URL, retrying a connection error, a 429 and a 5xx the way the
// harness always has (four tries, 2, 4, 8 seconds), and any other status at
// once.
func (f *Fetcher) get(ctx context.Context, rawURL string) ([]byte, error) {
	client := f.HTTP
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	sleep := f.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			sleep(time.Duration(1<<attempt) * time.Second)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "toktape-eval")
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			last = err
			continue
		}
		body, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		switch {
		case rerr != nil:
			last = rerr
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			last = fmt.Errorf("HTTP %d", resp.StatusCode)
		case resp.StatusCode < 200 || resp.StatusCode >= 300:
			return nil, fmt.Errorf("%s: HTTP %d", rawURL, resp.StatusCode)
		default:
			return body, nil
		}
	}
	return nil, fmt.Errorf("%s: gave up after 4 tries: %w", rawURL, last)
}

// raw returns one dataset file at its revision, from the cache when it is
// there. The cache key holds the revision, so a cached file is never stale.
func (f *Fetcher) raw(ctx context.Context, src SourceDataset, file string) ([]byte, error) {
	local := ""
	if f.CacheDir != "" {
		local = filepath.Join(f.CacheDir, strings.ReplaceAll(src.Repo, "/", "__"), src.Revision, strings.ReplaceAll(file, "/", "__"))
		if b, err := os.ReadFile(local); err == nil {
			return b, nil
		}
	}
	f.say("fetching %s@%.8s %s", src.Repo, src.Revision, file)
	u := fmt.Sprintf("%s/datasets/%s/resolve/%s/%s", f.base(), src.Repo, src.Revision, escapePath(file))
	b, err := f.get(ctx, u)
	if err != nil {
		return nil, err
	}
	if local != "" {
		if err := writeFileAtomic(local, b); err != nil {
			return nil, fmt.Errorf("caching %s: %w", file, err)
		}
	}
	return b, nil
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func writeFileAtomic(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".part"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// siblings lists the files of a dataset at a revision.
func (f *Fetcher) siblings(ctx context.Context, src SourceDataset) ([]string, error) {
	cache := ""
	if f.CacheDir != "" {
		cache = filepath.Join(f.CacheDir, strings.ReplaceAll(src.Repo, "/", "__"), src.Revision, "_files.json")
		if b, err := os.ReadFile(cache); err == nil {
			var names []string
			if json.Unmarshal(b, &names) == nil && len(names) > 0 {
				return names, nil
			}
		}
	}
	b, err := f.get(ctx, fmt.Sprintf("%s/api/datasets/%s/revision/%s", f.base(), src.Repo, src.Revision))
	if err != nil {
		return nil, err
	}
	var info struct {
		SHA      string `json:"sha"`
		Siblings []struct {
			Name string `json:"rfilename"`
		} `json:"siblings"`
	}
	if err := json.Unmarshal(b, &info); err != nil {
		return nil, fmt.Errorf("%s file list: %w", src.Repo, err)
	}
	if info.SHA != "" && info.SHA != src.Revision {
		return nil, fmt.Errorf("%s: asked for revision %s, the hub answered %s", src.Repo, src.Revision, info.SHA)
	}
	names := make([]string, 0, len(info.Siblings))
	for _, s := range info.Siblings {
		names = append(names, s.Name)
	}
	if cache != "" {
		if enc, err := json.Marshal(names); err == nil {
			_ = writeFileAtomic(cache, enc)
		}
	}
	return names, nil
}

// Dataset fetches (or reads from the cache) and samples one suite, and
// refuses by name items that do not hash to the pin.
func (f *Fetcher) Dataset(ctx context.Context, suite string) (*Dataset, error) {
	pin, err := f.pin(suite)
	if err != nil {
		return nil, err
	}
	d := &Dataset{Suite: suite, Revision: pin.Revision(), Origin: "fetched"}
	var canon []byte
	switch suite {
	case SuiteKMMLU:
		d.MC, err = f.kmmlu(ctx, pin)
		canon = CanonicalMC(suite, d.MC)
	case SuiteMMLUPro:
		var parquetBytes []byte
		if parquetBytes, err = f.raw(ctx, pin.Sources[0], "data/test-00000-of-00001.parquet"); err == nil {
			d.MC, err = BuildMMLUPro(parquetBytes, pin.PerStratum)
		}
		canon = CanonicalMC(suite, d.MC)
	case SuiteHumanEval:
		var plus, base []byte
		if plus, err = f.raw(ctx, pin.Sources[0], "test.jsonl"); err == nil {
			if base, err = f.raw(ctx, pin.Sources[1], "openai_humaneval/test-00000-of-00001.parquet"); err == nil {
				d.HE, err = BuildHumanEval(plus, base)
			}
		}
		canon = CanonicalHE(d.HE)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", suite, err)
	}
	d.SHA256 = SumHex(canon)
	if d.SHA256 != pin.SHA256 {
		return nil, &DataMismatchError{Suite: suite, Got: d.SHA256, Want: pin.SHA256}
	}
	return d, nil
}

func (f *Fetcher) kmmlu(ctx context.Context, pin Pin) ([]MCItem, error) {
	src := pin.Sources[0]
	files, err := f.siblings(ctx, src)
	if err != nil {
		return nil, err
	}
	var tests []string
	for _, n := range files {
		if strings.HasPrefix(n, "data/") && strings.HasSuffix(n, "-test.csv") && !strings.Contains(n, ".ipynb_checkpoints") {
			tests = append(tests, n)
		}
	}
	sort.Strings(tests)
	if len(tests) == 0 {
		return nil, errors.New("the dataset lists no data/*-test.csv files")
	}
	csvs := map[string][]byte{}
	for _, n := range tests {
		b, err := f.raw(ctx, src, n)
		if err != nil {
			return nil, err
		}
		csvs[strings.TrimSuffix(path.Base(n), "-test.csv")] = b
	}
	return BuildKMMLU(csvs, pin.PerStratum)
}

// pick is one sampled item: the index of a row within its stratum.
type pick struct {
	Stratum string
	Index   int
}

// samplePicks is fetch_data.py's stratified(): per item of each stratum in
// sorted order, a sorted random.sample of the stratum's row indexes, then one
// shuffle of everything, all from one generator seeded with Seed.
func samplePicks(sizes map[string]int, per int) ([]pick, error) {
	rng := NewRandom(Seed)
	names := make([]string, 0, len(sizes))
	for n := range sizes {
		names = append(names, n)
	}
	sort.Strings(names)
	var picked []pick
	for _, name := range names {
		n := sizes[name]
		if n < per {
			return nil, fmt.Errorf("stratum %s has %d rows, fewer than %d", name, n, per)
		}
		idx := rng.SampleRange(n, per)
		sort.Ints(idx)
		for _, i := range idx {
			picked = append(picked, pick{name, i})
		}
	}
	rng.Shuffle(len(picked), func(i, j int) { picked[i], picked[j] = picked[j], picked[i] })
	return picked, nil
}

// BuildKMMLU samples KMMLU's test split: csvs maps a subject to its
// <subject>-test.csv, per items of each, ids kmmlu/<subject>/<row>.
func BuildKMMLU(csvs map[string][]byte, per int) ([]MCItem, error) {
	pool := map[string][]MCItem{}
	sizes := map[string]int{}
	for subject, raw := range csvs {
		rows, err := dictRows(parsePyCSV(raw), "question", "A", "B", "C", "D", "answer")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", subject, err)
		}
		items := make([]MCItem, len(rows))
		for i, r := range rows {
			ans, err := strconv.Atoi(r["answer"])
			if err != nil || ans < 1 || ans > 4 {
				return nil, fmt.Errorf("%s row %d: answer %q is not 1 to 4", subject, i, r["answer"])
			}
			items[i] = MCItem{
				ID: fmt.Sprintf("kmmlu/%s/%d", subject, i), Group: subject, Question: r["question"],
				Options: []string{r["A"], r["B"], r["C"], r["D"]}, Answer: string("ABCD"[ans-1]),
			}
		}
		pool[subject], sizes[subject] = items, len(items)
	}
	picks, err := samplePicks(sizes, per)
	if err != nil {
		return nil, err
	}
	out := make([]MCItem, len(picks))
	for i, p := range picks {
		out[i] = pool[p.Stratum][p.Index]
	}
	return out, nil
}

// BuildMMLUPro samples MMLU-Pro's test parquet, per items of each category,
// ids mmlupro/<question_id>, the options without their "N/A" padding.
func BuildMMLUPro(raw []byte, per int) ([]MCItem, error) {
	rows, err := readParquet[mmluProRow](raw)
	if err != nil {
		return nil, err
	}
	pool := map[string][]MCItem{}
	sizes := map[string]int{}
	for _, r := range rows {
		var opts []string
		for _, o := range r.Options {
			if o != "N/A" {
				opts = append(opts, o)
			}
		}
		if len(opts) < 2 || len(opts) > 10 {
			return nil, fmt.Errorf("question %d has %d options", r.QuestionID, len(opts))
		}
		if r.AnswerIndex < 0 || int(r.AnswerIndex) >= len(opts) || r.Answer != string("ABCDEFGHIJ"[r.AnswerIndex]) {
			return nil, fmt.Errorf("question %d: answer %q does not match answer_index %d", r.QuestionID, r.Answer, r.AnswerIndex)
		}
		pool[r.Category] = append(pool[r.Category], MCItem{
			ID: fmt.Sprintf("mmlupro/%d", r.QuestionID), Group: r.Category, Question: r.Question, Options: opts, Answer: r.Answer,
		})
	}
	for c, items := range pool {
		sizes[c] = len(items)
	}
	picks, err := samplePicks(sizes, per)
	if err != nil {
		return nil, err
	}
	out := make([]MCItem, len(picks))
	for i, p := range picks {
		out[i] = pool[p.Stratum][p.Index]
	}
	return out, nil
}

// BuildHumanEval joins HumanEval+ (the plus tests) with OpenAI's HumanEval
// (the base tests) on task id, every task, in numeric id order. A task in
// brokenPlus gets its base test as its plus test.
func BuildHumanEval(plusJSONL, baseParquet []byte) ([]HEItem, error) {
	type plusRow struct {
		TaskID     string `json:"task_id"`
		Prompt     string `json:"prompt"`
		EntryPoint string `json:"entry_point"`
		Canonical  string `json:"canonical_solution"`
		Test       string `json:"test"`
	}
	var plus []plusRow
	for n, line := range strings.Split(string(plusJSONL), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r plusRow
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, fmt.Errorf("humanevalplus line %d: %w", n+1, err)
		}
		plus = append(plus, r)
	}
	baseRows, err := readParquet[humanEvalBaseRow](baseParquet)
	if err != nil {
		return nil, err
	}
	base := map[string]humanEvalBaseRow{}
	for _, r := range baseRows {
		base[r.TaskID] = r
	}
	if len(plus) != 164 || len(base) != 164 {
		return nil, fmt.Errorf("expected 164 tasks in each source, got %d plus and %d base", len(plus), len(base))
	}
	items := make([]HEItem, 0, len(plus))
	for _, r := range plus {
		b, ok := base[r.TaskID]
		if !ok {
			return nil, fmt.Errorf("%s is in humanevalplus but not in openai_humaneval", r.TaskID)
		}
		if r.EntryPoint != b.EntryPoint {
			return nil, fmt.Errorf("%s: entry points differ between the sources (%q, %q)", r.TaskID, r.EntryPoint, b.EntryPoint)
		}
		testPlus := r.Test
		if _, broken := brokenPlus[r.TaskID]; broken {
			testPlus = b.Test
		}
		items = append(items, HEItem{ID: r.TaskID, Prompt: r.Prompt, EntryPoint: r.EntryPoint, Canonical: r.Canonical, TestPlus: testPlus, TestBase: b.Test})
	}
	var bad error
	num := func(id string) int {
		n, err := strconv.Atoi(strings.TrimPrefix(id, "HumanEval/"))
		if err != nil && bad == nil {
			bad = fmt.Errorf("task id %q is not HumanEval/<n>", id)
		}
		return n
	}
	sort.SliceStable(items, func(i, j int) bool { return num(items[i].ID) < num(items[j].ID) })
	return items, bad
}
