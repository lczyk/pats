package cache

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"

	"github.com/lczyk/pats/src/sandbox/proxy"
	"github.com/lczyk/pats/src/starlib"
)

// Policy is what one scope may have cached and may reach.
type Policy struct {
	Entries []RawEntry `json:"entries"`
	// AllowPrivate lets the cache dial private, loopback and link-local
	// targets for the scope, where its sandbox reaches them itself.
	AllowPrivate bool `json:"allow_private,omitempty"`
}

// Config is the cache's whole configuration. pats hands it over by env; a
// person runs `pats cache run --policy` with one policy and no secret.
type Config struct {
	// Policies by name. a scope's token names one.
	Policies map[string]Policy `json:"policies"`
	// Secret signs the scopes' tokens. "": one policy, no token asked for.
	Secret string `json:"secret,omitempty"`
	// Mark is the invocation's: an object fetched under it is this run's.
	Mark string `json:"mark"`
	// Shared says the store outlives the run and other caches of the
	// invocation use it too (--cache-dir): a key is held against them while
	// it is fetched or checked, and tmp/ is the lead's to clean.
	Shared bool `json:"shared,omitempty"`
	// Lead is the invocation's first cache on a shared store: it is refused
	// while a cache of an earlier invocation still serves from it, and then
	// cleans tmp/. every cache of a shared store holds serving for its life.
	Lead bool `json:"lead,omitempty"`
	// ProbeHold names a file under the store's tmp/ the first cache of a
	// shared store takes a hold on and keeps; Probe one each other cache must
	// be refused, or the two mounts carry no lock between them.
	ProbeHold string `json:"probe_hold,omitempty"`
	Probe     string `json:"probe,omitempty"`
	// Refresh makes the run treat no object as fixed: everything of an
	// earlier run is checked (--cache-refresh).
	Refresh bool `json:"refresh,omitempty"`
	// Hello names a file the cache writes under tmp/ once it is up, for pats
	// to see who it comes out as on the machine.
	Hello string `json:"hello,omitempty"`
	// Refuse lists ranges never dialled, whatever a policy allows: pats's
	// egress pool, the cache's own listener.
	Refuse []netip.Prefix `json:"refuse,omitempty"`
	// CACert and CAKey are the cache's CA, pem, for the hosts a url entry
	// terminates. they travel by env, apart from the rest.
	CACert string `json:"-"`
	CAKey  string `json:"-"`
	// Roots are certificates an origin may be vouched for by besides the
	// system's: the machine proxy's, behind one that inspects tls. pem.
	Roots string `json:"-"`
}

// Token is the credential a scope's sandbox is handed, in its proxy url:
// user is "<policy>~<label>", password a mac of it under the secret.
func Token(secret, policy, label string) (user, password string) {
	user = policy + "~" + label
	return user, mac(secret, user)
}

func mac(secret, user string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(user))
	return hex.EncodeToString(m.Sum(nil))
}

// scope is a policy compiled, with its own dial and transport: the guard
// differs from one to the next.
type scope struct {
	entries []Entry
	up      proxy.Upstream
	// reach names what the scope may dial, which partitions the store: an
	// object one scope fetched from where another may not reach is never the
	// other's, since a hit dials nothing for the guard to refuse.
	reach string
}

// Server is the cache.
type Server struct {
	cfg     Config
	signer  *proxy.Signer // nil: no CA, no host terminated
	hello   time.Duration // helloWait, but for a test
	probe   *os.File      // the probe hold, for the first cache of a shared store
	serving *os.File      // the hold on serving, for every cache of a shared store
	scopes  map[string]*scope
	store   *Store
	log     io.Writer
	logMu   sync.Mutex

	mu       sync.Mutex
	inflight map[string]*fetch
	sessions map[*http.Server]struct{} // terminated connections being served
	closing  bool
	full     bool // the disk filled: nothing more is stored
}

// fetch is one fetch of a key, which the requests for it in this cache wait
// on.
type fetch struct {
	done chan struct{}
	why  string // why it stored nothing, for the requests that waited on it
}

// New compiles cfg's policies and opens the store at dir.
func New(cfg Config, dir string, chain *proxy.Chain, log io.Writer) (*Server, error) {
	if len(cfg.Policies) == 0 {
		return nil, errors.New("no policy")
	}
	if cfg.Secret == "" && len(cfg.Policies) > 1 {
		return nil, errors.New("several policies need a secret to tell their scopes apart")
	}
	s := &Server{cfg: cfg, scopes: map[string]*scope{}, store: &Store{Dir: dir}, log: log, inflight: map[string]*fetch{}, hello: helloWait}
	if s.log == nil {
		s.log = io.Discard
	}
	if cfg.CACert != "" {
		var err error
		if s.signer, err = proxy.NewSigner(cfg.CACert, cfg.CAKey); err != nil {
			return nil, fmt.Errorf("ca: %w", err)
		}
	}
	tlsConf := &tls.Config{VerifyConnection: proxy.CheckStaple}
	if cfg.Roots != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(cfg.Roots)) {
			return nil, errors.New("roots: no certificates")
		}
		tlsConf.RootCAs = pool
	}
	for name, p := range cfg.Policies {
		es, err := ParseList(p.Entries)
		if err != nil {
			return nil, fmt.Errorf("policy %s: %w", name, err)
		}
		g := &proxy.Guard{AllowPrivate: p.AllowPrivate, Refuse: cfg.Refuse}
		reach := "public"
		if p.AllowPrivate {
			reach = "private"
		}
		sc := &scope{entries: es, up: proxy.NewUpstream(g, chain, tlsConf, true), reach: reach}
		if sc.terminatesAny() && s.signer == nil {
			return nil, fmt.Errorf("policy %s: a url entry terminates tls, which needs the cache's CA", name)
		}
		s.scopes[name] = sc
	}
	if err := s.store.Open(!cfg.Shared); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if cfg.Shared {
		f, err := s.store.Serving(cfg.Lead)
		if err != nil {
			return nil, err
		}
		s.serving = f
	}
	if cfg.ProbeHold != "" {
		f, err := s.store.HoldProbe(cfg.ProbeHold)
		if err != nil {
			s.closeProbe()
			return nil, err
		}
		s.probe = f // kept open: the hold lasts as long as the cache
	}
	if cfg.Probe != "" {
		if err := s.store.Probe(cfg.Probe); err != nil {
			s.closeProbe()
			return nil, err
		}
	}
	if cfg.Hello != "" {
		f, err := os.OpenFile(filepath.Join(s.store.tmpDir(), cfg.Hello), os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
		if err == nil {
			err = f.Close()
		}
		if err != nil {
			s.closeProbe()
			return nil, fmt.Errorf("store: %w", err)
		}
	}
	return s, nil
}

