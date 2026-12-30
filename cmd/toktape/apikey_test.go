package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/midagedev/toktape/internal/check/checktest"
	"github.com/midagedev/toktape/internal/eval"
	"github.com/midagedev/toktape/internal/tape"
)

// --api-key-env (eval090, 2026-12-30): the key reaches the server and nothing
// toktape writes.

const (
	keyVar    = "TOKTAPE_TEST_SERVER_KEY"
	serverKey = "sk-live+7Hq/2vN0pLzR4tXw9"
)

// keyServer passes a request that carries the key on to inner and refuses any
// other, quoting what it was sent. It counts the requests of each kind.
func keyServer(t *testing.T, inner http.Handler) (srv *httptest.Server, passed, refused *atomic.Int32) {
	t.Helper()
	passed, refused = new(atomic.Int32), new(atomic.Int32)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+serverKey {
			refused.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, `{"error":{"message":"Incorrect API key provided: %s"}}`, got)
			return
		}
		passed.Add(1)
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, passed, refused
}

// keyVerbs is a run of each verb that takes the flag, against a server that
// answers it. The eval server repeats the Authorization header in its props and
// in every reply, as a gateway that logs into its answers does.
func keyVerbs(t *testing.T) map[string]struct {
	inner http.Handler
	args  []string
} {
	t.Helper()
	agentOnHost(t)
	talks := http.NewServeMux()
	talks.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"model_path":"/m/stub.gguf","thinking_off":"both","build_info":"b1 %s"}`, r.Header.Get("Authorization"))
	})
	talks.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"stub.gguf"}]}`) })
	talks.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, chatJSON("B", "asked with "+r.Header.Get("Authorization"), "stop", 1, 0))
	})
	works, _ := agentServer(t, agentProps, solvesAll, nil)
	checks := checktest.New(t)
	forward := func(to string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req, _ := http.NewRequest(r.Method, to+r.URL.Path, r.Body)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			w.WriteHeader(resp.StatusCode)
			var b bytes.Buffer
			_, _ = b.ReadFrom(resp.Body)
			_, _ = w.Write(b.Bytes())
		})
	}
	return map[string]struct {
		inner http.Handler
		args  []string
	}{
		"eval":  {talks, []string{"--suite", "kmmlu", "--data-dir", evalData(t), "--parallel", "2"}},
		"agent": {works.Config.Handler, []string{"--tasks", "tool-io-2"}},
		"check": {forward(checks.URL), nil},
	}
}

// holdsNoKey fails when the key is in what a run printed or in a file it wrote.
func holdsNoKey(t *testing.T, name, out, stdout, stderr string) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(out, "*"))
	texts := map[string]string{"stdout": stdout, "stderr": stderr}
	for _, f := range files {
		if tp, err := tape.Read(f); err == nil { // a tape is compressed: read as its reader does
			texts[f] = fmt.Sprintf("%+v", tp)
			for _, r := range tp.Evals {
				texts[f] += string(r.Request)
			}
			for _, r := range tp.Checks {
				texts[f] += string(r.Request) + string(r.Response)
			}
		} else {
			b, _ := os.ReadFile(f)
			texts[f] = string(b)
		}
	}
	for where, text := range texts {
		if strings.Contains(text, serverKey) || strings.Contains(text, serverKey[8:]) {
			t.Errorf("%s: %s holds the key:\n%.2000s", name, where, text)
		}
	}
}

func TestAPIKeyReachesTheServerAndNothingElse(t *testing.T) {
	for verb, v := range keyVerbs(t) {
		for _, format := range []string{"", "json"} {
			if verb == "check" && format != "" {
				continue
			}
			srv, passed, refused := keyServer(t, v.inner)
			out := t.TempDir()
			t.Setenv(keyVar, serverKey+"\n") // as a file read into a variable leaves it
			args := append([]string{verb, "--url", srv.URL, "--api-key-env", keyVar, "--out", out}, v.args...)
			if format != "" {
				args = append(args, "-o", format)
			}
			code, stdout, stderr := exec(t, args...)
			if code != exitOK || passed.Load() == 0 || refused.Load() != 0 {
				t.Errorf("%s: exit %d, %d requests with the key and %d without\n%s", verb, code, passed.Load(), refused.Load(), stderr)
			}
			firstTape(t, out)
			holdsNoKey(t, verb, out, stdout, stderr)
			if os.Getenv(keyVar) != "" {
				t.Errorf("%s left the key in the environment its child processes get", verb)
			}
		}
	}
}

