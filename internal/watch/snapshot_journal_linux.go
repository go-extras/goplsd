//go:build linux

package watch

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/contract"
)

const snapshotDirectoryMask = unix.IN_ATTRIB | unix.IN_CLOSE_WRITE | unix.IN_CREATE |
	unix.IN_DELETE | unix.IN_DELETE_SELF | unix.IN_MODIFY | unix.IN_MOVE_SELF |
	unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_UNMOUNT | unix.IN_DONT_FOLLOW |
	unix.IN_EXCL_UNLINK | unix.IN_ONLYDIR

// A journal without file marks trusts the watches of the directories for this
// time. They do not report a write through a hard link in another directory,
// nor one through a memory mapping before the mapping ends. The next check
// after that time compares the metadata of the complete scope.
const directoryWalkInterval = 5 * time.Second

type platformSnapshotJournal struct {
	setup   *journalSetup
	mu      sync.Mutex
	fd      int
	mountFD int
	// mounts holds the mount table lines that can change what a path below
	// mountRoots resolves to, as read after mountFD was opened.
	mounts     []string
	mountRoots []string
	// files is nil if the journal has only the watches of the directories.
	// walked is then the start of the last walk through the complete scope.
	files   *fanotifyFileJournal
	walked  time.Time
	maximum int
	roots   map[string]rootBinding
	watched map[string]int32
	// downloads holds the module cache download directories whose only
	// tracked entries are .ziphash and .partial files. filtered marks their
	// watches while no other use needs every entry. A watch that any use
	// needs in full stays widened, whichever path reached it and in whatever
	// order the uses registered.
	downloads map[string]downloadDirectory
	filtered  map[int32]downloadDirectory
	widened   map[int32]bool
	// opened has the directories that the scan has read, by their paths. The
	// scan holds them open, but a watch follows the path.
	opened map[string]fs.FileInfo
	// filesystems tells for each device of a file whether the journal
	// supports its filesystem.
	filesystems map[uint64]bool
	dirty       bool
	closed      bool
	// settled is set once the scan that built the journal has finished and
	// its first check passed. Work that assumes the scan is over waits for it.
	settled bool
	// buffer belongs to the holder of mu. The scanners have their own.
	buffer [64 << 10]byte
}

// downloadDirectory names the tracked entries of a module cache download
// directory and the versions they belong to.
type downloadDirectory struct {
	names    map[string]bool
	versions map[string]bool
}

type snapshotFileProof struct {
	path        string
	info        fs.FileInfo
	fingerprint Fingerprint
}

// journalSetup belongs to one observation. Its scans run serially and
// only the scan building a journal installs watches. A failed install
// can leave thousands of watches to discard before the next poll.
type journalSetup struct {
	retryAfter time.Time
	install    func(int, string, uint32) (int, error)
	files      func(int, func()) *fanotifyFileJournal
	mark       func(int, uint, uint64, int, string) error
	// declined is the reason why the system did not support a complete
	// journal at the last attempt.
	declined string
	// directories permits a journal without file marks. After the system
	// refused marks for the reason in refusedMarks, marksAfter is the time of
	// the next attempt.
	directories  bool
	refusedMarks string
	marksAfter   time.Time
}

func (setup *journalSetup) allowDirectories() { setup.directories = true }

func (setup *journalSetup) fullScans() string { return setup.declined }

// backOff declines a journal for a minute. Its next attempt would install and
// discard thousands of watches or marks again.
func (setup *journalSetup) backOff(reason string) {
	setup.declined, setup.retryAfter = reason, time.Now().Add(time.Minute)
}

// backOffMarks declines file marks for a minute. If the watches of the
// directories are enough, the next check can still have a journal.
func (setup *journalSetup) backOffMarks(reason string) {
	if !setup.directories {
		setup.backOff(reason)
		return
	}
	setup.declined, setup.refusedMarks, setup.marksAfter = reason, reason, time.Now().Add(time.Minute)
}

// directoriesSuffice reports whether the watches of the directories see the
// ordinary changes of a scope. A file that is a mount of its own belongs to a
// directory elsewhere, and shallow roots are inputs outside the checkout.
func (setup *journalSetup) directoriesSuffice(options Options, journal *platformSnapshotJournal) bool {
	return setup.directories && len(options.ShallowRoots) == 0 && len(options.GoCandidates) == 0 &&
		!mountsFile(journal.mounts, journal.mountRoots)
}

// refuseFilesystem backs off when the scope contains a filesystem whose changes
// the journal cannot follow, such as one mounted below the checkout root.
func (j *platformSnapshotJournal) refuseFilesystem() {
	j.mu.Lock()
	if !j.dirty {
		j.setup.backOff(FullScansFilesystem)
	}
	j.dirty = true
	j.mu.Unlock()
}

