package cache

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lczyk/assert"
	"github.com/lczyk/assert/require"
	"gopkg.in/yaml.v3"
)

type origin struct {
	*httptest.Server
	hits atomic.Int32
	body atomic.Value // string
	hdr  http.Header
	hold chan struct{} // nil: answer at once
}

func newOrigin(t *testing.T) *origin {
	o := &origin{hdr: http.Header{}}
	o.body.Store("v1")
	o.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.hits.Add(1)
		for k, v := range o.hdr {
			w.Header()[k] = v
		}
		if o.hold != nil {
			<-o.hold
		}
		io.WriteString(w, o.body.Load().(string)+":"+r.URL.Path)
	}))
	t.Cleanup(o.Close)
	return o
}

func (o *origin) host() string { return strings.TrimPrefix(o.URL, "http://") }

type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) lines(t *testing.T) []Line {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Line
	sc := bufio.NewScanner(strings.NewReader(l.b.String()))
	for sc.Scan() {
		var ln Line
		require.NoError(t, json.Unmarshal(sc.Bytes(), &ln))
		out = append(out, ln)
	}
	return out
}

func results(ls []Line) []string {
	var out []string
	for _, l := range ls {
		r := l.Result
		if l.Reason != "" {
			r += "/" + l.Reason
		}
		out = append(out, r)
	}
	return out
}

func newCache(t *testing.T, cfg Config) (*Server, *logBuf, string) {
	t.Helper()
	var lb logBuf
	if cfg.Mark == "" {
		cfg.Mark = "run1"
	}
	s, err := New(cfg, t.TempDir(), nil, &lb)
	require.NoError(t, err)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, &lb, srv.URL
}

func client(proxyURL string, user, pass string) *http.Client {
	u, _ := url.Parse(proxyURL)
	if user != "" {
		u.User = url.UserPassword(user, pass)
	}
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u), DisableCompression: true}}
}

func get(t *testing.T, c *http.Client, u string, h map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", u, nil)
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func onePolicy(o *origin) Config {
	return Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: o.host()}}, AllowPrivate: true}}}
}

func TestMissThenHit(t *testing.T) {
	o := newOrigin(t)
	_, lb, purl := newCache(t, onePolicy(o))
	c := client(purl, "", "")
	code, body := get(t, c, o.URL+"/a.deb", nil)
	assert.Equal(t, code, 200)
	assert.Equal(t, body, "v1:/a.deb")
	o.body.Store("v2") // frozen within the run
	_, body = get(t, c, o.URL+"/a.deb", nil)
	assert.Equal(t, body, "v1:/a.deb")
	assert.Equal(t, o.hits.Load(), int32(1))
	ls := lb.lines(t)
	assert.EqualArrays(t, results(ls), []string{"miss", "hit"})
	assert.That(t, ls[1].FetchMS >= 0 && ls[1].Stored != "", "%+v", ls[1])
}

func TestManyAtOnceFetchOnce(t *testing.T) {
	o := newOrigin(t)
	o.hold = make(chan struct{})
	_, lb, purl := newCache(t, onePolicy(o))
	c := client(purl, "", "")
	var wg sync.WaitGroup
	bodies := make([]string, 20)
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, bodies[i] = get(t, c, o.URL+"/big", nil)
		}()
	}
	for o.hits.Load() == 0 {
		// the first fetch has reached the origin
	}
	close(o.hold)
	wg.Wait()
	for _, b := range bodies {
		assert.Equal(t, b, "v1:/big")
	}
	assert.Equal(t, o.hits.Load(), int32(1))
	assert.Equal(t, len(lb.lines(t)), 20)
}

