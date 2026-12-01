package cache

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lczyk/assert"
	"github.com/lczyk/assert/require"
	"gopkg.in/yaml.v3"
)

// fileOrigin serves files by path, counting the requests for each.
type fileOrigin struct {
	*httptest.Server
	mu    sync.Mutex
	files map[string][]byte
	hits  map[string]int
	total atomic.Int32
}

func newFileOrigin(t *testing.T, files map[string][]byte) *fileOrigin {
	o := &fileOrigin{files: files, hits: map[string]int{}}
	o.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.total.Add(1)
		o.mu.Lock()
		o.hits[r.URL.Path]++
		b, ok := o.files[r.URL.Path]
		o.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Set-Cookie", "__cf_bm=x; path=/")
		w.Header().Set("Etag", fmt.Sprintf(`"%x"`, sha256.Sum256(b)))
		if r.Header.Get("If-None-Match") == w.Header().Get("Etag") {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(o.Close)
	return o
}

func (o *fileOrigin) set(path string, b []byte) {
	o.mu.Lock()
	o.files[path] = b
	o.mu.Unlock()
}

func (o *fileOrigin) host() string { return strings.TrimPrefix(o.URL, "http://") }

func sum256(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// debSpec is a deb-like kind for an origin on a test host: the builtin's
// scripts, its hosts the origin.
func debSpec(hosts ...string) KindSpec {
	return KindSpec{Name: "deb", Hosts: hosts,
		Request: `
parts = req.path.split("/")
root = parts[1] if len(parts) > 1 else ""
i = req.path.find("/pool/")
if req.query:
    pass
elif i >= 0:
    out.object(root + " " + req.path[i + 1:], fixed = True)
elif req.path.endswith("/Packages.gz"):
    out.object(req.host + req.path, index = True)
`,
		Index: `
if line == "":
    state.clear()
elif line.startswith("Filename: "):
    state["file"] = line[len("Filename: "):]
elif line.startswith("SHA256: "):
    state["sha"] = line[len("SHA256: "):]
if "file" in state and "sha" in state:
    out.digest(index.root + " " + state["file"], "sha256:" + state["sha"])
    state.clear()
`}
}

func gz(t *testing.T, s string) []byte {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	z.Write([]byte(s))
	require.NoError(t, z.Close())
	return b.Bytes()
}

// kindRun is one run of a cache on dir with these entries.
type kindRun struct {
	t   *testing.T
	lb  *logBuf
	c   *http.Client
	srv *Server
}

func newKindRun(t *testing.T, dir, mark string, refresh bool, entries ...RawEntry) *kindRun {
	t.Helper()
	var lb logBuf
	cfg := Config{Mark: mark, Shared: true, Refresh: refresh,
		Policies: map[string]Policy{"p": {Entries: entries, AllowPrivate: true}}}
	s, err := New(cfg, dir, nil, &lb)
	require.NoError(t, err)
	t.Cleanup(s.closeProbe)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &kindRun{t: t, lb: &lb, c: client(srv.URL, "", ""), srv: s}
}

func (k *kindRun) get(u string) (int, string) {
	k.t.Helper()
	return get(k.t, k.c, u, nil)
}

// results waits for an index's line, which is written once it is read.
func (k *kindRun) results(want int) []string {
	k.t.Helper()
	for range 100 {
		if len(k.lb.lines(k.t)) >= want {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return results(k.lb.lines(k.t))
}

func kindEntry(spec KindSpec) RawEntry { return RawEntry{Kind: spec.Name, Spec: &spec} }

// a deb its index named is served across runs with no request; one it did
// not name, or whose bytes differ, is not.
func TestKindFixedAcrossRuns(t *testing.T) {
	deb := []byte("a deb")
	other := []byte("an unlisted deb")
	o := newFileOrigin(t, map[string][]byte{
		"/ubuntu/pool/main/h/hello.deb": deb,
		"/ubuntu/pool/main/o/other.deb": other,
		"/ubuntu/dists/x/main/binary-amd64/Packages.gz": gz(t,
			"Package: hello\nFilename: pool/main/h/hello.deb\nSHA256: "+sum256(deb)+"\n\n"),
	})
	dir := t.TempDir()
	e := kindEntry(debSpec(o.host()))

	r1 := newKindRun(t, dir, "run1", false, e)
	r1.get(o.URL + "/ubuntu/dists/x/main/binary-amd64/Packages.gz")
	_, b := r1.get(o.URL + "/ubuntu/pool/main/h/hello.deb")
	assert.Equal(t, b, "a deb")
	r1.get(o.URL + "/ubuntu/pool/main/o/other.deb")
	assert.EqualArrays(t, r1.results(4), []string{"miss", "index", "miss", "miss"})
	ls := r1.lb.lines(t)
	assert.Equal(t, ls[1].Learned, 1)
	require.That(t, ls[2].Verified != nil && *ls[2].Verified, "the listed deb is verified")
	require.That(t, ls[3].Verified != nil && !*ls[3].Verified, "the unlisted deb is not")

	before := o.total.Load()
	r2 := newKindRun(t, dir, "run2", false, e)
	_, b = r2.get(o.URL + "/ubuntu/pool/main/h/hello.deb")
	assert.Equal(t, b, "a deb")
	r2.get(o.URL + "/ubuntu/pool/main/h/hello.deb")
	r2.get(o.URL + "/ubuntu/pool/main/o/other.deb")
	assert.EqualArrays(t, r2.results(3), []string{"kept", "hit", "checked"})
	assert.Equal(t, o.total.Load()-before, int32(1)) // the unverified one's check

	// --cache-refresh checks it too.
	r3 := newKindRun(t, dir, "run3", true, e)
	r3.get(o.URL + "/ubuntu/pool/main/h/hello.deb")
	assert.EqualArrays(t, r3.results(1), []string{"checked"})
}

// bytes that do not hash to the digest learned for their name are not put in
// place, and the request is cut short.
func TestKindDigestMismatch(t *testing.T) {
	o := newFileOrigin(t, map[string][]byte{
		"/ubuntu/pool/main/h/hello.deb": []byte("tampered"),
		"/ubuntu/dists/x/main/binary-amd64/Packages.gz": gz(t,
			"Filename: pool/main/h/hello.deb\nSHA256: "+sum256([]byte("a deb"))+"\n"),
	})
	r := newKindRun(t, t.TempDir(), "run1", false, kindEntry(debSpec(o.host())))
	r.get(o.URL + "/ubuntu/dists/x/main/binary-amd64/Packages.gz")
	r.results(2)
	resp, err := r.c.Get(o.URL + "/ubuntu/pool/main/h/hello.deb")
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	assert.That(t, err != nil, "a body that fails its digest reads as cut short")
	ls := r.lb.lines(t)
	assert.Equal(t, results(ls)[len(ls)-1], "bypass/digest")
}

// a digest in the request's own path verifies it with no index.
func TestKindRequestDigest(t *testing.T) {
	b := []byte("by hash")
	h := sum256(b)
	o := newFileOrigin(t, map[string][]byte{"/by-hash/" + h: b, "/by-hash/" + strings.Repeat("0", 64): b})
	spec := KindSpec{Name: "bh", Hosts: []string{o.host()}, Request: `
h = req.path.rsplit("/", 1)[1]
out.object("by-hash " + h, fixed = True, digest = "sha256:" + h)
`}
	dir := t.TempDir()
	r := newKindRun(t, dir, "run1", false, kindEntry(spec))
	_, got := r.get(o.URL + "/by-hash/" + h)
	assert.Equal(t, got, "by hash")
	resp, err := r.c.Get(o.URL + "/by-hash/" + strings.Repeat("0", 64))
	if err == nil {
		io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	// a client may make the GET again once it is cut before any byte: each
	// is refused.
	rs := r.results(2)
	assert.Equal(t, rs[0], "miss")
	for _, x := range rs[1:] {
		assert.Equal(t, x, "bypass/digest")
	}
	r2 := newKindRun(t, dir, "run2", false, kindEntry(spec))
	r2.get(o.URL + "/by-hash/" + h)
	assert.EqualArrays(t, r2.results(1), []string{"kept"})
}

// a kind's hosts share an object under one name; two kinds never do.
func TestKindNames(t *testing.T) {
	deb := []byte("one deb")
	files := map[string][]byte{"/ubuntu/pool/a.deb": deb}
	a, b := newFileOrigin(t, files), newFileOrigin(t, map[string][]byte{"/ubuntu/pool/a.deb": deb})
	r := newKindRun(t, t.TempDir(), "run1", false, kindEntry(debSpec(a.host(), b.host())))
	r.get(a.URL + "/ubuntu/pool/a.deb")
	r.get(b.URL + "/ubuntu/pool/a.deb")
	assert.EqualArrays(t, r.results(2), []string{"miss", "hit"})
	assert.Equal(t, b.total.Load(), int32(0))

	// another kind with the same script: its own object.
	other := debSpec(a.host())
	other.Name = "deb2"
	r2 := newKindRun(t, t.TempDir(), "run1", false, kindEntry(debSpec(b.host())), kindEntry(other))
	r2.get(b.URL + "/ubuntu/pool/a.deb")
	r2.get(a.URL + "/ubuntu/pool/a.deb")
	assert.EqualArrays(t, r2.results(2), []string{"miss", "miss"})
}

// a learned digest that disagrees with one learned before is a conflict: the
// name is not served unchecked again.
func TestKindDigestConflict(t *testing.T) {
	deb := []byte("a deb")
	o := newFileOrigin(t, map[string][]byte{
		"/ubuntu/pool/h.deb":                       deb,
		"/ubuntu/dists/a/binary-amd64/Packages.gz": gz(t, "Filename: pool/h.deb\nSHA256: "+sum256(deb)+"\n"),
		"/ubuntu/dists/b/binary-amd64/Packages.gz": gz(t, "Filename: pool/h.deb\nSHA256: "+sum256([]byte("else"))+"\n"),
	})
	dir := t.TempDir()
	e := kindEntry(debSpec(o.host()))
	r := newKindRun(t, dir, "run1", false, e)
	r.get(o.URL + "/ubuntu/dists/a/binary-amd64/Packages.gz")
	r.results(2)
	r.get(o.URL + "/ubuntu/pool/h.deb")
	r.get(o.URL + "/ubuntu/dists/b/binary-amd64/Packages.gz")
	ls := r.lb.lines(t)
	for range 100 {
		if ls = r.lb.lines(t); len(ls) >= 5 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	assert.That(t, strings.HasPrefix(ls[len(ls)-1].Reason, "digest-conflict"), "%v", results(ls))
	// the object goes with its name's trust: no 304 brings it back.
	r2 := newKindRun(t, dir, "run2", false, e)
	r2.get(o.URL + "/ubuntu/pool/h.deb")
	assert.EqualArrays(t, r2.results(1), []string{"miss"})
}

// one index naming a file twice with two digests teaches a conflict.
func TestKindIndexTwoDigests(t *testing.T) {
	k, err := debSpec("a.test").Compile()
	require.NoError(t, err)
	body := "Filename: pool/x.deb\nSHA256: " + strings.Repeat("a", 64) + "\n\nFilename: pool/x.deb\nSHA256: " + strings.Repeat("b", 64) + "\n"
	got, _, err := k.LearnIndex(strings.NewReader(body), "http://a.test/ubuntu/dists/x/Packages")
	require.NoError(t, err)
	assert.Equal(t, got["ubuntu pool/x.deb"], conflict)
}

// a truncated compressed index teaches nothing.
func TestKindIndexTruncated(t *testing.T) {
	k, err := debSpec("a.test").Compile()
	require.NoError(t, err)
	b := gz(t, strings.Repeat("Filename: pool/x.deb\nSHA256: "+strings.Repeat("a", 64)+"\n\n", 2000))
	_, _, err = k.LearnIndex(bytes.NewReader(b[:len(b)/2]), "http://a.test/ubuntu/dists/x/Packages.gz")
	assert.That(t, err != nil, "a cut stream learned")
}

// an object verified against its path's digest, which an index later
// contradicts, is not served unchecked.
func TestKindVerifiedThenContradicted(t *testing.T) {
	b := []byte("by hash")
	h := sum256(b)
	o := newFileOrigin(t, map[string][]byte{"/ubuntu/f/" + h: b,
		"/ubuntu/dists/x/binary-amd64/Packages.gz": gz(t, "Filename: f/"+h+"\nSHA256: "+strings.Repeat("c", 64)+"\n")})
	spec := debSpec(o.host())
	spec.Request = `
parts = req.path.split("/")
if "/f/" in req.path:
    out.object(parts[1] + " f/" + parts[-1], fixed = True, digest = "sha256:" + parts[-1])
elif req.path.endswith("/Packages.gz"):
    out.object(req.host + req.path, index = True)
`
	dir := t.TempDir()
	r := newKindRun(t, dir, "run1", false, kindEntry(spec))
	r.get(o.URL + "/ubuntu/f/" + h)
	r.get(o.URL + "/ubuntu/dists/x/binary-amd64/Packages.gz")
	r.results(3)
	r2 := newKindRun(t, dir, "run2", false, kindEntry(spec))
	r2.get(o.URL + "/ubuntu/f/" + h)
	assert.EqualArrays(t, r2.results(1), []string{"miss"})
}

// an object stored unverified, served in a later run once its digest is
// known, is hashed first.
func TestKindVerifiedLate(t *testing.T) {
	deb := []byte("a deb")
	o := newFileOrigin(t, map[string][]byte{"/ubuntu/pool/h.deb": deb})
	dir := t.TempDir()
	e := kindEntry(debSpec(o.host()))
	r := newKindRun(t, dir, "run1", false, e)
	r.get(o.URL + "/ubuntu/pool/h.deb")
	o.set("/ubuntu/dists/a/binary-amd64/Packages.gz", gz(t, "Filename: pool/h.deb\nSHA256: "+sum256(deb)+"\n"))
	r.get(o.URL + "/ubuntu/dists/a/binary-amd64/Packages.gz")
	r.results(3)
	before := o.total.Load()
	r2 := newKindRun(t, dir, "run2", false, e)
	r2.get(o.URL + "/ubuntu/pool/h.deb")
	assert.EqualArrays(t, r2.results(1), []string{"kept"})
	assert.Equal(t, o.total.Load(), before)
}

// skip passes a request by; a failing script ends the walk; a kind's own
// credential header passes it by.
func TestKindRequestCalls(t *testing.T) {
	o := newFileOrigin(t, map[string][]byte{"/a": []byte("a"), "/skip": []byte("s"), "/bad": []byte("b")})
	spec := KindSpec{Name: "k", Hosts: []string{o.host()}, Credentials: []string{"X-Api-Key"}, Request: `
if req.path == "/skip":
    out.skip()
elif req.path == "/bad":
    out.object("")
else:
    out.object("a")
`}
	r := newKindRun(t, t.TempDir(), "run1", false, kindEntry(spec))
	r.get(o.URL + "/a")
	r.get(o.URL + "/a")
	r.get(o.URL + "/skip")
	r.get(o.URL + "/bad")
	get(t, r.c, o.URL+"/a", map[string]string{"X-Api-Key": "k"})
	assert.EqualArrays(t, r.results(4), []string{"miss", "hit", "bypass/kind-error", "bypass/credentials"})
}

// a response script drops a header from what is stored, never one that says
// what the bytes are; a cookie is never stored.
func TestKindResponse(t *testing.T) {
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "1")
		w.Header().Set("Set-Cookie", "a=b")
		w.Header().Set("Vary", "Accept")
		io.WriteString(w, "x")
	}))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "http://")
	spec := KindSpec{Name: "k", Hosts: []string{host}, Response: `
out.strip("X-Request-Id")
out.store(True)
`}
	r := newKindRun(t, t.TempDir(), "run1", false, kindEntry(spec))
	r.get(o.URL + "/f")
	resp, err := r.c.Get(o.URL + "/f")
	require.NoError(t, err)
	io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, resp.Header.Get("X-Request-Id"), "")
	assert.Equal(t, resp.Header.Get("Set-Cookie"), "")
	assert.EqualArrays(t, r.results(2), []string{"miss", "hit"})

	bad := spec
	bad.Response = `out.strip("Content-Type")`
	r2 := newKindRun(t, t.TempDir(), "run1", false, kindEntry(bad))
	r2.get(o.URL + "/f")
	assert.EqualArrays(t, r2.results(1), []string{"bypass/kind-error"})
}