// Line is one line of the cache's log: one request an entry covered.
type Line struct {
	TS      string `json:"ts"`
	Pair    string `json:"pair,omitempty"`
	Method  string `json:"method"`
	URL     string `json:"url"`
	Key     string `json:"key,omitempty"`
	Result  string `json:"result"`
	Reason  string `json:"reason,omitempty"`
	Status  int    `json:"status,omitempty"`
	Bytes   int64  `json:"bytes"`
	MS      int64  `json:"ms"`
	Stored  string `json:"stored,omitempty"`
	FetchMS int64  `json:"fetch_ms,omitempty"`
	// Error is what the origin's or the store's trouble said, for a failed
	// fetch and for the write that stopped the storing.
	Error string `json:"error,omitempty"`
	// Kind is the cache kind that named the object, and Verified whether a
	// fixed object's bytes matched a digest known for it.
	Kind     string `json:"kind,omitempty"`
	Verified *bool  `json:"verified,omitempty"`
	// Learned and Failed are an index's: the digests it taught and the lines
	// its script failed on.
	Learned int `json:"learned,omitempty"`
	Failed  int `json:"failed,omitempty"`
}

func (s *Server) record(l Line) {
	b, _ := json.Marshal(l)
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.log.Write(append(b, '\n'))
}

// who reads the scope from the request's credential.
func (s *Server) who(req *http.Request) (*scope, string, bool) {
	if s.cfg.Secret == "" {
		for _, sc := range s.scopes {
			return sc, "", true
		}
	}
	auth := req.Header.Get("Proxy-Authorization")
	b64, ok := strings.CutPrefix(auth, "Basic ")
	if !ok {
		return nil, "", false
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, "", false
	}
	user, pass, ok := strings.Cut(string(raw), ":")
	if !ok || !hmac.Equal([]byte(pass), []byte(mac(s.cfg.Secret, user))) {
		return nil, "", false
	}
	policy, label, _ := strings.Cut(user, "~")
	sc := s.scopes[policy]
	return sc, label, sc != nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	sc, label, ok := s.who(req)
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="pats cache"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	req.Header.Del("Proxy-Authorization")
	if req.Method == http.MethodConnect {
		s.tunnel(w, req, sc, label)
		return
	}
	if req.URL.Scheme != "http" || req.URL.Host == "" {
		http.Error(w, "a proxy request names its url", http.StatusBadRequest)
		return
	}
	s.serve(w, req, sc, label, "http")
}

// tunnel pipes a CONNECT the cache does not terminate: it checks the dial and
// copies bytes.
func (s *Server) tunnel(w http.ResponseWriter, req *http.Request, sc *scope, label string) {
	host, port, ok := splitHostPort(req.Host)
	if !ok {
		http.Error(w, "a CONNECT names a host and a port", http.StatusBadRequest)
		return
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))
	if sc.terminates(host, port) {
		s.terminate(w, req, sc, label, host, port)
		return
	}
	up, err := sc.up.Dial(req.Context(), "tcp", target)
	if err != nil {
		http.Error(w, "upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "no tunnel here", http.StatusInternalServerError)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	// a bare success: a CONNECT's answer carries no framing, which a strict
	// client refuses the tunnel over.
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		conn.Close()
		up.Close()
		return
	}
	if n := buf.Reader.Buffered(); n > 0 {
		b, _ := buf.Reader.Peek(n)
		up.Write(b)
	}
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, conn); closeWrite(up); done <- struct{}{} }()
	go func() { io.Copy(conn, up); closeWrite(conn); done <- struct{}{} }()
	<-done
	<-done
	conn.Close()
	up.Close()
}

// closeWrite passes an end of input on, through any wrapper that hides it:
// a connection the chain hands back with bytes it had read already.
func closeWrite(c net.Conn) {
	for {
		if cw, ok := c.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
			return
		}
		u, ok := c.(interface{ NetConn() net.Conn })
		if !ok {
			return
		}
		c = u.NetConn()
	}
}

// hopHeaders are a connection's, not the object's: never stored, never
// passed on.
var hopHeaders = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func endToEnd(h http.Header) http.Header {
	out := h.Clone()
	for _, f := range out.Values("Connection") {
		for _, k := range strings.Split(f, ",") {
			out.Del(strings.TrimSpace(k))
		}
	}
	for _, k := range hopHeaders {
		out.Del(k)
	}
	return out
}

