package cache

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lczyk/assert"
	"github.com/lczyk/assert/require"
	"gopkg.in/yaml.v3"
)

// an origin behind a cdn that sets its own cookie on every answer.
func cookieOrigin() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "__cf_bm=x; path=/")
		if strings.HasPrefix(r.URL.Path, "/gone") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		io.WriteString(w, r.URL.Path)
	}))
}

func getResp(t *testing.T, c *http.Client, u string) (*http.Response, string) {
	t.Helper()
	resp, err := c.Get(u)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestStoreKeepsPastACookie(t *testing.T) {
	o := cookieOrigin()
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	lb, c := whenCache(t, host, []RawEntry{{Match: host + "/**", Store: `out.store(True)`}})

	// the cookie is the first asker's, and nobody's after.
	resp, b := getResp(t, c, o.URL+"/a.tgz")
	assert.Equal(t, b, "/a.tgz")
	assert.Equal(t, resp.Header.Get("Set-Cookie"), "__cf_bm=x; path=/")
	resp, b = getResp(t, c, o.URL+"/a.tgz")
	assert.Equal(t, b, "/a.tgz")
	assert.Equal(t, resp.Header.Get("Set-Cookie"), "")
	// only a whole 200 is kept, whatever the store says.
	getResp(t, c, o.URL+"/gone")
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss", "hit", "bypass/status"})
}

func TestStoreUnsaidIsTheFixedRules(t *testing.T) {
	o := cookieOrigin()
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	lb, c := whenCache(t, host, []RawEntry{{Match: host + "/**", Store: `
if req.path.endswith(".tgz"):
    out.store("set-cookie" in resp.headers and resp.status == 200)
`}})
	for _, p := range []string{"/a.tgz", "/a.tgz", "/a.json", "/a.json"} {
		getResp(t, c, o.URL+p)
	}
	// a listed host's cookie keeps nothing out: no call is the rules, which keep it.
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss", "hit", "miss", "hit"})
}

func TestStoreRefusesWhatTheRulesKeep(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") }))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	lb, c := whenCache(t, host, []RawEntry{{Match: host + "/**", Store: `out.store(not req.path.endswith(".sig"))`}})
	for _, p := range []string{"/a.sig", "/a.sig", "/a", "/a"} {
		getResp(t, c, o.URL+p)
	}
	assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/store", "bypass/store", "miss", "hit"})
}

func TestStoreFailureKeepsNothing(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") }))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	for _, store := range []string{`out.store("yes")`, `out.store(True)` + "\n" + `out.store(True)`, `fail("no")`} {
		lb, c := whenCache(t, host, []RawEntry{{Match: host + "/**", Store: store}})
		_, b := getResp(t, c, o.URL+"/f")
		assert.Equal(t, b, "x")
		assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/store-error"}, store)
	}
}

// an answer that varies on Accept is kept once its entry names the header
// in the key and says so: one object for each Accept.
func TestStoreKeepsPastAVaryTheKeyNames(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Accept, Accept-Encoding")
		io.WriteString(w, r.Header.Get("Accept"))
	}))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	e := RawEntry{Match: host + "/**",
		Key:   `out.key(req.host + req.path + " " + req.headers.get("accept", ("",))[0])`,
		Store: `out.store(True)`}
	lb, c := whenCache(t, host, []RawEntry{e})
	for _, a := range []string{"a/json", "a/html", "a/json", "a/html"} {
		_, b := get(t, c, o.URL+"/simple/x/", map[string]string{"Accept": a})
		assert.Equal(t, b, a)
	}
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss", "miss", "hit", "hit"})

	// without the store, the fixed rule stands.
	e.Store = ""
	lb, c = whenCache(t, host, []RawEntry{e})
	get(t, c, o.URL+"/simple/x/", map[string]string{"Accept": "a/json"})
	assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/vary"})
}

// across runs: a 304 that carries the cdn's cookie still vouches for an
// object its entry's store keeps.
func TestStoreCheckedAcrossRuns(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "__cf_bm=x; path=/")
		w.Header().Set("Etag", `"1"`)
		if r.Header.Get("If-None-Match") == `"1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		io.WriteString(w, "v1")
	}))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	dir := t.TempDir()
	run := func(mark, store string) *logBuf {
		var lb logBuf
		cfg := Config{Mark: mark, Shared: true, Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: host, Store: store}}, AllowPrivate: true}}}
		s, err := New(cfg, dir, nil, &lb)
		require.NoError(t, err)
		t.Cleanup(s.closeProbe)
		srv := httptest.NewServer(s)
		t.Cleanup(srv.Close)
		c := client(srv.URL, "", "")
		for range 2 {
			_, b := getResp(t, c, o.URL+"/f")
			assert.Equal(t, b, "v1")
		}
		return &lb
	}
	assert.EqualArrays(t, results(run("run1", `out.store(True)`).lines(t)), []string{"miss", "hit"})
	assert.EqualArrays(t, results(run("run2", `out.store(True)`).lines(t)), []string{"checked", "hit"})
	// the store taken away: the object goes at its check, and nothing is kept.
	assert.EqualArrays(t, results(run("run3", `out.store(None)`).lines(t)), []string{"bypass/store-error", "bypass/store-error"})
}

func TestStoreInAnEntry(t *testing.T) {
	var es []RawEntry
	require.NoError(t, yaml.Unmarshal([]byte("- match: 'a.test/**'\n  store: out.store(True)\n"), &es))
	assert.Equal(t, es[0].Store, "out.store(True)")
	_, err := ParseList(es)
	assert.NoError(t, err)
	_, err = ParseList([]RawEntry{{Match: "a.test", Store: `out.store(`}})
	assert.Error(t, err, "store:")
	// a store alone makes a mapping, and round-trips as one.
	out, err := yaml.Marshal(es)
	require.NoError(t, err)
	assert.That(t, strings.Contains(string(out), "store: out.store(True)"), "%s", out)
}

// a request that waits on a kept fetch is answered from the object, which
// holds no cookie: the cookie is the fetch's first asker's alone.
func TestStoreWaiterGetsNoCookie(t *testing.T) {
	started := make(chan struct{})
	var hits atomic.Int32
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
		}
		w.Header().Set("Set-Cookie", "__cf_bm=x; path=/")
		io.WriteString(w, "first,")
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, "second")
	}))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	lb, c := whenCache(t, host, []RawEntry{{Match: host + "/**", Store: `out.store(True)`}})
	type got struct{ cookie, body string }
	ask := func(ch chan got) {
		resp, b := getResp(t, c, o.URL+"/a.tgz")
		ch <- got{resp.Header.Get("Set-Cookie"), b}
	}
	first, second := make(chan got, 1), make(chan got, 1)
	go ask(first)
	<-started
	go ask(second)
	f, s := <-first, <-second
	assert.Equal(t, f, got{"__cf_bm=x; path=/", "first,second"})
	assert.Equal(t, s, got{"", "first,second"})
	assert.Equal(t, hits.Load(), int32(1))
	rs := results(lb.lines(t))
	sort.Strings(rs)
	assert.EqualArrays(t, rs, []string{"miss", "shared"})
}

// the store spends from the request's budget, what its whens left: with
// enough entries asked before it, a store that fits a call of its own fails.
func TestStoreBudgetIsTheRequests(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") }))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	spin := "n = 0\nfor i in range(6000):\n    n += 1\n"
	not := RawEntry{Match: host + "/**", When: spin + "out.match(False)"}
	last := RawEntry{Match: host + "/**", Store: spin + "out.store(True)"}
	// more whens each time: kept, then the store out of budget, then a when.
	var seen []string
	for k := 0; k <= 60; k += 2 {
		var es []RawEntry
		for range k {
			es = append(es, not)
		}
		lb, c := whenCache(t, host, append(es, last))
		getResp(t, c, o.URL+"/f")
		r := results(lb.lines(t))[0]
		if len(seen) == 0 || seen[len(seen)-1] != r {
			seen = append(seen, r)
		}
		if r == "bypass/when-error" {
			break
		}
	}
	assert.EqualArrays(t, seen, []string{"miss", "bypass/store-error", "bypass/when-error"})
}
