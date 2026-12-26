package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/tools/gopls/goplsdengine"

	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

// packageLists lets a session use the package list of an earlier load of the
// same content in place of go list, in any directory.
type packageLists struct {
	core    *goplsdengine.Engine
	modules watch.PackageListInputs

	mu   sync.Mutex
	sdks map[string]*sdkDigest
}

// sessionLists are the lists for one session. The methods of a nil value do
// nothing.
type sessionLists struct {
	*goplsdengine.PackageLists
	modules *watch.PackageListInputs
	options watch.Options

	mu     sync.Mutex
	root   string // empty before the first digest
	module watch.PackageListDigest
}

// forSession returns the lists for a session that starts from an inventory. If
// shared is set, later sessions wait for the list of this one.
func (p *packageLists) forSession(options watch.Options, inventory watch.Snapshot, shared bool) *sessionLists {
	lists := &sessionLists{modules: &p.modules, options: options}
	lists.PackageLists = p.core.PackageLists(func(ctx context.Context, root, sdk string) (digest [sha256.Size]byte, ok bool) {
		module, ok := p.modules.Digest(ctx, options, inventory, root)
		if !ok || !selfContainedModule(ctx, root) {
			return digest, false
		}
		toolchain, err := p.sdk(ctx, sdk)
		if err != nil {
			return digest, false
		}
		lists.mu.Lock()
		lists.root, lists.module = root, module
		lists.mu.Unlock()
		return sha256.Sum256(append(module.Inputs[:], toolchain[:]...)), true
	}, shared)
	return lists
}

// context returns a context for the core to serve the session with.
func (l *sessionLists) context(ctx context.Context) context.Context {
	if l == nil {
		return ctx
	}
	return goplsdengine.WithPackageLists(ctx, l.PackageLists)
}

// drop ends the use of the lists without a look at the files.
func (l *sessionLists) drop() {
	if l != nil {
		l.Settle(false)
	}
}

// settle ends the use of the lists. The inventories are from before the load
// and from a moment after it, before the session learns about any change.
func (l *sessionLists) settle(ctx context.Context, before, after watch.Snapshot) {
	switch {
	case l == nil:
	case before.Revision != after.Revision:
		l.Outdate()
	default:
		l.Settle(watch.Untouched(before, after) && l.sameEmbeds(ctx, after))
	}
}

// sameEmbeds looks at the embedded files again, because the inventory can
// leave out directories with such files.
func (l *sessionLists) sameEmbeds(ctx context.Context, after watch.Snapshot) bool {
	l.mu.Lock()
	root, module := l.root, l.module
	l.mu.Unlock()
	if module.Embeds == (watch.PackageListDigest{}).Embeds {
		return true
	}
	now, ok := l.modules.Digest(ctx, l.options, after, root)
	return ok && now == module
}

// Local replacements have packages outside of the inventory.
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

// sdkDigestAge limits how long an edit inside of a Go SDK can stay unseen. A
// new SDK in the same place is noticed at once.
const sdkDigestAge = 10 * time.Minute

type sdkDigest struct {
	mu    sync.Mutex
	taken time.Time
	marks []fs.FileInfo
	sum   [sha256.Size]byte
}

func (p *packageLists) sdk(ctx context.Context, path string) ([sha256.Size]byte, error) {
	p.mu.Lock()
	if p.sdks == nil {
		p.sdks = make(map[string]*sdkDigest)
	}
	digest := p.sdks[path]
	if digest == nil {
		digest = new(sdkDigest)
		p.sdks[path] = digest
	}
	p.mu.Unlock()
	digest.mu.Lock()
	defer digest.mu.Unlock()
	marks, err := sdkMarks(path)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	if slices.EqualFunc(marks, digest.marks, sameFile) && time.Since(digest.taken) < sdkDigestAge {
		return digest.sum, nil
	}
	taken := time.Now()
	sum, err := sdkSources(ctx, path)
	if err != nil {
		return sum, err
	}
	digest.taken, digest.marks, digest.sum = taken, marks, sum
	return digest.sum, nil
}

// sdkMarks returns files that show a replacement of the SDK.
func sdkMarks(path string) ([]fs.FileInfo, error) {
	var marks []fs.FileInfo
	for _, name := range []string{"VERSION", "src", filepath.Join("src", "builtin")} {
		info, err := os.Stat(filepath.Join(path, name))
		if err != nil {
			return nil, err
		}
		// On Windows, only this comparison reads the identity of the file.
		if !os.SameFile(info, info) {
			return nil, fmt.Errorf("the identity of %s in the Go SDK is unknown", name)
		}
		marks = append(marks, info)
	}
	return marks, nil
}

func sameFile(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.Mode() == b.Mode() && a.ModTime().Equal(b.ModTime())
}

// sdkSources describes the version of the SDK and the files of the standard
// library by name, size and time. A module cannot import the packages of the Go
// tools.
func sdkSources(ctx context.Context, path string) (sum [sha256.Size]byte, err error) {
	version, err := os.ReadFile(filepath.Join(path, "VERSION")) // #nosec G304 -- the profile selects this SDK.
	if err != nil {
		return sum, err
	}
	library, err := safefs.OpenRoot(filepath.Join(path, "src"))
	if err != nil {
		return sum, err
	}
	hash := sha256.New()
	hash.Write(fmt.Appendf(nil, "%q\n", version))
	err = fs.WalkDir(library.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err = errors.Join(err, ctx.Err()); err != nil {
			return err
		}
		if entry.IsDir() && (name == "cmd" || entry.Name() == "testdata") {
			return fs.SkipDir
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			_, err = fmt.Fprintf(hash, "%q\n", name)
			return err
		}
		_, err = fmt.Fprintf(hash, "%q %d %s %d\n", name, info.Size(), info.Mode(), info.ModTime().UnixNano())
		return err
	})
	hash.Sum(sum[:0])
	return sum, errors.Join(err, library.Close())
}
