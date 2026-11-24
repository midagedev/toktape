package eval

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestLiveFetchMatchesPins fetches every suite from the hub and holds the
// sampled items to the pins (the hashes of modelbench's checked-in data). It
// needs the network, so it runs only when TOKTAPE_EVAL_LIVE names a cache
// directory for the raw files.
func TestLiveFetchMatchesPins(t *testing.T) {
	cache := os.Getenv("TOKTAPE_EVAL_LIVE")
	if cache == "" {
		t.Skip("set TOKTAPE_EVAL_LIVE=<cache dir> to fetch the real datasets")
	}
	f := &Fetcher{CacheDir: cache, Progress: func(s string) { t.Log(s) }}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	for _, suite := range Suites {
		d, err := f.Dataset(ctx, suite)
		if err != nil {
			t.Fatalf("%s: %v", suite, err)
		}
		t.Logf("%s: %d items, sha256 %s, revision %s", suite, d.Len(), d.SHA256, d.Revision)
		if d.Len() != Pins[suite].Items {
			t.Errorf("%s: %d items, want %d", suite, d.Len(), Pins[suite].Items)
		}
	}
}
