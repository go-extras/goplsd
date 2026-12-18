package watch

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"golang.org/x/sys/unix"
)

// Inotify registrations are attached to opened directory objects. A replaced
// pathname cannot redirect a kernel watch outside the already-open checkout.
type linuxCheckoutHints struct {
	file      *os.File
	rootWatch int32
	scope     hintScope
}

func openCheckoutHints(ctx context.Context, scope hintScope, snapshot Snapshot, limit int) (CheckoutHints, error) {
	root := scope.root
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	// #nosec G115 -- successful InotifyInit1 returns a nonnegative descriptor.
	file := os.NewFile(uintptr(fd), "checkout-inotify")
	h := &linuxCheckoutHints{file: file, scope: scope}
	if err := h.registerCheckoutDirs(ctx, fd, root, snapshot, limit); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return h, nil
}

func (h *linuxCheckoutHints) registerCheckoutDirs(ctx context.Context, fd int, root string, snapshot Snapshot, limit int) (resultErr error) {
	caps, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, caps.Close()) }()
	info, err := caps.Stat(".")
	if err != nil || !os.SameFile(info, snapshot.Roots[root].Info) {
		return errors.New("checkout root replaced during registration")
	}
	add := func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir, err := caps.OpenFile(name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		mask := uint32(unix.IN_CLOSE_WRITE | unix.IN_CREATE | unix.IN_DELETE | unix.IN_ATTRIB | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_ONLYDIR)
		wd, err := unix.InotifyAddWatch(fd, "/proc/self/fd/"+strconv.FormatUint(uint64(dir.Fd()), 10), mask)
		if name == "." && err == nil {
			// #nosec G115 -- Linux watch descriptors have signed 32-bit ABI width.
			h.rootWatch = int32(wd)
		}
		return errors.Join(err, dir.Close())
	}
	if err = add("."); err != nil {
		return err
	}
	// Register only already observed directories. Missing or newly created
	// directories remain covered by full request scans and periodic audits.
	var dirs []string
	for path, item := range snapshot.Entries {
		if path != root && item.Mode.IsDir() && h.scope.includes(path) {
			dirs = append(dirs, path)
		}
	}
	slices.Sort(dirs)
	for _, path := range dirs[:min(limit-1, len(dirs))] {
		name, err := filepath.Rel(root, path)
		if err != nil || add(name) != nil {
			break
		}
	}
	return ctx.Err()
}

func (h *linuxCheckoutHints) Run(ctx context.Context, wake func()) {
	// os.File uses the runtime poller for this nonblocking descriptor. Closing
	// it wakes a pending Read; join that callback before returning ownership.
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		if err := h.Close(); err != nil {
			wake()
		}
		close(done)
	})
	defer func() {
		if !stop() {
			<-done
		}
	}()
	var buf [32 << 10]byte
	for {
		n, err := h.file.Read(buf[:])
		if err != nil {
			if ctx.Err() == nil {
				wake()
			}
			return
		}
		changed := false
		for off := 0; off+unix.SizeofInotifyEvent <= n; {
			mask := binary.NativeEndian.Uint32(buf[off+4 : off+8])
			// #nosec G115 -- inotify encodes its signed descriptor as four bytes.
			wd := int32(binary.NativeEndian.Uint32(buf[off : off+4]))
			if mask&unix.IN_Q_OVERFLOW != 0 || wd == h.rootWatch && mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_UNMOUNT|unix.IN_IGNORED) != 0 {
				wake()
				return
			}
			nameLen := int(binary.NativeEndian.Uint32(buf[off+12 : off+16]))
			end := off + unix.SizeofInotifyEvent + nameLen
			if end > n || end < off {
				wake()
				return
			}
			name := buf[off+unix.SizeofInotifyEvent : end]
			if i := slices.Index(name, byte(0)); i >= 0 {
				name = name[:i]
			}
			// Every registered directory lies below the root, so a
			// child that the scope ignores leaves the inventory.
			if !h.scope.ignores(string(name)) {
				changed = true
			}
			off = end
		}
		if changed {
			wake()
		}
	}
}

func (h *linuxCheckoutHints) Close() error {
	err := h.file.Close()
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}
