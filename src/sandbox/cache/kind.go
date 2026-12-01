package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sync"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"

	"github.com/lczyk/pats/src/sandbox/proxy"
	"github.com/lczyk/pats/src/starlib"
)

// KindSpec is a cache kind as a table writes it (docs/spec/cache-kinds.md):
// the hosts of an ecosystem and the scripts that read its urls.
type KindSpec struct {
	Name        string   `json:"name" yaml:"-"`
	Hosts       []string `json:"hosts" yaml:"hosts"`
	Request     string   `json:"request,omitempty" yaml:"request,omitempty"`
	Response    string   `json:"response,omitempty" yaml:"response,omitempty"`
	Index       string   `json:"index,omitempty" yaml:"index,omitempty"`
	Credentials []string `json:"credentials,omitempty" yaml:"credentials,omitempty"`
}

// Kind is a compiled kind.
type Kind struct {
	Spec  KindSpec
	ns    string // the namespace of its objects and digests
	hosts []proxy.Entry

	request, response, index *starlib.Script
}

var kindNameRe = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// KindName says whether s is written as a kind's name.
func KindName(s string) bool { return kindNameRe.MatchString(s) }

// Check checks what is cheap to check of a kind: its name, that it has
// hosts, and its scripts. a table checks every kind it loads with it; the
// hosts are parsed when a config names the kind (Compile).
func (k KindSpec) Check() error {
	if !KindName(k.Name) {
		return fmt.Errorf("%q is not a kind's name: lower-case letters, digits and single hyphens, a letter first", k.Name)
	}
	if len(k.Hosts) == 0 {
		return errors.New("hosts: at least one")
	}
	for _, sc := range []struct {
		name, src string
		handed    []string
	}{
		{"request", k.Request, []string{"req", "re", "out"}},
		{"response", k.Response, []string{"req", "resp", "re", "out"}},
		{"index", k.Index, []string{"line", "state", "index", "json", "re", "out"}},
	} {
		if sc.src == "" {
			continue
		}
		if _, err := starlib.CompileScript(sc.name, sc.src, sc.handed...); err != nil {
			return fmt.Errorf("%s: %w", sc.name, err)
		}
	}
	return nil
}

// compiled are kinds compiled before, by their spec: a table is read many
// times over a run, and a compiled kind never changes.
var compiled sync.Map // string(json of the spec) -> compileResult

type compileResult struct {
	k   *Kind
	err error
}

// Compile checks a kind: its name, its hosts and its scripts.
func (k KindSpec) Compile() (*Kind, error) {
	b, _ := json.Marshal(k)
	if r, ok := compiled.Load(string(b)); ok {
		return r.(compileResult).k, r.(compileResult).err
	}
	out, err := k.compile(b)
	compiled.Store(string(b), compileResult{out, err})
	return out, err
}

func (k KindSpec) compile(b []byte) (*Kind, error) {
	if !KindName(k.Name) {
		return nil, fmt.Errorf("%q is not a kind's name: lower-case letters, digits and single hyphens, a letter first", k.Name)
	}
	if len(k.Hosts) == 0 {
		return nil, errors.New("hosts: at least one")
	}
	out := &Kind{Spec: k}
	for _, h := range k.Hosts {
		e, err := proxy.ParseRawEntry(proxy.RawEntry{Match: h}, false)
		if err != nil {
			return nil, fmt.Errorf("hosts: %q: %w", h, err)
		}
		if e.Methods() != nil {
			return nil, fmt.Errorf("hosts: %q: a method has no place in a kind's hosts", h)
		}
		out.hosts = append(out.hosts, e)
	}
	var err error
	if k.Request != "" {
		if out.request, err = starlib.CompileScript("request", k.Request, "req", "re", "out"); err != nil {
			return nil, fmt.Errorf("request: %w", err)
		}
	}
	if k.Response != "" {
		if out.response, err = starlib.CompileScript("response", k.Response, "req", "resp", "re", "out"); err != nil {
			return nil, fmt.Errorf("response: %w", err)
		}
	}
	if k.Index != "" {
		if out.index, err = starlib.CompileScript("index", k.Index, "line", "state", "index", "json", "re", "out"); err != nil {
			return nil, fmt.Errorf("index: %w", err)
		}
	}
	for _, c := range k.Credentials {
		if http.CanonicalHeaderKey(c) == "" {
			return nil, fmt.Errorf("credentials: %q is no header", c)
		}
	}
	sum := sha256.Sum256(b)
	out.ns = k.Name + "-" + hex.EncodeToString(sum[:])[:16]
	return out, nil
}

// covers says whether a host of the kind covers q.
func (k *Kind) covers(q proxy.Req) bool {
	for _, e := range k.hosts {
		if ok, _ := e.Admits(q); ok {
			return true
		}
	}
	return false
}

// terminates says whether the kind reads host's https on port.
func (k *Kind) terminates(host string, port uint16) bool {
	for _, e := range k.hosts {
		if e.URL() && e.Covers(host, port) {
			return true
		}
	}
	return false
}

func (k *Kind) url() bool {
	for _, e := range k.hosts {
		if e.URL() {
			return true
		}
	}
	return false
}

// credential says whether the request carries one of the kind's own
// credential headers.
func (k *Kind) credential(h http.Header) bool {
	for _, c := range k.Spec.Credentials {
		if _, ok := h[http.CanonicalHeaderKey(c)]; ok {
			return true
		}
	}
	return false
}