// serve answers a plain http request: from the store, by a fetch it stores,
// or passed to its origin as with no cache.
func (s *Server) serve(w http.ResponseWriter, req *http.Request, sc *scope, label, scheme string) {
	start := time.Now()
	host, port := hostPort(req.URL)
	q := proxy.Req{Host: host, Port: port, Method: req.Method, Scheme: scheme, Path: req.URL.Path, RawQuery: req.URL.RawQuery, Header: req.Header}
	line := Line{Pair: label, Method: req.Method, URL: req.URL.Redacted()}
	finish := func() {
		line.TS = start.UTC().Format("2006-01-02T15:04:05.000Z07:00")
		line.MS = time.Since(start).Milliseconds()
		s.record(line)
	}

	key, by, info, ask, why := s.walk(sc, q, req.URL)
	if by == nil {
		if why != "" {
			line.Result, line.Reason = "bypass", why
			defer finish()
		}
		s.pass(w, req, sc, &line)
		return
	}
	line.Key = key
	if info.kind != nil {
		line.Kind = info.kind.Spec.Name
	}
	defer finish()
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		line.Result, line.Reason = "bypass", "method"
		s.pass(w, req, sc, &line)
		return
	}
	// any field at all, empty or not: an origin may read the second of two.
	if _, ok := req.Header["Authorization"]; ok || req.URL.User != nil {
		line.Result, line.Reason = "bypass", "credentials"
		s.pass(w, req, sc, &line)
		return
	}
	// a browser's cross-origin request: its answer is the origin's for that
	// origin, which a stored one for none would not be.
	if _, ok := req.Header["Origin"]; ok {
		line.Result, line.Reason = "bypass", "origin"
		s.pass(w, req, sc, &line)
		return
	}
	if _, ok := req.Header["Cookie"]; ok || (info.kind != nil && info.kind.credential(req.Header)) {
		line.Result, line.Reason = "bypass", "credentials"
		s.pass(w, req, sc, &line)
		return
	}
	if req.ContentLength != 0 && req.Body != nil && req.Body != http.NoBody {
		line.Result, line.Reason = "bypass", "body"
		s.pass(w, req, sc, &line)
		return
	}
	if req.Header.Get("If-Match") != "" || req.Header.Get("If-Unmodified-Since") != "" {
		line.Result, line.Reason = "bypass", "precondition"
		s.pass(w, req, sc, &line)
		return
	}
	key = sc.reach + "\x00" + key + "\x00" + strings.Join(req.Header.Values("Accept-Encoding"), ",")

	for {
		// an object of an earlier run is the origin's to vouch for again
		// before it is served: a check, made by the fetch's leader.
		if obj, err := s.store.Get(key); err == nil {
			if obj.Head.Mark == s.cfg.Mark {
				s.answer(w, req, obj, &line, "hit")
				return
			}
			if kept, ok := s.keptFixed(key, obj); ok {
				s.answer(w, req, kept, &line, "kept")
				return
			}
		}
		if req.Method == http.MethodHead {
			line.Result, line.Reason = "bypass", "head"
			s.pass(w, req, sc, &line)
			return
		}
		if req.Header.Get("Range") != "" || req.Header.Get("If-None-Match") != "" || req.Header.Get("If-Modified-Since") != "" {
			// a part, or an answer that may have no body: not the whole
			// object, so not one to store.
			line.Result, line.Reason = "bypass", "range"
			if req.Header.Get("Range") == "" {
				line.Reason = "precondition"
			}
			s.pass(w, req, sc, &line)
			return
		}
		s.mu.Lock()
		f := s.inflight[key]
		lead := f == nil
		if lead {
			f = &fetch{done: make(chan struct{})}
			s.inflight[key] = f
		}
		full := s.full
		s.mu.Unlock()
		if lead {
			// the waiters are let go once: when the fetch ends, or sooner
			// when its answer turns out to be one they must ask for
			// themselves. a newer fetch of the key is never removed.
			release := sync.OnceFunc(func() {
				f.why = line.Reason // whatever ended it: an abort's too
				s.mu.Lock()
				if s.inflight[key] == f {
					delete(s.inflight, key)
				}
				s.mu.Unlock()
				close(f.done)
			})
			defer release()
			// the key's hold, against the other caches sharing the store:
			// let go with the waiters, once the object is in place or its
			// answer shows none will be. it is only ever one, never taken
			// while another is held.
			if s.cfg.Shared {
				unhold, err := s.store.Hold(key)
				if err != nil {
					line.Result, line.Reason = "bypass", "hold"
					s.pass(w, req, sc, &line)
					return
				}
				waiters := release
				both := sync.OnceFunc(func() { waiters(); unhold() })
				defer both()
				release = both
			}
			// another fetch may have put it in place between the miss and
			// this one leading, or checked it.
			var stale *Object
			had := false
			if obj, err := s.store.Get(key); err == nil {
				had = true
				if obj.Head.Mark == s.cfg.Mark {
					release() // in place: no one need wait on this client
					s.answer(w, req, obj, &line, "shared")
					return
				}
				if kept, ok := s.keptFixed(key, obj); ok {
					release()
					s.answer(w, req, kept, &line, "kept")
					return
				}
				// keptFixed closed it: an earlier run's object, checked only by
				// the url it came from, and only with a validator: otherwise
				// fetched plain, and replaced.
				if obj, err := s.store.Get(key); err == nil {
					if obj.Head.URL == req.URL.String() && validators(obj.Head.Header) != nil {
						stale = obj
					} else {
						obj.Close()
					}
				} else {
					had = false // a fixed object that failed its digest is gone
				}
			}
			if full {
				if stale != nil {
					stale.Close()
				}
				line.Result, line.Reason = "bypass", "disk-full"
				s.pass(w, req, sc, &line)
				return
			}
			s.fetchAndStore(w, req, sc, key, &line, release, stale, had, keeper(by, q, ask), info)
			if had && line.Result == "miss" {
				line.Result = "replaced" // an earlier run's object, fetched again
			}
			return
		}
		select {
		case <-f.done:
		case <-req.Context().Done():
			line.Result, line.Reason = "cut", "client-gone"
			return
		}
		// only what this invocation fetched or checked: a check that failed
		// leaves an earlier run's object in place, which is no answer.
		if obj, err := s.store.Get(key); err == nil {
			if obj.Head.Mark == s.cfg.Mark {
				s.answer(w, req, obj, &line, "shared")
				return
			}
			obj.Close()
		}
		// the fetch stored nothing: this request asks for itself, as with no
		// cache, for the reason that fetch had.
		line.Result, line.Reason = "bypass", f.why
		if line.Reason == "" {
			line.Reason = "failed"
		}
		s.pass(w, req, sc, &line)
		return
	}
}