// Without the key, and with a wrong one, a 401 ends each verb with a hint that
// names the flag, and the words of the refusal are printed without the key.
func TestAPIKeyRefusalNamesTheFlag(t *testing.T) {
	verbs := keyVerbs(t)
	wall := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"error":{"message":"%s may not use this model"}}`, strings.ReplaceAll(r.Header.Get("Authorization"), "/", `\/`))
	})
	for verb, v := range verbs {
		for _, tc := range []struct {
			name  string
			inner http.Handler
			flag  []string
			want  string
		}{
			{"no key", v.inner, nil, "name that with --url URL --api-key-env NAME"},
			{"refused key", wall, []string{"--api-key-env", keyVar}, "check the variable --api-key-env names"},
		} {
			srv, _, _ := keyServer(t, tc.inner)
			out := t.TempDir()
			t.Setenv(keyVar, serverKey)
			code, stdout, stderr := exec(t, append(append([]string{verb, "--url", srv.URL, "--out", out}, v.args...), tc.flag...)...)
			if code != exitStreams || !strings.Contains(stderr, tc.want) || !strings.Contains(stderr, "HTTP 40") {
				t.Errorf("%s, %s: exit %d, want %d and %q\n%s", verb, tc.name, code, exitStreams, tc.want, stderr)
			}
			holdsNoKey(t, verb+", "+tc.name, out, stdout, stderr)
		}
	}
}

// A key that stops being accepted part way: the partial tape keeps the
// refusals, without the key.
func TestAPIKeyRefusedPartWay(t *testing.T) {
	hermetic(t)
	var asked atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) > 2 {
			http.Error(w, "expired: "+r.Header.Get("Authorization"), http.StatusUnauthorized)
			return
		}
		_, body := letter("A")
		fmt.Fprint(w, body)
	})
	srv, _, _ := keyServer(t, mux)
	out := t.TempDir()
	t.Setenv(keyVar, serverKey)
	code, stdout, stderr := exec(t, "eval", "--url", srv.URL, "--api-key-env", keyVar, "--suite", "kmmlu", "--data-dir", evalData12(t), "--out", out)
	tp, _ := firstTape(t, out)
	if code != exitStreams || len(tp.Evals) != 7 || tp.Evals[6].Error != "HTTP 401: expired: Bearer [api key]" || !strings.Contains(stderr, "check the variable --api-key-env names") {
		t.Errorf("exit %d, %d records, the last %q\n%s", code, len(tp.Evals), tp.Evals[len(tp.Evals)-1].Error, stderr)
	}
	holdsNoKey(t, "eval", out, stdout, stderr)
}

// The flag is refused before a request goes out, and never repeats its value:
// a caller who passed the key itself would read it back.
func TestAPIKeyEnvRefusals(t *testing.T) {
	hermetic(t)
	srv, passed, refused := keyServer(t, http.NotFoundHandler())
	t.Setenv("TOKTAPE_TEST_EMPTY", " ")
	t.Setenv("TOKTAPE_TEST_BROKEN", serverKey+"\nX: y")
	for _, verb := range []string{"eval", "agent", "check"} {
		for name, tc := range map[string]struct {
			args []string
			want string
		}{
			"unset":            {[]string{"--url", srv.URL, "--api-key-env", "TOKTAPE_TEST_NOT_SET"}, "is not set, or is empty"},
			"empty":            {[]string{"--url", srv.URL, "--api-key-env", "TOKTAPE_TEST_EMPTY"}, "is not set, or is empty"},
			"no name":          {[]string{"--url", srv.URL, "--api-key-env", ""}, "is not set, or is empty"},
			"the key itself":   {[]string{"--url", srv.URL, "--api-key-env", serverKey}, "takes the name of a variable, not the key"},
			"two lines":        {[]string{"--url", srv.URL, "--api-key-env", "TOKTAPE_TEST_BROKEN"}, "a character a header cannot carry"},
			"no --url":         {[]string{"--api-key-env", keyVar}, "needs --url"},
			"a flag for a key": {[]string{"--url", srv.URL, "--api-key", serverKey}, "--api-key-env NAME"},
		} {
			t.Setenv(keyVar, serverKey)
			t.Setenv("TOKTAPE_TEST_BROKEN", serverKey+"\nX: y")
			out := t.TempDir()
			code, stdout, stderr := exec(t, append([]string{verb, "--out", out}, tc.args...)...)
			if code != exitUsage || !strings.Contains(stderr, tc.want) {
				t.Errorf("%s, %s: exit %d, want %d and %q\n%s", verb, name, code, exitUsage, tc.want, stderr)
			}
			holdsNoKey(t, verb+", "+name, out, stdout, stderr)
		}
		t.Setenv(keyVar, serverKey)
		code, help, stderr := exec(t, verb, "--api-key-env", keyVar, "--help")
		if code != exitOK || !strings.Contains(help, "--api-key-env NAME") {
			t.Errorf("%s --help: exit %d\n%s", verb, code, help)
		}
		holdsNoKey(t, verb+" --help", t.TempDir(), help, stderr)
	}
	if passed.Load()+refused.Load() != 0 {
		t.Errorf("%d requests went out", passed.Load()+refused.Load())
	}
}

// The datasets come from a server of their own: the keyed client is not theirs.
func TestAPIKeyIsNotTheDatasetFetchers(t *testing.T) {
	hermetic(t)
	var got eval.Options
	prev := evalRun
	evalRun = func(_ context.Context, o eval.Options) (*tape.Tape, error) {
		got = o
		return nil, eval.ErrNothingAsked
	}
	t.Cleanup(func() { evalRun = prev })
	t.Setenv(keyVar, serverKey)
	exec(t, "eval", "--url", "http://127.0.0.1:1", "--api-key-env", keyVar)
	if got.HTTP == nil || got.Fetcher == nil || got.Fetcher.HTTP != nil {
		t.Errorf("HTTP %v, fetcher %+v", got.HTTP, got.Fetcher)
	}
	if text := fmt.Sprintf("%+v", got); strings.Contains(text, serverKey) {
		t.Error("the run's options hold the key")
	}
}
