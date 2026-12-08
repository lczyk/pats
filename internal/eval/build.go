package eval

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lczyk/pats/images"
	"github.com/lczyk/pats/internal/config"
	"github.com/lczyk/pats/src/sandbox"
)

// usedSandboxes returns the set of sandbox names referenced by pairs (both
// agent sandboxes and task step sandboxes). unresolvable references are
// skipped here so their errors surface later (per-pair or per-agent for agent
// sandboxes, and globally in preflight for step sandboxes).
func usedSandboxes(cfg *config.Config, pairs []config.TestPair) map[string]bool {
	agents := index(cfg.Agents, func(a config.Agent) string { return a.Name })
	tasks := index(cfg.Tasks, func(t config.Task) string { return t.Name })
	used := map[string]bool{}
	for _, p := range pairs {
		if name, err := cfg.ResolveSandbox(agents[p.Agent]); err == nil {
			used[name] = true
		}
		if t, ok := tasks[p.Task]; ok && t.StepSandbox != "" {
			if name, err := cfg.One("sandbox", t.StepSandbox); err == nil {
				used[name] = true
			}
		}
	}
	return used
}

// scorerStepSandboxes returns the step sandboxes used by scorers in suites.
func scorerStepSandboxes(cfg *config.Config, suites []string) (map[string]bool, error) {
	sps, err := cfg.ExpandScorePairs(suites...)
	if err != nil {
		return nil, err
	}
	scorers := index(cfg.Scorers, func(s config.Scorer) string { return s.Name })
	out := map[string]bool{}
	for _, sp := range sps {
		if sc := scorers[sp.Scorer]; sc.StepSandbox != "" {
			if name, err := cfg.One("sandbox", sc.StepSandbox); err == nil {
				out[name] = true
			}
		}
	}
	return out, nil
}

// provisions reports whether a sandbox makes its image from base / provision.
func provisions(sb config.Sandbox) bool {
	return sb.Base != "" || sb.Provision != ""
}

// buildLog is where a build or pull writes: its log, and under -vv the
// terminal too.
func (o Options) buildLog(log io.Writer) io.Writer {
	if s := o.stream(); s != nil {
		return io.MultiWriter(log, s)
	}
	return log
}

// lxdImage builds an lxd sandbox image on h, logging to logPath. with no base,
// it builds pats's own sandbox layer on ubuntu first, then the project's
// provision layer on top. layers holds intermediate layer fingerprints bottom
// first; upstream maps each remote base ref to the fingerprint built against.
func lxdImage(ctx context.Context, h builder, sb config.Sandbox, placed []sandbox.Placed, clis []string, opts Options, logPath string, force bool) (img sandbox.Image, layers []string, built bool, upstream map[string]string, err error) {
	upstream = map[string]string{}
	based := func(ref, fp string) {
		if strings.Contains(ref, ":") && !strings.HasPrefix(ref, "pats-img-") {
			upstream[ref] = fp
		}
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return img, nil, false, nil, err
	}
	logF, err := os.Create(logPath)
	if err != nil {
		return img, nil, false, nil, err
	}
	defer logF.Close()
	log := opts.buildLog(logF)
	lg := logw{opts.Out, opts.Color, opts.Verbose}
	progress := func(msg string) { lg.detail("sandbox %q: %s", sb.Name, msg) }
	warn := func(msg string) { lg.warn("sandbox %q: %s", sb.Name, msg) }
	fail := func(err error) error {
		return fmt.Errorf("%w%s\n(full log: %s)", err, sandbox.LogTail(fileTail(logPath, 64<<10)), relToCwd(logPath))
	}
	// build pats's own layer first when using the default base or placing harness clis.
	base, anyBuilt := sb.Base, false
	if base == "" || len(placed) > 0 {
		own := sandbox.BuildSpec{Base: base, Progress: progress, Warn: warn, Role: "sandbox", Sandbox: sb.Name, Force: force,
			Harness: placed, Stamp: clis, Limits: driverLimits(sb.Limits), Nested: sb.Nested.Driver()}
		if base == "" {
			material, argv, err := stageMaterial(sb.Driver, opts.ConfigDir, images.ProvisionSandbox, sandbox.ProvisionMount)
			if err != nil {
				return img, nil, false, nil, err
			}
			defer sandbox.RemoveTemp(material)
			own.Base, own.Material, own.Argv = lxdSandboxBase, material, argv
		}
		layer, fp, b, err := h.Build(ctx, own, log)
		if err != nil {
			return img, nil, false, nil, fail(err)
		}
		based(own.Base, fp)
		base, anyBuilt = layer.Name, b
		layers = append(layers, layer.ID)
		img = layer
	}
	spec := sandbox.BuildSpec{Base: base, Progress: progress, Warn: warn, Role: "project", Sandbox: sb.Name, Force: force, Stamp: clis,
		Limits: driverLimits(sb.Limits), Nested: sb.Nested.Driver()}
	if sb.Provision != "" {
		material, argv, err := stageMaterial(sb.Driver, opts.ConfigDir, sb.Provision, sandbox.ProvisionMount)
		if err != nil {
			return img, nil, false, nil, err
		}
		defer sandbox.RemoveTemp(material)
		spec.Material, spec.Argv = material, argv
	} else if len(layers) > 0 {
		// no project layer: the pats sandbox layer is the image.
		return img, nil, anyBuilt, upstream, nil
	}
	img, fp, built, err := h.Build(ctx, spec, log)
	if err != nil {
		return img, nil, false, nil, fail(err)
	}
	based(base, fp)
	return img, layers, built || anyBuilt, upstream, nil
}

