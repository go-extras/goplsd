//go:build linux

package watch

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"golang.org/x/sys/unix"
)

const inotifyMask = unix.IN_ATTRIB | unix.IN_CLOSE_WRITE | unix.IN_CREATE |
	unix.IN_DELETE | unix.IN_DELETE_SELF | unix.IN_MODIFY | unix.IN_MOVE_SELF |
	unix.IN_MOVED_FROM | unix.IN_MOVED_TO

type inotifyChangeSource struct {
	changeSourceState
	ctx      context.Context
	cancel   context.CancelFunc
	fd       int
	wakeRead int
	wakeSend int
	journal  *changeJournal
	done     chan struct{}
	close    sync.Once
	closeErr error
	options  Options
	filters  directoryFilters
	watches  map[int32]string
	paths    map[string]int32
}

type changeSourceState struct {
	mu  sync.Mutex
	err error
}

func (s *changeSourceState) setError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
}

func (s *changeSourceState) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func newChangeSource(ctx context.Context, options Options) (ChangeSource, error) {
	filters, err := parseFilters(options.Filters)
	if err != nil {
		return nil, err
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, errors.Join(ErrChangeSourceUnavailable, err)
	}
	wake := [2]int{-1, -1}
	if err := unix.Pipe2(wake[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		return nil, errors.Join(ErrChangeSourceUnavailable, err, unix.Close(fd))
	}
	watchCtx, cancel := context.WithCancel(context.Background())
	s := &inotifyChangeSource{ctx: watchCtx, cancel: cancel, fd: fd, wakeRead: wake[0], wakeSend: wake[1], journal: newChangeJournal(options.MaxFiles), done: make(chan struct{}), options: options, filters: filters, watches: make(map[int32]string), paths: make(map[string]int32)}
	if err := s.arm(ctx); err != nil {
		cancel()
		cleanupErr := errors.Join(unix.Close(s.wakeRead), unix.Close(s.wakeSend), unix.Close(s.fd))
		return nil, errors.Join(ErrChangeSourceUnavailable, err, cleanupErr)
	}
	go s.run()
	return s, nil
}

func (s *inotifyChangeSource) Changes() <-chan struct{} { return s.journal.wake }
func (s *inotifyChangeSource) Cursor() uint64           { return s.journal.cursor() }
func (s *inotifyChangeSource) Drain() ChangeBatch       { return s.journal.drain() }

func (s *inotifyChangeSource) Close() error {
	s.close.Do(func() {
		s.cancel()
		// Close owns the only write endpoint. Closing it wakes the reader via
		// POLLHUP even if no notification has arrived.
		closeErr := unix.Close(s.wakeSend)
		<-s.done
		s.closeErr = errors.Join(closeErr, s.Err())
	})
	return s.closeErr
}

func (s *inotifyChangeSource) arm(ctx context.Context) error {
	// An exact journal path must use the same spelling as the inventory. The
	// signal-only fallback could watch an alias target, but mapping an event
	// back through multiple aliases is ambiguous. Retain polling for aliases.
	for logical, binding := range s.options.bindings {
		if logical != binding.physical {
			return ErrChangeSourceUnavailable
		}
	}
	remaining := s.options.MaxFiles
	for _, root := range s.watchRoots() {
		if err := s.addTree(ctx, root, &remaining); err != nil {
			return err
		}
	}
	return nil
}

func (s *inotifyChangeSource) watchRoots() []string {
	var roots []string
	add := func(path string) {
		path = filepath.Clean(path)
		if binding, ok := s.options.bindings[path]; ok {
			path = binding.physical
		}
		for _, current := range roots {
			if Within(current, path) {
				return
			}
		}
		roots = slices.DeleteFunc(roots, func(current string) bool { return Within(path, current) })
		roots = append(roots, path)
	}
	for _, root := range slices.Concat(s.options.Roots, s.options.ShallowRoots, s.options.IdentityRoots) {
		add(root)
	}
	for _, path := range slices.Concat(s.options.Files, s.options.GoCandidates) {
		base := s.options.configurationBases[filepath.Clean(path)]
		if base == "" {
			base = filepath.Dir(path)
		}
		add(base)
	}
	slices.Sort(roots)
	return roots
}

func (s *inotifyChangeSource) addTree(ctx context.Context, root string, remaining *int) error {
	pending := []string{root}
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := pending[len(pending)-1]
		pending[len(pending)-1] = ""
		pending = pending[:len(pending)-1]
		if err := s.add(path); err != nil {
			return err
		}
		var err error
		pending, err = s.queueDirectories(ctx, path, pending, remaining)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *inotifyChangeSource) queueDirectories(ctx context.Context, path string, pending []string, remaining *int) (_ []string, resultErr error) {
	// #nosec G304 -- The caller enumerates directories beneath its registered roots.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	// #nosec G115 -- A successfully opened Linux file descriptor is nonnegative.
	file := os.NewFile(uintptr(fd), path)
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, readErr := file.ReadDir(min(*remaining, 127) + 1)
		if len(entries) > *remaining {
			return nil, errors.New("filesystem change source exceeded traversal limit")
		}
		*remaining -= len(entries)
		for _, entry := range entries {
			child := filepath.Join(path, entry.Name())
			if !s.interested(child, entry.IsDir()) {
				continue
			}
			// A linked target can be outside the watched path set.
			if entry.Type()&os.ModeSymlink != 0 {
				return nil, ErrChangeSourceUnavailable
			}
			if entry.IsDir() && entry.Name() != ".git" {
				pending = append(pending, child)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return pending, nil
		}
		if readErr != nil {
			return nil, readErr
		}
	}
}

func (s *inotifyChangeSource) interested(path string, directory bool) bool {
	if excludedRoot(s.options, path) {
		return false
	}
	for _, scopes := range [][]string{s.options.Files, s.options.GoCandidates, s.options.ShallowRoots} {
		for _, scope := range scopes {
			if Within(scope, path) || directory && Within(path, scope) {
				return true
			}
		}
	}
	if s.leavesOut(path, directory) {
		return false
	}
	roots := s.options.Roots
	if s.options.FilterRoot != "" {
		roots = []string{s.options.FilterRoot}
	}
	include, descend := filterPath(roots, s.filters, path)
	return include || directory && descend
}

// leavesOut reports a path in a hidden directory, or a directory that is
// another checkout. The inventory lists such a directory only for a root inside
// it, an inclusion filter or an embed pattern. Events for an embedded one are
// not reported. Each request compares its files.
func (s *inotifyChangeSource) leavesOut(path string, directory bool) bool {
	roots := slices.Concat(s.options.Roots, s.options.IdentityRoots)
	if directory && slices.ContainsFunc(roots, func(root string) bool { return Within(path, root) }) {
		return false
	}
	base := ""
	for _, root := range roots {
		if root = filepath.Clean(root); len(root) > len(base) && Within(root, path) {
			base = root
		}
	}
	if base == "" {
		return false
	}
	parent := path
	if !directory {
		parent = filepath.Dir(path)
	}
	for ; parent != base && Within(base, parent); parent = filepath.Dir(parent) {
		if hiddenDirectory(parent) && !s.filters.nameDirectory(s.options, parent) {
			return true
		}
	}
	return directory && s.nestedCheckout(path)
}

func (s *inotifyChangeSource) nestedCheckout(path string) bool {
	if _, err := os.Lstat(filepath.Join(path, ".git")); err != nil || s.filters.nameDirectory(s.options, path) {
		return false
	}
	directory, err := os.OpenRoot(path)
	if err != nil {
		return false
	}
	nested, err := nestedCheckout(directory)
	return directory.Close() == nil && err == nil && nested
}

func (s *inotifyChangeSource) add(path string) error {
	path = filepath.Clean(path)
	if _, exists := s.paths[path]; exists {
		return nil
	}
	if len(s.paths) >= s.options.MaxFiles {
		return errors.New("filesystem change source exceeded inventory limit")
	}
	wd, err := unix.InotifyAddWatch(s.fd, path, inotifyMask|unix.IN_ONLYDIR|unix.IN_EXCL_UNLINK)
	if err != nil {
		return err
	}
	// #nosec G115 -- Linux inotify watch descriptors are signed 32-bit kernel values returned through an int API.
	descriptor := int32(wd)
	s.watches[descriptor] = path
	s.paths[path] = descriptor
	return nil
}

func (s *inotifyChangeSource) run() {
	defer close(s.done)
	defer close(s.journal.wake)
	defer s.cancel()
	defer func() {
		s.setError(errors.Join(unix.Close(s.fd), unix.Close(s.wakeRead)))
	}()
	// #nosec G115 -- Linux file descriptors fit the pollfd ABI's signed 32-bit field.
	poll := []unix.PollFd{{Fd: int32(s.fd), Events: unix.POLLIN}, {Fd: int32(s.wakeRead), Events: unix.POLLIN}}
	buffer := make([]byte, 64<<10)
	for {
		_, err := unix.Poll(poll, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			s.setError(err)
			return
		}
		if poll[1].Revents != 0 {
			return
		}
		if poll[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			s.setError(errors.New("inotify descriptor became unavailable"))
			return
		}
		if poll[0].Revents&unix.POLLIN == 0 {
			continue
		}
		n, readErr := unix.Read(s.fd, buffer)
		if errors.Is(readErr, unix.EINTR) || errors.Is(readErr, unix.EAGAIN) {
			continue
		}
		if readErr != nil {
			s.setError(readErr)
			return
		}
		if !s.consume(buffer[:n]) {
			return
		}
	}
}

func (s *inotifyChangeSource) consume(buffer []byte) bool {
	const header = unix.SizeofInotifyEvent
	remaining := s.options.MaxFiles
	for offset := 0; offset+header <= len(buffer); {
		// #nosec G115 -- Preserve the kernel's signed 32-bit inotify descriptor bit pattern, including -1 for overflow.
		wd := int32(binary.NativeEndian.Uint32(buffer[offset:]))
		mask := binary.NativeEndian.Uint32(buffer[offset+4:])
		nameLen := int(binary.NativeEndian.Uint32(buffer[offset+12:]))
		next := offset + header + nameLen
		if next > len(buffer) {
			s.setError(errors.New("truncated inotify event"))
			return false
		}
		name := buffer[offset+header : next]
		if zero := slices.Index(name, byte(0)); zero >= 0 {
			name = name[:zero]
		}
		parent, known := s.watches[wd]
		path := parent
		if len(name) != 0 {
			path = filepath.Join(parent, string(name))
		}
		if mask&unix.IN_IGNORED != 0 {
			if known {
				delete(s.watches, wd)
				delete(s.paths, parent)
			}
		}
		if mask&unix.IN_Q_OVERFLOW != 0 {
			// Lost events may include creation or retirement of a watched
			// directory. Publish a reconciliation request and end this source;
			// the editor switches back to its bounded inventory poll.
			s.journal.record(PathChange{}, true)
			return false
		}
		if !known {
			s.journal.record(PathChange{}, true)
			offset = next
			continue
		}
		directory := mask&unix.IN_ISDIR != 0
		if !s.interested(path, directory || len(name) == 0) {
			offset = next
			continue
		}
		if mask&(unix.IN_MOVE_SELF|unix.IN_UNMOUNT) != 0 || directory && mask&unix.IN_MOVED_FROM != 0 {
			// The old descriptors can continue to report events under their
			// previous names. Switch to polling instead of trusting the map.
			s.journal.record(PathChange{}, true)
			return false
		}
		reconcile := mask&(unix.IN_UNMOUNT|unix.IN_MOVE_SELF|unix.IN_DELETE_SELF|unix.IN_IGNORED) != 0
		var change ChangeMask
		if mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0 {
			change |= ChangeCreated
		}
		if mask&(unix.IN_ATTRIB|unix.IN_CLOSE_WRITE|unix.IN_MODIFY) != 0 {
			change |= ChangeModified
		}
		if mask&(unix.IN_DELETE|unix.IN_MOVED_FROM|unix.IN_DELETE_SELF) != 0 {
			change |= ChangeDeleted
		}
		if mask&unix.IN_ISDIR != 0 && mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0 && len(name) != 0 {
			if err := s.addTree(s.ctx, path, &remaining); err != nil {
				// A partial walk can leave other branches unwatched, even
				// when the first missing entry is an ordinary rename race.
				s.journal.record(PathChange{}, true)
				if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, context.Canceled) {
					s.setError(err)
				}
				return false
			}
			// A moved-in directory may already contain files for which inotify
			// cannot retroactively report events.
			reconcile = true
		}
		if change != 0 || reconcile {
			s.journal.record(PathChange{Path: path, Mask: change, Directory: directory}, reconcile)
		}
		offset = next
	}
	return true
}