// walk asks the scope's entries in order: the first that covers the request
// names its key, and is by. why is a failure that ended the walk. info is
// what a kind said of the request. ask is the request's budget, for what by is
// asked later.
func (s *Server) walk(sc *scope, q proxy.Req, u *url.URL) (key string, by *Entry, info reqInfo, ask *proxy.Asking, why string) {
	ask = proxy.NewAsking()
	for i := range sc.entries {
		e := &sc.entries[i]
		if e.kind != nil {
			if !e.kind.covers(q) {
				continue
			}
			got, err := e.kind.asked(q, u.String(), ask.Budget())
			if err != nil {
				return "", nil, got, ask, "kind-error"
			}
			if got.skip {
				return "", nil, got, ask, ""
			}
			n := got.name
			if n == "" {
				n = defaultKey(q, u)
			}
			return "kind:" + e.kind.ns + ":" + n, e, got, ask, ""
		}
		ok, werr := e.e.AdmitsWith(q, ask)
		if werr != "" {
			return "", nil, info, ask, "when-error"
		}
		if !ok {
			continue
		}
		if e.key == nil {
			return defaultKey(q, u), e, info, ask, ""
		}
		k := &starlib.Once{Name: "out.key"}
		out := starlarkstruct.FromStringDict(starlark.String("out"), starlark.StringDict{"key": k.Builtin()})
		if err := e.key.Run(starlark.StringDict{"req": proxy.ReqValue(q), "re": starlib.Re, "out": out}, ask.Budget()); err != nil {
			return "", nil, info, ask, "key-error"
		}
		if !k.Called {
			continue // not this one
		}
		name, ok := k.Value.(starlark.String)
		if !ok || len(name) == 0 || len(name) > 1024 {
			return "", nil, info, ask, "key-error"
		}
		return "key:" + hashText(e.Raw.Key) + ":" + string(name), e, info, ask, ""
	}
	return "", nil, info, ask, ""
}

// keeper says why an answer to q may not be kept, or "", and the headers to
// drop from what is stored: the fixed rules, and over them the store of the
// entry or the response of the kind that covers q.
func keeper(by *Entry, q proxy.Req, ask *proxy.Asking) func(*http.Response) (string, []string) {
	return func(resp *http.Response) (string, []string) {
		why := storable(resp)
		if by.kind != nil {
			return by.kind.answered(q, resp, why, ask.Budget())
		}
		if by.store == nil || (why != "" && !storeMayKeep[why]) {
			return why, nil
		}
		st := &starlib.Once{Name: "out.store"}
		out := starlarkstruct.FromStringDict(starlark.String("out"), starlark.StringDict{"store": st.Builtin()})
		err := by.store.Run(starlark.StringDict{"req": proxy.ReqValue(q), "resp": proxy.RespValue(resp.StatusCode, resp.Header), "re": starlib.Re, "out": out}, ask.Budget())
		if err != nil {
			return "store-error", nil
		}
		if !st.Called {
			return why, nil // nothing said: the fixed rules
		}
		keep, ok := st.Value.(starlark.Bool)
		switch {
		case !ok:
			return "store-error", nil
		case !bool(keep):
			return "store", nil
		}
		return "", nil
	}
}

// storeMayKeep are the fixed rules an entry's store may keep an answer past.
// a status, a trailer and a body cut short are not: only a whole 200 is kept.
var storeMayKeep = map[string]bool{"vary": true}

func hashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// defaultKey is the request's url, one reading of where it goes: the scheme,
// the host as a policy compares it, the port always written, the path as sent
// (escapes kept: "/a%2Fb" is not "/a/b" to every origin) and the query as
// sent, an empty one apart from none.
func defaultKey(q proxy.Req, u *url.URL) string {
	h, _ := proxy.NormalizeHost(q.Host)
	k := "url:" + q.Scheme + "://" + net.JoinHostPort(h, strconv.Itoa(int(q.Port))) + u.EscapedPath()
	if u.ForceQuery || u.RawQuery != "" {
		k += "?" + u.RawQuery
	}
	return k
}

func hostPort(u *url.URL) (string, uint16) {
	port := uint16(80)
	if u.Scheme == "https" {
		port = 443
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.ParseUint(p, 10, 16); err == nil {
			port = uint16(n)
		}
	}
	return u.Hostname(), port
}

