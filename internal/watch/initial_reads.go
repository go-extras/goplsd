package watch

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/go-extras/goplsd/internal/contract"
)

// A cold checkout has no manifest to partition. Lend idle scanners to
// sibling names, retaining each open parent until all its children finish.
// A scanner never waits for a slot: when all are busy, it walks inline.
type initialReads struct {
	idle  chan *scanner
	mu    sync.Mutex
	files int
	bytes int64
	err   error
}

// Each reader walks disjoint logical paths. Only admission counts are
// shared. The root owner joins the inventories before any overlapping
// configuration scopes run.
func (s *scanner) walkInitialRoot(scope scanScope) error {
	pool := &initialReads{files: s.options.MaxFiles, bytes: s.options.MaxBytes}
	s.initial = pool
	err := s.walk(scope.base.root, scope.name, scope.logical, scope.physical, nil, false, 0)
	s.initial = nil
	if pool.idle == nil {
		return err
	}
	close(pool.idle)
	for reader := range pool.idle {
		// If only a worker used the link authority, keep its handle for
		// the final check after the remaining scopes have been scanned.
		if s.linkRoot.root == nil {
			s.linkRoot, reader.linkRoot = reader.linkRoot, scanRoot{}
		}
		if closeErr := reader.closeLinkRoot(err == nil); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		if err != nil {
			continue
		}
		if len(s.result.Entries) < len(reader.result.Entries) {
			s.result.Entries, reader.result.Entries = reader.result.Entries, s.result.Entries
		}
		for path, entry := range reader.result.Entries {
			if _, seen := s.result.Entries[path]; seen {
				err = failure(contract.CodeNotReady, nil)
				break
			}
			s.result.Entries[path] = entry
		}
		maps.Copy(s.traversed, reader.traversed)
		s.result.Bytes += reader.result.Bytes
		s.result.HashedBytes += reader.result.HashedBytes
		s.result.HasAliases = s.result.HasAliases || reader.result.HasAliases
		s.result.GoAliases = s.result.GoAliases || reader.result.GoAliases
		for path, target := range reader.result.goLinks {
			s.result.recordGoLink(path, target)
		}
		if links := reader.result.fileAliases; links != nil {
			for name, target := range links.targets {
				s.recordFileAlias(name, target)
			}
		}
	}
	return err
}

// Start only after a small serial prefix so tiny checkouts don't pay for
// extra hash buffers. Until the first handoff only the root owner can be
// here. The channel is immutable once published to the readers.
func (s *scanner) startReaders() {
	pool := s.initial
	pool.idle = make(chan *scanner, min(6, runtime.GOMAXPROCS(0))-1)
	for range cap(pool.idle) {
		pool.idle <- &scanner{ctx: s.ctx, options: s.options, scopes: s.scopes, filters: s.filters, initial: pool,
			reusePath: newContentReuseDomains(), cutoff: s.cutoff, traversed: make(map[string]bool),
			result: Snapshot{Entries: make(map[string]Fingerprint)}}
	}
}

func (pool *initialReads) reserve(size int64) error {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.err != nil {
		return pool.err
	}
	if pool.files <= 0 || size < 0 || size > pool.bytes {
		return failure(contract.CodeResourceExhausted, nil)
	}
	pool.files--
	pool.bytes -= size
	return nil
}

func (s *scanner) readInitialDirectory(dir *os.Root, logical, physical string, ancestors []fs.FileInfo) error {
	pool := s.initial
	var children sync.WaitGroup
	// A child appends to this slice when descending. Never share spare capacity.
	ancestors = slices.Clip(ancestors)
	err := readDirectory(dir, func(name string) error {
		if name == ".git" {
			return nil
		}
		if pool.idle == nil && len(s.result.Entries) >= 32 {
			s.startReaders()
		}
		path, target := filepath.Join(logical, name), filepath.Join(physical, name)
		select {
		case reader := <-pool.idle:
			children.Go(func() {
				if err := reader.walk(dir, name, path, target, ancestors, false, 0); err != nil {
					pool.mu.Lock()
					if pool.err == nil {
						pool.err = err
					}
					pool.mu.Unlock()
				}
				pool.idle <- reader
			})
			return nil
		default:
			return s.walk(dir, name, path, target, ancestors, false, 0)
		}
	})
	children.Wait()
	if err != nil {
		return err
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.err
}