// markFiles returns the file half of a journal, or nil without fanotify inode
// marks. Containers often deny them, and some filesystems and older kernels do
// not have them. An inotify watch per file is no substitute. Reading a file to
// verify it queues an event in every other journal of the same checkout, so
// two journals keep invalidating each other, and a few large checkouts use up
// the watch limit of the user.
func (setup *journalSetup) markFiles(options Options, idle func()) *fanotifyFileJournal {
	if time.Now().Before(setup.marksAfter) {
		setup.declined = setup.refusedMarks
		return nil
	}
	files := setup.files(options.MaxFiles, idle)
	if files == nil {
		setup.declined = FullScansNoFileEvents
		return nil
	}
	files.mark = setup.mark
	for _, binding := range options.bindings {
		if !files.supports(binding.physical) {
			setup.declined = FullScansNoFileEvents
			_ = files.close() //nolint:errcheck // The new journal holds no marks yet.
			return nil
		}
	}
	return files
}

func (setup *journalSetup) open(options Options) *platformSnapshotJournal {
	// Skip only the optional journal. scanTracked still checks the entire
	// scope using the same fallback as an unsupported filesystem.
	if time.Now().Before(setup.retryAfter) {
		return nil
	}
	setup.declined = ""
	if setup.install == nil {
		setup.install = unix.InotifyAddWatch
	}
	if setup.files == nil {
		setup.files = newFanotifyFileJournal
	}
	if setup.mark == nil {
		setup.mark = unix.FanotifyMark
	}
	// Only the explicit poll in current may consume this descriptor's mount event.
	mountFD, err := unix.Open("/proc/self/mountinfo", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	owned := false
	defer func() {
		if !owned {
			_ = unix.Close(mountFD) //nolint:errcheck // This constructor declined the optional kernel observation.
		}
	}()
	var filesystem unix.Statfs_t
	if unix.Fstatfs(mountFD, &filesystem) != nil || filesystem.Type != unix.PROC_SUPER_MAGIC {
		return nil
	}
	for path, binding := range options.bindings {
		if filepath.Clean(path) != filepath.Clean(binding.physical) || !snapshotJournalFilesystem(binding.physical) {
			setup.declined = FullScansFilesystem
			return nil
		}
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		if errors.Is(err, unix.EMFILE) {
			setup.declined = FullScansWatchLimit
		}
		return nil
	}
	owned = true
	maximum := options.MaxFiles
	if len(options.bindings) <= int(^uint(0)>>1)-maximum {
		maximum += len(options.bindings)
	}
	mountRoots := snapshotMountRoots(options)
	mounts, err := relevantMounts(mountRoots)
	if err != nil {
		_ = unix.Close(fd) //nolint:errcheck // The new inotify descriptor holds no watches yet.
		owned = false
		return nil
	}
	journal := &platformSnapshotJournal{setup: setup, walked: time.Now(), fd: fd, mountFD: mountFD, mounts: mounts, mountRoots: mountRoots, maximum: maximum, roots: options.bindings, watched: make(map[string]int32),
		downloads: downloadDirectories(options), filtered: make(map[int32]downloadDirectory), widened: make(map[int32]bool), opened: make(map[string]fs.FileInfo), filesystems: make(map[uint64]bool)}
	journal.files = setup.markFiles(options, journal.settleIdleOpens)
	if journal.files == nil {
		if !setup.directoriesSuffice(options, journal) {
			_ = journal.close() //nolint:errcheck // The new inotify descriptor holds no watches yet.
			return nil
		}
		setup.declined = FullScansNoFileEvents
	}
	for _, binding := range options.bindings {
		path := filepath.Clean(binding.physical)
		journal.watchDirectoryAs(path, journal.downloads[path].names != nil)
	}
	if journal.dirty {
		_ = journal.close() //nolint:errcheck // Setup has already failed closed and this constructor cannot return a cleanup error.
		return nil
	}
	return journal
}

func snapshotJournalFilesystem(path string) bool {
	supported, err := journalFilesystem(path)
	return supported && err == nil
}

func journalFilesystem(path string) (bool, error) {
	var info unix.Statfs_t
	if err := unix.Statfs(path, &info); err != nil {
		return false, err
	}
	return supportedJournalFilesystem(info), nil
}

func supportedJournalFilesystem(info unix.Statfs_t) bool {
	switch int64(info.Type) {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.TMPFS_MAGIC:
		return true
	default:
		return false
	}
}

// downloadDirectories finds the explicit-file bases that are module cache
// download directories: every scope path based there is a .ziphash or
// .partial file directly inside, and no root, shallow root, identity root or
// Go candidate covers the directory.
func downloadDirectories(options Options) map[string]downloadDirectory {
	downloads := make(map[string]downloadDirectory)
	disqualified := make(map[string]bool)
	for _, path := range options.Files {
		path = filepath.Clean(path)
		base := options.configurationBases[path]
		name := filepath.Base(path)
		version, ok := strings.CutSuffix(name, ".ziphash")
		if !ok {
			version, ok = strings.CutSuffix(name, ".partial")
		}
		if !ok || version == "" || filepath.Dir(path) != base {
			disqualified[base] = true
			continue
		}
		directory := downloads[base]
		if directory.names == nil {
			directory = downloadDirectory{names: make(map[string]bool), versions: make(map[string]bool)}
			downloads[base] = directory
		}
		directory.names[name] = true
		directory.versions[version] = true
	}
	for _, path := range options.GoCandidates {
		path = filepath.Clean(path)
		disqualified[path] = true
		disqualified[options.configurationBases[path]] = true
	}
	for _, path := range slices.Concat(options.ShallowRoots, options.IdentityRoots) {
		disqualified[filepath.Clean(path)] = true
	}
	for base := range downloads {
		if disqualified[base] || slices.ContainsFunc(options.Roots, func(root string) bool { return Within(root, base) }) {
			delete(downloads, base)
		}
	}
	return downloads
}

// watchDirectory watches a directory whose every entry can matter.
func (j *platformSnapshotJournal) watchDirectory(path string) {
	j.watchDirectoryAs(filepath.Clean(path), false)
}

// watchOpenedDirectory watches a directory that the scan reads through a handle.
func (j *platformSnapshotJournal) watchOpenedDirectory(path string, opened fs.FileInfo) {
	path = filepath.Clean(path)
	j.watchDirectory(path)
	j.mu.Lock()
	defer j.mu.Unlock()
	if known := j.opened[path]; known != nil && !os.SameFile(known, opened) {
		j.dirty = true
	}
	j.opened[path] = opened
}

// watchDirectoryFor watches a directory for a lookup of the named entry.
func (j *platformSnapshotJournal) watchDirectoryFor(path, name string) {
	path = filepath.Clean(path)
	j.watchDirectoryAs(path, j.downloads[path].names[name])
}

// watchDirectoryAs watches a directory. A download directory keeps its
// filter only while every use names one of its tracked entries; any other
// use widens the watch to every entry for the life of the journal. The kernel
// gives every path to one directory the same watch, so widening belongs to
// the watch rather than to the path.
func (j *platformSnapshotJournal) watchDirectoryAs(path string, download bool) {
	j.mu.Lock()
	watch, exists := j.watched[path]
	if exists {
		j.useWatch(watch, path, download)
	}
	skip := j.dirty || j.closed || exists
	j.mu.Unlock()
	if skip {
		return
	}
	if supported, err := journalFilesystem(path); err != nil {
		j.invalidate()
		return
	} else if !supported {
		j.refuseFilesystem()
		return
	}
	watch, watched := j.addWatch(path)
	if !watched {
		return
	}
	j.mu.Lock()
	j.useWatch(watch, path, download)
	j.mu.Unlock()
}

// useWatch records one use of a directory watch. The caller holds j.mu.
func (j *platformSnapshotJournal) useWatch(watch int32, path string, download bool) {
	if !download {
		j.widened[watch] = true
	}
	if j.widened[watch] {
		delete(j.filtered, watch)
	} else if _, filtered := j.filtered[watch]; !filtered {
		j.filtered[watch] = j.downloads[path]
	}
}

// transientDownload reports whether an event concerns only the go command's
// bookkeeping for a failed download of a tracked version's zip. Go creates
// the temporary file with os.CreateTemp beside the zip, so its name is the zip
// name followed by ASCII digits and ".tmp", and removes it when the download
// fails. It serializes downloads with an empty <version>.lock file that it
// creates and reopens for writing without ever writing to it. Neither name can
// name, or fold to, a tracked .ziphash or .partial entry, and the go command
// never reads either as module content. A completed download is renamed to
// the zip, which is a different event and still counts, as does any other
// change to the lock.
func transientDownload(directory downloadDirectory, mask uint32, name string) bool {
	if directory.names == nil || name == "" || mask&unix.IN_ISDIR != 0 {
		return false
	}
	if version, ok := strings.CutSuffix(name, ".lock"); ok {
		return directory.versions[version] && mask&^uint32(unix.IN_CREATE|unix.IN_CLOSE_WRITE) == 0
	}
	if mask&^uint32(unix.IN_CREATE|unix.IN_DELETE|unix.IN_MODIFY|unix.IN_CLOSE_WRITE|unix.IN_ATTRIB|unix.IN_MOVED_FROM) != 0 {
		return false
	}
	stem, ok := strings.CutSuffix(name, ".tmp")
	if !ok {
		return false
	}
	digits := len(stem)
	for digits > 0 && stem[digits-1] >= '0' && stem[digits-1] <= '9' {
		digits--
	}
	if digits == len(stem) {
		return false
	}
	version, ok := strings.CutSuffix(stem[:digits], ".zip")
	return ok && directory.versions[version]
}

// readFile hashes a file and watches it with one open. The scanners of a first
// scan call it at the same time. It returns false if the journal cannot watch
// the file, for example because another program has it open for writing. The
// journal has then given up, and the caller reads the file without it.
func (j *platformSnapshotJournal) readFile(ctx context.Context, parent *os.Root, name, path string, observed fs.FileInfo,
	identity [reuseIdentitySize]byte, buffer []byte,
) (Fingerprint, fs.FileInfo, bool) {
	file, leased := j.leaseFile(parent, name, observed)
	if file == nil {
		return Fingerprint{}, nil, false
	}
	defer func() {
		if err := file.Close(); err != nil {
			j.invalidate()
		}
	}()
	digest, err := hashSnapshotFile(ctx, file, leased.Size(), buffer)
	if err != nil {
		j.invalidate()
		return Fingerprint{}, nil, false
	}
	fingerprint := Fingerprint{Digest: digest, ReuseIdentity: identity, Size: leased.Size(), Mode: leased.Mode(), Modified: leased.ModTime()}
	if j.markFile(ctx, parent, name, path, file, leased, fingerprint) != nil {
		return Fingerprint{}, nil, false
	}
	return fingerprint, leased, true
}

// watchFile watches a file that the scan has read before, or whose content an
// earlier scan has proven.
func (j *platformSnapshotJournal) watchFile(ctx context.Context, parent *os.Root, name, path string, observed, expected fs.FileInfo, fingerprint Fingerprint, buffer []byte) error {
	file, leased := j.leaseFile(parent, name, nil)
	if file == nil {
		return nil
	}
	defer func() {
		if err := file.Close(); err != nil {
			j.invalidate()
		}
	}()
	if !sameSnapshotFile(expected, leased) {
		j.invalidate()
		return failure(contract.CodeNotReady, nil)
	}
	// A qualified identity from before the read may prove the same bytes.
	// Otherwise, reproduce the fingerprint while writers are excluded.
	observedIdentity, _ := contentReuseIdentity(path, observed)
	current, err := j.verifyFileContent(ctx, file, snapshotFileProof{path: path, fingerprint: fingerprint}, leased,
		observedIdentity == fingerprint.ReuseIdentity, buffer)
	if err != nil || !current {
		j.invalidate()
		return failure(contract.CodeNotReady, err)
	}
	return j.markFile(ctx, parent, name, path, file, leased, fingerprint)
}

// leaseFile opens a file for the journal and excludes writers until it is
// closed. It returns no file if the journal has given up. A temporary read
// lease proves that no writable descriptor or shared writable mapping predates
// the file watch. The watch then observes every later open, including one
// through an outside hard link, before it can create a writable mapping.
// Without an expected file, the caller compares the metadata.
func (j *platformSnapshotJournal) leaseFile(parent *os.Root, name string, expected fs.FileInfo) (*os.File, fs.FileInfo) {
	if !j.watchesFiles() {
		return nil, nil
	}
	file, err := parent.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		j.invalidate()
		return nil, nil
	}
	leased := leaseSnapshotFile(file)
	info, err := file.Stat()
	switch {
	case err != nil:
		j.invalidate()
	case !j.supportsFile(file, info):
		j.refuseFilesystem()
	case !leased || expected != nil && !sameSnapshotFile(expected, info):
		j.invalidate()
	default:
		return file, info
	}
	_ = file.Close() //nolint:errcheck // The journal has given up, and nothing was read.
	return nil, nil
}

