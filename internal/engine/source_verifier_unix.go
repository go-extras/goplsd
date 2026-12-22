//go:build darwin || linux

package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"

	"golang.org/x/mod/modfile"
	"golang.org/x/sys/unix"
	"golang.org/x/tools/gopls/goplsdengine"

	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

type sourceVerifier struct {
	mu       sync.Mutex
	scans    map[sourceRoot]*sourceScan
	sessions map[string]int
}

type sourceRoot struct {
	path        string
	moduleCache bool
	checkout    bool
	workspace   bool
}

type sourceDigest struct {
	inputs, fence [sha256.Size]byte
	files         sourceFiles
}

type sourceFiles map[string][sha256.Size]byte

type sourceScan struct {
	observation *watch.Observation[sourceDigest]
	users       int
}

func enableSourceVerification(core *goplsdengine.Engine) *sourceVerifier {
	v := &sourceVerifier{scans: make(map[sourceRoot]*sourceScan)}
	if runtime.GOOS == "linux" {
		core.SetModuleVerifier(v.verifyModule, readModuleSource)
		core.SetWorkspaceVerifier(v.verifyWorkspace)
		return v
	}
	core.SetSourceVerifier(v.verify)
	return nil
}

// enter tracks live editor and disk sessions on this engine. A second
// session may consume a package list for the very same root. Collecting
// file contents only helps another checkout. When roots overlap, skip
// that optional inventory but still walk every name and check the SDK,
// module cache and checkout. A wrong prediction can only cost a load.
func (v *sourceVerifier) enter(root string) func() {
	if v == nil {
		return func() {}
	}
	v.mu.Lock()
	if v.sessions == nil {
		v.sessions = make(map[string]int)
	}
	v.sessions[root]++
	v.mu.Unlock()
	return func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.sessions[root]--
		if v.sessions[root] == 0 {
			delete(v.sessions, root)
		}
	}
}

// verify runs on cold module loads only. A complete walk also sees
// directories that didn't contain packages last time, missing modules
// that became available, and new files selected by embed patterns.
func (v *sourceVerifier) verify(ctx context.Context, root, sdk, modcache string) (inputs, fence [sha256.Size]byte, ok bool) {
	sum, _, ok := v.verifyAll(ctx, sourceRoot{path: root}, sdk, modcache)
	return sum.inputs, sum.fence, ok
}

func readModuleSource(ctx context.Context, root, name string) ([]byte, bool) {
	if !filepath.IsLocal(name) || ctx.Err() != nil {
		return nil, false
	}
	r, err := safefs.OpenRoot(root)
	if err != nil {
		return nil, false
	}
	data, _, err := safefs.ReadFile(ctx, r, name, 1<<20)
	return data, r.Close() == nil && err == nil
}

func (v *sourceVerifier) verifyModule(ctx context.Context, root, sdk, modcache string) ([32]byte, [32]byte, [32]byte, map[string][32]byte, bool) {
	v.mu.Lock()
	collect := v.sessions[root] < 2
	v.mu.Unlock()
	sum, external, ok := v.verifyAll(ctx, sourceRoot{path: root, checkout: collect}, sdk, modcache)
	return sum.inputs, sum.fence, external, sum.files, ok
}

