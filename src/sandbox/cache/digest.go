package cache

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
	"go.starlark.net/lib/json"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"golang.org/x/crypto/blake2b"
	"golang.org/x/crypto/sha3"

	"github.com/lczyk/pats/src/starlib"
)

// digestAlgos are the digests a kind may name, by the name it writes.
var digestAlgos = map[string]func() hash.Hash{
	"sha256": sha256.New,
	"sha512": sha512.New,
	"sha1":   sha1.New,
	"sha3_384": func() hash.Hash {
		return sha3.New384()
	},
	"blake2b_256": func() hash.Hash {
		h, _ := blake2b.New256(nil)
		return h
	},
}

// parseDigest reads `algo:hex` or npm's `algo-base64`, into its canonical
// `algo:hex` and its bytes.
func parseDigest(s string) (string, []byte, error) {
	if algo, h, ok := strings.Cut(s, ":"); ok {
		if digestAlgos[algo] == nil {
			return "", nil, fmt.Errorf("digest %q: no algorithm %q", s, algo)
		}
		if h != strings.ToLower(h) {
			return "", nil, fmt.Errorf("digest %q: hex is lower-case", s)
		}
		b, err := hex.DecodeString(h)
		if err != nil || len(b) != digestAlgos[algo]().Size() {
			return "", nil, fmt.Errorf("digest %q: not a %s", s, algo)
		}
		return s, b, nil
	}
	if algo, b64, ok := strings.Cut(s, "-"); ok {
		b, err := base64.StdEncoding.DecodeString(b64)
		if digestAlgos[algo] == nil || err != nil || len(b) != digestAlgos[algo]().Size() {
			return "", nil, fmt.Errorf("digest %q: not algo:hex nor algo-base64", s)
		}
		return algo + ":" + hex.EncodeToString(b), b, nil
	}
	return "", nil, fmt.Errorf("digest %q: not algo:hex nor algo-base64", s)
}

// verifier hashes bytes as they come, for one digest.
type verifier struct {
	want string // canonical algo:hex
	h    hash.Hash
}

func newVerifier(d string) *verifier {
	c, _, err := parseDigest(d)
	if err != nil {
		return nil
	}
	algo, _, _ := strings.Cut(c, ":")
	return &verifier{want: c, h: digestAlgos[algo]()}
}

func (v *verifier) Write(p []byte) (int, error) { return v.h.Write(p) }

func (v *verifier) ok() bool {
	algo, _, _ := strings.Cut(v.want, ":")
	return algo+":"+hex.EncodeToString(v.h.Sum(nil)) == v.want
}

// conflict is what a digest file holds once two digests were learned for one
// name.
const conflict = "conflict"

// digestBook is what the store learned of one kind's objects: a log under
// d/, one line a digest, read into memory and followed as other caches of
// the invocation append to it.
type digestBook struct {
	seen map[string]string
	off  int64
}

func (s *Store) digestFile(ns string) string { return filepath.Join(s.Dir, "d", ns+".digests") }

// book is ns's digests, with whatever was appended since it was last read.
// the caller holds s.dmu.
func (s *Store) book(ns string) *digestBook {
	if s.books == nil {
		s.books = map[string]*digestBook{}
	}
	b := s.books[ns]
	if b == nil {
		b = &digestBook{seen: map[string]string{}}
		s.books[ns] = b
	}
	p := s.digestFile(ns)
	if realDir(filepath.Dir(p)) != nil {
		return b
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return b
	}
	defer f.Close()
	if _, err := f.Seek(b.off, io.SeekStart); err != nil {
		return b
	}
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			break // a line not yet whole is read next time
		}
		b.off += int64(len(line))
		n, d, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if !ok {
			continue
		}
		b.add(n, d)
	}
	return b
}

// add merges one digest into the book: a second that differs is a conflict,
// and a conflict stays.
func (b *digestBook) add(n, d string) (changed bool) {
	had := b.seen[n]
	switch {
	case had == d || had == conflict:
		return false
	case had != "":
		d = conflict
	}
	b.seen[n] = d
	return true
}

// Digest is what the store learned a kind's object should hash to: "" for
// nothing, and conflict for two that disagreed.
func (s *Store) Digest(ns, objName string) string {
	s.dmu.Lock()
	defer s.dmu.Unlock()
	return s.book(ns).seen[objName]
}