func TestKindCompile(t *testing.T) {
	for spec, want := range map[*KindSpec]string{
		{Name: "Bad"}: "kind's name",
		{Name: "k"}:   "hosts",
		{Name: "k", Hosts: []string{"GET a.test"}}:                       "method",
		{Name: "k", Hosts: []string{"a.test"}, Request: "out.object("}:   "request",
		{Name: "k", Hosts: []string{"a.test"}, Index: "nothere(line)"}:   "index",
		{Name: "k", Hosts: []string{"a.test"}, Response: "out.strip(x)"}: "response",
	} {
		_, err := spec.Compile()
		assert.Error(t, err, want, spec.Name)
	}
}

func TestParseDigest(t *testing.T) {
	h := sum256([]byte("x"))
	for in, want := range map[string]string{
		"sha256:" + h: "sha256:" + h,
		"sha512-" + strings.Repeat("A", 86) + "==": "sha512:" + strings.Repeat("0", 128),
	} {
		got, _, err := parseDigest(in)
		require.NoError(t, err, in)
		assert.Equal(t, got, want, in)
	}
	for _, bad := range []string{"md5:" + h, "sha256:" + strings.ToUpper(h), "sha256:abc", "nonsense", "sha512-!!"} {
		_, _, err := parseDigest(bad)
		assert.That(t, err != nil, "%s parsed", bad)
	}
}

