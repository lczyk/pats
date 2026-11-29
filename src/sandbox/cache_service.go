package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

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
}

// CacheService is a running cache: where the sandboxes of its place reach
// it, and how it stops.
type CacheService struct {
	Host string // host:port, as a sandbox of the place dials it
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
// proxy the cache chains through may inspect tls.
func (s *CacheService) Upstream(user, password string, machine *MachineProxy) (*MachineProxy, error) {
	u := &url.URL{Scheme: "http", Host: s.Host, User: url.UserPassword(user, password)}
	// a server the agent starts in its own sandbox is not the cache's to dial.
	c, err := proxy.NewChain(u.String(), u.String(), "localhost,127.0.0.1,::1")
	if err != nil {
		return nil, err
	}
	return &MachineProxy{Chain: c, Trust: machine.trust()}, nil
}

// CacheRunner is a driver that can run a place's cache.
type CacheRunner interface {
	StartCache(ctx context.Context, cs CacheStart) (*CacheService, error)
}

// cachePort is where the cache listens in its container or instance.
const cachePort = "8081"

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
	name := namePrefix + "cache-" + cs.ID
	store, err := c.p.mkTemp(namePrefix + "cache-")
	if err != nil {
		return nil, err
	}
	img := cs.Image
	if img == "" {
		img, _ = ProxyImage("")
	}
	var logs *follower
	stop := func() {
		_, _ = c.docker(context.Background(), "rm", "-f", name)
		if logs != nil {
			logs.stop(c.p.clock, c.p.t.followerGrace)
		}
		RemoveTemp(store)
	}
	args := []string{"run", "-d", "--rm", "--name", name, "--network", c.defaultNetwork(),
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
	env := mergeEnv(c.o.Machine.chain().Env(), map[string]string{
		"PATS_CACHE_CONFIG": cs.Config,
		"PATS_CACHE_LISTEN": ":" + cachePort,
		"PATS_CACHE_STORE":  "/store",
	})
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
	ip := strings.TrimSpace(strings.Fields(out + " ")[0])
	if err != nil || net.ParseIP(ip) == nil {
		stop()
		return nil, errors.Join(fmt.Errorf("cache: %s has no address on %s", name, c.defaultNetwork()), err)
	}
	return &CacheService{Host: net.JoinHostPort(ip, cachePort), stop: stop}, nil
}
