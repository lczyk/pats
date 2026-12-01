package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"

	"github.com/lczyk/pats/src/sandbox/cache"
	"github.com/lczyk/pats/src/sandbox/proxy"
)

// CacheCommand groups the cache proxy subcommands.
type CacheCommand struct {
	Run CacheRunCommand `command:"run" description:"serve the cache: the run's entrypoint for it, and standalone use"`
}

// CacheRunCommand serves the cache. with --policy it is one scope, that file's
// list; with no flags it is the form pats starts, its config by env.
type CacheRunCommand struct {
	Policy       string `long:"policy" description:"a cache: list, verbatim: one scope, no token asked for"`
	Dir          string `long:"dir" description:"the store (env PATS_CACHE_STORE; default a temp dir removed when the cache stops)"`
	Listen       string `long:"listen" description:"listen address (env PATS_CACHE_LISTEN; default 127.0.0.1:8081 with --policy, else :8081)"`
	Log          string `long:"log" description:"log path, one json line per request an entry covered (default stdout)"`
	AllowPrivate bool   `long:"allow-private" description:"with --policy: dial private, loopback and link-local targets"`
	CACert       string `long:"ca-cert" description:"CA cert for the hosts a url entry terminates: a pem file, or the pem itself (env PATS_CACHE_CA_CERT)"`
	CAKey        string `long:"ca-key" description:"its key (env PATS_CACHE_CA_KEY)"`
}

func (c *CacheRunCommand) Execute(args []string) error {
	var o cache.Options
	switch {
	case c.Policy != "":
		data, err := os.ReadFile(c.Policy)
		if err != nil {
			return err
		}
		var entries []cache.RawEntry
		if err := yaml.Unmarshal(data, &entries); err != nil {
			return fmt.Errorf("%s: %w", c.Policy, err)
		}
		o.Config = cache.Config{Mark: "standalone", Policies: map[string]cache.Policy{"policy": {Entries: entries, AllowPrivate: c.AllowPrivate}}}
	default:
		raw := os.Getenv("PATS_CACHE_CONFIG")
		if raw == "" {
			return errors.New("no --policy, and no PATS_CACHE_CONFIG")
		}
		if err := json.Unmarshal([]byte(raw), &o.Config); err != nil {
			return fmt.Errorf("PATS_CACHE_CONFIG: %w", err)
		}
		if o.Config.Secret == "" {
			return errors.New("PATS_CACHE_CONFIG has no secret")
		}
	}
	for _, r := range strings.Split(os.Getenv("PATS_CACHE_REFUSE"), ",") {
		if r = strings.TrimSpace(r); r == "" {
			continue
		}
		pfx, err := netip.ParsePrefix(r)
		if err != nil {
			return fmt.Errorf("PATS_CACHE_REFUSE %q: %w", r, err)
		}
		o.Config.Refuse = append(o.Config.Refuse, pfx)
	}
	o.Config.CACert = firstOf(c.CACert, os.Getenv("PATS_CACHE_CA_CERT"))
	o.Config.CAKey = firstOf(c.CAKey, os.Getenv("PATS_CACHE_CA_KEY"))
	if r := os.Getenv("PATS_CACHE_ROOTS"); r != "" {
		if !strings.Contains(r, "-----BEGIN") {
			b, err := os.ReadFile(r)
			if err != nil {
				return fmt.Errorf("PATS_CACHE_ROOTS: %w", err)
			}
			r = string(b)
		}
		o.Config.Roots = r
	}
	o.Listen = firstOf(c.Listen, os.Getenv("PATS_CACHE_LISTEN"))
	if o.Listen == "" && c.Policy != "" {
		// standalone, no token is asked for: this machine's alone unless
		// --listen says otherwise.
		o.Listen = "127.0.0.1:8081"
	}
	o.Dir = firstOf(c.Dir, os.Getenv("PATS_CACHE_STORE"))
	if o.Dir == "" {
		d, err := os.MkdirTemp("", "pats-cache-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(d)
		o.Dir = d
	}
	chain, err := proxy.ChainFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	o.Chain = chain
	var log io.Writer = os.Stdout
	if c.Log != "" {
		f, err := os.OpenFile(c.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		log = f
	}
	o.Log, o.Ready = log, os.Stderr
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return cache.Serve(ctx, o)
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
