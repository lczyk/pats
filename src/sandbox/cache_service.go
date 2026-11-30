package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lczyk/pats/src/sandbox/proxy"
)

// CacheStart is what a place's cache is started with (docs/spec/cache-proxy.md).
type CacheStart struct {
	// Config is the cache's config as json (cache.Config): the place's
	// policies, the secret, the invocation's mark. it travels by env.
	Config string
	// Log gets the cache's log, one json line per request an entry covered.
	Log io.Writer
	// ID names what the cache leaves behind: unique to the invocation.
	ID string
	// Image is the proxy image the cache runs from: the place's pinned one.
	// "": the published proxy image of this pats.
	Image string
	// CACert and CAKey are the cache's CA, pem, for the hosts a url entry
	// terminates; "" for none. they travel by env, never a command line.
	CACert, CAKey string
	// Dir is the store that outlives the run (--cache-dir), a path on this
	// machine: bound in, as the user. "": a store of the run's own.
	Dir string
}

// CacheService is a running cache: where the sandboxes of its place reach
// it, and how it stops.
type CacheService struct {
	Host string // host:port, as a sandbox of the place dials it
	CA   string // the cache's CA certificate, pem; "" when it terminates nothing
	stop func()
}

// Stop ends the cache and removes what it made. safe to call twice.
func (s *CacheService) Stop() {
	if s != nil && s.stop != nil {
		s.stop()
		s.stop = nil
	}
}

// Upstream is the machine proxy a start of the place is handed: the cache,
// under the scope's credential, with the machine's trust beside it, since a
// proxy the cache chains through may inspect tls, and the cache's own CA
// when it terminates a host. that trust reaches every sandbox behind the
// cache and a pair's own egress proxy's roots by the path a machine proxy's
// does.
func (s *CacheService) Upstream(user, password string, machine *MachineProxy) (*MachineProxy, error) {
	u := &url.URL{Scheme: "http", Host: s.Host, User: url.UserPassword(user, password)}
	// a server the agent starts in its own sandbox is not the cache's to dial.
	c, err := proxy.NewChain(u.String(), u.String(), "localhost,127.0.0.1,::1")
	if err != nil {
		return nil, err
	}
	trust := machine.trust()
	if s.CA != "" {
		trust = append(append(append([]byte{}, trust...), '\n'), s.CA...)
	}
	return &MachineProxy{Chain: c, Trust: trust}, nil
}

// CacheRunner is a driver that can run a place's cache.
type CacheRunner interface {
	StartCache(ctx context.Context, cs CacheStart) (*CacheService, error)
}

// cachePort is where the cache listens in its container or instance.
const cachePort = "8081"

// cacheStopGrace bounds how long a cache gets to finish what is in flight
// when the run ends: its own shutdown grace and a little more.
const cacheStopGrace = 5 * time.Second

