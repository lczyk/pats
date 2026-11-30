package cache

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lczyk/assert"
	"github.com/lczyk/assert/require"
)

func whenCache(t *testing.T, host string, entries []RawEntry) (*logBuf, *http.Client) {
	t.Helper()
	ca, key, _ := testCA(t)
	cfg := Config{CACert: ca, CAKey: key, Policies: map[string]Policy{"p": {Entries: entries, AllowPrivate: true}}}
	_, lb, purl := newCache(t, cfg)
	return lb, client(purl, "", "")
}

func TestWhenOnACacheEntry(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.URL.Path) }))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	lb, c := whenCache(t, host, []RawEntry{
		// only the debs; everything else on the host is not this entry's.
		{Match: host + "/**", When: `out.match(req.path.endswith(".deb"))`},
	})
	for _, p := range []string{"/a.deb", "/a.deb", "/index.html"} {
		_, b := get(t, c, o.URL+p, nil)
		assert.Equal(t, b, p)
	}
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss", "hit"})
}

func TestWhenFalsePassesToTheNextEntry(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") }))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	lb, c := whenCache(t, host, []RawEntry{
		{Match: host + "/**", When: `out.match(False)`, Key: `out.key("never")`},
		{Match: host + "/**"},
	})
	get(t, c, o.URL+"/f", nil)
	ls := lb.lines(t)
	require.That(t, len(ls) == 1, "lines %v", ls)
	assert.That(t, strings.HasPrefix(ls[0].Key, "url:"), "key %q: the second entry's", ls[0].Key)
}

func TestWhenFailureEndsTheWalk(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") }))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	for _, when := range []string{`x = 1`, `out.match("yes")`, `out.match(True)` + "\n" + `out.match(True)`, `fail("no")`} {
		lb, c := whenCache(t, host, []RawEntry{
			{Match: host + "/**", When: when},
			{Match: host + "/**"}, // never reached: a failure is no "not this one"
		})
		_, b := get(t, c, o.URL+"/f", nil)
		assert.Equal(t, b, "x")
		assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/when-error"}, when)
	}
}

// the step budget is the request's, across every entry asked about it.
func TestWhenBudgetIsTheRequests(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") }))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	spin := "n = 0\nfor i in range(30000):\n    n += 1\nout.match(False)"
	var es []RawEntry
	for range 40 {
		es = append(es, RawEntry{Match: host + "/**", When: spin})
	}
	lb, c := whenCache(t, host, es)
	get(t, c, o.URL+"/f", nil)
	assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/when-error"})
}
