package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// Driver is one execution backend (docker, podman, lxd, bwrap, or host),
// bound to a single target (e.g. one lxd remote). see
// docs/spec/sandbox-seams.md, "drivers".
type Driver interface {
	// Target names the place in a pin file, with the daemon id and server
	// version when available.
	Target(ctx context.Context) (Target, error)
	// CPUs returns the backend's cpu count for -j auto, or 0 when unknown.
	CPUs(ctx context.Context) int

	// Resolve returns the image named by ref, wrapping ErrNoImage if absent.
	Resolve(ctx context.Context, ref string) (Image, error)
	// Images returns every image id held by the backend, tagged or not.
	Images(ctx context.Context) (map[string]bool, error)
	// Pull ensures ref is present, fetching when absent or forced.
	Pull(ctx context.Context, ref string, force bool, log io.Writer) (img Image, fetched bool, err error)
	// Build builds one layer (or reuses an identical cached build) and
	// returns the resolved base used for its key.
	Build(ctx context.Context, spec BuildSpec, log io.Writer) (img Image, base string, built bool, err error)
	// ProxyImage ensures the egress proxy is present: pulled from ref
	// (containers), built (lxd), or forwarder binary fetched from ref (bwrap).
	ProxyImage(ctx context.Context, ref string, force bool, log io.Writer) (img Image, fetched bool, err error)
	// Stamps returns the versions of the requested clis present in image id.
	Stamps(ctx context.Context, id string, clis []string) (map[string]string, error)
	// RemoveImage removes image id; an image in use errors, while a missing
	// image is a no-op.
	RemoveImage(ctx context.Context, id string) error
	// Upstream returns the current upstream id or digest for ref.
	Upstream(ctx context.Context, ref string) (string, error)
	// Arch returns the harness cli architecture (amd64 or arm64) for an image
	// built on base: the base image's arch under container engines (which may
	// emulate), the server's under lxd, or the local host's under bwrap.
	Arch(ctx context.Context, base string) (string, error)

	Sandbox(o SandboxOptions) (Sandbox, error)

	// Runs returns unjudged per-run resources held by the backend (see Clean).
	Runs(ctx context.Context) ([]RunRecord, error)
	// Remove deletes one run resource; an already-missing resource is a no-op.
	Remove(ctx context.Context, r Resource) error
}

// ImageUsage is what lxd's server records of an image's use; a container
// daemon records none, and init judges container images by the projects'
// pins instead.
type ImageUsage interface {
	Usage(ctx context.Context, id string) (ImageUse, error)
}

// ImageUse is what decides whether an lxd image may go: when an instance
// was last made from it (zero: never), when it was uploaded, and whether a
// run holds it under a run-private alias (pats-img-<key>-<token>) between
// publish and claim.
type ImageUse struct {
	LastUsed, Uploaded time.Time
	RunPrivate         bool
}

// Target is where a driver's images live, as a pin file names it.
type Target struct {
	Key     string // docker:<context>, podman:<connection>, lxd:<remote>
	Daemon  string // the daemon answering, "" where Key says it all
	Version string // the server's version, where it says
}

// Image is one image on a driver's place.
type Image struct {
	ID     string // a container image id, an lxd fingerprint
	Name   string // the ref it was asked for, "" when none
	Digest string // the registry digest of Name's repository, containers only
	Repo   string // the repository Digest belongs to
}

// ErrNoImage is what Resolve and Usage wrap when the image is not there, as
// opposed to a failure to ask.
var ErrNoImage = errors.New("no such image")

// BuildSpec is one layer init builds: a dockerfile and its context
// (containers), or provision material and argv run as root on Base.
type BuildSpec struct {
	// Base is the image the layer is provisioned on: an image ref (lxd:
	// ubuntu:26.04 or a pats-img- alias). "" on a container driver is the
	// pats sandbox, through SandboxImage.
	Base     string
	Material string   // a host dir at ProvisionMount while Argv runs, its bin/ first on PATH
	Argv     []string // the provision step
	// Dir and Dockerfile are a container build's context, instead of the
	// above.
	Dir, Dockerfile string
	// SandboxImage is the pats sandbox image, asked for only when the
	// build uses it (PATS_SANDBOX).
	SandboxImage func() string
	// Stamp is the clis whose versions an lxd build records on its image.
	Stamp []string
	// Harness is the clis placed in the image, each from its fetched
	// artefact, over the base and under the provision step.
	Harness []Placed
	// Role (sandbox | project | proxy) and Sandbox are recorded on an lxd
	// image as pats.role and pats.sandbox, for people listing images.
	Role, Sandbox string
	// Force builds even when an image of the key exists, and points the
	// key at the new one.
	Force bool
	// Limits and Nested are the sandbox's: an lxd vm builder for a
	// sandbox with nested: vms runs under its limits and is probed before
	// the provision step.
	Limits Limits
	Nested Nested
	// Progress and Warn, when set, get each build step and warning as they
	// happen; the log gets them too.
	Progress func(msg string)
	Warn     func(msg string)
}

// Placed is one cli a build places: its artefact, and the fetched file of it
// in the cache.
type Placed struct {
	Artefact Artefact
	File     string
}