// Learn records digests for a kind's objects. one that disagrees with what
// was learned before marks its name a conflict.
func (s *Store) Learn(ns string, learned map[string]string) (conflicts int, err error) {
	s.dmu.Lock()
	defer s.dmu.Unlock()
	b := s.book(ns)
	var lines strings.Builder
	for n, d := range learned {
		if strings.ContainsAny(n, "\t\n") {
			continue
		}
		if !b.add(n, d) {
			continue
		}
		if b.seen[n] == conflict {
			conflicts++
		}
		lines.WriteString(n + "\t" + b.seen[n] + "\n")
	}
	return conflicts, s.appendDigests(ns, lines.String())
}

// markConflict marks a name a conflict: a stored object that does not hash to
// its learned digest.
func (s *Store) markConflict(ns, objName string) error {
	if strings.ContainsAny(objName, "\t\n") {
		return nil
	}
	s.dmu.Lock()
	defer s.dmu.Unlock()
	s.book(ns).seen[objName] = conflict
	return s.appendDigests(ns, objName+"\t"+conflict+"\n")
}

// appendDigests appends whole lines to ns's log, under a lock against the
// other caches on the store. the caller holds s.dmu.
func (s *Store) appendDigests(ns, lines string) error {
	if lines == "" {
		return nil
	}
	p := s.digestFile(ns)
	if err := realDir(filepath.Dir(p)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	_, err = f.WriteString(lines)
	return err
}

// decompressed reads r as its magic says: gzip, xz, bzip2, zstd or plain.
func decompressed(r io.Reader) (io.Reader, func(), error) {
	br := bufio.NewReader(r)
	magic, _ := br.Peek(6)
	switch {
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		z, err := gzip.NewReader(br)
		if err != nil {
			return nil, nil, err
		}
		return z, func() { z.Close() }, nil
	case bytes.HasPrefix(magic, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		z, err := xz.NewReader(br)
		return z, func() {}, err
	case bytes.HasPrefix(magic, []byte("BZh")):
		return bzip2.NewReader(br), func() {}, nil
	case bytes.HasPrefix(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		z, err := zstd.NewReader(br)
		if err != nil {
			return nil, nil, err
		}
		return z, z.Close, nil
	}
	return br, func() {}, nil
}

// indexSteps bound an index's script: per line, and over the whole object.
const (
	indexStepsLine  = 20_000_000 // a packument is one line, with every version
	indexStepsTotal = 200_000_000
	indexLineMax    = 64 << 20
	indexBytesMax   = 1 << 30
)

// learnIndex runs a kind's index script over body, decompressed, one line at
// a time: the digests it named, once the body read to its end with no error,
// and the count of lines that failed.
func (k *Kind) learnIndex(body io.Reader, host, path string) (map[string]string, int, error) {
	if k.index == nil {
		return nil, 0, nil
	}
	r, done, err := decompressed(body)
	if err != nil {
		return nil, 0, err
	}
	defer done()
	lim := &io.LimitedReader{R: r, N: indexBytesMax + 1}
	sc := bufio.NewScanner(lim)
	sc.Buffer(make([]byte, 64<<10), indexLineMax)
	root := ""
	if parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 2); len(parts) > 0 {
		root = parts[0]
	}
	idx := starlarkstruct.FromStringDict(starlark.String("index"), starlark.StringDict{
		"host": starlark.String(host), "path": starlark.String(path), "root": starlark.String(root)})
	state := starlark.NewDict(4)
	learned := map[string]string{}
	digest := starlark.NewBuiltin("out.digest", func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var n, d string
		if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 2, &n, &d); err != nil {
			return nil, err
		}
		if len(n) == 0 || len(n) > 1024 {
			return nil, errors.New("out.digest: a name is 1 to 1024 bytes")
		}
		c, _, err := parseDigest(d)
		if err != nil {
			return nil, err
		}
		if had, ok := learned[n]; ok && had != c {
			c = conflict // one index, two digests for a name
		}
		learned[n] = c
		return starlark.None, nil
	})
	out := starlarkstruct.FromStringDict(starlark.String("out"), starlark.StringDict{"digest": digest})
	budget := &starlib.Budget{PerCall: indexStepsLine, Total: indexStepsTotal}
	failed := 0
	for sc.Scan() {
		err := k.index.Run(starlark.StringDict{"line": starlark.String(sc.Text()), "state": state, "index": idx,
			"json": json.Module, "re": starlib.Re, "out": out}, budget)
		if errors.Is(err, starlib.ErrBudget) {
			return nil, failed, err
		}
		if err != nil {
			failed++
		}
	}
	if err := sc.Err(); err != nil {
		return nil, failed, err // a body cut short teaches nothing
	}
	if lim.N <= 0 {
		return nil, failed, fmt.Errorf("an index past %d bytes teaches nothing", int64(indexBytesMax))
	}
	return learned, failed, nil
}