// answer serves a stored object: a whole GET, a HEAD, one range, a 304 to a
// condition, as net/http serves a file. nothing is added to its headers.
func (s *Server) answer(w http.ResponseWriter, req *http.Request, obj *Object, line *Line, result string) {
	defer obj.Close()
	line.Result = result
	line.Stored = obj.Head.Stored.UTC().Format(time.RFC3339)
	line.FetchMS = obj.Head.FetchMS
	for k, v := range obj.Head.Header {
		if k != "Content-Length" {
			w.Header()[k] = v
		}
	}
	if _, ok := obj.Head.Header["Content-Type"]; !ok {
		w.Header()["Content-Type"] = nil // no sniffing
	}
	if _, ok := obj.Head.Header["Date"]; !ok {
		w.Header()["Date"] = nil
	}
	cw := &countWriter{ResponseWriter: w}
	modtime := time.Time{}
	if lm, err := http.ParseTime(obj.Head.Header.Get("Last-Modified")); err == nil {
		modtime = lm
	}
	http.ServeContent(cw, req, "", modtime, obj.Body)
	line.Status, line.Bytes = cw.status, cw.n
}

type countWriter struct {
	http.ResponseWriter
	status int
	n      int64
}

func (c *countWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *countWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	return n, err
}

// origin sends req to its origin as the cache's own request: hop-by-hop
// headers dropped, the encoding the client asked for and nothing decoded.
func (s *Server) origin(ctx context.Context, req *http.Request, sc *scope, cond http.Header) (*http.Response, error) {
	out := req.Clone(ctx)
	out.RequestURI = ""
	// the client's wish for its own connection, not this one's: left set, the
	// transport would dial the origin anew for every request.
	out.Close = false
	out.Header = endToEnd(req.Header)
	for k, v := range cond {
		out.Header[k] = v
	}
	return sc.up.Transport.RoundTrip(out)
}

