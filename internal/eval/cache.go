package eval

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lczyk/pats/internal/config"
	"github.com/lczyk/pats/internal/machine"
	"github.com/lczyk/pats/src/sandbox"
	"github.com/lczyk/pats/src/sandbox/cache"
)

// runCache is an invocation's caches, one for each place whose selected
// sandboxes have a cache list (docs/spec/cache-proxy.md).
type runCache struct {
	secret  string
	byPlace map[string]*sandbox.CacheService
	placeOf map[string]string // sandbox name -> its place
	machine *sandbox.MachineProxy
	log     *cacheLog
	dir     string // --cache-dir: "" for each cache's own store
	unlock  func() // lets go of dir's lock, once the caches are stopped
	lg      logw
}

// placeKey names a sandbox's place: its driver and, under lxd, its server,
// the cli's default remote spelled out where the sandbox names none.
func placeKey(ctx context.Context, sb config.Sandbox) string {
	d := sb.Driver
	if d == "" {
		d = "docker"
	}
	return d + "\x00" + sandbox.ResolvedRemote(ctx, placeOptions(sb))
}

// policyName is the policy a pair's start is scoped to: its sandbox's list,
// with its task's before it when the task has one. a "/" is in no name, so
// two pairs of names never make one policy's.
func policyName(sb config.Sandbox, t config.Task) string {
	if len(t.Cache) == 0 {
		return sb.Name
	}
	return sb.Name + "/" + t.Name
}

// cachePolicy is what a scope may have cached and may reach. the guard
// mirrors the sandbox: an open docker or podman sandbox reaches private
// targets itself, an open lxd one has its bridge refuse them, and one with a
// policy reaches them only with allow-private.
func cachePolicy(sb config.Sandbox, t config.Task, tables *machine.Tables) cache.Policy {
	// a kind the task and its sandbox both name is the task's.
	list := append([]cache.RawEntry{}, t.Cache...)
	named := map[string]bool{}
	for _, e := range t.Cache {
		named[e.Kind] = e.Kind != ""
	}
	for _, e := range sb.Cache {
		if e.Kind == "" || !named[e.Kind] {
			list = append(list, e)
		}
	}
	if resolved, err := config.ResolveKinds(tables, list); err == nil {
		list = resolved
	}
	p := cache.Policy{Entries: list}
	switch {
	case sb.Egress.Set:
		p.AllowPrivate = sb.Egress.AllowPrivate
	case sb.Driver == "lxd":
		p.AllowPrivate = false
	default:
		p.AllowPrivate = true
	}
	return p
}

// startCaches starts a cache on each place some selected pair's sandbox
// with a cache list runs on, before any sandbox of the place starts. nil
// with none.
func startCaches(ctx context.Context, cfg *config.Config, pairs []config.TestPair, lg logw, dir string, off, refresh bool) (*runCache, error) {
	if off {
		return nil, nil
	}
	agents := map[string]config.Agent{}
	for _, a := range cfg.Agents {
		agents[a.Name] = a
	}
	tasks := map[string]config.Task{}
	for _, t := range cfg.Tasks {
		tasks[t.Name] = t
	}
	sandboxes := map[string]config.Sandbox{}
	for _, s := range cfg.Sandboxes {
		sandboxes[s.Name] = s
	}
	configs := map[string]*cache.Config{}
	places := map[string]config.Sandbox{}
	placeOf := map[string]string{}
	var order []string
	secret, mark := randomHex(32), randomHex(8)
	for _, p := range pairs {
		sbID, err := cfg.ResolveSandbox(agents[p.Agent])
		if err != nil {
			continue
		}
		sb := sandboxes[sbID]
		if len(sb.Cache) == 0 {
			continue
		}
		key, ok := placeOf[sb.Name]
		if !ok {
			key = placeKey(ctx, sb)
			placeOf[sb.Name] = key
		}
		c := configs[key]
		if c == nil {
			c = &cache.Config{Secret: secret, Mark: mark, Shared: dir != "", Refresh: refresh, Policies: map[string]cache.Policy{}}
			configs[key], places[key] = c, sb
			order = append(order, key)
		}
		c.Policies[policyName(sb, tasks[p.Task])] = cachePolicy(sb, tasks[p.Task], cfg.Tables())
	}
	if len(configs) == 0 {
		return nil, nil
	}
	mp, err := sandbox.Machine()
	if err != nil {
		return nil, err
	}
	rc := &runCache{secret: secret, byPlace: map[string]*sandbox.CacheService{}, placeOf: placeOf, machine: mp, log: newCacheLog(), dir: dir, lg: lg}
	if dir != "" {
		// the invocation's lock. what a killed cache left in tmp/ is the
		// first cache's to clean, once none of an earlier invocation serves.
		unlock, err := lockCacheDir(dir)
		if err != nil {
			return nil, err
		}
		rc.unlock = unlock
	}
	for i, key := range order {
		sb := places[key]
		d, err := sandbox.Open(placeOptions(sb))
		if err != nil {
			rc.stop()
			return nil, err
		}
		cr, ok := d.(sandbox.CacheRunner)
		if !ok {
			rc.stop()
			return nil, fmt.Errorf("sandbox %q: driver %q runs no cache", sb.Name, sb.Driver)
		}
		cfgJSON, err := json.Marshal(configs[key])
		if err != nil {
			rc.stop()
			return nil, err
		}
		img := sb.ProxyImage // the pin: an image id, or under lxd a fingerprint
		if img == "" {
			img, _ = sandbox.ProxyImage(sb.Egress.Image)
		}
		id := fmt.Sprintf("%s-%d", mark, i)
		if dir != "" {
			// two places on one directory: the first holds a probe the
			// others must be refused, or their mounts share no lock.
			configs[key].Hello = "hello-" + id
			configs[key].Lead = i == 0
			if len(order) > 1 {
				if i == 0 {
					configs[key].ProbeHold = "probe-" + mark
				} else {
					configs[key].Probe = "probe-" + mark
				}
			}
			if cfgJSON, err = json.Marshal(configs[key]); err != nil {
				rc.stop()
				return nil, err
			}
		}
		cs := sandbox.CacheStart{Config: string(cfgJSON), Log: rc.log.source(), ID: id, Image: img, Dir: dir}
		if terminates(configs[key]) {
			cert, caKey, err := sandbox.GenCAFor("pats cache CA", cacheCALife)
			if err != nil {
				rc.stop()
				return nil, fmt.Errorf("cache CA: %w", err)
			}
			cs.CACert, cs.CAKey = string(cert), string(caKey)
		}
		svc, err := cr.StartCache(ctx, cs)
		if err != nil {
			rc.stop()
			return nil, fmt.Errorf("sandbox %q: %w", sb.Name, err)
		}
		rc.byPlace[key] = svc
		where := strings.ReplaceAll(strings.TrimSuffix(key, "\x00"), "\x00", " ")
		if dir == "" {
			lg.info("cache on %s: this run only", where)
			continue
		}
		if err := ownedByUser(filepath.Join(dir, "tmp", "hello-"+id)); err != nil {
			rc.stop()
			return nil, fmt.Errorf("sandbox %q: the cache's files in %s: %w", sb.Name, dir, err)
		}
		lg.info("cache on %s: %s", where, dir)
	}
	return rc, nil
}