func TestStoreRules(t *testing.T) {
	for name, tc := range map[string]struct {
		hdr    http.Header
		req    map[string]string
		reason string
	}{
		"set-cookie":    {hdr: http.Header{"Set-Cookie": {"a=b"}}, reason: "set-cookie"},
		"no-store":      {hdr: http.Header{"Cache-Control": {"private, no-store"}}, reason: "no-store"},
		"vary":          {hdr: http.Header{"Vary": {"Accept-Encoding, Accept"}}, reason: "vary"},
		"authorization": {req: map[string]string{"Authorization": "Bearer x"}, reason: "credentials"},
		"cookie":        {req: map[string]string{"Cookie": "a=b"}, reason: "credentials"},
		"if-match":      {req: map[string]string{"If-Match": `"x"`}, reason: "precondition"},
	} {
		t.Run(name, func(t *testing.T) {
			o := newOrigin(t)
			o.hdr = tc.hdr
			_, lb, purl := newCache(t, onePolicy(o))
			c := client(purl, "", "")
			get(t, c, o.URL+"/x", tc.req)
			get(t, c, o.URL+"/x", tc.req)
			assert.Equal(t, o.hits.Load(), int32(2))
			assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/" + tc.reason, "bypass/" + tc.reason})
		})
	}
	// private and max-age are not read.
	o := newOrigin(t)
	o.hdr = http.Header{"Cache-Control": {"private, max-age=0"}, "Vary": {"Accept-Encoding"}}
	_, _, purl := newCache(t, onePolicy(o))
	c := client(purl, "", "")
	get(t, c, o.URL+"/x", nil)
	get(t, c, o.URL+"/x", nil)
	assert.Equal(t, o.hits.Load(), int32(1))
}

func TestServedFromAnObject(t *testing.T) {
	o := newOrigin(t)
	o.hdr = http.Header{"Etag": {`"e1"`}, "Content-Type": {"application/octet-stream"}}
	_, lb, purl := newCache(t, onePolicy(o))
	c := client(purl, "", "")
	get(t, c, o.URL+"/f", nil)

	code, body := get(t, c, o.URL+"/f", map[string]string{"Range": "bytes=0-1"})
	assert.Equal(t, code, http.StatusPartialContent)
	assert.Equal(t, body, "v1")
	code, _ = get(t, c, o.URL+"/f", map[string]string{"If-None-Match": `"e1"`})
	assert.Equal(t, code, http.StatusNotModified)
	resp, err := c.Head(o.URL + "/f")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, resp.StatusCode, 200)
	assert.Equal(t, o.hits.Load(), int32(1))
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss", "hit", "hit", "hit"})
}

func TestUncoveredPassesWithoutALine(t *testing.T) {
	o := newOrigin(t)
	cfg := Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: "elsewhere.test"}}, AllowPrivate: true}}}
	_, lb, purl := newCache(t, cfg)
	c := client(purl, "", "")
	code, _ := get(t, c, o.URL+"/x", nil)
	assert.Equal(t, code, 200)
	get(t, c, o.URL+"/x", nil)
	assert.Equal(t, o.hits.Load(), int32(2))
	assert.Equal(t, len(lb.lines(t)), 0)
}

func TestScopesAndTokens(t *testing.T) {
	o := newOrigin(t)
	cfg := Config{Secret: "s3cret", Policies: map[string]Policy{
		"a": {Entries: []RawEntry{{Match: o.host()}}, AllowPrivate: true},
		"b": {Entries: []RawEntry{{Match: "elsewhere.test"}}, AllowPrivate: true},
	}}
	_, lb, purl := newCache(t, cfg)

	code, _ := get(t, client(purl, "", ""), o.URL+"/x", nil)
	assert.Equal(t, code, http.StatusProxyAuthRequired)
	code, _ = get(t, client(purl, "a~p1", "wrong"), o.URL+"/x", nil)
	assert.Equal(t, code, http.StatusProxyAuthRequired)

	u, p := Token("s3cret", "a", "pair-1")
	get(t, client(purl, u, p), o.URL+"/x", nil)
	u, p = Token("s3cret", "b", "pair-2")
	get(t, client(purl, u, p), o.URL+"/x", nil) // not covered for b
	assert.Equal(t, o.hits.Load(), int32(2))
	ls := lb.lines(t)
	assert.Equal(t, len(ls), 1)
	assert.Equal(t, ls[0].Pair, "pair-1")
}

