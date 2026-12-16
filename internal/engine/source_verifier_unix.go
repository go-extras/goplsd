//go:build darwin || linux

package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"golang.org/x/mod/modfile"
	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

type sourceVerifier struct {
	mu    sync.Mutex
	scans map[sourceRoot]*sourceScan
}

type sourceRoot struct {
	path        string
	moduleCache bool
}

type sourceDigest struct {
	inputs, fence [sha256.Size]byte
}

type sourceScan struct {
	observation *watch.Observation[sourceDigest]
	users       int
}

func enableSourceVerification(core any) {
	if c, ok := core.(interface {
		SetSourceVerifier(func(context.Context, string, string, string) (inputs, fence [sha256.Size]byte, ok bool))
	}); ok {
		v := &sourceVerifier{scans: make(map[sourceRoot]*sourceScan)}
		c.SetSourceVerifier(v.verify)
	}
}

// verify runs on cold module loads only. A complete walk also sees
// directories that didn't contain packages last time, missing modules
// that became available, and new files selected by embed patterns.
func (v *sourceVerifier) verify(ctx context.Context, root, sdk, modcache string) (inputs, fence [sha256.Size]byte, ok bool) {
	var zero [sha256.Size]byte
	goPath, err := exec.LookPath("go")
	if err != nil || goPath != filepath.Join(sdk, "bin", "go") {
		return zero, zero, false
	}
	scopes := [...]sourceRoot{{path: root}, {path: sdk}, {path: modcache, moduleCache: true}}
	for _, scope := range scopes {
		path := scope.path
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) == "/" {
			return zero, zero, false
		}
	}
	// Enroll simultaneous loads in the common SDK and module-cache
	// observations immediately, regardless of checkout enumeration time.
	scan, cancel := context.WithCancel(ctx)
	defer cancel()
	var results [len(scopes)]sourceDigest
	var workers sync.WaitGroup
	for i, scope := range scopes {
		workers.Go(func() {
			digest, err := v.observe(scan, scope)
			if err != nil {
				cancel()
				return
			}
			results[i] = digest
		})
	}
	workers.Wait()
	if scan.Err() != nil || !selfContainedModule(ctx, root) {
		return zero, zero, false
	}
	h, guard := sha256.New(), sha256.New()
	for _, sum := range results {
		h.Write(sum.inputs[:])
		guard.Write(sum.fence[:])
	}
	h.Sum(inputs[:0])
	guard.Sum(fence[:0])
	return inputs, fence, true
}

// Local replacements can put candidate import providers outside all
// three trees even when they supply no packages in the current graph.
func selfContainedModule(ctx context.Context, root string) bool {
	dir, err := safefs.OpenRoot(root)
	if err != nil {
		return false
	}
	b, _, err := safefs.ReadFile(ctx, dir, "go.mod", 1<<20)
	if dir.Close() != nil || err != nil {
		return false
	}
	mod, err := modfile.Parse("go.mod", b, nil)
	if err != nil || mod.Module == nil {
		return false
	}
	for _, replace := range mod.Replace {
		if replace.New.Version == "" {
			return false
		}
	}
	return true
}

// Concurrent sessions can use the same SDK and module cache. A caller
// arriving after enumeration has begun must wait for a new scan. Keep
// neither descriptors nor results after the last caller leaves.
func (v *sourceVerifier) observe(ctx context.Context, path sourceRoot) (sourceDigest, error) {
	v.mu.Lock()
	s := v.scans[path]
	if s == nil {
		s = &sourceScan{observation: watch.NewObservation(func(ctx context.Context) (sourceDigest, error) {
			return directoryDigest(ctx, path)
		})}
		v.scans[path] = s
	}
	s.users++
	v.mu.Unlock()
	defer func() {
		v.mu.Lock()
		s.users--
		last := s.users == 0
		if last {
			delete(v.scans, path)
		}
		v.mu.Unlock()
		if last {
			s.observation.Close()
		}
	}()
	return s.observation.Observe(ctx)
}

type sourceTree struct {
	h, guard    hash.Hash
	moduleCache bool
	top         [2]string
	buffer      [11 * 8]byte
	remaining   int
}

const directoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW

