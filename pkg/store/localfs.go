package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/zeebo/blake3"
)

// LocalFS is a Store backed by a plain directory. It is used for local-only
// repositories, for the unpushed-object area of a repo that also has a remote,
// and for tests.
//
// Mutations are serialized through an in-process mutex plus a cross-process
// lock file, which gives the same atomic-if-absent / compare-and-swap
// semantics S3 provides through conditional writes.
type LocalFS struct {
	root   string
	lockf  string
	mu     *sync.Mutex
	noSync bool
}

// NewLocalFS opens (creating if needed) a directory-backed store.
func NewLocalFS(root string) (*LocalFS, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	locks := filepath.Join(abs, ".locks")
	if err := os.MkdirAll(locks, 0o755); err != nil {
		return nil, err
	}
	return &LocalFS{root: abs, lockf: filepath.Join(locks, "global.lock"), mu: &sync.Mutex{}}, nil
}

// Unsynced returns a Store view that skips per-object fsync on PutIfAbsent.
// Used for derived, additive sidecars (dirs/locs/accelerators/ancestors) whose
// loss or corruption falls back to canonical objects or backfill.
func (s *LocalFS) Unsynced() Store { return s.WithoutSync() }

// WithoutSync returns a view of s that skips per-object fsync on PutIfAbsent
// while preserving atomic temp-file rename visibility and full fsync durability
// on CompareAndSwap (mutable refs). Intended for bulk content-addressed imports
// that write thousands of immutable objects before durably committing refs.
func (s *LocalFS) WithoutSync() *LocalFS {
	return &LocalFS{
		root:   s.root,
		lockf:  s.lockf,
		mu:     s.mu,
		noSync: true,
	}
}

// Root reports the absolute directory backing the store.
func (s *LocalFS) Root() string { return s.root }

// Sub returns a child LocalFS rooted at s.root/<prefix>.
func (s *LocalFS) Sub(prefix string) (Store, error) {
	if err := ValidateKeyPrefix(prefix); err != nil {
		return nil, err
	}
	clean := strings.Trim(prefix, "/")
	if clean == "" {
		return s, nil
	}
	return NewLocalFS(filepath.Join(s.root, filepath.FromSlash(clean)))
}

func (s *LocalFS) path(key string) string {
	return filepath.Join(s.root, filepath.FromSlash(key))
}

// withLock serializes a mutating operation across goroutines and processes.
func (s *LocalFS) withLock(ctx context.Context, fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	release, err := s.acquireLock(ctx)
	if err != nil {
		return err
	}
	defer release()
	return fn()
}

func hashBytes(b []byte) string {
	sum := blake3.Sum256(b)
	return fmt.Sprintf("%x", sum[:])
}

type bytesReadSeekCloser struct {
	*bytes.Reader
	buf []byte
}

func (b bytesReadSeekCloser) Close() error { return nil }

// Bytes exposes the already-read file bytes so callers that would otherwise
// io.ReadAll the reader can avoid copying the whole object.
func (b bytesReadSeekCloser) Bytes() []byte { return b.buf }

// Has reports whether key currently exists on local disk without reading its
// contents.
func (s *LocalFS) Has(key string) bool {
	if err := ValidateKey(key); err != nil {
		return false
	}
	info, err := os.Stat(s.path(key))
	return err == nil && !info.IsDir()
}

func (s *LocalFS) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if err := ValidateKey(key); err != nil {
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	b, err := os.ReadFile(s.path(key))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", ErrNotFound
		}
		return nil, "", err
	}
	return bytesReadSeekCloser{Reader: bytes.NewReader(b), buf: b}, hashBytes(b), nil
}

func (s *LocalFS) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	if length < 0 || offset < 0 {
		return nil, fmt.Errorf("store: negative range")
	}
	if length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	f, err := os.Open(s.path(key))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &limitedFile{f: f, r: io.LimitReader(f, length)}, nil
}

type limitedFile struct {
	f *os.File
	r io.Reader
}

func (l *limitedFile) Read(p []byte) (int, error) { return l.r.Read(p) }
func (l *limitedFile) Close() error               { return l.f.Close() }

func (s *LocalFS) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	etag := hashBytes(b)
	err = s.withLock(ctx, func() error {
		dst := s.path(key)
		if _, statErr := os.Stat(dst); statErr == nil {
			return ErrAlreadyExists
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return statErr
		}
		return writeAtomic(dst, b, !s.noSync)
	})
	if err != nil {
		return "", err
	}
	return etag, nil
}

func (s *LocalFS) CompareAndSwap(ctx context.Context, key string, expectedETag string, r io.Reader) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	newTag := hashBytes(b)
	err = s.withLock(ctx, func() error {
		dst := s.path(key)
		cur, readErr := os.ReadFile(dst)
		switch {
		case readErr == nil:
			if expectedETag == "" {
				return ErrPreconditionFailed
			}
			if hashBytes(cur) != expectedETag {
				return ErrPreconditionFailed
			}
		case errors.Is(readErr, fs.ErrNotExist):
			if expectedETag != "" {
				return ErrPreconditionFailed
			}
		default:
			return readErr
		}
		return writeAtomic(dst, b, true)
	})
	if err != nil {
		return "", err
	}
	return newTag, nil
}

func writeAtomic(dst string, b []byte, syncFile bool) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if syncFile {
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, dst); err != nil {
		return err
	}
	renamed = true
	return nil
}

func (s *LocalFS) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	var out []ObjectInfo
	walkRoot := s.root
	if idx := strings.LastIndex(prefix, "/"); idx >= 0 {
		if dirPrefix := prefix[:idx]; dirPrefix != "" && ValidateKeyPrefix(dirPrefix) == nil {
			walkRoot = filepath.Join(s.root, filepath.FromSlash(dirPrefix))
			if _, err := os.Stat(walkRoot); err != nil {
				if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
					return nil, nil
				}
				return nil, err
			}
		}
	}
	err := filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, relErr := filepath.Rel(s.root, p)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			// Skip internal bookkeeping directories entirely.
			if d.Name() == ".locks" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".tmp-") || rel == ".locks" {
			return nil
		}
		if !strings.HasPrefix(rel, prefix) {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		out = append(out, ObjectInfo{Key: rel, Size: info.Size(), LastModified: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (s *LocalFS) ListAfter(ctx context.Context, prefix, startAfter string) ([]ObjectInfo, error) {
	all, err := s.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	if startAfter == "" {
		return all, nil
	}
	var out []ObjectInfo
	for _, info := range all {
		if info.Key > startAfter {
			out = append(out, info)
		}
	}
	return out, nil
}

func (s *LocalFS) Delete(ctx context.Context, key string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	return s.withLock(ctx, func() error {
		err := os.Remove(s.path(key))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}