func TestGuardRefusesPrivate(t *testing.T) {
	o := newOrigin(t)
	cfg := Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: o.host()}}}}}
	_, lb, purl := newCache(t, cfg)
	code, _ := get(t, client(purl, "", ""), o.URL+"/x", nil)
	assert.Equal(t, code, http.StatusBadGateway)
	assert.EqualArrays(t, results(lb.lines(t)), []string{"failed/refused"})
}

func TestKey(t *testing.T) {
	o := newOrigin(t)
	cfg := Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{
		{Match: o.host(), Key: "if not req.path.startswith(\"/skip\"):\n    out.key(req.host + req.path)"},
	}, AllowPrivate: true}}}
	_, lb, purl := newCache(t, cfg)
	c := client(purl, "", "")
	_, a := get(t, c, o.URL+"/f?sig=1", nil)
	_, b := get(t, c, o.URL+"/f?sig=2", nil)
	assert.Equal(t, a, b)
	get(t, c, o.URL+"/skip", nil)
	get(t, c, o.URL+"/skip", nil)
	assert.Equal(t, o.hits.Load(), int32(3))
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss", "hit"})
}

func TestEntriesAtLoad(t *testing.T) {
	for raw, want := range map[string]string{
		"GET a.test/**": "a method",
	} {
		_, err := RawEntry{Match: raw}.Parse()
		assert.Error(t, err, want, raw)
	}
	_, err := RawEntry{Match: "a.test", Key: "nothere"}.Parse()
	assert.Error(t, err, "undefined")
	// the cache reads no https, so an entry has no path, and none of what an
	// egress entry hangs on one.
	_, err = RawEntry{Match: "a.test/**"}.Parse()
	assert.Error(t, err, "is a host")
	for _, field := range []string{"when: out.match(True)", "except: [/x]", "store: out.store(True)"} {
		var es []RawEntry
		err = yaml.Unmarshal([]byte("- match: a.test\n  "+field+"\n"), &es)
		assert.Error(t, err, "unknown field", field)
	}
}
func TestSplitHostPort(t *testing.T) {
	for in, want := range map[string]string{
		"a.test":       "a.test 443 true",
		"a.test:8443":  "a.test 8443 true",
		"[::1]:8443":   "::1 8443 true",
		"[::1]":        "::1 443 true",
		"a.test:bad":   " 0 false",
		"a.test:99999": " 0 false",
		"a.test:0":     " 0 false",
		"a.test:":      " 0 false",
		"::1":          " 0 false",
		"":             " 443 false",
	} {
		h, p, ok := splitHostPort(in)
		assert.Equal(t, fmt.Sprint(h, " ", p, " ", ok), want, in)
	}
}

func TestKeyErrors(t *testing.T) {
	for _, key := range []string{"out.key(1)", "out.key(\"a\")\nout.key(\"b\")", "out.key(\"\")", "fail(\"no\")"} {
		o := newOrigin(t)
		cfg := Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: o.host(), Key: key}}, AllowPrivate: true}}}
		_, lb, purl := newCache(t, cfg)
		get(t, client(purl, "", ""), o.URL+"/x", nil)
		assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/key-error"}, key)
	}
}

// a credential is any field of its name, an empty first one included.
func TestCredentialsAnyField(t *testing.T) {
	o := newOrigin(t)
	_, lb, purl := newCache(t, onePolicy(o))
	c := client(purl, "", "")
	req, _ := http.NewRequest("GET", o.URL+"/x", nil)
	req.Header["Cookie"] = []string{"", "session=1"}
	resp, err := c.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/credentials"})
}

