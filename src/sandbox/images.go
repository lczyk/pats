package sandbox

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/lczyk/pats/internal/version"
)

// pats publishes two images per release, tagged v<version> by
// publish_images.yml: the default sandbox (harness clis on ubuntu) and the
// egress proxy (src/sandbox/proxy, speaking the PATS_EGRESS_* env protocol).
// :latest tracks the newest stable release.
const (
	patsRegistry = "ghcr.io/lczyk/pats"
	sandboxRepo  = patsRegistry + "/sandbox"
	proxyRepo    = patsRegistry + "/egress-proxy"
)

// SandboxImage resolves the default sandbox image; see publishedImage.
func SandboxImage(configured string) (image, warn string) {
	return publishedImage(sandboxRepo, configured, "set image: to pin")
}

// ProxyImage resolves a sandbox's egress proxy image; see publishedImage.
func ProxyImage(configured string) (image, warn string) {
	return publishedImage(proxyRepo, configured, "set a sandbox proxy-image to pin")
}

// publishedImage resolves one of pats's published images. a configured ref
// wins; otherwise release builds pin to repo:v<version> because the proxy
// protocol and sandbox cli set are coupled to the binary. non-release builds
// (dev, dirty, unset) fall back to :latest with a warning naming hint.
// a leading v is stripped before checking so manual version overrides still
// pin on release builds.
func publishedImage(repo, configured, hint string) (image, warn string) {
	if configured != "" {
		return configured, ""
	}
	v := strings.TrimPrefix(version.Info.Version, "v")
	if !releaseVersion(v) {
		return repo + ":latest", fmt.Sprintf("pats version %q is not a release; using %s:latest, which may not match this build (%s)", version.Info.Version, repo, hint)
	}
	return repo + ":v" + v, ""
}

// releaseBuild says whether this binary is a tagged install of a release:
// no vcs stamp, a release-shaped version. a clone build counts as dev even
// at its tag.
func releaseBuild() bool {
	return version.Info.CommitSHA == "" && IsRelease(version.Info.Version)
}

// IsRelease reports whether v (a leading v allowed) is a tagged release
// version, one with published images.
func IsRelease(v string) bool { return releaseVersion(strings.TrimPrefix(v, "v")) }

// releaseVersion reports whether bare semver v (X.Y.Z, optionally with an
// alpha, beta, or rc pre-release) has a published v<version> image.
func releaseVersion(v string) bool {
	core, pre, _ := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if !digits(p) {
			return false
		}
	}
	return pre == "" || preRelease.MatchString(pre)
}

var preRelease = regexp.MustCompile(`^(alpha|beta|rc)\.?[0-9]*$`)

func digits(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}
