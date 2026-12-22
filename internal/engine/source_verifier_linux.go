package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

type sourceTraversal struct {
	scratch []byte
}

func sourceHandle(fd int, name string) *os.File {
	// #nosec G115 -- A successful open returns a nonnegative descriptor.
	return os.NewFile(uintptr(fd), name)
}

func sourceFilesystem(fd int) bool {
	var st unix.Statfs_t
	if unix.Fstatfs(fd, &st) != nil {
		return false
	}
	switch st.Type {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.TMPFS_MAGIC:
		return true
	}
	return false
}

func (t *sourceTree) read(ctx context.Context, f *os.File, fd int, dir *unix.Stat_t, depth int) bool {
	// Split below the top-level source directories of a checkout or
	// SDK, and below each module host (including its download cache).
	// Only the root reader can split, regardless of inventory eligibility.
	split := t.budget == nil && (depth == 1 && (!t.moduleCache || t.top[0] != "cache") ||
		t.moduleCache && depth == 3 && t.top == [2]string{"cache", "download"})
	var branches []sourceBranch
	for ctx.Err() == nil {
		names, err := f.Readdirnames(128)
		for _, name := range names {
			var st unix.Stat_t
			if !t.takeSource() || unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Dev != dir.Dev {
				return false
			}
			t.write([]byte(name), &st, depth)
			if t.files != nil && !t.record(fd, name, &st) {
				if t.inventory.workspace {
					return false
				}
				t.files = nil
			}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFREG:
			case unix.S_IFLNK:
				if t.files == nil || !t.inventory.workspace {
					return false
				}
			case unix.S_IFDIR:
				if split {
					branches = append(branches, sourceBranch{name: name, stat: st})
					if len(branches) == 32 {
						if !t.visitBranches(ctx, fd, depth+1, branches) {
							return false
						}
						branches = branches[:0]
					}
					continue
				}
				previous := t.prefix
				if t.files != nil {
					t.prefix += name + "/"
				}
				if !t.walk(ctx, fd, name, &st, depth+1) {
					return false
				}
				t.prefix = previous
			default:
				return false
			}
		}
		if err != nil {
			return errors.Is(err, io.EOF) && (len(branches) == 0 || t.visitBranches(ctx, fd, depth+1, branches))
		}
	}
	return false
}

// The separate, optional checkout inventory has tighter limits than the
// metadata walk. Readers reserve entries and bytes before opening a file.
type sourceInventoryBudget struct {
	entries, bytes atomic.Int64
	workspace      bool
}

// record binds names in the checkout to the file data observed through
// their parent descriptors. A miss only disables cross-checkout use.
func (t *sourceTree) record(dir int, name string, st *unix.Stat_t) (ok bool) {
	entries, file, bytes := int64(16384), int64(4<<20), int64(64<<20)
	if t.inventory.workspace {
		entries, file, bytes = 65536, 8<<20, 384<<20
	}
	if t.inventory.entries.Add(1) > entries || len(t.prefix)+len(name) > 1024 {
		return false
	}
	if t.prefix == "" && name == ".git" {
		// The source driver passes -buildvcs=false. A .git directory may
		// be large, so restrict this optimization to plain worktrees.
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return false
		}
		t.files[name] = [32]byte{}
		return true
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		t.files[t.prefix+name+"/"] = [32]byte{}
		return true
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK && t.inventory.workspace {
		return t.recordLink(dir, name, st)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size < 0 || st.Size > file || t.inventory.bytes.Add(st.Size) > bytes {
		return false
	}
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer func() { ok = unix.Close(fd) == nil && ok }()
	var got unix.Stat_t
	if unix.Fstat(fd, &got) != nil || !sameSourceStat(&got, st) {
		return false
	}
	if int64(cap(t.scratch)) < st.Size {
		t.scratch = make([]byte, max(32768, st.Size))
	}
	data := t.scratch[:st.Size]
	for pending := data; len(pending) > 0; {
		n, err := unix.Read(fd, pending)
		if err != nil || n == 0 {
			return false
		}
		pending = pending[n:]
	}
	if unix.Fstat(fd, &got) != nil || !sameSourceStat(&got, st) ||
		unix.Fstatat(dir, name, &got, unix.AT_SYMLINK_NOFOLLOW) != nil || !sameSourceStat(&got, st) {
		return false
	}
	t.files[t.prefix+name] = sha256.Sum256(data)
	return true
}

// Record the spelling of an internal link without following it. The
// target must occur as an ordinary file or directory in the same walk.
// A NUL separates the two file names and cannot occur in either.
func (t *sourceTree) recordLink(dir int, name string, st *unix.Stat_t) bool {
	if strings.HasSuffix(name, ".go") || name == "go.work" || name == "go.mod" || name == "go.sum" || name == "go.work.sum" || name == "vendor" || name == "modules.txt" {
		return false
	}
	var buf [1024]byte
	n, err := unix.Readlinkat(dir, name, buf[:])
	if err != nil || n <= 0 || n == len(buf) {
		return false
	}
	target := string(buf[:n])
	if !filepath.IsLocal(target) || filepath.Clean(target) != target || target == "." {
		return false
	}
	var after unix.Stat_t
	if unix.Fstatat(dir, name, &after, unix.AT_SYMLINK_NOFOLLOW) != nil || !sameSourceStat(st, &after) {
		return false
	}
	t.files[t.prefix+name+"\x00"+target] = [32]byte{}
	return true
}