// every Accept-Encoding field names the variant, and escapes in a path stay.
func TestKeyVariants(t *testing.T) {
	o := newOrigin(t)
	_, lb, purl := newCache(t, onePolicy(o))
	c := client(purl, "", "")
	req, _ := http.NewRequest("GET", o.URL+"/v", nil)
	req.Header["Accept-Encoding"] = []string{"gzip"}
	resp, _ := c.Do(req)
	resp.Body.Close()
	req, _ = http.NewRequest("GET", o.URL+"/v", nil)
	req.Header["Accept-Encoding"] = []string{"gzip", "br"}
	resp, _ = c.Do(req)
	resp.Body.Close()
	get(t, c, o.URL+"/a/b", nil)
	get(t, c, o.URL+"/a%2Fb", nil)
	assert.Equal(t, o.hits.Load(), int32(4))
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss", "miss", "miss", "miss"})
}

// a scope that may not reach private targets is never served what one that
// may fetched: a hit dials nothing for its guard to refuse.
func TestReachPartitionsTheStore(t *testing.T) {
	o := newOrigin(t)
	cfg := Config{Secret: "s", Policies: map[string]Policy{
		"open":   {Entries: []RawEntry{{Match: o.host()}}, AllowPrivate: true},
		"closed": {Entries: []RawEntry{{Match: o.host()}}},
	}}
	_, lb, purl := newCache(t, cfg)
	u, p := Token("s", "open", "a")
	get(t, client(purl, u, p), o.URL+"/x", nil)
	u, p = Token("s", "closed", "b")
	code, _ := get(t, client(purl, u, p), o.URL+"/x", nil)
	assert.Equal(t, code, http.StatusBadGateway)
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss", "failed/refused"})
}

// a tunnel's success has no framing, and the bytes after it are the origin's.
func TestTunnelAnswer(t *testing.T) {
	o := newOrigin(t)
	_, _, purl := newCache(t, onePolicy(o))
	conn, err := net.Dial("tcp", strings.TrimPrefix(purl, "http://"))
	require.NoError(t, err)
	defer conn.Close()
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", o.host(), o.host())
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	require.NoError(t, err)
	assert.ContainsString(t, status, " 200 ")
	blank, err := br.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, blank, "\r\n")
	fmt.Fprintf(conn, "GET /t HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", o.host())
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	b, _ := io.ReadAll(resp.Body)
	assert.Equal(t, string(b), "v1:/t")
}

func TestLogRedactsAPassword(t *testing.T) {
	o := newOrigin(t)
	_, lb, purl := newCache(t, onePolicy(o))
	u := strings.Replace(o.URL, "http://", "http://user:hunter2@", 1)
	get(t, client(purl, "", ""), u+"/x", nil)
	ls := lb.lines(t)
	require.Equal(t, len(ls), 1)
	assert.That(t, !strings.Contains(ls[0].URL, "hunter2"), "%s", ls[0].URL)
}

// a body its origin cuts short reaches the client as an error, not as a
// shorter whole: passed through, and fetched to be stored.
func TestCutBodyIsAnError(t *testing.T) {
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "a=b") // not storable on /pass
		if r.URL.Path == "/store" {
			w.Header().Del("Set-Cookie")
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		io.WriteString(w, "part")
		w.(http.Flusher).Flush()
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	}))
	defer cut.Close()
	host := strings.TrimPrefix(cut.URL, "http://")
	cfg := Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: host}}, AllowPrivate: true}}}
	_, lb, purl := newCache(t, cfg)
	c := client(purl, "", "")
	for _, p := range []string{"/pass", "/store"} {
		resp, err := c.Get(cut.URL + p)
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		assert.That(t, err != nil, "%s: a cut body read as whole", p)
	}
	for _, l := range lb.lines(t) {
		assert.Equal(t, l.Result, "bypass", l.URL)
	}
}