func (v *sourceVerifier) verifyAll(ctx context.Context, checkout sourceRoot, sdk, modcache string) (sourceDigest, [sha256.Size]byte, bool) {
	var zero [sha256.Size]byte
	goPath, err := exec.LookPath("go")
	if err != nil || goPath != filepath.Join(sdk, "bin", "go") {
		return sourceDigest{}, zero, false
	}
	scopes := [...]sourceRoot{checkout, {path: sdk}, {path: modcache, moduleCache: true}}
	for _, scope := range scopes {
		path := scope.path
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) == "/" {
			return sourceDigest{}, zero, false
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
	if scan.Err() != nil {
		return sourceDigest{}, zero, false
	}
	if checkout.workspace {
		if !results[0].files.selfContainedWorkspace(ctx, checkout.path) {
			return sourceDigest{}, zero, false
		}
	} else if !selfContainedModule(ctx, checkout.path) {
		return sourceDigest{}, zero, false
	}
	h, guard := sha256.New(), sha256.New()
	for _, sum := range results {
		h.Write(sum.inputs[:])
		guard.Write(sum.fence[:])
	}
	sum := sourceDigest{files: results[0].files}
	h.Sum(sum.inputs[:0])
	guard.Sum(sum.fence[:0])
	// A sibling has its own checkout identity. The SDK and module
	// cache, including lookup candidates, must still match exactly.
	var external [sha256.Size]byte
	if sum.files != nil {
		h.Reset()
		h.Write(results[1].inputs[:])
		h.Write(results[2].inputs[:])
		h.Sum(external[:0])
	}
	return sum, external, true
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
	sourceReaders
	files sourceFiles
	sourceTraversal
	h, guard    hash.Hash
	moduleCache bool
	top         [2]string
	buffer      [1 + 11*8]byte
}

const (
	directoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	maxSourceDepth = 48
)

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
	tree := sourceTree{
		remaining:   131072,
		h:           sha256.New(),
		guard:       sha256.New(),
		moduleCache: scope.moduleCache,
	}
	if scope.checkout {
		tree.files = make(sourceFiles)
		tree.inventory = &sourceInventoryBudget{workspace: scope.workspace}
	}
	tree.write([]byte(path), &root, -1)
	if !tree.walk(ctx, unix.AT_FDCWD, path, &root, 0) {
		return sum, os.ErrInvalid
	}
	p, err = filepath.EvalSymlinks(path)
	if err != nil || p != path {
		return sum, os.ErrInvalid
	}
	sum.files = tree.files
	tree.h.Sum(sum.inputs[:0])
	tree.guard.Sum(sum.fence[:0])
	return sum, nil
}

// Names are length-delimited. A directory terminator is distinct from
// every entry, so identical file names under different parents cannot
// collide. Unstable enumeration order is a harmless miss.
func (t *sourceTree) write(name []byte, st *unix.Stat_t, depth int) {
	// #nosec G115 -- The digest preserves signed stat fields as bit patterns.
	for i, n := range [...]uint64{uint64(st.Dev), st.Ino, uint64(st.Mode), uint64(st.Uid), uint64(st.Gid), uint64(st.Size),
		uint64(st.Mtim.Sec), uint64(st.Mtim.Nsec), uint64(st.Ctim.Sec), uint64(st.Ctim.Nsec), uint64(len(name))} {
		binary.LittleEndian.PutUint64(t.buffer[1+i*8:], n)
	}
	if t.moduleCache && depth >= 0 && depth < len(t.top) {
		t.top[depth] = string(name)
	}
	// Offline go commands can create and remove temporary downloads.
	// An @v directory's size and clocks must not move during a load.
	// Between sessions we compare its identity, permissions and every
	// child, including lock, partial and archive files. The directory
	// timestamps themselves do not affect package selection.
	if t.moduleCache && depth >= 3 && t.top == [2]string{"cache", "download"} && string(name) == "@v" && st.Mode&unix.S_IFMT == unix.S_IFDIR {
		t.guard.Write(t.buffer[1:])
		clear(t.buffer[1+5*8 : 1+10*8])
	}
	t.buffer[0] = 1
	t.h.Write(t.buffer[:])
	t.h.Write(name)
}

func sameSourceStat(a, b *unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode == b.Mode && a.Size == b.Size && a.Mtim == b.Mtim && a.Ctim == b.Ctim
}

// Bind each descent to the observed child and recheck the descriptor
// and its live name after the subtree. Reject special files, nested devices,
// resource limits and errors. Only a workspace can record internal links.
func (t *sourceTree) walk(ctx context.Context, parent int, name string, want *unix.Stat_t, depth int) bool {
	if depth >= maxSourceDepth || ctx.Err() != nil {
		return false
	}
	fd, err := unix.Openat(parent, name, directoryFlags, 0)
	if err != nil {
		return false
	}
	f := sourceHandle(fd, name)
	var st unix.Stat_t
	ok := (depth != 0 || sourceFilesystem(fd)) &&
		unix.Fstat(fd, &st) == nil && sameSourceStat(&st, want) &&
		t.read(ctx, f, fd, want, depth) &&
		unix.Fstat(fd, &st) == nil && sameSourceStat(&st, want) &&
		unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && sameSourceStat(&st, want)
	t.buffer[0] = 0
	t.h.Write(t.buffer[:1])
	return f.Close() == nil && ok
}
