package cache

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Head is what is kept of an answer beside its body: what the origin said of
// the object, and how it came to be here.
type Head struct {
	Status  int         `json:"status"`
	Header  http.Header `json:"header"`
	Size    int64       `json:"size"`
	URL     string      `json:"url"`      // where it was fetched from
	Stored  time.Time   `json:"stored"`   // when
	FetchMS int64       `json:"fetch_ms"` // how long the whole fetch took
	Mark    string      `json:"mark"`     // the invocation that last fetched or checked it
	// Kind is the namespace of the kind that named it, Name the name, Fixed
	// whether the name is for these bytes forever, Verified whether they
	// matched a digest known for them (docs/spec/cache-kinds.md).
	Kind     string `json:"kind,omitempty"`
	Name     string `json:"name,omitempty"`
	Fixed    bool   `json:"fixed,omitempty"`
	Verified bool   `json:"verified,omitempty"`
	Digest   string `json:"digest,omitempty"` // what it was verified against
}

// Object is a stored object, open for reading. the caller closes it.
type Object struct {
	Head Head
	Body *io.SectionReader
	f    *os.File
}

func (o *Object) Close() error { return o.f.Close() }

// Store keeps objects, one file each: the body, the head as json, the
// head's length in 8 bytes. a file is written under tmp/ and renamed into place whole, so a
// reader sees an object whole or not at all.
type Store struct {
	Dir string

	dmu   sync.Mutex
	books map[string]*digestBook // learned digests, by kind namespace
}

// name is an object's file name: a hash of its key, so any key is one name.
func name(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (s *Store) path(key string) string {
	n := name(key)
	return filepath.Join(s.Dir, "o", n[:2], n)
}

func (s *Store) tmpDir() string { return filepath.Join(s.Dir, "tmp") }

// Open makes the store's directories. clean empties tmp/ of what a killed
// cache left, regular files only, no link followed: only for a store no other
// cache shares, since a shared one's tmp/ holds the others' fetches and holds
// and is cleaned once by the lead (Serving).
func (s *Store) Open(clean bool) error {
	for _, d := range []string{s.tmpDir(), filepath.Join(s.Dir, "o")} {
		if err := realDir(d); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.tmpDir(), 0o700); err != nil {
		return err
	}
	if clean {
		if err := Clean(s.Dir); err != nil {
			return err
		}
	}
	return os.MkdirAll(filepath.Join(s.Dir, "o"), 0o700)
}

// realDir refuses a store's own subdirectory that is a link or no directory:
// the store would write wherever it points. a missing one is made after.
func realDir(d string) error {
	st, err := os.Lstat(d)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is a link or no directory", d)
	}
	// another user who may write in it can swap a hold's file or a fetch's.
	if st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by others (%v)", d, st.Mode().Perm())
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && !ownerOK(int(sys.Uid), os.Getuid()) {
		return fmt.Errorf("%s is not the cache's user's (uid %d)", d, sys.Uid)
	}
	return nil
}

// ownerOK says whether a store directory owned by uid is one the cache, run
// as me, may use. root's is: another user cannot make one, and Docker
// Desktop's bind mounts report root for a directory that is the user's.
func ownerOK(uid, me int) bool { return uid == me || uid == 0 }