func (j *platformSnapshotJournal) watchesFiles() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.files != nil && !j.dirty && !j.closed
}

// supportsFile checks the filesystem of a file once for each device. A mount
// that replaces the device ends the journal.
func (j *platformSnapshotJournal) supportsFile(file *os.File, info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	device := uint64(stat.Dev)
	supported, known := j.filesystems[device]
	if !known {
		var filesystem unix.Statfs_t
		supported = unix.Fstatfs(int(file.Fd()), &filesystem) == nil && supportedJournalFilesystem(filesystem)
		j.filesystems[device] = supported
	}
	return supported
}

// markFile marks a leased file whose content the fingerprint describes.
func (j *platformSnapshotJournal) markFile(ctx context.Context, parent *os.Root, name, path string, file *os.File, leased fs.FileInfo, fingerprint Fingerprint) error {
	// Mark the file through the leased descriptor. The original path can move
	// in the meantime, even when it later names this file again.
	j.mu.Lock()
	if !j.dirty && !j.closed && !j.files.add(ctx, file, path, leased, fingerprint) {
		j.dirty = true
		if refused := j.files.refused; errors.Is(refused, unix.ENOSPC) {
			j.setup.backOffMarks(FullScansWatchLimit)
		} else if refused != nil {
			j.setup.backOffMarks(FullScansNoFileEvents)
		}
	}
	j.mu.Unlock()
	after, afterErr := parent.Lstat(name)
	if afterErr != nil || !sameSnapshotFile(leased, after) || !snapshotReadLeaseCurrent(file) {
		j.invalidate()
		return failure(contract.CodeNotReady, afterErr)
	}
	return nil
}