// StartCache runs the place's cache in a container of the egress proxy's
// image, started as `pats cache run`, on the engine's default network: where
// an egress sidecar has its way out and an open sandbox sits. it runs as the
// user, so what it writes is the user's, and keeps its store in a temp dir
// of the run's, bound in.
func (c *container) StartCache(ctx context.Context, cs CacheStart) (*CacheService, error) {
	if err := c.p.holdLease(); err != nil {
		return nil, err
	}
	if err := c.o.machineCheck(c.driver); err != nil {
		return nil, err
	}
	// the store is a temp dir of the user's, 0700: an engine that runs the
	// cache's uid as another on the host cannot open it.
	if remaps, err := c.RemapsUIDs(ctx); err != nil {
		return nil, err
	} else if remaps {
		return nil, fmt.Errorf("cache: %s maps uids (rootless or userns-remap), which the cache's store does not take yet", c.driver)
	}
	name := namePrefix + "cache-" + cs.ID
	store, own := cs.Dir, false
	if store == "" {
		var err error
		if store, err = c.p.mkTemp(namePrefix + "cache-"); err != nil {
			return nil, err
		}
		own = true
	}
	img := cs.Image
	if img == "" {
		img, _ = ProxyImage("")
	}
	var logs *follower
	var roots string
	stop := func() {
		// SIGTERM first, so the cache serves out what is in flight and its
		// log lines reach the follower; then whatever is left goes.
		bg, done := context.WithTimeout(context.Background(), cacheStopGrace+10*time.Second)
		_, _ = c.docker(bg, "stop", "-t", strconv.Itoa(int(cacheStopGrace/time.Second)), name)
		done()
		_, _ = c.docker(context.Background(), "rm", "-f", name)
		if logs != nil {
			logs.stop(c.p.clock, c.p.t.followerGrace)
		}
		if own {
			RemoveTemp(store)
		}
		if roots != "" {
			_ = RemoveTemp(roots)
		}
	}
	// no --rm: a cache that exits at start keeps its log for the error.
	args := []string{"run", "-d", "--name", name, "--network", c.defaultNetwork(),
		"--user", strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()),
		"--entrypoint", "/pats", "--cap-drop", "ALL", "-v", store + ":/store"}
	args = append(args, c.p.runLabels()...)
	nnp, err := c.noNewPrivs(ctx)
	if err != nil {
		stop()
		return nil, err
	}
	args = append(args, nnp...)
	args = append(args, engines[c.driver].runFlags...)
	for _, k := range proxyVars {
		args = append(args, "-e", k+"=")
	}
	pool, err := parsePool(c.egressPool)
	if err != nil {
		stop()
		return nil, err
	}
	env := mergeEnv(c.o.Machine.chain().Env(), map[string]string{
		"PATS_CACHE_CONFIG":  cs.Config,
		"PATS_CACHE_CA_CERT": cs.CACert,
		"PATS_CACHE_CA_KEY":  cs.CAKey,
		"PATS_CACHE_LISTEN":  ":" + cachePort,
		"PATS_CACHE_STORE":   "/store",
		// never another pair's sidecar or agent, whatever a scope reaches.
		"PATS_CACHE_REFUSE": pool.String(),
	})
	if t := c.o.Machine.trust(); len(t) > 0 {
		// a file, as a whole bundle overruns the env's size for one value.
		dir, err := c.p.mkTemp(namePrefix + "cache-roots-")
		if err != nil {
			stop()
			return nil, err
		}
		roots = dir
		if err := os.WriteFile(filepath.Join(dir, "roots.pem"), t, 0o644); err != nil {
			stop()
			return nil, err
		}
		args = append(args, "-v", dir+":/roots:ro")
		env["PATS_CACHE_ROOTS"] = "/roots/roots.pem"
	}
	flags, r := envFlags(c.r, "-e", env)
	args = append(args, flags...)
	args = append(args, img, "cache", "run")
	if out, err := combined(ctx, r, args...); err != nil {
		stop()
		return nil, fmt.Errorf("cache: start: %w (%s)", err, out)
	}
	log := cs.Log
	if log == nil {
		log = io.Discard
	}
	if logs, err = follow(c.r, nil, log, "logs", "-f", name); err != nil {
		stop()
		return nil, fmt.Errorf("cache: follow its log: %w", err)
	}
	if err := logs.ready(c.p.clock, c.p.t.proxyReady); err != nil {
		stop()
		return nil, fmt.Errorf("cache: %s: %w", name, err)
	}
	out, err := c.docker(ctx, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", name)
	ip := ""
	if f := strings.Fields(out); len(f) > 0 {
		ip = f[0]
	}
	if err != nil || net.ParseIP(ip) == nil {
		stop()
		return nil, errors.Join(fmt.Errorf("cache: %s has no address on %s", name, c.defaultNetwork()), err)
	}
	return &CacheService{Host: net.JoinHostPort(ip, cachePort), CA: cs.CACert, stop: stop}, nil
}

// lxdCacheStore is the cache's store in its instance: the run's own, gone
// with the instance.
const lxdCacheStore = "/var/lib/pats-cache"

// lxdCacheRoots is where the machine's trust bundle is pushed for the cache.
const lxdCacheRoots = "/var/lib/pats-cache-roots.pem"

