package cache

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lczyk/assert"
	"github.com/lczyk/assert/require"
)

// shared starts a cache on dir under mark, as one run of --cache-dir.
func shared(t *testing.T, dir, mark, host string) (*logBuf, *http.Client) {
	t.Helper()
	var lb logBuf
	cfg := Config{Mark: mark, Shared: true, Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: host}}, AllowPrivate: true}}}
	s, err := New(cfg, dir, nil, &lb)
	require.NoError(t, err)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &lb, client(srv.URL, "", "")
}

// an origin whose answer, etag and status the test sets.
type etagOrigin struct {
	mu     sync.Mutex
	body   string
	etag   string
	status int
	conds  []string // the If-None-Match of each request
	n      atomic.Int32
}

func (o *etagOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.n.Add(1)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.conds = append(o.conds, r.Header.Get("If-None-Match"))
	if o.status != 0 {
		w.WriteHeader(o.status)
		return
	}
	if o.etag == "" {
		io.WriteString(w, o.body)
		return
	}
	w.Header().Set("Etag", o.etag)
	if r.Header.Get("If-None-Match") == o.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	io.WriteString(w, o.body)
}

func TestAcrossRuns(t *testing.T) {
	o := &etagOrigin{body: "v1", etag: `"1"`}
	srv := httptest.NewServer(o)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	dir := t.TempDir()
	u := srv.URL + "/f"

	lb, c := shared(t, dir, "run1", host)
	_, b := get(t, c, u, nil)
	assert.Equal(t, b, "v1")
	_, b = get(t, c, u, nil)
	assert.Equal(t, b, "v1")
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss", "hit"})

	// the next run checks once, and then serves it as its own.
	lb, c = shared(t, dir, "run2", host)
	_, b = get(t, c, u, nil)
	assert.Equal(t, b, "v1")
	_, b = get(t, c, u, nil)
	assert.Equal(t, b, "v1")
	assert.EqualArrays(t, results(lb.lines(t)), []string{"checked", "hit"})
	assert.EqualArrays(t, o.conds, []string{"", `"1"`})

	// the origin moved on: the check gets a 200 and replaces the object.
	o.mu.Lock()
	o.body, o.etag = "v2", `"2"`
	o.mu.Unlock()
	lb, c = shared(t, dir, "run3", host)
	_, b = get(t, c, u, nil)
	assert.Equal(t, b, "v2")
	_, b = get(t, c, u, nil)
	assert.Equal(t, b, "v2")
	assert.EqualArrays(t, results(lb.lines(t)), []string{"replaced", "hit"})

	// withdrawn: a 404 to the check is passed back and takes the object away.
	o.mu.Lock()
	o.status = http.StatusNotFound
	o.mu.Unlock()
	lb, c = shared(t, dir, "run4", host)
	code, _ := get(t, c, u, nil)
	assert.Equal(t, code, http.StatusNotFound)
	assert.EqualArrays(t, results(lb.lines(t)), []string{"bypass/status"})
	n := 0
	filepath.WalkDir(filepath.Join(dir, "o"), func(_ string, d os.DirEntry, _ error) error {
		if d != nil && d.Type().IsRegular() {
			n++
		}
		return nil
	})
	assert.Equal(t, n, 0)
}

// an origin out of reach for the check: the request fails, nothing stale
// is served.
func TestCheckUnreachableServesNothingStale(t *testing.T) {
	o := &etagOrigin{body: "v1", etag: `"1"`}
	srv := httptest.NewServer(o)
	host := strings.TrimPrefix(srv.URL, "http://")
	u := srv.URL + "/f"
	dir := t.TempDir()
	_, c := shared(t, dir, "run1", host)
	get(t, c, u, nil)
	srv.Close()
	lb, c := shared(t, dir, "run2", host)
	code, _ := get(t, c, u, nil)
	assert.Equal(t, code, http.StatusBadGateway)
	ls := lb.lines(t)
	assert.EqualArrays(t, results(ls), []string{"failed/dial"})
	assert.That(t, strings.Contains(ls[0].Error, "connect"), "the line says what failed: %q", ls[0].Error)
}

// root's directory is as good as the cache's own: no other user makes one,
// and Docker Desktop's bind mounts report it for the user's.
func TestStoreDirOwner(t *testing.T) {
	assert.That(t, ownerOK(501, 501))
	assert.That(t, ownerOK(0, 501))
	assert.That(t, !ownerOK(502, 501))
}

// two caches on one directory in one invocation: one fetch between them.
func TestTwoCachesOneFetch(t *testing.T) {
	unblock := make(chan struct{})
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		<-unblock
		io.WriteString(w, "body")
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	dir := t.TempDir()
	la, ca := shared(t, dir, "run1", host)
	lb, cb := shared(t, dir, "run1", host)
	var wg sync.WaitGroup
	for _, c := range []*http.Client{ca, cb} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, b := get(t, c, srv.URL+"/x", nil)
			assert.Equal(t, b, "body")
		}()
	}
	time.Sleep(300 * time.Millisecond)
	close(unblock)
	wg.Wait()
	assert.Equal(t, n.Load(), int32(1))
	got := append(results(la.lines(t)), results(lb.lines(t))...)
	assert.Equal(t, fmt.Sprint(len(got)), "2")
	assert.That(t, strings.Contains(strings.Join(got, " "), "miss") && strings.Contains(strings.Join(got, " "), "shared"), "got %v", got)
}

