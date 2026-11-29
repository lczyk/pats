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

// Open makes the store's directories and empties tmp/ of what a killed cache
// left: regular files only, no link followed.
func (s *Store) Open() error {
	if err := os.MkdirAll(s.tmpDir(), 0o700); err != nil {
		return err
	}
	ents, err := os.ReadDir(s.tmpDir())
	if err != nil {
		return err
	}
	for _, e := range ents {
		if e.Type().IsRegular() {
			_ = os.Remove(filepath.Join(s.tmpDir(), e.Name()))
		}
	}
	return os.MkdirAll(filepath.Join(s.Dir, "o"), 0o700)
}

// ErrMiss is a key with no whole object.
var ErrMiss = errors.New("no object")

// Get opens the object for key. one that does not read back whole, or is no
// regular file, is a miss.
func (s *Store) Get(key string) (*Object, error) {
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
