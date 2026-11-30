//go:build linux

package watch

import (
	"encoding/binary"
	"errors"
	"io/fs"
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
	fd       int
	wakeRead int
	wakeSend int
	journal  *changeJournal
	done     chan struct{}
	close    sync.Once
	closeErr error
	options  Options
	filters  []directoryFilter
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

func newChangeSource(options Options) (ChangeSource, error) {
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
	s := &inotifyChangeSource{fd: fd, wakeRead: wake[0], wakeSend: wake[1], journal: newChangeJournal(options.MaxFiles), done: make(chan struct{}), options: options, filters: filters, watches: make(map[int32]string), paths: make(map[string]int32)}
	if err := s.arm(); err != nil {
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
		// Close owns the only write endpoint. Closing it wakes the reader via
		// POLLHUP even if no notification has arrived.
		closeErr := unix.Close(s.wakeSend)
		<-s.done
		s.closeErr = errors.Join(closeErr, s.Err())
	})
	return s.closeErr
}

func (s *inotifyChangeSource) arm() error {
	// An exact journal path must use the same spelling as the inventory. The
	// signal-only fallback could watch an alias target, but mapping an event
	// back through multiple aliases is ambiguous. Retain polling for aliases.
	for logical, binding := range s.options.bindings {
		if logical != binding.physical {
			return ErrChangeSourceUnavailable
		}
	}
	for _, root := range s.watchRoots() {
		if err := s.addTree(root, true); err != nil {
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

func (s *inotifyChangeSource) addTree(root string, recursive bool) error {
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return s.add(filepath.Dir(root))
	}
	if !recursive {
		return s.add(root)
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !s.interested(path, entry.IsDir()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// A write through a link target outside the watched tree need not emit
		// an event for the link's parent. Retain polling rather than claiming a
		// complete event path for an inventory containing aliases.
		if entry.Type()&os.ModeSymlink != 0 {
			return ErrChangeSourceUnavailable
		}
		if !entry.IsDir() {
			return nil
		}
		if path != root && filepath.Base(path) == ".git" {
			return filepath.SkipDir
		}
		return s.add(path)
	})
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
	roots := s.options.Roots
	if s.options.FilterRoot != "" {
		roots = []string{s.options.FilterRoot}
	}
	include, descend := filterPath(roots, s.filters, path)
	return include || directory && descend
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
			if err := s.addTree(path, true); err != nil && !errors.Is(err, os.ErrNotExist) {
				s.setError(err)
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