func TestKindEntries(t *testing.T) {
	var es []RawEntry
	require.NoError(t, yamlUnmarshal("- deb\n- kind: pypi\n  hosts: [mirror.test]\n- files.test\n", &es))
	assert.Equal(t, es[0].Kind, "deb")
	assert.Equal(t, es[1].Kind, "pypi")
	assert.EqualArrays(t, es[1].KindHosts, []string{"mirror.test"})
	assert.Equal(t, es[2].Match, "files.test")
	for src, want := range map[string]string{
		"- Deb\n":                          "no kind's name",
		"- kind: deb\n  match: a.test\n":   "not both",
		"- kind: deb\n  key: out.key(1)\n": "nothing else",
		"- match: a.test\n  hosts: [b]\n":  "goes with a kind",
	} {
		var es []RawEntry
		assert.Error(t, yamlUnmarshal(src, &es), want, src)
	}
	_, err := ParseList([]RawEntry{{Kind: "deb"}})
	assert.Error(t, err, "not resolved")
}

func yamlUnmarshal(src string, v any) error { return yaml.Unmarshal([]byte(src), v) }

// under --cache-refresh a 304 does not vouch for a fixed object's bytes: its
// digest does.
func TestKindCheckedAgainstDigest(t *testing.T) {
	deb := []byte("a deb")
	o := newFileOrigin(t, map[string][]byte{"/ubuntu/pool/h.deb": deb})
	dir := t.TempDir()
	e := kindEntry(debSpec(o.host()))
	r := newKindRun(t, dir, "run1", false, e)
	r.get(o.URL + "/ubuntu/pool/h.deb") // no digest known: stored unverified
	o.set("/ubuntu/dists/a/binary-amd64/Packages.gz", gz(t, "Filename: pool/h.deb\nSHA256: "+sum256([]byte("else"))+"\n"))
	r.get(o.URL + "/ubuntu/dists/a/binary-amd64/Packages.gz")
	r.results(3)
	r2 := newKindRun(t, dir, "run2", true, e)
	resp, err := r2.c.Get(o.URL + "/ubuntu/pool/h.deb")
	if err == nil {
		io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	rs := r2.results(1)
	assert.Equal(t, rs[0], "bypass/digest", "%v", rs)
}