// lockCacheDir takes the invocation's lock on a --cache-dir, not waited for:
// an exclusive flock on its lock file, which the kernel drops when pats
// exits. the directory is made, the user's alone, when missing.
func lockCacheDir(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cache dir %s: %w", dir, err)
	}
	if st, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("cache dir %s: %w", dir, err)
	} else if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Getuid() {
		return nil, fmt.Errorf("cache dir %s is not yours (uid %d)", dir, sys.Uid)
	} else if st.Mode().Perm()&0o022 != 0 {
		// another user could put a lock of their own in place of this one.
		return nil, fmt.Errorf("cache dir %s is writable by others (%v): chmod go-w it", dir, st.Mode().Perm())
	}
	path := filepath.Join(dir, "lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cache dir %s: its lock: %w", dir, err)
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("cache dir %s: its lock is no regular file", dir)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another pats command is using %s (lock held)", dir)
		}
		return nil, fmt.Errorf("cache dir %s: its filesystem refuses the lock: %w", dir, err)
	}
	return func() { f.Close() }, nil
}

// ownedByUser checks a file the cache wrote comes out as the user's on this
// machine, and takes it away.
func ownedByUser(path string) error {
	defer os.Remove(path)
	st, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("the cache wrote no %s: %w", filepath.Base(path), err)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if int(sys.Uid) != os.Getuid() {
		return fmt.Errorf("they come out as uid %d, not yours (%d): under lxd the store needs a server that can shift ids (shift=true)", sys.Uid, os.Getuid())
	}
	return nil
}

// cacheCALife is how long a cache's CA is valid: past any run, and its key
// dies with the cache.
const cacheCALife = 30 * 24 * time.Hour

// terminates says whether a place's cache terminates any host: some policy
// has a url entry, which a CA is minted for.
func terminates(c *cache.Config) bool {
	for _, p := range c.Policies {
		for _, e := range p.Entries {
			if pe, err := e.Parse(); err == nil && pe.URL() {
				return true
			}
		}
	}
	return false
}