// pass relays req to its origin and its answer back, storing nothing.
func (s *Server) pass(w http.ResponseWriter, req *http.Request, sc *scope, line *Line) {
	resp, err := s.origin(req.Context(), req, sc, nil)
	if err != nil {
		if line.Result == "" {
			line.Result = "failed"
		}
		line.Reason, line.Error = failReason(err, line.Reason), cutError(err)
		http.Error(w, "upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	s.relay(w, resp, endToEnd(resp.Header), line)
}

// abortOn ends a response cut short by its origin so that its client sees
// it fail: net/http would otherwise end it as if it were whole.
func abortOn(err error, line *Line) {
	if err == nil {
		return
	}
	if line.Result == "" || line.Result == "miss" {
		line.Result = "bypass"
	}
	if line.Reason == "" {
		line.Reason = "incomplete"
	}
	panic(http.ErrAbortHandler)
}

func failReason(err error, had string) string {
	if had != "" {
		return had
	}
	var re *proxy.RefusedError
	if errors.As(err, &re) {
		return "refused"
	}
	return "dial"
}

// validators are the conditions a check asks with: the object's ETag and
// Last-Modified, or nil when it has neither.
func validators(h http.Header) http.Header {
	c := http.Header{}
	if v := h.Get("Etag"); v != "" {
		c.Set("If-None-Match", v)
	}
	// with an etag, the etag alone: a date is the weaker word of the two.
	if v := h.Get("Last-Modified"); v != "" && len(c) == 0 {
		c.Set("If-Modified-Since", v)
	}
	if len(c) == 0 {
		return nil
	}
	return c
}

var mootVary = map[string]bool{"Accept-Encoding": true, "Authorization": true, "Cookie": true, "Origin": true}

// storable says why an answer may not be kept, or "" when it may. a listed
// host is one the config says serves public files, so a Set-Cookie and a
// no-store keep nothing out: a request that carries a credential never
// reaches the store, and a cookie is never stored.
func storable(resp *http.Response) string {
	switch {
	case resp.StatusCode != http.StatusOK:
		return "status"
	case len(resp.Trailer) > 0:
		return "trailer" // an object is kept and replayed without them
	}
	// a field no stored request carries makes no difference to what is
	// stored: Authorization, Cookie and Origin send a request past the
	// store, and Accept-Encoding is in the key.
	for _, v := range resp.Header.Values("Vary") {
		for _, f := range strings.Split(v, ",") {
			if f = strings.TrimSpace(f); f != "" && !mootVary[http.CanonicalHeaderKey(f)] {
				return "vary"
			}
		}
	}
	return ""
}

// helloWait is how long a client on a terminated port may wait before it
// speaks, and still be taken for tls.
const helloWait = 2 * time.Second

// fetchIdle is how long a shared fetch's origin may be silent.
var fetchIdle = time.Minute

// clientStall is how long a write to the first asker may block before the
// cache stops writing to it and goes on with the fetch for the others.
var clientStall = 30 * time.Second

// fetchAndStore fetches the object for its first asker, sends it the bytes as
// they arrive and puts the object in place before it sends the last of them:
// a request never has the whole object while the directory has not
// (docs/spec/fizz/cache_hold.fizz).
func (s *Server) fetchAndStore(w http.ResponseWriter, req *http.Request, sc *scope, key string, line *Line, release func(), stale *Object, had bool, keep func(*http.Response) (string, []string), info reqInfo) {
	start := time.Now()
	// the fetch is the waiting requests' too: its first asker going away
	// does not end it. an origin silent for fetchIdle, for its head or
	// between two reads of its body, does: the key is not held forever.
	ctx, cancel := context.WithCancel(context.WithoutCancel(req.Context()))
	defer cancel()
	var silent atomic.Bool
	idle := time.AfterFunc(fetchIdle, func() { silent.Store(true); cancel() })
	defer idle.Stop()
	var cond http.Header
	if stale != nil {
		cond = validators(stale.Head.Header)
	}
	resp, err := s.origin(ctx, req, sc, cond)
	if err != nil {
		if stale != nil {
			stale.Close() // an origin out of reach serves nothing stale
		}
		if silent.Load() {
			err = fmt.Errorf("no answer from the origin in %s", fetchIdle)
		}
		line.Result, line.Reason, line.Error = "failed", failReason(err, ""), cutError(err)
		http.Error(w, "upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if stale != nil {
		switch resp.StatusCode {
		case http.StatusNotModified:
			resp.Body.Close()
			if why, _ := keep(&http.Response{StatusCode: http.StatusOK, Header: resp.Header}); why != "" {
				// a 304 saying what would keep a 200 out: the object goes,
				// and the request is made again as any miss.
				stale.Close()
				_ = s.store.Remove(key)
				idle.Stop()
				s.fetchAndStore(w, req, sc, key, line, release, nil, false, keep, info)
				return
			}
			// a fixed object's bytes answer to its digest, whatever its
			// origin says of its validators.
			if d := s.fixedDigest(info, stale.Head); d != "" && !s.matches(stale, d) {
				stale.Close()
				_ = s.store.Remove(key)
				idle.Stop()
				s.fetchAndStore(w, req, sc, key, line, release, nil, false, keep, info)
				return
			}
			obj, err := s.store.Remark(key, s.cfg.Mark, stale)
			if err != nil {
				s.diskFull()
				line.Result, line.Reason, line.Error = "bypass", "disk-full", cutError(err)
				s.pass(w, req, sc, line)
				return
			}
			release()
			s.answer(w, req, obj, line, "checked")
			return
		}
		stale.Close()
	}
	why, strip := keep(resp)
	if had {
		// an earlier run's object, checked or fetched plain: one its origin
		// withdrew, or no longer lets be kept, goes, so no later 304 brings
		// it back.
		switch {
		case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone,
			resp.StatusCode == http.StatusOK && why != "":
			_ = s.store.Remove(key)
		}
	}
	header := endToEnd(resp.Header)
	if why != "" {
		line.Result, line.Reason = "bypass", why
		release() // the waiters ask for themselves: no need to wait on this body
		idle.Stop()
		s.relay(w, resp, header, line)
		return
	}
	ow, err := s.store.Create(key)
	if err != nil {
		s.diskFull()
		line.Result, line.Reason, line.Error = "bypass", "disk-full", cutError(err)
		s.relay(w, resp, header, line)
		return
	}
	// a fixed object is hashed as it comes, and checked against the digest
	// known for it before it is put in place.
	fixed, digest := info.fixed, info.digest
	if fixed && digest == "" && info.kind != nil {
		switch d := s.store.Digest(info.kind.ns, info.name); d {
		case conflict:
			fixed = false
		default:
			digest = d
		}
	}
	var v *verifier
	if fixed && digest != "" {
		v = newVerifier(digest)
	}
	for k, v := range header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	line.Status = resp.StatusCode

	rc := http.NewResponseController(w)
	// one chunk is held back from the client until the object is in place.
	buf := make([]byte, 32<<10)
	var held []byte
	var sent int64
	clientGone := false
	for {
		idle.Reset(fetchIdle)
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if v != nil {
				v.Write(buf[:n])
			}
			if _, werr := ow.Write(buf[:n]); werr != nil {
				s.diskFull()
				ow.Abort()
				line.Result, line.Reason, line.Error = "bypass", "disk-full", cutError(werr)
				// the object is lost: this request is cut short, as a
				// failed fetch cuts its requests, and its client is told.
				panic(http.ErrAbortHandler)
			}
			if held != nil && !clientGone {
				// a client that stops reading is dropped, not waited on: the
				// fetch is the waiting requests' too.
				_ = rc.SetWriteDeadline(time.Now().Add(clientStall))
				if _, err := w.Write(held); err != nil {
					clientGone = true
				}
				sent += int64(len(held))
			}
			held = append(held[:0:0], buf[:n]...)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			ow.Abort()
			line.Result, line.Reason, line.Bytes = "bypass", "incomplete", sent
			panic(http.ErrAbortHandler)
		}
	}
	if resp.ContentLength >= 0 && ow.body != resp.ContentLength {
		ow.Abort()
		line.Result, line.Reason, line.Bytes = "bypass", "incomplete", sent
		panic(http.ErrAbortHandler)
	}
	fetchMS := time.Since(start).Milliseconds()
	if v != nil {
		ok := v.ok()
		line.Verified = &ok
		if !ok {
			// the bytes are not what the name says: nothing is put in place,
			// and every request on the fetch is cut short.
			ow.Abort()
			line.Result, line.Reason, line.Bytes = "bypass", "digest", sent
			line.Error = "the bytes do not hash to " + v.want
			panic(http.ErrAbortHandler)
		}
	} else if fixed {
		no := false
		line.Verified = &no
	}
	// a cookie is its first asker's alone, and a kind may drop more.
	kept := header.Clone()
	kept.Del("Set-Cookie")
	for _, h := range strip {
		kept.Del(h)
	}
	head := Head{Status: resp.StatusCode, Header: kept, URL: req.URL.String(),
		Stored: time.Now(), FetchMS: fetchMS, Mark: s.cfg.Mark}
	if info.kind != nil {
		head.Kind, head.Name, head.Fixed, head.Verified = info.kind.ns, info.name, fixed, v != nil
		if v != nil {
			head.Digest = v.want
			// a digest the request named is the name's: an index that says
			// otherwise, in this run or a later one, is a conflict.
			_, _ = s.store.Learn(info.kind.ns, map[string]string{info.name: v.want})
		}
	}
	put, err := ow.Commit(head)
	if err != nil {
		s.diskFull()
		line.Result, line.Reason, line.Bytes, line.Error = "bypass", "disk-full", sent, cutError(err)
		panic(http.ErrAbortHandler) // cut short: the last bytes are never sent without the object in place
	}
	if !put {
		// another cache of the invocation put it first: what this one holds
		// back may differ, so the rest comes from the object in place.
		if obj, err := s.store.Get(key); err == nil {
			defer obj.Close()
			if !clientGone {
				if _, err := obj.Body.Seek(sent, io.SeekStart); err == nil {
					n, _ := io.Copy(w, obj.Body)
					sent += n
				}
			}
			line.Result, line.FetchMS, line.Bytes = "shared", obj.Head.FetchMS, sent
			return
		}
	}
	if held != nil && !clientGone {
		// a deadline of its own: an earlier write's ran out while the rest
		// came in and the object went into place.
		_ = rc.SetWriteDeadline(time.Now().Add(clientStall))
		w.Write(held)
		sent += int64(len(held))
	}
	_ = rc.SetWriteDeadline(time.Time{})
	line.Result, line.FetchMS, line.Bytes = "miss", fetchMS, sent
	if info.index && info.kind != nil {
		go func() {
			learning <- struct{}{}
			defer func() { <-learning }()
			s.learnFrom(info, key, req.URL, line.Pair)
		}()
	}
}

// learning bounds how many indexes are read at once.
var learning = make(chan struct{}, 4)

// fixedDigest is the digest a fixed object's bytes must hash to: the
// request's, else the one learned for its name. "" when it is no fixed
// object, or none is known.
func (s *Server) fixedDigest(info reqInfo, h Head) string {
	if info.kind == nil || !info.fixed {
		return ""
	}
	if info.digest != "" {
		c, _, _ := parseDigest(info.digest)
		return c
	}
	if d := s.store.Digest(info.kind.ns, info.name); d != conflict {
		return d
	}
	return ""
}

// matches hashes an object's body against d.
func (s *Server) matches(obj *Object, d string) bool {
	v := newVerifier(d)
	if v == nil {
		return false
	}
	_, err := io.Copy(v, io.NewSectionReader(obj.Body, 0, obj.Head.Size))
	return err == nil && v.ok()
}

// learnFrom runs a kind's index script over an index object just stored, and
// keeps the digests it names.
func (s *Server) learnFrom(info reqInfo, key string, u *url.URL, pair string) {
	obj, err := s.store.Get(key)
	if err != nil {
		return
	}
	defer obj.Close()
	start := time.Now()
	learned, failed, err := info.kind.learnIndex(obj.Body, u.Hostname(), u.Path)
	line := Line{Pair: pair, Method: "INDEX", URL: u.Redacted(), Key: key, Kind: info.kind.Spec.Name,
		Result: "index", Learned: len(learned), Failed: failed}
	if err != nil {
		line.Result, line.Error, line.Learned = "bypass", cutError(err), 0
		line.Reason = "index"
	} else if conflicts, err := s.store.Learn(info.kind.ns, learned); err != nil {
		line.Error = cutError(err)
	} else if conflicts > 0 {
		line.Reason = fmt.Sprintf("digest-conflict:%d", conflicts)
	}
	line.TS = start.UTC().Format("2006-01-02T15:04:05.000Z07:00")
	line.MS = time.Since(start).Milliseconds()
	s.record(line)
}

// keptFixed serves an earlier run's object with no request when its kind
// marked it fixed and its bytes were verified, or verify now against a digest
// learned since: the object, re-marked this run's. it takes obj, and closes
// it when it is not kept.
func (s *Server) keptFixed(key string, obj *Object) (*Object, bool) {
	h := obj.Head
	if s.cfg.Refresh || !h.Fixed || h.Kind == "" {
		obj.Close()
		return nil, false
	}
	d := s.store.Digest(h.Kind, h.Name)
	if d == conflict || (h.Verified && d != "" && d != h.Digest) {
		// two digests for one name: the bytes in place may be either's, and
		// no check of them by their validators can say which.
		obj.Close()
		_ = s.store.Remove(key)
		if d != conflict {
			_ = s.store.markConflict(h.Kind, h.Name)
		}
		return nil, false
	}
	if !h.Verified {
		v := newVerifier(d)
		if v == nil {
			obj.Close()
			return nil, false
		}
		if _, err := io.Copy(v, io.NewSectionReader(obj.Body, 0, h.Size)); err != nil || !v.ok() {
			obj.Close()
			_ = s.store.Remove(key)
			_ = s.store.markConflict(h.Kind, h.Name)
			return nil, false
		}
		obj.Head.Verified, obj.Head.Digest = true, v.want
	}
	kept, err := s.store.Remark(key, s.cfg.Mark, obj)
	if err != nil {
		return nil, false
	}
	return kept, true
}

func (s *Server) relay(w http.ResponseWriter, resp *http.Response, header http.Header, line *Line) {
	for k, v := range header {
		w.Header()[k] = v
	}
	// the trailers the origin declared, their values once the body is read.
	for k := range resp.Trailer {
		w.Header().Add("Trailer", k)
	}
	w.WriteHeader(resp.StatusCode)
	n, err := io.Copy(w, resp.Body)
	line.Status, line.Bytes = resp.StatusCode, n
	for k, v := range resp.Trailer {
		w.Header()[k] = v
	}
	abortOn(err, line)
}

// cutError is an error's text as a log line carries it, cut to 200 bytes.
func cutError(err error) string {
	msg := err.Error()
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}

func (s *Server) diskFull() {
	s.mu.Lock()
	s.full = true
	s.mu.Unlock()
}

// Size is how much the store holds.
func (s *Server) Size() int64 { return s.store.Size() }

// terminates says whether the scope terminates host's tls on port: some url
// entry of its names the host there.
func (sc *scope) terminates(host string, port uint16) bool {
	for _, e := range sc.entries {
		if e.kind != nil {
			if e.kind.terminates(host, port) {
				return true
			}
			continue
		}
		if e.e.URL() && e.e.Covers(host, port) {
			return true
		}
	}
	return false
}

func (sc *scope) terminatesAny() bool {
	for _, e := range sc.entries {
		if e.URL() {
			return true
		}
	}
	return false
}

// splitHostPort splits a CONNECT target or a Host: 443 when no port is
// written, and not ok for a port that is not one.
func splitHostPort(hp string) (string, uint16, bool) {
	h, p, err := net.SplitHostPort(hp)
	if err != nil {
		if strings.Contains(strings.TrimSuffix(strings.TrimPrefix(hp, "["), "]"), ":") && !strings.HasPrefix(hp, "[") {
			return "", 0, false
		}
		return strings.TrimSuffix(strings.TrimPrefix(hp, "["), "]"), 443, hp != ""
	}
	n, err := strconv.ParseUint(p, 10, 16)
	if err != nil || n == 0 {
		return "", 0, false
	}
	return h, uint16(n), true
}

// terminate answers a CONNECT to a host a url entry names: a leaf from the
// cache's CA for that host, and each request on the connection served as a
// plain one is, under https. a client whose first bytes are not tls is piped
// to the origin untouched, as what the cache does not read it does not keep.
func (s *Server) terminate(w http.ResponseWriter, req *http.Request, sc *scope, label, host string, port uint16) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no tunnel here", http.StatusInternalServerError)
		return
	}
	raw, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	if _, err := raw.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		raw.Close()
		return
	}
	br := rw.Reader
	// a tls client speaks first, at once. one that says nothing for a while
	// waits on its server (smtp, ssh) and is piped.
	_ = raw.SetReadDeadline(time.Now().Add(s.hello))
	first, err := br.Peek(3)
	_ = raw.SetReadDeadline(time.Time{})
	var ne net.Error
	// a client that sent a byte or two and half-closed is piped too.
	if err != nil && !(errors.As(err, &ne) && ne.Timeout()) && !(errors.Is(err, io.EOF) && len(first) > 0) {
		raw.Close()
		return
	}
	conn := proxy.BufConn(raw, br)
	if err != nil || first[0] != 0x16 || first[1] != 0x03 || first[2] > 0x04 { // no tls handshake record: piped as it is
		// the request's context ended at the hijack.
		s.pipe(context.WithoutCancel(req.Context()), conn, sc, net.JoinHostPort(host, strconv.Itoa(int(port))))
		return
	}
	want, err := proxy.NormalizeHost(host)
	if err != nil {
		raw.Close()
		return
	}
	tconn := tls.Server(conn, &tls.Config{
		GetCertificate: func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if chi.ServerName != "" {
				if got, err := proxy.NormalizeHost(chi.ServerName); err != nil || got != want {
					return nil, errors.New("sni does not name the CONNECT host")
				}
			}
			return s.signer.Leaf(want)
		},
		NextProtos: []string{"http/1.1"},
	})
	_ = raw.SetDeadline(time.Now().Add(30 * time.Second))
	if err := tconn.Handshake(); err != nil {
		tconn.Close()
		return
	}
	_ = raw.SetDeadline(time.Time{})
	proxy.ServeConn(tconn, 2*time.Minute, http.HandlerFunc(func(w http.ResponseWriter, inner *http.Request) {
		// every request names the host and port its connection was opened
		// for.
		ih, ip, ok := splitHostPort(inner.Host)
		if n, err := proxy.NormalizeHost(ih); !ok || err != nil || n != want || ip != port {
			http.Error(w, "the request names another host than its connection", http.StatusMisdirectedRequest)
			return
		}
		inner.URL.Scheme, inner.URL.Host = "https", net.JoinHostPort(host, strconv.Itoa(int(port)))
		if port == 443 {
			inner.URL.Host = strings.TrimSuffix(inner.URL.Host, ":443")
		}
		inner.Host = inner.URL.Host
		s.serve(w, inner, sc, label, "https")
	}), s.track)
}