func TestProbe(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "tmp"), 0o700))
	s := &Store{Dir: dir}
	// nobody holds it yet: the second cache's probe is not refused.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tmp", "probe"), nil, 0o600))
	assert.ErrorIs(t, s.Probe("probe"), ErrProbeTaken)
	f, err := s.HoldProbe("probe")
	require.NoError(t, err)
	defer f.Close()
	assert.NoError(t, s.Probe("probe"))
}

// a shared store's tmp/ is not the cache's to clean: another cache's fetch
// in progress is there.
func TestSharedKeepsTmp(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "tmp"), 0o700))
	other := filepath.Join(dir, "tmp", "fetch-other")
	require.NoError(t, os.WriteFile(other, []byte("x"), 0o600))
	shared(t, dir, "run1", "a.test")
	_, err := os.Stat(other)
	assert.NoError(t, err)
}

func TestStoreRefusesALinkedSubdir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(dir, "tmp")))
	assert.Error(t, (&Store{Dir: dir}).Open(false), "link or no directory")
	assert.Error(t, Clean(dir), "link or no directory")
}

func TestValidatorsPreferTheEtag(t *testing.T) {
	h := http.Header{"Etag": {`"1"`}, "Last-Modified": {"Mon, 01 Jan 2024 00:00:00 GMT"}}
	c := validators(h)
	assert.Equal(t, c.Get("If-None-Match"), `"1"`)
	assert.Equal(t, c.Get("If-Modified-Since"), "")
	c = validators(http.Header{"Last-Modified": {"Mon, 01 Jan 2024 00:00:00 GMT"}})
	assert.Equal(t, c.Get("If-Modified-Since"), "Mon, 01 Jan 2024 00:00:00 GMT")
}

// a check that fails leaves the earlier run's object in place: a request that
// waited on it asks for itself, and is never served the stale one.
func TestWaiterGetsNothingStale(t *testing.T) {
	o := &etagOrigin{body: "v1", etag: `"1"`}
	srv := httptest.NewServer(o)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	u := srv.URL + "/f"
	dir := t.TempDir()
	_, c := shared(t, dir, "run1", host)
	get(t, c, u, nil)

	// the check is slow and then fails; a second request waits on it.
	o.mu.Lock()
	o.status = http.StatusInternalServerError
	o.mu.Unlock()
	lb, c := shared(t, dir, "run2", host)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); codes[i], _ = get(t, c, u, nil) }()
	}
	wg.Wait()
	assert.EqualArrays(t, codes, []int{500, 500})
	for _, r := range results(lb.lines(t)) {
		assert.That(t, !strings.HasPrefix(r, "shared") && !strings.HasPrefix(r, "hit"), "served stale: %v", r)
	}
}

func TestCommitRefusesALinkedShard(t *testing.T) {
	dir := t.TempDir()
	s := &Store{Dir: dir}
	require.NoError(t, s.Open(true))
	shard := filepath.Dir(s.path("k"))
	require.NoError(t, os.Symlink(t.TempDir(), shard))
	w, err := s.Create("k")
	require.NoError(t, err)
	io.WriteString(w, "x")
	_, err = w.Commit(Head{Mark: "m"})
	assert.Error(t, err, "link or no directory")
	_, err = s.Get("k")
	assert.ErrorIs(t, err, ErrMiss)
}

func TestStoreRefusesAnOpenSubdir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "tmp"), 0o700))
	require.NoError(t, os.Chmod(filepath.Join(dir, "tmp"), 0o777))
	assert.Error(t, (&Store{Dir: dir}).Open(false), "writable by others")
}

func TestRefetchWithdrawnRemoves(t *testing.T) {
	o := &etagOrigin{body: "v1"} // no validator: the next run fetches plain
	srv := httptest.NewServer(o)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	dir := t.TempDir()
	u := srv.URL + "/f"

	lb, c := shared(t, dir, "run1", host)
	get(t, c, u, nil)
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss"})

	o.mu.Lock()
	o.status = http.StatusGone
	o.mu.Unlock()
	lb, c = shared(t, dir, "run2", host)
	code, _ := get(t, c, u, nil)
	assert.Equal(t, code, http.StatusGone)
	n := 0
	filepath.WalkDir(filepath.Join(dir, "o"), func(_ string, d os.DirEntry, _ error) error {
		if d != nil && d.Type().IsRegular() {
			n++
		}
		return nil
	})
	assert.Equal(t, n, 0)
}

// a cache of a killed pats may outlive it: the next invocation's lead is
// refused until it is gone, and only then cleans tmp/.
func TestLeadRefusedWhileAnEarlierCacheServes(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Mark: "run1", Shared: true, Lead: true, Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: "a.test"}}}}}
	old, err := New(cfg, dir, nil, nil)
	require.NoError(t, err)
	// the same invocation's other caches share the hold.
	cfg.Lead = false
	other, err := New(cfg, dir, nil, nil)
	require.NoError(t, err)
	defer other.closeProbe()
	left := filepath.Join(dir, "tmp", "hold-x")
	require.NoError(t, os.WriteFile(left, nil, 0o600))

	cfg.Mark, cfg.Lead = "run2", true
	_, err = New(cfg, dir, nil, nil)
	assert.ErrorIs(t, err, ErrStillServing)
	_, err = os.Stat(left)
	assert.NoError(t, err) // a live cache's file stays

	old.closeProbe()
	other.closeProbe()
	s, err := New(cfg, dir, nil, nil)
	require.NoError(t, err)
	defer s.closeProbe()
	_, err = os.Stat(left)
	assert.ErrorIs(t, err, os.ErrNotExist)
}