// leaseSnapshotFile takes a read lease. SIGWINCH is harmless if a conflicting
// open races the short lease window; the default SIGIO action could terminate
// the daemon.
func leaseSnapshotFile(file *os.File) bool {
	if _, err := unix.FcntlInt(file.Fd(), unix.F_SETSIG, int(unix.SIGWINCH)); err != nil {
		return false
	}
	_, err := unix.FcntlInt(file.Fd(), unix.F_SETLEASE, unix.F_RDLCK)
	return err == nil
}

func snapshotReadLeaseCurrent(file *os.File) bool {
	lease, err := unix.FcntlInt(file.Fd(), unix.F_GETLEASE, 0)
	return err == nil && lease == unix.F_RDLCK
}

func sameSnapshotFile(left, right fs.FileInfo) bool {
	return os.SameFile(left, right) && left.Mode() == right.Mode() && left.Size() == right.Size() && left.ModTime().Equal(right.ModTime())
}

func (j *platformSnapshotJournal) addWatch(path string) (int32, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.dirty || j.closed {
		return 0, false
	}
	path = filepath.Clean(path)
	if watch, exists := j.watched[path]; exists {
		return watch, true
	}
	if len(j.watched) >= j.maximum {
		j.dirty = true
		return 0, false
	}
	watch, err := j.setup.install(j.fd, path, snapshotDirectoryMask)
	if err != nil {
		if errors.Is(err, unix.ENOSPC) {
			j.setup.backOff(FullScansWatchLimit)
		}
		j.dirty = true
		return 0, false
	}
	// #nosec G115 -- Linux inotify watch descriptors are signed 32-bit kernel values returned through an int API.
	descriptor := int32(watch)
	j.watched[path] = descriptor
	return descriptor, true
}

