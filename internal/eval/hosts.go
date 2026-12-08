package eval

import (
	"context"
	"io"
	"strings"

	"github.com/lczyk/pats/internal/config"
	"github.com/lczyk/pats/src/sandbox"
)

// imageHost, puller, builder, and host are narrow subsets of sandbox.Driver
// for eval's image, build, and preflight operations. see sandbox.Driver for
// method semantics.
type imageHost interface {
	Target(ctx context.Context) (sandbox.Target, error)
	Resolve(ctx context.Context, ref string) (sandbox.Image, error)
	Stamps(ctx context.Context, id string, clis []string) (map[string]string, error)
}

type puller interface {
	imageHost
	Images(ctx context.Context) (map[string]bool, error)
	Pull(ctx context.Context, ref string, force bool, log io.Writer) (sandbox.Image, bool, error)
}

type builder interface {
	puller
	Build(ctx context.Context, spec sandbox.BuildSpec, log io.Writer) (sandbox.Image, string, bool, error)
	ProxyImage(ctx context.Context, ref string, force bool, log io.Writer) (sandbox.Image, bool, error)
	Arch(ctx context.Context, base string) (string, error)
}

type host interface {
	builder
	Upstream(ctx context.Context, ref string) (string, error)
	CPUs(ctx context.Context) int
}

// hostFor opens the driver for a sandbox's place; swappable in tests.
var hostFor = func(sb config.Sandbox) (host, error) {
	d, err := sandbox.Open(placeOptions(sb))
	if err != nil {
		return nil, err
	}
	return d, nil
}

func placeOptions(sb config.Sandbox) sandbox.Options {
	return sandbox.Options{Driver: sb.Driver, Remote: sb.Remote, VM: sb.VM, ImageCache: sb.ImageCache}.WithEnv()
}

// newSandbox constructs a sandbox for a place; swappable in tests.
var newSandbox = func(o sandbox.Options, s sandbox.SandboxOptions) (sandbox.Sandbox, error) {
	d, err := sandbox.Open(o)
	if err != nil {
		return nil, err
	}
	return d.Sandbox(s)
}

// stepLog is a build log that also reports its steps: each "==> " line
// to step, each "==> warning: " line to warn.
type stepLog struct {
	w          io.Writer
	step, warn func(msg string)
	partial    []byte
}

func (s *stepLog) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	s.partial = append(s.partial, p...)
	for {
		line, rest, ok := strings.Cut(string(s.partial), "\n")
		if !ok {
			break
		}
		s.partial = []byte(rest)
		if msg, ok := strings.CutPrefix(line, "==> warning: "); ok {
			s.warn(msg)
		} else if msg, ok := strings.CutPrefix(line, "==> "); ok {
			s.step(msg)
		}
	}
	return n, err
}

// warnUnboxed warns once per used sandbox when agents run unsandboxed on the
// host or when security.nesting duplicates what nested already configures.
func warnUnboxed(cfg *config.Config, pairs []config.TestPair, lg logw) {
	used := usedSandboxes(cfg, pairs)
	for _, sb := range cfg.Sandboxes {
		if used[sb.Name] && sandbox.TraitsOf(sb.Driver).Unboxed {
			lg.warn("sandbox %q runs agents on this machine, unsandboxed (sand-not-boxed); egress is advisory", sb.Name)
		}
		if _, raw := sb.Config["security.nesting"]; used[sb.Name] && raw && sb.Nested.Run != "" && !sb.VM {
			lg.warn("sandbox %q: nested: %s sets security.nesting itself; the config key can go", sb.Name, sb.Nested.Run)
		}
	}
}
