package eval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lczyk/assert"
	"github.com/lczyk/assert/require"
)

func TestLockCacheDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "c")
	unlock, err := lockCacheDir(dir)
	require.NoError(t, err)
	st, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, st.Mode().Perm(), os.FileMode(0o700))
	// a second invocation is refused, not made to wait.
	_, err = lockCacheDir(dir)
	assert.Error(t, err, "another pats command is using")
	unlock()
	unlock2, err := lockCacheDir(dir)
	require.NoError(t, err)
	unlock2()
}

func TestLockCacheDirRefusesALink(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(dir, "elsewhere"), filepath.Join(dir, "lock")))
	_, err := lockCacheDir(dir)
	assert.Error(t, err, "its lock")
}

func TestOwnedByUser(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hello")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	assert.NoError(t, ownedByUser(p))
	_, err := os.Stat(p)
	assert.That(t, os.IsNotExist(err), "the hello file stays")
	err = ownedByUser(p)
	assert.That(t, err != nil && strings.Contains(err.Error(), "wrote no"), "got %v", err)
}

func TestLockCacheDirRefusesOthersWrite(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o777))
	_, err := lockCacheDir(dir)
	assert.Error(t, err, "writable by others")
}