func (j *platformSnapshotJournal) invalidate() {
	j.mu.Lock()
	j.dirty = true
	j.mu.Unlock()
}

// settle marks the end of the scan that built the journal.
func (j *platformSnapshotJournal) settle() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.settled = true
}

func (j *platformSnapshotJournal) hasCoverage() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return !j.dirty && !j.closed
}

func (j *platformSnapshotJournal) current(ctx context.Context) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.currentLocked(ctx, true, nil)
}

// walkDue reports whether the watches of the directories no longer suffice.
func (j *platformSnapshotJournal) walkDue() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.files == nil && time.Since(j.walked) >= directoryWalkInterval
}

// walkedSince records a walk through the complete scope.
func (j *platformSnapshotJournal) walkedSince(started time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.walked = started
}

// settleIdleOpens verifies the opens that were queued while no request
// checked this journal, so that the next request does not wait for them. It
// gives way to a request that holds the journal, which then sees the opens
// itself, and does nothing until the journal's scan has settled. It never
// waits for an overlapping peer while it holds the journal; the opens then
// stay queued for the next request, which waits with its own deadline. A
// failed check leaves the journal dirty, as the next request would have.
func (j *platformSnapshotJournal) settleIdleOpens() {
	if !j.mu.TryLock() {
		return
	}
	defer j.mu.Unlock()
	if !j.settled {
		return
	}
	_, _ = j.currentLocked(context.Background(), false, nil) //nolint:errcheck // A failed check has already marked the journal dirty for the next request.
}