// placeArch is a go arch pats places harness clis for, or an error naming one
// it does not.
func placeArch(arch string) (string, error) {
	switch arch {
	case "amd64", "arm64":
		return arch, nil
	case "x86_64":
		return "amd64", nil
	case "aarch64":
		return "arm64", nil
	}
	return "", fmt.Errorf("no harness cli is published for %s (amd64 and arm64 are)", arch)
}

// TreeHost is a place whose images hold no placed cli: it keeps each cli's
// tree beside them, and stacks the ones a sandbox names over its image as a
// session starts (bwrap, which builds no image).
type TreeHost interface {
	// PlaceTrees makes each placed cli's tree present, unpacked once, and
	// returns their ids in order.
	PlaceTrees(ctx context.Context, placed []Placed) ([]string, error)
	// MissingTree is the first of ids that is not there, or that is no
	// tree's id at all; ok is false when all are.
	MissingTree(ids []string) (id string, ok bool)
	// StampsOver are the versions of clis in a session of image id with
	// trees over it: what a sandbox of the two would run.
	StampsOver(ctx context.Context, id string, trees, clis []string) (map[string]string, error)
}

// SandboxOptions are what one sandbox needs on top of its place.
type SandboxOptions struct {
	Image string // a container image, or an lxd image alias or fingerprint
	// Trees are the harness trees stacked over the image, by id, on a place
	// that keeps them beside its images (TreeHost).
	Trees  []string
	Limits Limits
	// ProxyImage is the egress proxy image a run uses as is (lxd): a
	// fingerprint or alias in the pats project. "" -> built on demand.
	ProxyImage string
	Profiles   []string          // lxd: in the pats project
	Config     map[string]string // lxd: instance config, passed through
	Nested     Nested            // what the agent may start inside (lxd)
}

// OpenTarget is the driver of the place a pin file's target names
// (docker:<context>, lxd:<remote>, bwrap:<host>), as it answers now. ok is
// false for a target this process cannot reach as named: an unknown kind,
// or another context, connection or daemon answering than the pin was made
// against.
func OpenTarget(ctx context.Context, target, daemon string) (d Driver, ok bool) {
	kind, rest, _ := strings.Cut(target, ":")
	def, ok := drivers[kind]
	if !ok || def.reopen == nil {
		return nil, false
	}
	return def.reopen(ctx, target, rest, daemon)
}

// Place is one place pats may have left things in, and a name for it.
type Place struct {
	Name    string
	Options Options
}

// Places are the places to sweep: the engines and lxd remotes named, or with
// neither named, every engine whose cli is on PATH and the default lxd
// remote when lxc is.
func Places(drivers, remotes []string) []Place {
	var out []Place
	if drivers == nil {
		for _, d := range Engines() {
			if _, err := exec.LookPath(d); err == nil {
				out = append(out, Place{d, Options{Driver: d}.WithEnv()})
			}
		}
		if remotes == nil {
			if _, err := exec.LookPath("lxc"); err == nil {
				remotes = []string{""}
			}
		}
	}
	for _, d := range drivers {
		out = append(out, Place{d, Options{Driver: d}.WithEnv()})
	}
	for _, r := range remotes {
		name := LXDDriver
		if r != "" {
			name += " " + r
		}
		out = append(out, Place{name, Options{Driver: LXDDriver, Remote: r}.WithEnv()})
	}
	return out
}

// Open is the driver o names, on this process.
func Open(o Options) (Driver, error) {
	return newDriver(defaultProcess, nil, o)
}

// newDriver is the driver o names on p, running its cli through r (nil:
// the driver's own cli).
func newDriver(p *process, r runner, o Options) (Driver, error) {
	if o.Driver == "" {
		return nil, errors.New("sandbox: empty driver")
	}
	def, ok := drivers[o.Driver]
	if !ok {
		return nil, fmt.Errorf("sandbox: unknown driver %q", o.Driver)
	}
	return def.open(p, r, o), nil
}

// engineRunner runs o's container cli, aimed where o says through the
// environment its engine reads (podman's overrides).
func engineRunner(o Options) runner {
	r := execRunner{bin: o.Driver, waitDelay: 10 * time.Second}
	if env := engines[o.Driver].env; env != nil {
		r.env = env(o)
	}
	return r
}

// Shutdown ends this process's leases across all drivers (host lease file and
// lxd server markers) and retries deferred lxd deletions. a crash skips this,
// leaving `pats clean` to sweep once the lease goes stale.
func Shutdown() { defaultProcess.shutdown() }

// notFound reports whether a cli error means the requested object is absent.
func notFound(err error) bool {
	m := strings.ToLower(err.Error())
	if strings.Contains(m, "executable file not found") {
		return false // missing cli binary says nothing about the image
	}
	return strings.Contains(m, "no such image") || strings.Contains(m, "image not known") ||
		strings.Contains(m, "not found")
}

func noImage(err error) error {
	if err != nil && notFound(err) && !errors.Is(err, ErrNoImage) {
		return fmt.Errorf("%w: %w", ErrNoImage, err)
	}
	return err
}