// fileTail is up to n bytes off the end of a file, "" when it can't be read.
func fileTail(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > n {
		if _, err := f.Seek(-n, io.SeekEnd); err != nil {
			return ""
		}
	}
	b, _ := io.ReadAll(io.LimitReader(f, n))
	return string(b)
}

// lxdSandboxBase is what the pats sandbox is provisioned on under lxd: the
// release the published docker sandbox image is built from.
const lxdSandboxBase = "ubuntu:26.04"

// resolveBuildSpec resolves a sandbox build spec (relative to configDir) into
// (context dir, dockerfile path). a directory uses its Dockerfile; a file uses
// its parent directory as context.
func resolveBuildSpec(configDir, spec string) (ctxDir, dockerfile string, err error) {
	p := spec
	if !filepath.IsAbs(p) {
		p = filepath.Join(configDir, p)
	}
	fi, err := os.Stat(p)
	if err != nil {
		return "", "", fmt.Errorf("build context: %w", err)
	}
	if fi.IsDir() {
		return p, filepath.Join(p, "Dockerfile"), nil
	}
	return filepath.Dir(p), p, nil
}

// dockerSnapReach says why the docker snap's cli cannot read a build context
// at dir, nil when it can: the cli is confined to the user's home, less the
// hidden directories at its top and other snaps' data.
func dockerSnapReach(dir, home string) error {
	why := ""
	rel, err := filepath.Rel(resolved(home), resolved(dir))
	top, _, _ := strings.Cut(rel, string(filepath.Separator))
	switch {
	case home == "" || err != nil || rel == ".." || strings.HasPrefix(rel, "../"):
		why = "not under the home"
	case strings.HasPrefix(top, ".") && top != ".":
		why = "in a hidden directory at the top of the home"
	case top == "snap" && !within(filepath.Join("snap", "docker"), rel):
		why = "in another snap's data"
	default:
		return nil
	}
	return fmt.Errorf("the build context %s is %s, where the docker snap's cli cannot read it: keep it under the home and not in a hidden directory there", dir, why)
}

// proxyImageID names the sidecar image a proxy-mode sandbox ran: its registry
// digest (repo@sha256:...) when it was pulled, else the local image id (a
// locally built image has no registry digest). "" when neither can be read.
func proxyImageID(ctx context.Context, sb config.Sandbox) string {
	if !sb.IsContainer() {
		return ""
	}
	h, err := hostFor(sb)
	if err != nil {
		return ""
	}
	img, err := h.Resolve(ctx, sb.ProxyImage)
	switch {
	case err != nil:
		return ""
	case img.Digest != "":
		return img.Repo + "@" + img.Digest
	}
	return img.ID
}

func driverLimits(l config.Limits) sandbox.Limits {
	return sandbox.Limits{CPU: l.CPU, Memory: l.Memory, Disk: l.Disk}
}
