package sandbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// MkTemp creates a temp dir under CacheDir suitable for bind-mounting into a
// sandbox. it avoids /tmp because confined daemons (notably the docker snap)
// run in their own mount namespace and cannot see host /tmp, whereas they do
// share $HOME. dirs the docker snap cli opens itself come from MkTempFor
// (see cliroot.go). the caller removes the dir.
//
// NOTE: if XDG_CACHE_HOME points outside $HOME, confined daemons hit the same
// mount-namespace issue -- unset it to fix. fully remote daemons with no
// shared fs are out of scope.
//
// a sibling <dir>.owner holds this process's run token so `pats clean` can
// judge liveness via the run's lease; it sits outside because the dir is often
// bind-mounted as the agent's workdir.
func MkTemp(prefix string) (string, error) {
	return defaultProcess.mkTemp(prefix)
}

func (p *process) mkTemp(prefix string) (string, error) {
	if err := p.holdLease(); err != nil {
		return "", err
	}
	home, err := p.home()
	if err != nil {
		return "", err
	}
	base := filepath.Join(home, "tmp")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(base, prefix)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(dir+ownerSuffix, []byte(p.token), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// RemoveTemp removes a MkTemp dir and its owner file.
func RemoveTemp(dir string) error {
	err := removeTree(dir)
	_ = os.Remove(dir + ownerSuffix)
	if inCLIRoot(dir) {
		// the client's dir in the docker snap's data goes once empty.
		_ = os.Remove(filepath.Dir(dir))
	}
	return err
}

// ownerSuffix names the owner file beside each MkTemp dir.
const ownerSuffix = ".owner"

// processAlive asks the kernel whether pid exists: signal 0 delivers nothing
// but still checks. EPERM means it exists under another user.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// TempRoot is the directory MkTemp creates its dirs in.
func TempRoot() (string, error) {
	cache, err := CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "tmp"), nil
}

// removeTree removes p, making what is under it writable first: an unpacked
// image has read-only dirs, and overlayfs leaves its work dir mode 000.
func removeTree(p string) error {
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	// a dir is visited before it is read, so its chmod comes first.
	_ = filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(q, 0o700)
		}
		return nil
	})
	return os.RemoveAll(p)
}
