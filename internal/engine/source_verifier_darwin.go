package engine

import (
	"context"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/watch"
)

// The macOS walk collects no checkout inventory.
type sourceInventoryBudget struct {
	workspace bool
}

func sourceFilesystem(fd int) bool {
	var st unix.Statfs_t
	return unix.Fstatfs(fd, &st) == nil && unix.ByteSliceToString(st.Fstypename[:]) == "apfs"
}

// Each level owns a page across recursive visits. Reuse it for siblings.
type sourceTraversal struct {
	pages [maxSourceDepth][]byte
}

// Bulk enumeration needs only the descriptor. Avoid allocating an os.File
// and registering it with the runtime poller for each visited directory.
type sourceDescriptor int

func sourceHandle(fd int, _ string) sourceDescriptor { return sourceDescriptor(fd) }
func (d sourceDescriptor) Close() error              { return unix.Close(int(d)) }

func (t *sourceTree) read(ctx context.Context, _ sourceDescriptor, fd int, dir *unix.Stat_t, depth int) bool {
	if t.pages[depth] == nil {
		t.pages[depth] = make([]byte, 32<<10)
	}
	// Under a module host the packages of unrelated owners are independent.
	// The download tree has the same layout below cache/download.
	split := t.moduleCache && t.budget == nil && (depth == 1 && t.top[0] != "cache" ||
		depth == 3 && t.top == [2]string{"cache", "download"})
	var branches []sourceBranch
	ok := watch.VisitSourceDirectory(ctx, fd, t.pages[depth], func(name []byte, st unix.Stat_t) bool {
		if st.Dev != dir.Dev || !t.takeSource() {
			return false
		}
		t.write(name, &st, depth)
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			return true
		}
		if split {
			branches = append(branches, sourceBranch{name: string(name), stat: st})
			return true
		}
		return t.walk(ctx, fd, string(name), &st, depth+1)
	})
	return ok && (len(branches) == 0 || t.visitBranches(ctx, fd, depth+1, branches))
}
