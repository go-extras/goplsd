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
	changes  chan struct{}
	done     chan struct{}
	close    sync.Once
	options  Options
	watches  map[int32]string
	paths    map[string]int32
}

func newChangeSource(options Options) (ChangeSource, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, errors.Join(ErrChangeSourceUnavailable, err)
	}
	wake := [2]int{-1, -1}
	if err := unix.Pipe2(wake[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		_ = unix.Close(fd)
		return nil, errors.Join(ErrChangeSourceUnavailable, err)
	}
	s := &inotifyChangeSource{fd: fd, wakeRead: wake[0], wakeSend: wake[1], changes: make(chan struct{}, 1), done: make(chan struct{}), options: options, watches: make(map[int32]string), paths: make(map[string]int32)}
	if err := s.arm(); err != nil {
		_ = unix.Close(s.wakeRead)
		_ = unix.Close(s.wakeSend)
		_ = unix.Close(s.fd)
		return nil, errors.Join(ErrChangeSourceUnavailable, err)
	}
	go s.run()
	return s, nil
}

func (s *inotifyChangeSource) Changes() <-chan struct{} { return s.changes }

func (s *inotifyChangeSource) Close() error {
	s.close.Do(func() {
		_, _ = unix.Write(s.wakeSend, []byte{1})
		<-s.done
	})
	return nil
}

func (s *inotifyChangeSource) arm() error {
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
		if excludedRoot(s.options, path) {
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
	s.watches[int32(wd)] = path
	s.paths[path] = int32(wd)
	return nil
}

func (s *inotifyChangeSource) run() {
	defer close(s.done)
	defer close(s.changes)
	defer func() {
		_ = unix.Close(s.fd)
		_ = unix.Close(s.wakeRead)
		_ = unix.Close(s.wakeSend)
	}()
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
		for {
			n, readErr := unix.Read(s.fd, buffer)
			if errors.Is(readErr, unix.EINTR) {
				continue
			}
			if errors.Is(readErr, unix.EAGAIN) {
				break
			}
			if readErr != nil {
				s.setError(readErr)
				return
			}
			if n == 0 {
				break
			}
			if !s.consume(buffer[:n]) {
				return
			}
		}
	}
}

func (s *inotifyChangeSource) consume(buffer []byte) bool {
	const header = unix.SizeofInotifyEvent
	dirty := false
	for offset := 0; offset+header <= len(buffer); {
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
		if mask&unix.IN_IGNORED != 0 {
			if path, exists := s.watches[wd]; exists {
				delete(s.watches, wd)
				delete(s.paths, path)
			}
		}
		if mask&unix.IN_Q_OVERFLOW != 0 {
			dirty = true
		}
		if mask&(unix.IN_UNMOUNT|unix.IN_MOVE_SELF|unix.IN_DELETE_SELF) != 0 {
			dirty = true
		}
		if mask&inotifyMask != 0 {
			dirty = true
		}
		if mask&unix.IN_ISDIR != 0 && mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0 && len(name) != 0 {
			if parent, exists := s.watches[wd]; exists {
				if err := s.addTree(filepath.Join(parent, string(name)), true); err != nil && !errors.Is(err, os.ErrNotExist) {
					s.setError(err)
					return false
				}
			}
		}
		offset = next
	}
	if dirty {
		select {
		case s.changes <- struct{}{}:
		default:
		}
	}
	return true
}