// currentLocked checks the journal. Without waitForPeers it returns false
// and leaves the journal as it was when an overlapping peer is verifying.
func (j *platformSnapshotJournal) currentLocked(ctx context.Context, waitForPeers bool, edit *journalWrite) (current bool, resultErr error) {
	if j.dirty || j.closed {
		return false, nil
	}
	deferred := false
	defer func() {
		if deferred {
			return
		}
		if current && resultErr == nil {
			current, resultErr = j.mountsCurrent(ctx)
		}
		if !current || resultErr != nil {
			j.dirty = true
		}
	}()
	for path, binding := range j.roots {
		checked, err := checkPinnedPath(path, binding)
		if err != nil {
			return false, nil
		}
		if !checked {
			info, err := rootInfo(binding.physical)
			if err != nil || !os.SameFile(binding.info, info) {
				return false, nil
			}
		}
	}
	if changed, err := j.drain(ctx, edit); changed || err != nil {
		return false, err
	}
	if j.files == nil {
		return true, nil
	}
	if edit != nil && edit.name != "" {
		if !j.refreshFile(ctx, edit) {
			return false, nil
		}
		// Check the directory again after reading the file. The ordinary
		// file checks below also cover every open queued during the read.
		if changed, err := j.drain(ctx, nil); changed || err != nil {
			return false, err
		}
	}
	pending, changed, err := j.files.pending(ctx)
	if err != nil || changed {
		return false, err
	}
	if !pending {
		return true, nil
	}
	if waitForPeers {
		if !j.files.beginRevalidation(ctx) {
			return false, ctx.Err()
		}
	} else if wait, reserved := j.files.reserveRevalidation(); !reserved {
		return false, nil
	} else if wait != nil {
		deferred = true
		return false, nil
	}
	defer j.files.endRevalidation()
	// Take the remaining opens and any events queued during the wait.
	// Even when a peer proved every open, recheck directories below.
	opens, changed, err := j.files.drain(ctx, nil)
	if err != nil || changed {
		return false, err
	}
	var leased []leasedSnapshotFile
	verify := func(ctx context.Context, proof snapshotFileProof) (*os.File, error) {
		file, err := j.verifyOpenedFile(ctx, proof)
		if file != nil {
			leased = append(leased, leasedSnapshotFile{file: file, proof: proof})
		}
		return file, err
	}
	unchanged, err := revalidateSnapshotOpens(ctx, opens, j.files.proofs, verify, func() (map[fanotifyFileKey]int, bool, error) {
		opens, changed, err := j.files.drain(ctx, leased)
		leased = leased[:0]
		return opens, changed, err
	})
	if err != nil || !unchanged {
		return false, err
	}
	changed, err = j.drain(ctx, nil)
	return !changed && err == nil, err
}

// mountsCurrent reports whether no mount that matters to the roots changed.
// Any mount or unmount in the namespace wakes the descriptor, including the
// container and build mounts of unrelated programs. Only a change to a mount
// on a root, on one of its ancestors or below it can hide or reveal a
// watched path, so the table is read again and only those lines compared.
// The replacement descriptor is opened before that read, so it wakes for
// any change the read did not see.
//
// The comparison only shows the table as it is now. While the scan that
// builds the journal runs, a mount that came and went could have shown it
// another directory's entries. The first check after the scan therefore also
// compares each path with the directory or file that the scan has watched. Later,
// the journal reads no directory through a path again: inotify and fanotify marks follow inodes, and a verification
// compares the reopened inode. A mount that left the table as it was
// therefore changed nothing the journal recorded.
func (j *platformSnapshotJournal) mountsCurrent(ctx context.Context) (bool, error) {
	quiet, err := snapshotMountsCurrent(ctx, j.mountFD)
	if quiet || err != nil {
		return quiet, err
	}
	next, err := unix.Open("/proc/self/mountinfo", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, nil
	}
	mounts, err := relevantMounts(j.mountRoots)
	if err != nil || !slices.Equal(mounts, j.mounts) || !j.settled && !j.watchesNamedFiles(ctx) {
		_ = unix.Close(next) //nolint:errcheck // A read-only proc descriptor has nothing to flush.
		return false, nil
	}
	_ = unix.Close(j.mountFD) //nolint:errcheck // A read-only proc descriptor has nothing to flush.
	j.mountFD = next
	return true, nil
}

// snapshotMountRoots returns the directories whose mounts the journal
// depends on: every bound root and the directory of every tracked file,
// both as named and as resolved.
// watchesNamedFiles reports whether the paths name the directories and files
// that the scan has read. A mount could have covered some of them during a part
// of the scan, also only between the open of a directory and its watch. Without
// file marks, the journal does not know the files. It neither knows what a
// lookup through a link has met.
func (j *platformSnapshotJournal) watchesNamedFiles(ctx context.Context) bool {
	if j.files == nil || j.files.multiplePaths {
		return false
	}
	for path, watch := range j.watched {
		if _, root := j.roots[path]; !root || j.opened[path] != nil {
			info, err := os.Lstat(path)
			if err != nil || j.opened[path] == nil || !os.SameFile(j.opened[path], info) {
				return false
			}
		}
		// The kernel returns the existing watch for the same directory.
		again, err := j.setup.install(j.fd, path, snapshotDirectoryMask)
		if err != nil || again != int(watch) || ctx.Err() != nil {
			return false
		}
	}
	for _, proof := range j.files.proofs {
		info, err := os.Lstat(proof.path)
		if err != nil || !sameSnapshotFile(proof.info, info) || ctx.Err() != nil {
			return false
		}
	}
	return true
}