// reqInfo is what a kind's request script said of a request.
type reqInfo struct {
	kind   *Kind
	name   string // the object's name, "" for the url
	fixed  bool
	digest string
	index  bool
	skip   bool
}

// asked runs the kind's request script about q.
func (k *Kind) asked(q proxy.Req, u string, b *starlib.Budget) (reqInfo, error) {
	info := reqInfo{kind: k}
	if k.request == nil {
		return info, nil
	}
	called := false
	object := starlark.NewBuiltin("out.object", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if called {
			return nil, errors.New("out: called twice")
		}
		var name, digest string
		var fixed, index bool
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "name", &name, "fixed?", &fixed, "digest?", &digest, "index?", &index); err != nil {
			return nil, err
		}
		if len(name) == 0 || len(name) > 1024 {
			return nil, errors.New("out.object: a name is 1 to 1024 bytes")
		}
		if digest != "" {
			if _, _, err := parseDigest(digest); err != nil {
				return nil, fmt.Errorf("out.object: %w", err)
			}
		}
		called = true
		info.name, info.fixed, info.digest, info.index = name, fixed, digest, index
		return starlark.None, nil
	})
	skip := starlark.NewBuiltin("out.skip", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if called {
			return nil, errors.New("out: called twice")
		}
		if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 0); err != nil {
			return nil, err
		}
		called, info.skip = true, true
		return starlark.None, nil
	})
	out := starlarkstruct.FromStringDict(starlark.String("out"), starlark.StringDict{"object": object, "skip": skip})
	err := k.request.Run(starlark.StringDict{"req": reqWithURL(q, u), "re": starlib.Re, "out": out}, b)
	return info, err
}

// reqWithURL is `req`, with `url` beside its parts.
func reqWithURL(q proxy.Req, u string) starlark.Value {
	return &urlReq{Value: proxy.ReqValue(q).(starlark.HasAttrs), url: u}
}

type urlReq struct {
	starlark.Value
	url string
}

func (r *urlReq) Attr(name string) (starlark.Value, error) {
	if name == "url" {
		return starlark.String(r.url), nil
	}
	return r.Value.(starlark.HasAttrs).Attr(name)
}

func (r *urlReq) AttrNames() []string {
	return append(r.Value.(starlark.HasAttrs).AttrNames(), "url")
}

// stripRefused are the headers a response script may not drop from what is
// stored: what the bytes are and how they came.
var stripRefused = map[string]bool{"Content-Type": true, "Content-Encoding": true, "Content-Length": true,
	"Etag": true, "Last-Modified": true, "Vary": true}

// answered runs the kind's response script: why the answer may not be kept
// ("" when it may), and the headers to drop from what is stored.
func (k *Kind) answered(q proxy.Req, resp *http.Response, why string, b *starlib.Budget) (string, []string) {
	if k == nil || k.response == nil || (why != "" && !storeMayKeep[why]) {
		return why, nil
	}
	st := &starlib.Once{Name: "out.store"}
	var strip []string
	stripFn := starlark.NewBuiltin("out.strip", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var h string
		if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &h); err != nil {
			return nil, err
		}
		h = http.CanonicalHeaderKey(h)
		if stripRefused[h] {
			return nil, fmt.Errorf("out.strip: %s says what the bytes are, and stays", h)
		}
		strip = append(strip, h)
		return starlark.None, nil
	})
	out := starlarkstruct.FromStringDict(starlark.String("out"), starlark.StringDict{"store": st.Builtin(), "strip": stripFn})
	if err := k.response.Run(starlark.StringDict{"req": proxy.ReqValue(q), "resp": proxy.RespValue(resp.StatusCode, resp.Header), "re": starlib.Re, "out": out}, b); err != nil {
		return "kind-error", nil
	}
	if !st.Called {
		return why, strip
	}
	keep, ok := st.Value.(starlark.Bool)
	switch {
	case !ok:
		return "kind-error", nil
	case !bool(keep):
		return "store", nil
	}
	return "", strip
}

// Asked is what the kind says of a GET of rawURL with header: `pats cache
// check`, and the builtins' tests.
type Asked struct {
	Covered bool
	Name    string
	Fixed   bool
	Digest  string
	Index   bool
	Skip    bool
}

// Ask asks the kind about a GET of rawURL.
func (k *Kind) Ask(rawURL string, header http.Header) (Asked, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return Asked{}, err
	}
	host, port := hostPort(u)
	if u.Scheme == "https" && u.Port() == "" {
		port = 443
	}
	q := proxy.Req{Host: host, Port: port, Method: http.MethodGet, Scheme: u.Scheme, Path: u.Path, RawQuery: u.RawQuery, Header: header}
	if !k.covers(q) {
		return Asked{}, nil
	}
	info, err := k.asked(q, u.String(), nil)
	if err != nil {
		return Asked{Covered: true}, err
	}
	return Asked{Covered: true, Name: info.name, Fixed: info.fixed, Digest: info.digest, Index: info.index, Skip: info.skip}, nil
}

// LearnIndex runs the kind's index script over body, an index fetched from
// rawURL: the digests it names.
func (k *Kind) LearnIndex(body io.Reader, rawURL string) (map[string]string, int, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, 0, err
	}
	return k.learnIndex(body, u.Hostname(), u.Path)
}