// track keeps a terminated connection's server, for Shutdown to drain. none
// is taken once Shutdown began.
func (s *Server) track(srv *http.Server) (bool, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false, nil
	}
	if s.sessions == nil {
		s.sessions = map[*http.Server]struct{}{}
	}
	s.sessions[srv] = struct{}{}
	return true, func() {
		s.mu.Lock()
		delete(s.sessions, srv)
		s.mu.Unlock()
	}
}

// Shutdown drains the terminated connections, which the outer server let go
// of at their hijack: idle ones close, and requests in flight finish, until
// ctx ends.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	srvs := make([]*http.Server, 0, len(s.sessions))
	for srv := range s.sessions {
		srvs = append(srvs, srv)
	}
	s.mu.Unlock()
	errs := make(chan error, len(srvs))
	for _, srv := range srvs {
		go func() { errs <- srv.Shutdown(ctx) }()
	}
	var err error
	for range srvs {
		err = errors.Join(err, <-errs)
	}
	return err
}

// pipe copies a connection the cache does not read to target and back.
func (s *Server) pipe(ctx context.Context, conn net.Conn, sc *scope, target string) {
	up, err := sc.up.Dial(ctx, "tcp", target)
	if err != nil {
		conn.Close()
		return
	}
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, conn); closeWrite(up); done <- struct{}{} }()
	go func() { io.Copy(conn, up); closeWrite(conn); done <- struct{}{} }()
	<-done
	<-done
	conn.Close()
	up.Close()
}

func (s *Server) closeProbe() {
	if s.probe != nil {
		s.probe.Close()
	}
	if s.serving != nil {
		s.serving.Close()
	}
}
