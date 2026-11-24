package eval

import (
	"bufio"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func readLines(t *testing.T, name string) []string {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}

// The id columns of modelbench's checked-in data/*.jsonl (testdata/ids_*.txt)
// are the items fetch_data.py drew. The sampler must draw the same items in
// the same order from the same pools: testdata/pool_kmmlu.tsv holds each
// subject's row count and pool_mmlupro.tsv each category's question ids in
// file order, both read off the upstream files at the pinned revisions.
func TestSamplingReproducesModelbenchItems(t *testing.T) {
	sizes := map[string]int{}
	for _, l := range readLines(t, "pool_kmmlu.tsv") {
		name, n, _ := strings.Cut(l, "\t")
		v, err := strconv.Atoi(n)
		if err != nil {
			t.Fatal(err)
		}
		sizes[name] = v
	}
	picks, err := samplePicks(sizes, Pins[SuiteKMMLU].PerStratum)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range picks {
		got = append(got, fmt.Sprintf("kmmlu/%s/%d", p.Stratum, p.Index))
	}
	if want := readLines(t, "ids_kmmlu.txt"); !reflect.DeepEqual(got, want) {
		t.Errorf("kmmlu: %d ids, first %v, want %d, first %v", len(got), got[:3], len(want), want[:3])
	}

	pool := map[string][]string{}
	sizes = map[string]int{}
	for _, l := range readLines(t, "pool_mmlupro.tsv") {
		name, ids, _ := strings.Cut(l, "\t")
		pool[name] = strings.Fields(ids)
		sizes[name] = len(pool[name])
	}
	picks, err = samplePicks(sizes, Pins[SuiteMMLUPro].PerStratum)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	for _, p := range picks {
		got = append(got, "mmlupro/"+pool[p.Stratum][p.Index])
	}
	if want := readLines(t, "ids_mmlupro.txt"); !reflect.DeepEqual(got, want) {
		t.Errorf("mmlupro: %d ids, first %v, want %d, first %v", len(got), got[:3], len(want), want[:3])
	}
}

func TestSamplePicksRefusesAThinStratum(t *testing.T) {
	_, err := samplePicks(map[string]int{"a": 12, "b": 3}, 10)
	if err == nil || !strings.Contains(err.Error(), "stratum b has 3 rows, fewer than 10") {
		t.Fatalf("err = %v", err)
	}
}

// Expected rows are what csv.reader(io.StringIO(text, newline=”)) returns.
func TestParsePyCSVMatchesPython(t *testing.T) {
	for _, c := range []struct {
		in   string
		want [][]string
	}{
		{"a,b,c\r\n1,2,3\r\n", [][]string{{"a", "b", "c"}, {"1", "2", "3"}}},
		{"h1,h2\n\"x\r\ny\",\"he said \"\"hi\"\"\"\n", [][]string{{"h1", "h2"}, {"x\r\ny", "he said \"hi\""}}},
		{"h1,h2\nab\"cd,ef\n", [][]string{{"h1", "h2"}, {"ab\"cd", "ef"}}},
		{"h1,h2\n\"ab\"cd,ef\n", [][]string{{"h1", "h2"}, {"abcd", "ef"}}},
		{"h1,h2\n1,\n\n\n3,4", [][]string{{"h1", "h2"}, {"1", ""}, nil, nil, {"3", "4"}}},
		{"h1,h2\r1,2\r3,4\r", [][]string{{"h1", "h2"}, {"1", "2"}, {"3", "4"}}},
		{"h1,h2\n\"unterminated, field\nstill", [][]string{{"h1", "h2"}, {"unterminated, field\nstill"}}},
		{"h1,h2\n,\n", [][]string{{"h1", "h2"}, {"", ""}}},
		{"h1,h2\r\n\r\n1,2\r\n", [][]string{{"h1", "h2"}, nil, {"1", "2"}}},
		{"h,i\n\"a\",\n", [][]string{{"h", "i"}, {"a", ""}}},
	} {
		if got := parsePyCSV([]byte(c.in)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("parsePyCSV(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestDictRowsSkipsEmptyRowsAndNamesAMissingColumn(t *testing.T) {
	rows, err := dictRows(parsePyCSV([]byte("q,A\n\nx,1\n")), "q", "A")
	if err != nil || len(rows) != 1 || rows[0]["q"] != "x" {
		t.Fatalf("rows = %v, err = %v", rows, err)
	}
	if _, err := dictRows(parsePyCSV([]byte("q,A\nx,1\n")), "q", "B"); err == nil || !strings.Contains(err.Error(), `no "B" column`) {
		t.Fatalf("err = %v", err)
	}
	if _, err := dictRows(parsePyCSV([]byte("q,A\nx\n")), "q", "A"); err == nil || !strings.Contains(err.Error(), `no value for "A"`) {
		t.Fatalf("err = %v", err)
	}
}

// Python: json.dumps("a b\x7f\x01\x1f\"\\\n\r\t\b\f é 한", ensure_ascii=False).
func TestAppendPyStringMatchesPythonJSON(t *testing.T) {
	got := string(appendPyString(nil, "a b\x7f\x01\x1f\"\\\n\r\t\b\f é 한"))
	want := "\"a b\x7f\\u0001\\u001f\\\"\\\\\\n\\r\\t\\b\\f é 한\""
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestCanonicalMCIsTheFilePythonWrites(t *testing.T) {
	items := []MCItem{{ID: "kmmlu/Law/3", Group: "Law", Question: "q\n\"x\"", Options: []string{"a", "b", "c", "d"}, Answer: "C"}}
	want := "{\"id\": \"kmmlu/Law/3\", \"subject\": \"Law\", \"question\": \"q\\n\\\"x\\\"\", \"options\": [\"a\", \"b\", \"c\", \"d\"], \"answer\": \"C\"}\n"
	if got := string(CanonicalMC(SuiteKMMLU, items)); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := string(CanonicalMC(SuiteMMLUPro, items)); !strings.Contains(got, `"category": "Law"`) {
		t.Fatalf("mmlupro key: %q", got)
	}
}