func directoryDigest(ctx context.Context, scope sourceRoot) (sourceDigest, error) {
	var sum sourceDigest
	path := scope.path
	if ctx.Err() != nil {
		return sum, ctx.Err()
	}
	p, err := filepath.EvalSymlinks(path)
	if err != nil || p != path {
		return sum, os.ErrInvalid
	}
	var root unix.Stat_t
	if err := unix.Lstat(path, &root); err != nil {
		return sum, err
	}
	tree := sourceTree{h: sha256.New(), guard: sha256.New(), moduleCache: scope.moduleCache, remaining: 131072}
	tree.write(path, &root, -1)
	if !tree.walk(ctx, unix.AT_FDCWD, path, &root, 0) {
		return sum, os.ErrInvalid
	}
	p, err = filepath.EvalSymlinks(path)
	if err != nil || p != path {
		return sum, os.ErrInvalid
	}
	tree.h.Sum(sum.inputs[:0])
	tree.guard.Sum(sum.fence[:0])
	return sum, nil
}

// Names are length-delimited. A directory terminator is distinct from
// every entry, so identical file names under different parents cannot
// collide. Unstable enumeration order is a harmless miss.
func (t *sourceTree) write(name string, st *unix.Stat_t, depth int) {
	// #nosec G115 -- The digest preserves signed stat fields as bit patterns.
	for i, n := range [...]uint64{uint64(st.Dev), st.Ino, uint64(st.Mode), uint64(st.Uid), uint64(st.Gid), uint64(st.Size),
		uint64(st.Mtim.Sec), uint64(st.Mtim.Nsec), uint64(st.Ctim.Sec), uint64(st.Ctim.Nsec), uint64(len(name))} {
		binary.LittleEndian.PutUint64(t.buffer[i*8:], n)
	}
	if depth >= 0 && depth < len(t.top) {
		t.top[depth] = name
	}
	// Offline go commands can create and remove temporary downloads.
	// An @v directory's size and clocks must not move during a load.
	// Between sessions we compare its identity, permissions and every
	// child, including lock, partial and archive files. The directory
	// timestamps themselves do not affect package selection.
	if t.moduleCache && depth >= 3 && t.top == [2]string{"cache", "download"} && name == "@v" && st.Mode&unix.S_IFMT == unix.S_IFDIR {
		t.guard.Write(t.buffer[:])
		clear(t.buffer[5*8 : 10*8])
	}
	t.h.Write([]byte{1})
	t.h.Write(t.buffer[:])
	t.h.Write([]byte(name))
}

func sameDirectory(a, b *unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode == b.Mode && a.Size == b.Size && a.Mtim == b.Mtim && a.Ctim == b.Ctim
}

// Bind each descent to the observed child and recheck the descriptor
// and its live name after the subtree. Fall back on links, special files,
// nested devices, resource limits or any error.
func (t *sourceTree) walk(ctx context.Context, parent int, name string, want *unix.Stat_t, depth int) bool {
	if depth >= 48 || ctx.Err() != nil {
		return false
	}
	fd, err := unix.Openat(parent, name, directoryFlags, 0)
	if err != nil {
		return false
	}
	// #nosec G115 -- A successful open returns a nonnegative descriptor.
	f := os.NewFile(uintptr(fd), name)
	var st unix.Stat_t
	ok := (depth != 0 || sourceFilesystem(fd)) &&
		unix.Fstat(fd, &st) == nil && sameDirectory(&st, want) &&
		t.read(ctx, f, fd, want, depth) &&
		unix.Fstat(fd, &st) == nil && sameDirectory(&st, want) &&
		unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && sameDirectory(&st, want)
	t.h.Write([]byte{0})
	return f.Close() == nil && ok
}

func (t *sourceTree) read(ctx context.Context, f *os.File, fd int, dir *unix.Stat_t, depth int) bool {
	for ctx.Err() == nil {
		names, err := f.Readdirnames(128)
		for _, name := range names {
			var st unix.Stat_t
			t.remaining--
			if t.remaining < 0 || unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Dev != dir.Dev {
				return false
			}
			t.write(name, &st, depth)
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFREG:
			case unix.S_IFDIR:
				if !t.walk(ctx, fd, name, &st, depth+1) {
					return false
				}
			default:
				return false
			}
		}
		if err != nil {
			return errors.Is(err, io.EOF)
		}
	}
	return false
}
