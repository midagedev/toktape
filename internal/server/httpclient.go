package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The HTTP clients of the commands that ask one server many things: one pool
// setting, and one place a server's key is attached and kept out of what comes
// back.

// idleConnsPerHost is the idle connections a client of NewHTTPClient keeps to
// one host. http.DefaultTransport keeps two, so with three requests in flight
// or more it closes a connection after most replies and dials again.
const idleConnsPerHost = 64

// NewHTTPClient is an HTTP client that keeps a connection open for every one
// of lanes requests in flight to one server, so each lane dials once.
func NewHTTPClient(lanes int) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = max(idleConnsPerHost, lanes)
	t.MaxIdleConns = max(t.MaxIdleConns, t.MaxIdleConnsPerHost)
	return &http.Client{Transport: t}
}

// WithAPIKey is hc with key sent as a bearer token to the origin of baseURL
// (scheme, host and port) and to no other. The transport attaches it to each
// request, not the caller: net/http copies a caller's Authorization header to
// a redirect that stays on the host name, whatever its port or scheme.
//
// What the server sends back is cleared of the key too, because a refusal often
// quotes the key it refused, and those words reach the tape and the terminal.
// The reply is read whole for that, so the client is for replies that are not
// streamed.
func WithAPIKey(hc *http.Client, baseURL, key string) (*http.Client, error) {
	u, err := url.Parse(NormalizeBaseURL(baseURL))
	if err != nil || u.Host == "" {
		return nil, errors.New("server: a key needs the URL of the server it goes to")
	}
	if key == "" || !utf8.ValidString(key) || strings.ContainsFunc(key, unicode.IsControl) {
		return nil, errors.New("server: the key is empty or holds a character a header cannot carry")
	}
	next := hc.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	cp := *hc
	cp.Transport = &keyTransport{next: next, origin: originOf(u), key: key, spelled: spellings(key)}
	return &cp, nil
}

// originOf is u's scheme, host and port, the scheme's own port when it names
// none.
func originOf(u *url.URL) string {
	scheme, port := strings.ToLower(u.Scheme), u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// keyTransport sends the key to one origin and clears it from the replies.
type keyTransport struct {
	next    http.RoundTripper
	origin  string
	key     string
	spelled *regexp.Regexp
}

func (t *keyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if originOf(req.URL) != t.origin {
		return t.next.RoundTrip(req)
	}
	keyed := req.Clone(req.Context())
	keyed.Header.Set("Authorization", "Bearer "+t.key)
	resp, err := t.next.RoundTrip(keyed)
	if err != nil {
		// net/http quotes a status line it cannot read.
		if msg := t.clear([]byte(err.Error()), true); string(msg) != err.Error() {
			err = errors.New(string(msg))
		}
		return nil, err
	}
	resp.Request = req // not the copy that holds the key
	refused := resp.StatusCode < 200 || resp.StatusCode >= 300
	resp.Status = string(t.clear([]byte(resp.Status), refused))
	for _, values := range resp.Header {
		for i, v := range values {
			values[i] = string(t.clear([]byte(v), refused))
		}
	}
	body, rerr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if cleared := t.clear(body, refused); !bytes.Equal(cleared, body) {
		body = cleared
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	if rerr == nil {
		rerr = io.EOF
	}
	resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), failedReader{rerr}))
	return resp, nil
}

// failedReader ends a body the way the connection did.
type failedReader struct{ err error }

func (r failedReader) Read([]byte) (int, error) { return 0, r.err }

// clearedKey is what stands where the key stood.
const clearedKey = "[api key]"

// secretLen is the length from which a key is too long to be in a reply by
// chance. A shorter one may be a word ("test", "EMPTY", "password") that a
// model's answer holds: clearing it there would change the text that is scored,
// so it is cleared from refusals alone, and only where it stands as a word.
const secretLen = 16

// clear replaces the key in b, in every spelling a JSON string may give it.
func (t *keyTransport) clear(b []byte, refused bool) []byte {
	long := len(t.key) >= secretLen
	if !long && !refused {
		return b
	}
	var out []byte
	last := 0
	for _, m := range t.spelled.FindAllIndex(b, -1) {
		if !long && (wordEndsAt(b[:m[0]]) || wordStartsAt(b[m[1]:])) {
			continue
		}
		out = append(append(out, b[last:m[0]]...), clearedKey...)
		last = m[1]
	}
	if last == 0 {
		return b
	}
	return append(out, b[last:]...)
}

func wordEndsAt(b []byte) bool {
	r, _ := utf8.DecodeLastRune(b)
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func wordStartsAt(b []byte) bool {
	r, _ := utf8.DecodeRune(b)
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// spellings matches key as it is written plain and in a JSON string, where any
// character may stand as itself, after a backslash or as \u and its number.
func spellings(key string) *regexp.Regexp {
	var b strings.Builder
	for _, r := range key {
		fmt.Fprintf(&b, `(?:\\?%s|\\u(?i:%04x))`, regexp.QuoteMeta(string(r)), r)
	}
	return regexp.MustCompile(b.String())
}