// Clean removes the regular files under dir's tmp/, following no link.
func Clean(dir string) error {
	tmp := filepath.Join(dir, "tmp")
	if err := realDir(tmp); err != nil {
		return err
	}
	ents, err := os.ReadDir(tmp)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range ents {
		if e.Type().IsRegular() {
			if err := os.Remove(filepath.Join(tmp, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Hold takes key's hold against the other caches sharing the store, waiting
// for it: a flock on a file under tmp/ named by the key's hash. the kernel
// lets go of it when its holder dies.
func (s *Store) Hold(key string) (release func(), err error) {
	f, err := os.OpenFile(filepath.Join(s.tmpDir(), "hold-"+name(key)), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// ErrStillServing is a shared store a cache of an earlier invocation still
// serves from: a pats that was killed, whose caches outlived it.
var ErrStillServing = errors.New("a cache of an earlier pats command still serves from this directory: stop it (docker ps, lxc list) first")

// Serving takes the hold every cache of a shared store keeps on its
// serving file. the lead takes it alone first, which a live cache refuses,
// cleans tmp/ and then shares it.
func (s *Store) Serving(lead bool) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(s.Dir, "serving"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("serving: %w", err)
	}
	how := syscall.LOCK_SH
	if lead {
		how = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrStillServing
		}
		return nil, fmt.Errorf("serving: %w", err)
	}
	if lead {
		if err := Clean(s.Dir); err != nil {
			f.Close()
			return nil, err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
			f.Close()
			return nil, fmt.Errorf("serving: %w", err)
		}
	}
	return f, nil
}

// ErrProbeTaken is a probe hold this cache could take though another cache
// holds it: the two mounts of the store carry no lock between them, so the
// two caches could not hold a key against each other.
var ErrProbeTaken = errors.New("the store's mounts do not share locks between the caches")

// HoldProbe makes tmp/<file> and takes a hold on it, not waited for.
func (s *Store) HoldProbe(file string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(s.tmpDir(), file), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("probe: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("probe: the store refuses a lock: %w", err)
	}
	return f, nil
}

// Probe tries the hold the first cache keeps on tmp/<file>, without
// waiting: it must be refused.
func (s *Store) Probe(file string) error {
	f, err := os.OpenFile(filepath.Join(s.tmpDir(), file), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("probe: %w", err)
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return ErrProbeTaken
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil
	}
	return fmt.Errorf("probe: %w", err)
}

// Remove takes key's object away.
func (s *Store) Remove(key string) error {
	if err := realDir(filepath.Dir(s.path(key))); err != nil {
		return err
	}
	if st, err := os.Lstat(s.path(key)); err != nil || !st.Mode().IsRegular() {
		return nil // nothing of ours: what is no regular file is left where it is
	}
	err := os.Remove(s.path(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Remark puts obj back in place under mark, whole, as a put is: a check the
// origin answered 304. obj is closed; the object in place is returned.
func (s *Store) Remark(key, mark string, obj *Object) (*Object, error) {
	w, err := s.Create(key)
	if err != nil {
		obj.Close()
		return nil, err
	}
	_, err = io.Copy(w, io.NewSectionReader(obj.Body, 0, obj.Head.Size))
	h := obj.Head
	obj.Close()
	if err != nil {
		w.Abort()
		return nil, err
	}
	h.Mark = mark
	if _, err := w.Commit(h); err != nil {
		return nil, err
	}
	return s.Get(key)
}

// ErrMiss is a key with no whole object.
var ErrMiss = errors.New("no object")

// Get opens the object for key. one that does not read back whole, or is no
// regular file, is a miss.
func (s *Store) Get(key string) (*Object, error) {
	if realDir(filepath.Dir(s.path(key))) != nil {
		return nil, ErrMiss // a shard that points elsewhere holds nothing of ours
	}
	f, err := os.OpenFile(s.path(key), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, ErrMiss
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, ErrMiss
	}
	size := st.Size()
	var n [8]byte
	if size < 8 {
		f.Close()
		return nil, ErrMiss
	}
	if _, err := f.ReadAt(n[:], size-8); err != nil {
		f.Close()
		return nil, ErrMiss
	}
	hl := int64(binary.BigEndian.Uint64(n[:]))
	if hl <= 0 || hl > 1<<20 || hl+8 > size {
		f.Close()
		return nil, ErrMiss
	}
	hb := make([]byte, hl)
	if _, err := f.ReadAt(hb, size-8-hl); err != nil {
		f.Close()
		return nil, ErrMiss
	}
	var h Head
	if json.Unmarshal(hb, &h) != nil || h.Size != size-8-hl {
		f.Close()
		return nil, ErrMiss
	}
	return &Object{Head: h, Body: io.NewSectionReader(f, 0, h.Size), f: f}, nil
}

// Writer is an object being written. Commit puts it in place.
type Writer struct {
	s    *Store
	key  string
	f    *os.File
	body int64
	head Head
	err  error
}

// Create starts an object for key.
func (s *Store) Create(key string) (*Writer, error) {
	f, err := os.CreateTemp(s.tmpDir(), "fetch-*")
	if err != nil {
		return nil, err
	}
	return &Writer{s: s, key: key, f: f}, nil
}

func (w *Writer) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.f.Write(p)
	w.body += int64(n)
	if err != nil {
		w.err = err
	}
	return n, err
}

// Abort drops the object.
func (w *Writer) Abort() {
	w.f.Close()
	os.Remove(w.f.Name())
}

// Commit writes the head after the body and renames the object into place,
// unless one is there with the same mark: the first in wins, which is the
// run's snapshot. put says whether this one went in.
func (w *Writer) Commit(h Head) (put bool, err error) {
	defer func() {
		if !put {
			w.Abort()
		}
	}()
	if w.err != nil {
		return false, w.err
	}
	h.Size = w.body
	hb, err := json.Marshal(h)
	if err != nil {
		return false, err
	}
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(hb)))
	if _, err := w.f.Write(append(hb, n[:]...)); err != nil {
		return false, err
	}
	if err := w.f.Close(); err != nil {
		return false, err
	}
	dst := w.s.path(w.key)
	if err := realDir(filepath.Dir(dst)); err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return false, err
	}
	if old, err := w.s.Get(w.key); err == nil {
		mark := old.Head.Mark
		old.Close()
		if mark == h.Mark {
			return false, nil
		}
	}
	if err := os.Rename(w.f.Name(), dst); err != nil {
		return false, fmt.Errorf("put: %w", err)
	}
	return true, nil
}

// Size is how much the store holds, in bytes.
func (s *Store) Size() int64 {
	var total int64
	_ = filepath.WalkDir(filepath.Join(s.Dir, "o"), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if i, err := d.Info(); err == nil {
				total += i.Size()
			}
		}
		return nil
	})
	return total
}