// StartCache runs the place's cache in an instance of the proxy image on the
// shared uplink, where each pair's proxy has its second nic, as the proxy
// image's unprivileged user. an open sandbox's bridge acl cuts its address
// out of what it rejects, as it does a machine upstream's.
func (l *lxd) StartCache(ctx context.Context, cs CacheStart) (*CacheService, error) {
	// before anything is made on the server: a refusal leaves it as it was.
	storeDir := lxdCacheStore
	if cs.Dir != "" {
		// a disk device of this machine's path: only a server on this
		// machine sees it, and a mount that copies could not hold a store
		// two processes write.
		if local, err := l.localServer(ctx); err != nil {
			return nil, err
		} else if !local {
			return nil, fmt.Errorf("cache: --cache-dir needs the lxd server on this machine; remote %q cannot reach %s", l.o.Remote, cs.Dir)
		}
		storeDir = "/store"
	}
	if err := l.prepareServer(ctx); err != nil {
		return nil, err
	}
	if err := l.o.machineCheck("lxd"); err != nil {
		return nil, err
	}
	// the pinned proxy image, else this pats's own, made as a pair's would be.
	img := cs.Image
	if img == "" {
		var err error
		if img, _, err = l.proxyImage(ctx, false, nil); err != nil {
			return nil, fmt.Errorf("cache: proxy image: %w", final(err))
		}
	}
	uplink, err := l.uplink(ctx)
	if err != nil {
		return nil, err
	}
	p := &lxdSession{l: l, name: "pats-cache-" + cs.ID}
	var run *follower
	stop := func() {
		if run != nil {
			// SIGTERM first, and the follower kept until the cache has
			// exited, so what it served in its grace is logged.
			bg, done := context.WithTimeout(context.Background(), cacheStopGrace+10*time.Second)
			_, _ = p.exec(bg, Cmd{Argv: []string{"pkill", "-TERM", "-f", "/usr/local/bin/pats cache run"}, Root: true, Dir: "/"}, io.Discard, io.Discard)
			done()
			select {
			case <-run.done:
			case <-l.p.clock.After(cacheStopGrace):
			}
			run.stop(l.p.clock, l.p.t.followerGrace)
		}
		p.Close()
	}
	args := append([]string{"init", l.ref(img), p.inst(), "--project", lxdProject, "--storage", l.pool}, l.metaFlags()...)
	p.created = true
	if _, err := l.lxc(ctx, args...); err != nil {
		stop()
		return nil, fmt.Errorf("cache: %w", err)
	}
	if _, err := l.lxc(ctx, "config", "device", "add", p.inst(), "uplink0", "nic", "--project", lxdProject,
		"network="+uplink, "name=uplink0"); err != nil {
		stop()
		return nil, fmt.Errorf("cache: %w", err)
	}
	if cs.Dir != "" {
		// shifted, so a file has the same owner's number inside as out, and
		// the cache runs as the user's: what it writes is the user's.
		if _, err := l.lxc(ctx, "config", "device", "add", p.inst(), "store", "disk", "--project", lxdProject,
			"source="+cs.Dir, "path=/store", "shift=true"); err != nil {
			stop()
			return nil, fmt.Errorf("cache: bind %s (shift=true): %w", cs.Dir, err)
		}
	}
	if _, err := l.lxc(ctx, "start", p.inst(), "--project", lxdProject); err != nil {
		stop()
		return nil, fmt.Errorf("cache: %w", err)
	}
	if err := p.waitReady(ctx, true); err != nil {
		stop()
		return nil, fmt.Errorf("cache: %w", noRouteHint(err, uplink))
	}
	var out bytes.Buffer
	script := "install -d -m 0700 -o " + lxdProxyUser + " " + lxdCacheStore + " && ip -4 -o addr show dev uplink0"
	if cs.Dir != "" {
		script = "ip -4 -o addr show dev uplink0"
	}
	if code, err := p.exec(ctx, Cmd{Argv: []string{"sh", "-c", script}, Root: true, Dir: "/"}, &out, &out); err != nil || code != 0 {
		stop()
		return nil, fmt.Errorf("cache: set up its instance: %v %s", err, strings.TrimSpace(out.String()))
	}
	ip := uplinkAddr(out.String())
	if !ip.IsValid() {
		stop()
		return nil, fmt.Errorf("cache: %s has no address on %s: %s", p.name, uplink, strings.TrimSpace(out.String()))
	}
	var uid bytes.Buffer
	if code, err := p.exec(ctx, Cmd{Argv: probeProxyUser.argv(), Root: true, Dir: "/"}, &uid, io.Discard); err != nil || code != 0 {
		stop()
		return nil, fmt.Errorf("cache: proxy user: %v", err)
	}
	if p.uid, err = uidVerdict(uid.String()); err != nil {
		stop()
		return nil, fmt.Errorf("cache: proxy user: %w", err)
	}
	if cs.Dir != "" {
		p.uid, p.gid = strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	}
	pool, err := parsePool(l.o.EgressPool)
	if err != nil {
		stop()
		return nil, err
	}
	env := mergeEnv(l.o.Machine.chain().Env(), map[string]string{
		"PATS_CACHE_CONFIG":  cs.Config,
		"PATS_CACHE_CA_CERT": cs.CACert,
		"PATS_CACHE_CA_KEY":  cs.CAKey,
		"PATS_CACHE_LISTEN":  net.JoinHostPort(ip.String(), cachePort),
		"PATS_CACHE_STORE":   storeDir,
		"PATS_CACHE_REFUSE":  pool.String(),
	})
	if t := l.o.Machine.trust(); len(t) > 0 {
		f, err := os.CreateTemp("", "pats-cache-roots-")
		if err == nil {
			_, err = f.Write(t)
			f.Close()
			if err == nil {
				err = p.Push(ctx, f.Name(), lxdCacheRoots)
			}
			os.Remove(f.Name())
		}
		if err != nil {
			stop()
			return nil, fmt.Errorf("cache: roots: %w", err)
		}
		env["PATS_CACHE_ROOTS"] = lxdCacheRoots
	}
	log := cs.Log
	if log == nil {
		log = io.Discard
	}
	for i := 1; ; i++ {
		tag := newEnvTag()
		args, in := p.execArgs(Cmd{Argv: []string{"/usr/local/bin/pats", "cache", "run"}, Env: env, Dir: "/"}, nil, tag)
		if run, err = follow(l.r, in, log, args...); err != nil {
			stop()
			return nil, fmt.Errorf("cache: start: %w", err)
		}
		err = run.ready(l.p.clock, l.p.t.proxyReady)
		if err == nil {
			break
		}
		if i < envTries && strings.Contains(err.Error(), envLostMsg(tag)) {
			run.stop(l.p.clock, 0)
			continue
		}
		stop()
		return nil, fmt.Errorf("cache: %s: %w", p.name, err)
	}
	return &CacheService{Host: net.JoinHostPort(ip.String(), cachePort), CA: cs.CACert, stop: stop}, nil
}

// uplinkAddr reads the address out of `ip -4 -o addr show` output.
func uplinkAddr(out string) netip.Addr {
	f := strings.Fields(out)
	for i, w := range f {
		if w == "inet" && i+1 < len(f) {
			if p, err := netip.ParsePrefix(f[i+1]); err == nil {
				return p.Addr()
			}
		}
	}
	return netip.Addr{}
}

// localServer says whether the lxd server is this machine's own: the cli's
// remote for it is a unix socket.
func (l *lxd) localServer(ctx context.Context) (bool, error) {
	remote := l.o.Remote
	if remote == "" {
		var err error
		if remote, err = l.defaultRemote(ctx); err != nil {
			return false, err
		}
	}
	out, err := l.lxcIdem(ctx, "remote", "list", "--format", "csv")
	if err != nil {
		return false, err
	}
	for _, ln := range strings.Split(out, "\n") {
		f := strings.Split(ln, ",")
		if len(f) > 1 && strings.TrimSuffix(strings.TrimSpace(f[0]), " (current)") == remote {
			return strings.HasPrefix(f[1], "unix:"), nil
		}
	}
	return false, fmt.Errorf("lxd remote %q is not listed", remote)
}