func randomHex(n int) string {
	b := make([]byte, n/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// upstream is the machine proxy a pair's start is handed: its place's cache,
// under a token for its policy and its label. nil when its sandbox caches
// nothing.
func (rc *runCache) upstream(sb config.Sandbox, t config.Task, runDir, label string) (*sandbox.MachineProxy, error) {
	if rc == nil || len(sb.Cache) == 0 {
		return nil, nil
	}
	svc := rc.byPlace[rc.placeOf[sb.Name]]
	if svc == nil {
		return nil, nil
	}
	scope := filepath.Base(runDir) + "/" + label
	rc.log.route(filepath.Base(runDir), runDir)
	user, pass := cache.Token(rc.secret, policyName(sb, t), scope)
	return svc.Upstream(user, pass, rc.machine)
}

// stop ends the caches, which drains their logs, then writes each pair's
// record: a line may reach pats after its pair has ended, so a record made
// at the pair's end could be short.
func (rc *runCache) stop() {
	if rc == nil {
		return
	}
	for _, s := range rc.byPlace {
		s.Stop()
	}
	rc.log.close()
	rc.log.mu.Lock()
	dirs := make([]string, 0, len(rc.log.runs))
	for _, d := range rc.log.runs {
		dirs = append(dirs, d)
	}
	rc.log.mu.Unlock()
	for _, d := range dirs {
		writeCacheRecords(d)
	}
	if rc.dir != "" && len(rc.byPlace) > 0 {
		kept := ""
		rc.log.mu.Lock()
		if rc.log.kept > 0 {
			kept = fmt.Sprintf(", %d objects served unchecked (oldest %s)", rc.log.kept, time.Since(rc.log.oldest).Round(time.Minute))
		}
		rc.log.mu.Unlock()
		rc.lg.info("cache dir %s holds %s%s", rc.dir, humanBytes((&cache.Store{Dir: rc.dir}).Size()), kept)
	}
	if rc.unlock != nil {
		rc.unlock()
	}
}

// writeCacheRecords folds a run's cache.log by pair into each pair's
// metadata.json, as its cache record.
func writeCacheRecords(runDir string) {
	f, err := os.Open(filepath.Join(runDir, "cache.log"))
	if err != nil {
		return
	}
	recs := map[string]*cacheRecord{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	prefix := filepath.Base(runDir) + "/"
	for sc.Scan() {
		var ln cache.Line
		if json.Unmarshal(sc.Bytes(), &ln) != nil || !strings.HasPrefix(ln.Pair, prefix) {
			continue
		}
		label := strings.TrimPrefix(ln.Pair, prefix)
		r := recs[label]
		if r == nil {
			r = &cacheRecord{Results: map[string]int{}}
			recs[label] = r
		}
		r.add(ln)
	}
	f.Close()
	for label, r := range recs {
		p := filepath.Join(runDir, filepath.FromSlash(label), "metadata.json")
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		b, _ := json.Marshal(r)
		m["cache"] = b
		if out, err := json.MarshalIndent(m, "", "  "); err == nil {
			_ = os.WriteFile(p, append(out, '\n'), 0o644)
		}
	}
}

func (r *cacheRecord) add(ln cache.Line) {
	r.Results[ln.Result]++
	switch ln.Result {
	case "hit", "shared", "checked", "kept":
		r.Served += ln.Bytes
	case "miss", "replaced", "bypass":
		r.Fetched += ln.Bytes
	}
}

// cacheLog takes every cache's log and appends each line to the cache.log of
// the run its scope belongs to: pats is that file's only writer. each cache
// writes through a source of its own, which frames its stream into lines, so
// two caches' output never interleaves within one.
type cacheLog struct {
	mu    sync.Mutex
	runs  map[string]string   // run name -> run dir
	files map[string]*os.File // run dir -> its cache.log

	kept   int       // objects served unchecked
	oldest time.Time // when the oldest of them was stored
}

func newCacheLog() *cacheLog {
	return &cacheLog{runs: map[string]string{}, files: map[string]*os.File{}}
}

func (l *cacheLog) route(name, dir string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.runs[name] = dir
}

// source is a writer for one cache's log.
func (l *cacheLog) source() io.Writer { return &logSource{l: l} }

type logSource struct {
	l       *cacheLog
	partial []byte
}

func (s *logSource) Write(p []byte) (int, error) {
	s.partial = append(s.partial, p...)
	for {
		i := bytes.IndexByte(s.partial, '\n')
		if i < 0 {
			return len(p), nil
		}
		s.l.line(s.partial[:i+1])
		s.partial = s.partial[i+1:]
	}
}

func (l *cacheLog) line(line []byte) {
	var ln cache.Line
	if json.Unmarshal(line, &ln) != nil {
		return
	}
	run, _, _ := strings.Cut(ln.Pair, "/")
	l.mu.Lock()
	defer l.mu.Unlock()
	if ln.Result == "kept" {
		l.kept++
		if t, err := time.Parse(time.RFC3339, ln.Stored); err == nil && (l.oldest.IsZero() || t.Before(l.oldest)) {
			l.oldest = t
		}
	}
	dir := l.runs[run]
	if dir == "" {
		return
	}
	f := l.files[dir]
	if f == nil {
		var err error
		if f, err = os.OpenFile(filepath.Join(dir, "cache.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err != nil {
			return
		}
		l.files[dir] = f
	}
	_, _ = f.Write(line)
}

func (l *cacheLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, f := range l.files {
		f.Close()
	}
	l.files = map[string]*os.File{}
}

// cacheRecord is a pair's cache record in metadata.json: the count of each
// result, and the bytes served from a store and fetched.
type cacheRecord struct {
	Results map[string]int `json:"results"`
	Served  int64          `json:"bytes_served"`
	Fetched int64          `json:"bytes_fetched"`
}
