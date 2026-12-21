//go:build darwin || linux

package cgotools

import (
	"context"
	"errors"
	"hash"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/watch"
)

// compilerSelection is a session-local certificate for one replay. A miss
// always goes through the original commands. Both the positive inputs and
// the names that could take precedence over them must be accounted for.
type compilerSelection struct {
	verified                      []compilerFile
	trace                         hash.Hash
	programs, stamp               [32]byte
	recording, usedStamp          bool
	generated                     map[string]bool
	work, journal, driver, target string
	names                         []string
	records                       []watch.FileDigestProof
	files                         map[compilerFile]struct{}
	lookups                       map[string]lookupState
	groups                        []searchDirectory
	missing                       map[string]bool
	invalid                       bool
	plan                          *compilerSearch
}

const (
	maxCompilerLookups = 32 << 10
	maxCompilerSources = 64 << 20
)

func newCompilerSelection(ctx context.Context, root *os.Root, names, compiler []string, work string) *compilerSelection {
	if len(names) == 0 || len(compiler) != 1 || !filepath.IsAbs(compiler[0]) {
		return nil
	}
	target := selectionTarget(compiler)
	if target == "" {
		return nil
	}
	s := &compilerSelection{work: work, journal: root.Name(), driver: compiler[0], target: target,
		names: slices.Clone(names), files: make(map[compilerFile]struct{}), lookups: make(map[string]lookupState)}
	// Keep the journal bound to each exact file. A content-addressed
	// filename alone cannot establish that its contents are still intact.
	for _, name := range names {
		_, proof, err := watch.ProveFileDigest(ctx, filepath.Join(root.Name(), name), maxCompilerRecord)
		if err != nil || proof == (watch.FileDigestProof{}) {
			return nil
		}
		s.records = append(s.records, proof)
	}
	launcher, err := (compilerFile{Path: s.driver, Tool: true}).observe(ctx)
	if err != nil || launcher.Proof == (watch.FileDigestProof{}) {
		return nil
	}
	s.files[launcher] = struct{}{}
	return s
}

// capture extends the shared set of checks only by addition. A lookup
// already observed for an unsupported action is safe to keep. It can cause
// an extra replay, but it cannot remove another action's requirement.
func (s *compilerSelection) capture(ctx context.Context, c compilerCall) bool {
	if s.invalid {
		return false
	}
	if s.plan == nil {
		s.beginTrace()
		s.plan = newCompilerSearch(ctx, s, c)
		s.programs = s.finishTrace()
		if s.plan == nil {
			s.invalid = true
			return false
		}
	}
	s.beginTrace()
	s.trace.Write(s.programs[:])
	if !s.plan.selectCall(ctx, s, c) {
		s.trace = nil
		return false
	}
	s.stamp = s.finishTrace()
	for _, input := range [][]compilerFile{c.DriverTools, c.Dependencies} {
		for _, file := range input {
			if file.Physical != "" && file.Proof == (watch.FileDigestProof{}) {
				return false
			}
			s.files[file] = struct{}{}
		}
	}
	return true
}

// A changed search result requires a replay even if the old winner
// remains readable. Keep the path spelling the tool saw, including ".."
// following a symlink.
type lookupState struct {
	device, inode uint64
	mode          uint32
	ctime         unix.Timespec
}

func inspectLookup(name string) (lookupState, bool) {
	var st unix.Stat_t
	err := unix.Stat(name, &st)
	return observedLookup(st, err)
}

func observedLookup(st unix.Stat_t, err error) (lookupState, bool) {
	if errors.Is(err, unix.ENOENT) {
		return lookupState{}, true
	}
	if err != nil {
		return lookupState{}, false
	}
	// #nosec G115 -- Preserve the device number as an opaque identity, including signed Darwin device numbers.
	return lookupState{device: uint64(st.Dev), inode: st.Ino, mode: uint32(st.Mode), ctime: st.Ctim}, true
}

func (s *compilerSelection) lookup(name string) (lookupState, bool) {
	if st, ok := s.lookups[name]; ok {
		s.writeLookup(name, st)
		return st, true
	}
	if len(s.lookups) >= maxCompilerLookups || !filepath.IsAbs(name) || len(name) > 4096 {
		return lookupState{}, false
	}
	st, ok := inspectLookup(name)
	if !ok {
		return lookupState{}, false
	}
	s.lookups[name] = st
	s.writeLookup(name, st)
	return st, true
}

func (s *compilerSelection) absent(name string) bool {
	state, ok := s.lookup(name)
	return ok && state == (lookupState{})
}

// The replay must be able to create private inputs. A dangling symlink
// is not an absent directory or preamble, even if stat reports ENOENT.
func missingEntry(path string) bool {
	var st unix.Stat_t
	return errors.Is(unix.Lstat(path, &st), unix.ENOENT)
}

func (s *compilerSelection) missingPath(path string) bool {
	if s.missing[path] {
		return true
	}
	if len(s.missing) >= maxCompilerLookups || !missingEntry(path) {
		return false
	}
	if s.missing == nil {
		s.missing = make(map[string]bool)
	}
	s.missing[path] = true
	return true
}

func (s *compilerSelection) matches(ctx context.Context, root *os.Root, names, compiler []string) bool {
	if s.invalid || len(compiler) != 1 || s.driver != compiler[0] || !slices.Equal(names, s.names) ||
		root.Name() != s.journal || ctx.Err() != nil {
		return false
	}
	if s.plan == nil || !s.plan.current(ctx, s.driver) {
		return false
	}
	if !verifyProofItems(len(names), func(i int) bool {
		return s.records[i].Matches(ctx, filepath.Join(root.Name(), names[i]), maxCompilerRecord)
	}) {
		return false
	}
	for name := range s.missing {
		if ctx.Err() != nil || !missingEntry(name) {
			return false
		}
	}
	if s.groups == nil {
		s.groups = groupLookups(s.lookups)
	}
	if !verifyProofItems(len(s.groups), func(i int) bool { return s.groups[i].current(ctx) }) {
		return false
	}
	if s.verified == nil {
		s.verified = slices.Collect(maps.Keys(s.files))
	}
	if !verifyProofItems(len(s.verified), func(i int) bool { return s.verified[i].current(ctx) }) {
		return false
	}
	return ctx.Err() == nil
}

// Files and selector names outlive the replay. Header text does not.
func (s *compilerSelection) releaseSources() {
	s.plan.sources = nil
	s.lookups = nil
	s.files = nil
}

// Keep journal, search and file checks ordered. Within each phase the
// inputs are immutable. Bound the number of open files and wait for every
// worker before the caller can retire the session or reuse its work tree.
func verifyProofItems(n int, check func(int) bool) bool {
	workers := min(4, runtime.GOMAXPROCS(0), n/32)
	if workers <= 1 {
		for i := range n {
			if !check(i) {
				return false
			}
		}
		return true
	}
	var failed atomic.Bool
	var wg sync.WaitGroup
	part := func(start int) {
		for i := start; i < n && !failed.Load(); i += workers {
			if !check(i) {
				failed.Store(true)
				return
			}
		}
	}
	for i := 1; i < workers; i++ {
		wg.Go(func() { part(i) })
	}
	part(0)
	wg.Wait()
	return !failed.Load()
}
