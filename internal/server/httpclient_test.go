package server

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const longKey = "sk-live+7Hq/2vN0pLzR4tXw9"

// echoServer answers every request with status and body, and records the
// Authorization header of the last one.
func echoServer(t *testing.T, status int, body string, headers ...string) (*httptest.Server, func() string) {
	t.Helper()
	var mu sync.Mutex
	auth := "never asked"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() string { mu.Lock(); defer mu.Unlock(); return auth }
}

func keyed(t *testing.T, base, key string) *http.Client {
	t.Helper()
	hc, err := WithAPIKey(NewHTTPClient(1), base, key)
	if err != nil {
		t.Fatal(err)
	}
	return hc
}

func getBody(t *testing.T, hc *http.Client, url string) (*http.Response, string) {
	t.Helper()
	resp, err := hc.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

// Lanes that ask together dial once each, whatever they ask after: the number
// here is above the pool's own floor, which lanes raises.
func TestNewHTTPClientKeepsAConnectionForEveryLane(t *testing.T) {
	const lanes, rounds = idleConnsPerHost + 16, 3
	var opened atomic.Int32
	var here sync.WaitGroup
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		here.Done()
		here.Wait() // answered once the whole round is in flight
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	hc := NewHTTPClient(lanes)
	for range rounds {
		var asked sync.WaitGroup
		here.Add(lanes)
		for range lanes {
			asked.Go(func() {
				resp, err := hc.Get(srv.URL)
				if err != nil {
					t.Error(err)
					here.Done()
					return
				}
				resp.Body.Close()
			})
		}
		asked.Wait()
	}
	if got := opened.Load(); got != lanes {
		t.Errorf("%d lanes opened %d connections in %d rounds, want one each", lanes, got, rounds)
	}
}

// A redirect that leaves the origin leaves the key behind: another port of the
// same host is another origin, and net/http itself would send the key there.
func TestAPIKeyGoesToItsOriginAlone(t *testing.T) {
	other, otherAuth := echoServer(t, 200, "other")
	home, homeAuth := echoServer(t, 200, "home")
	away, awayAuth := echoServer(t, http.StatusTemporaryRedirect, "", "Location", other.URL+"/x")

	if _, body := getBody(t, keyed(t, home.URL, longKey), home.URL+"/props"); body != "home" || homeAuth() != "Bearer "+longKey {
		t.Errorf("its own server: %q with Authorization %q", body, homeAuth())
	}
	if _, body := getBody(t, keyed(t, away.URL, longKey), away.URL+"/props"); body != "other" || awayAuth() != "Bearer "+longKey || otherAuth() != "" {
		t.Errorf("a redirect: %q, the server saw %q and the other %q", body, awayAuth(), otherAuth())
	}
	getBody(t, keyed(t, home.URL, longKey), other.URL)
	if otherAuth() != "" {
		t.Errorf("a request to another server carries %q", otherAuth())
	}
}

func TestAPIKeyOriginIsSchemeHostAndPort(t *testing.T) {
	hc := keyed(t, "HTTPS://Gate.Example/v1", longKey)
	tr := hc.Transport.(*keyTransport)
	seen := ""
	tr.next = roundTrip(func(r *http.Request) (*http.Response, error) {
		seen = r.Header.Get("Authorization")
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	})
	for url, want := range map[string]bool{
		"https://gate.example/v1/models":      true,
		"https://gate.example:443/props":      true,
		"http://gate.example/v1/models":       false,
		"https://gate.example:8443/v1/models": false,
		"https://api.gate.example/v1/models":  false,
		"https://gate.example.evil/v1/models": false,
	} {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if got := seen != ""; got != want {
			t.Errorf("%s: key sent %v, want %v", url, got, want)
		}
		if req.Header.Get("Authorization") != "" || resp.Request.Header.Get("Authorization") != "" {
			t.Errorf("%s: the caller's request holds the key", url)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// What a server quotes of the key is cleared before anything reads it.
func TestAPIKeyIsClearedFromReplies(t *testing.T) {
	const word = "test"
	for _, tc := range []struct {
		name, key string
		status    int
		body      string
		want      string
	}{
		{"a refusal", longKey, 401, `{"error":"bad key ` + longKey + `"}`, `{"error":"bad key [api key]"}`},
		{"twice, inside other text", longKey, 403, "x" + longKey + "y" + longKey, "x[api key]y[api key]"},
		{"JSON escapes", longKey, 401, `sk-live\u002b7Hq\/2vN0pLzR4tXw9`, `[api key]`},
		{"an answer", longKey, 200, `{"content":"` + longKey + `"}`, `{"content":"[api key]"}`},
		{"a key as long as its stand-in", "abc-12345", 401, "no abc-12345.", "no [api key]."},
		{"a word in a refusal", word, 401, "the key test, 'test' or latest", "the key [api key], '[api key]' or latest"},
		{"a word in an answer", word, 200, "def test(): pass", "def test(): pass"},
		{"no key in it", longKey, 200, `{"content":"B"}`, `{"content":"B"}`},
	} {
		srv, _ := echoServer(t, tc.status, tc.body, "Www-Authenticate", "Bearer "+tc.key)
		resp, body := getBody(t, keyed(t, srv.URL, tc.key), srv.URL)
		if body != tc.want || resp.StatusCode != tc.status || resp.ContentLength != int64(len(tc.want)) {
			t.Errorf("%s: %d %q (length %d), want %q", tc.name, resp.StatusCode, body, resp.ContentLength, tc.want)
		}
		if got := resp.Header.Get("Www-Authenticate"); tc.status != 200 && got != "Bearer [api key]" {
			t.Errorf("%s: header %q", tc.name, got)
		}
	}
}

// net/http quotes the status line it could not read.
func TestAPIKeyIsClearedFromTransportErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(conn, r.Header.Get("Authorization")+"\r\n\r\n")
		conn.Close()
	}))
	defer srv.Close()
	_, err := keyed(t, srv.URL, longKey).Get(srv.URL)
	if err == nil || strings.Contains(err.Error(), longKey) || !strings.Contains(err.Error(), "[api key]") {
		t.Errorf("err %v", err)
	}
}

// A body the connection cut is still an error, not a short reply.
func TestAPIKeyClientKeepsACutBodyAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, "half")
	}))
	defer srv.Close()
	resp, err := keyed(t, srv.URL, longKey).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(resp.Body); string(b) != "half" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("body %q err %v", b, err)
	}
}

func TestWithAPIKeyRefusesWhatItCannotSend(t *testing.T) {
	for _, c := range [][2]string{{"", longKey}, {"http://", longKey}, {"http://h", ""}, {"http://h", "a\nX-Other: b"}, {"http://h", "\xff"}} {
		if _, err := WithAPIKey(&http.Client{Timeout: time.Second}, c[0], c[1]); err == nil || strings.Contains(err.Error(), longKey) {
			t.Errorf("WithAPIKey(%q, %q) = %v", c[0], c[1], err)
		}
	}
	if hc, err := WithAPIKey(&http.Client{Timeout: time.Second}, "h:1", longKey); err != nil || hc.Timeout != time.Second {
		t.Errorf("the client's own settings are kept: %v %v", hc, err)
	}
}
