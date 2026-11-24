package eval

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fakeRev = "0123456789abcdef0123456789abcdef01234567"

// fakeHub serves two KMMLU subjects at fakeRev the way the hub's resolve and
// file-list endpoints do, and counts requests.
func fakeHub(t *testing.T, listRev string) (*httptest.Server, *atomic.Int32, map[string][]byte) {
	t.Helper()
	csvs := map[string][]byte{
		"Alpha": []byte("question,A,B,C,D,answer\nq0,a,b,c,d,1\nq1,a,b,c,d,2\nq2,a,b,c,d,3\n"),
		"Beta":  []byte("question,A,B,C,D,answer\nr0,a,b,c,d,4\nr1,a,b,c,d,1\nr2,a,b,c,d,2\n"),
	}
	var n atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/datasets/HAERAE-HUB/KMMLU/revision/"+fakeRev, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"sha": listRev, "siblings": []any{
			map[string]string{"rfilename": "README.md"},
			map[string]string{"rfilename": "data/Alpha-test.csv"}, map[string]string{"rfilename": "data/Alpha-train.csv"},
			map[string]string{"rfilename": "data/Beta-test.csv"},
			map[string]string{"rfilename": "data/.ipynb_checkpoints/Beta-test-checkpoint.csv"},
		}})
	})
	for subject, body := range csvs {
		body := body
		mux.HandleFunc("/datasets/HAERAE-HUB/KMMLU/resolve/"+fakeRev+"/data/"+subject+"-test.csv", func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			w.Write(body)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &n, csvs
}

func fakePins(t *testing.T, csvs map[string][]byte) map[string]Pin {
	t.Helper()
	items, err := BuildKMMLU(csvs, 2)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]Pin{SuiteKMMLU: {
		Suite: SuiteKMMLU, Sources: []SourceDataset{{"HAERAE-HUB/KMMLU", fakeRev}},
		SHA256: SumHex(CanonicalMC(SuiteKMMLU, items)), Items: 4, PerStratum: 2,
	}}
}

func TestFetcherSamplesCachesAndChecksThePin(t *testing.T) {
	srv, n, csvs := fakeHub(t, fakeRev)
	pins := fakePins(t, csvs)
	cache := t.TempDir()
	f := &Fetcher{BaseURL: srv.URL, CacheDir: cache, Pins: pins, Sleep: func(time.Duration) {}}
	d, err := f.Dataset(context.Background(), SuiteKMMLU)
	if err != nil {
		t.Fatal(err)
	}
	if d.Len() != 4 || d.SHA256 != pins[SuiteKMMLU].SHA256 || d.Revision != "HAERAE-HUB/KMMLU@"+fakeRev || d.Origin != "fetched" {
		t.Errorf("dataset %+v", d)
	}
	for _, it := range d.MC {
		if !strings.HasPrefix(it.ID, "kmmlu/Alpha/") && !strings.HasPrefix(it.ID, "kmmlu/Beta/") {
			t.Errorf("id %q", it.ID)
		}
	}
	first := n.Load()
	if first != 3 { // the file list and the two test csvs: no train file, no checkpoint
		t.Errorf("%d requests, want 3", first)
	}
	// the second run reads the disk: the hub is not asked
	srv.Close()
	d2, err := f.Dataset(context.Background(), SuiteKMMLU)
	if err != nil || d2.SHA256 != d.SHA256 || n.Load() != first {
		t.Errorf("second run: %v, %d requests after the first's %d", err, n.Load(), first)
	}

	// a pin that says other items: refused by name, with the hash it got
	bad := map[string]Pin{SuiteKMMLU: pins[SuiteKMMLU]}
	p := bad[SuiteKMMLU]
	p.SHA256 = strings.Repeat("ab", 32)
	bad[SuiteKMMLU] = p
	f.Pins = bad
	_, err = f.Dataset(context.Background(), SuiteKMMLU)
	var mismatch *DataMismatchError
	if !errors.As(err, &mismatch) || mismatch.Got != pins[SuiteKMMLU].SHA256 || mismatch.Want != p.SHA256 || mismatch.Suite != SuiteKMMLU {
		t.Errorf("err = %v, want a DataMismatchError", err)
	}
}

func TestFetcherRefusesAHubThatAnswersAnotherRevision(t *testing.T) {
	srv, _, csvs := fakeHub(t, "ffffffffffffffffffffffffffffffffffffffff")
	f := &Fetcher{BaseURL: srv.URL, Pins: fakePins(t, csvs), Sleep: func(time.Duration) {}}
	if _, err := f.Dataset(context.Background(), SuiteKMMLU); err == nil || !strings.Contains(err.Error(), "the hub answered ffff") {
		t.Errorf("err = %v", err)
	}
}

func TestFetcherRefusesAThinStratum(t *testing.T) {
	srv, _, csvs := fakeHub(t, fakeRev)
	pins := fakePins(t, csvs)
	p := pins[SuiteKMMLU]
	p.PerStratum = 5 // each subject has 3 rows
	pins[SuiteKMMLU] = p
	f := &Fetcher{BaseURL: srv.URL, Pins: pins, Sleep: func(time.Duration) {}}
	if _, err := f.Dataset(context.Background(), SuiteKMMLU); err == nil || !strings.Contains(err.Error(), "fewer than 5") {
		t.Errorf("err = %v", err)
	}
}

func TestFetcherUnknownSuite(t *testing.T) {
	f := &Fetcher{}
	if _, err := f.Dataset(context.Background(), "gsm8k"); err == nil || !strings.Contains(err.Error(), `unknown suite "gsm8k"`) {
		t.Errorf("err = %v", err)
	}
}

func TestFetcherGetRetriesAsTheHarnessDoes(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.Write([]byte("body"))
		}
	}))
	defer srv.Close()
	var slept []time.Duration
	f := &Fetcher{Sleep: func(d time.Duration) { slept = append(slept, d) }}
	b, err := f.get(context.Background(), srv.URL)
	if err != nil || string(b) != "body" {
		t.Fatalf("get = %q, %v", b, err)
	}
	if want := []time.Duration{2 * time.Second, 4 * time.Second}; !reflect.DeepEqual(slept, want) {
		t.Errorf("waits %v, want %v", slept, want)
	}

	calls.Store(-100)
	slept = nil
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer srv500.Close()
	if _, err := f.get(context.Background(), srv500.URL); err == nil || !strings.Contains(err.Error(), "gave up after 4 tries") || len(slept) != 3 {
		t.Errorf("err %v waits %v", err, slept)
	}
	srv404 := httptest.NewServer(http.NotFoundHandler())
	defer srv404.Close()
	slept = nil
	if _, err := f.get(context.Background(), srv404.URL); err == nil || !strings.Contains(err.Error(), "HTTP 404") || len(slept) != 0 {
		t.Errorf("a 404 ends at once: err %v waits %v", err, slept)
	}
}

func TestEscapePath(t *testing.T) {
	if got := escapePath("data/a b/c#d.csv"); got != "data/a%20b/c%23d.csv" {
		t.Errorf("escapePath = %q", got)
	}
}
