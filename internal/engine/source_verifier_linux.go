package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"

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
				t.files = nil
			}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFREG:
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

// record binds names in the checkout to the file data observed through
// their parent descriptors. A miss only disables cross-checkout use.
func (t *sourceTree) record(dir int, name string, st *unix.Stat_t) (ok bool) {
	if t.inventory.entries.Add(1) > 16384 || len(t.prefix)+len(name) > 1024 {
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
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size < 0 || st.Size > 4<<20 || t.inventory.bytes.Add(st.Size) > 64<<20 {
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