func snapshotMountRoots(options Options) []string {
	roots := make([]string, 0, len(options.bindings)+2*len(options.Files))
	for _, binding := range options.bindings {
		roots = append(roots, filepath.Clean(binding.physical))
	}
	for _, file := range options.Files {
		roots = append(roots, filepath.Dir(filepath.Clean(file)))
		if physical, err := filepath.EvalSymlinks(file); err == nil {
			roots = append(roots, filepath.Dir(physical))
		}
	}
	slices.Sort(roots)
	return slices.Compact(roots)
}

// relevantMounts returns, in table order, the mountinfo lines whose mount
// point is one of roots, an ancestor of one or below one.
func relevantMounts(roots []string) ([]string, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return selectRelevantMounts(string(data), roots), nil
}

// selectRelevantMounts keeps the lines whose mount point is "/", one of
// the sorted roots, an ancestor of one or below one.
func selectRelevantMounts(table string, roots []string) []string {
	bound := make(map[string]bool, len(roots))
	for _, root := range roots {
		bound[root] = true
	}
	var relevant []string
	for line := range strings.SplitSeq(table, "\n") {
		// The kernel separates fields with single ASCII spaces and escapes
		// only space, tab, newline and backslash in paths, so a path can
		// hold other Unicode spaces that strings.Fields would split at.
		fields := strings.Split(line, " ")
		if len(fields) < 5 {
			continue
		}
		if mountAffects(unescapeMountPath(fields[4]), roots, bound) {
			relevant = append(relevant, line)
		}
	}
	return relevant
}

// mountsFile reports whether one of the mounts is a file below a root.
func mountsFile(mounts, roots []string) bool {
	return slices.ContainsFunc(mounts, func(line string) bool {
		point := filepath.Clean(unescapeMountPath(strings.Split(line, " ")[4]))
		if !slices.ContainsFunc(roots, func(root string) bool { return root != point && Within(root, point) }) {
			return false
		}
		info, err := os.Lstat(point)
		return err != nil || !info.IsDir()
	})
}

// mountAffects reports whether a mount at point can change what one of the
// sorted roots or a path below it names.
func mountAffects(point string, roots []string, bound map[string]bool) bool {
	point = filepath.Clean(point)
	for ancestor := point; ; ancestor = filepath.Dir(ancestor) {
		if bound[ancestor] {
			return true
		}
		if ancestor == "/" || ancestor == "." {
			break
		}
	}
	prefix := strings.TrimSuffix(point, "/") + "/"
	index, _ := slices.BinarySearch(roots, prefix)
	return index < len(roots) && strings.HasPrefix(roots[index], prefix)
}

// unescapeMountPath decodes the octal escapes that mountinfo uses for
// space, tab, newline and backslash.
func unescapeMountPath(field string) string {
	if !strings.Contains(field, "\\") {
		return field
	}
	var decoded strings.Builder
	for index := 0; index < len(field); index++ {
		if field[index] == '\\' && index+3 < len(field) {
			if value, err := strconv.ParseUint(field[index+1:index+4], 8, 8); err == nil {
				decoded.WriteByte(byte(value))
				index += 3
				continue
			}
		}
		decoded.WriteByte(field[index])
	}
	return decoded.String()
}

// Mount overlays can hide watched paths without delivering inotify events.
// A proc mountinfo descriptor remembers the namespace change counter at open.
func snapshotMountsCurrent(ctx context.Context, mountFD int) (bool, error) {
	// #nosec G115 -- Linux file descriptors fit the pollfd ABI's signed 32-bit field.
	poll := []unix.PollFd{{Fd: int32(mountFD), Events: unix.POLLPRI}}
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		count, err := unix.Poll(poll, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return count == 0 && err == nil, err
	}
}

func revalidateSnapshotOpens[K comparable](ctx context.Context, opens map[K]int, proofs map[K]snapshotFileProof,
	verify func(context.Context, snapshotFileProof) (*os.File, error), drain func() (map[K]int, bool, error)) (bool, error) {
	return revalidateSnapshotOpenBatches(ctx, opens, proofs, verify, snapshotReadLeaseCurrent, drain)
}