// trailers reach the client of a passed-through answer, and an answer that
// declares them is not kept.
func TestTrailers(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "Digest")
		io.WriteString(w, "body")
		w.Header().Set("Digest", "sha=1")
	}))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	cfg := Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: host}}, AllowPrivate: true}}}
	_, lb, purl := newCache(t, cfg)
	resp, err := client(purl, "", "").Get(o.URL + "/x")
	require.NoError(t, err)
	io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, resp.Trailer.Get("Digest"), "sha=1")
	assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/trailer"})
}

// an origin silent for longer than fetchIdle ends its fetch, and the key is
// free for the next request.
func TestFetchIdle(t *testing.T) {
	old := fetchIdle
	fetchIdle = 200 * time.Millisecond
	defer func() { fetchIdle = old }()
	var n atomic.Int32
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Second) // silent mid-body
			return
		}
		io.WriteString(w, "ok")
	}))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	cfg := Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: host}}, AllowPrivate: true}}}
	_, _, purl := newCache(t, cfg)
	c := client(purl, "", "")
	if resp, err := c.Get(o.URL + "/x"); err == nil {
		io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	_, body := get(t, c, o.URL+"/x", nil)
	assert.Equal(t, body, "ok")
}

// a client that asks for its own connection to be closed says nothing of the
// cache's to the origin: that one is kept and used again.
func TestClientCloseKeepsTheOriginConnection(t *testing.T) {
	var conns atomic.Int32
	o := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.URL.Path)
	}))
	o.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	o.Start()
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	_, _, proxyURL := newCache(t, Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: host}}, AllowPrivate: true}}})
	c := client(proxyURL, "", "")
	for i := range 5 {
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/%d", o.URL, i), nil)
		req.Close = true
		resp, err := c.Do(req)
		require.NoError(t, err)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assert.Equal(t, string(b), fmt.Sprintf("/%d", i))
	}
	assert.Equal(t, conns.Load(), int32(1))
}

// an origin that never answers is a failed fetch that says so, not a dial.
func TestSilentOriginSaysSo(t *testing.T) {
	old := fetchIdle
	fetchIdle = 200 * time.Millisecond
	defer func() { fetchIdle = old }()
	unblock := make(chan struct{})
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-unblock }))
	defer o.Close()
	defer close(unblock)
	host := strings.TrimPrefix(o.URL, "http://")
	_, lb, purl := newCache(t, Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: host}}, AllowPrivate: true}}})
	code, _ := get(t, client(purl, "", ""), o.URL+"/x", nil)
	assert.Equal(t, code, http.StatusBadGateway)
	ls := lb.lines(t)
	require.That(t, len(ls) == 1, "lines %v", ls)
	assert.Equal(t, ls[0].Result, "failed")
	assert.That(t, strings.Contains(ls[0].Error, "no answer from the origin"), "%q", ls[0].Error)
}

// a browser's cross-origin request passes by: its answer is for that origin.
func TestOriginBypasses(t *testing.T) {
	o := newOrigin(t)
	_, lb, purl := newCache(t, onePolicy(o))
	c := client(purl, "", "")
	for range 2 {
		get(t, c, o.URL+"/f", map[string]string{"Origin": "https://a.test"})
	}
	assert.Equal(t, o.hits.Load(), int32(2))
	assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/origin", "bypass/origin"})
}

// a CONNECT whose target is no host and port is refused, not dialled.
func TestTunnelBadTarget(t *testing.T) {
	o := newOrigin(t)
	_, _, purl := newCache(t, onePolicy(o))
	for _, target := range []string{o.host() + ":bad", "::1"} {
		conn, err := net.Dial("tcp", strings.TrimPrefix(purl, "http://"))
		require.NoError(t, err)
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
		status, _ := bufio.NewReader(conn).ReadString('\n')
		conn.Close()
		assert.ContainsString(t, status, " 400 ", target)
	}
	assert.Equal(t, o.hits.Load(), int32(0))
}