// drain reads the queued directory events and reports whether one of them
// changes the snapshot. It accepts the one file write that edit is prepared
// to read again.
func (j *platformSnapshotJournal) drain(ctx context.Context, edit *journalWrite) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		count, err := unix.Read(j.fd, j.buffer[:])
		switch {
		case count > 0:
			for offset := 0; offset+unix.SizeofInotifyEvent <= count; {
				// #nosec G115 -- Preserve the kernel's signed 32-bit inotify descriptor bit pattern.
				watch := int32(binary.NativeEndian.Uint32(j.buffer[offset : offset+4]))
				mask := binary.NativeEndian.Uint32(j.buffer[offset+4 : offset+8])
				length := int(binary.NativeEndian.Uint32(j.buffer[offset+12 : offset+16]))
				offset += unix.SizeofInotifyEvent
				if offset+length > count {
					return true, nil
				}
				name := strings.TrimRight(string(j.buffer[offset:offset+length]), "\x00")
				offset += length
				directory, filtered := j.filtered[watch]
				if (!filtered || !transientDownload(directory, mask, name)) && (edit == nil || !edit.accept(watch, mask, name)) {
					return true, nil
				}
			}
		case err == nil:
			continue
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EWOULDBLOCK):
			return false, nil
		default:
			return false, err
		}
	}
}

func openSnapshotFile(proof snapshotFileProof) (*os.File, error) {
	// #nosec G304 -- The journal retained this pathname inside a checked inventory root and compares the reopened inode before reading.
	fd, err := unix.Open(proof.path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	// #nosec G115 -- A successfully opened Linux file descriptor is nonnegative.
	return os.NewFile(uintptr(fd), proof.path), nil
}

func (j *platformSnapshotJournal) verifyOpenedFile(ctx context.Context, proof snapshotFileProof) (leased *os.File, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := openSnapshotFile(proof)
	if err != nil {
		return nil, nil
	}
	defer func() {
		if leased == nil {
			resultErr = errors.Join(resultErr, file.Close())
		}
	}()
	opened, err := file.Stat()
	if err != nil || !sameSnapshotFile(proof.info, opened) {
		return nil, nil
	}
	if !leaseSnapshotFile(file) {
		return nil, nil
	}
	before, err := file.Stat()
	if err != nil || !sameSnapshotFile(proof.info, before) {
		return nil, nil
	}
	current, err := j.verifyFileContent(ctx, file, proof, before, true, j.buffer[:])
	if err != nil || !current {
		return nil, err
	}
	pathInfo, err := os.Lstat(proof.path)
	if err != nil || !sameSnapshotFile(before, pathInfo) {
		return nil, nil
	}
	return file, nil
}

func (j *platformSnapshotJournal) verifyFileContent(ctx context.Context, file *os.File, proof snapshotFileProof, before fs.FileInfo, allowIdentity bool, buffer []byte) (bool, error) {
	fingerprint := proof.fingerprint
	if fingerprint.NotRead() {
		return before.Size() == fingerprint.Size && before.ModTime().Equal(fingerprint.Modified), nil
	}
	identity, supported := contentReuseIdentity(proof.path, before)
	supported = allowIdentity && supported && fingerprint.ReuseIdentity != ([reuseIdentitySize]byte{}) && contentReuseFilesystem(proof.path)
	if !supported || fingerprint.ReuseIdentity == ([reuseIdentitySize]byte{}) || identity != fingerprint.ReuseIdentity {
		length := fingerprint.Size
		if fingerprint.HeaderBytes > 0 {
			length = int64(fingerprint.HeaderBytes)
		}
		digest, err := hashSnapshotFile(ctx, file, length, buffer)
		if err != nil {
			return false, ctx.Err()
		}
		if digest != fingerprint.Digest {
			return false, nil
		}
	}
	after, err := file.Stat()
	return err == nil && sameSnapshotFile(before, after), nil
}

func hashSnapshotFile(ctx context.Context, file *os.File, length int64, buffer []byte) ([sha256.Size]byte, error) {
	digest := sha256.New()
	remaining := length
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return [sha256.Size]byte{}, err
		}
		chunk := min(int64(len(buffer)), remaining)
		read, readErr := file.Read(buffer[:chunk])
		if read > 0 {
			_, _ = digest.Write(buffer[:read])
			remaining -= int64(read)
		}
		if readErr != nil {
			return [sha256.Size]byte{}, readErr
		}
		if read == 0 {
			return [sha256.Size]byte{}, io.ErrUnexpectedEOF
		}
	}
	return [sha256.Size]byte(digest.Sum(nil)), nil
}

func (j *platformSnapshotJournal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return nil
	}
	j.closed = true
	err := errors.Join(unix.Close(j.fd), unix.Close(j.mountFD))
	if j.files != nil {
		err = errors.Join(err, j.files.close())
	}
	return err
}
