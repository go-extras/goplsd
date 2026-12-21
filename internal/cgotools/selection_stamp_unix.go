//go:build darwin || linux

package cgotools

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"path/filepath"
	"strings"
)

// Bind the search made for an individual action, before the compiler
// starts. The actual dependency report and the final tool and file checks
// remain mandatory. If the broker cannot reproduce these lookups on first
// use, it runs the full replay for the recorded action.
func (c *compilerCall) bindSearch(ctx context.Context, config compilerConfig) {
	if (c.Preprocessed != nil && c.Preprocessed.Status != 0) || len(config.Command) != 1 {
		return
	}
	target := gccTarget(config.Command)
	if target == "" {
		return
	}
	s := &compilerSelection{work: config.WorkDir, driver: config.Command[0], target: target,
		lookups: make(map[string]lookupState), files: make(map[compilerFile]struct{}),
		recording: true, generated: make(map[string]bool)}
	for _, f := range c.Generated {
		if _, ok := goWorkPath(f.Name); !ok || !f.Present {
			return
		}
		s.generated[filepath.Join(s.work, f.Name)] = true
	}
	if s.capture(ctx, *c) {
		c.Search = s.stamp
	}
}

// Lookup order follows the dependency report and the lexical order of
// each directive. An order mismatch can only force another replay.
func (s *compilerSelection) writeLookup(name string, st lookupState) {
	if s.trace == nil {
		return
	}
	writePath(s.trace, name)
	var b [36]byte
	binary.LittleEndian.PutUint64(b[0:8], st.device)
	binary.LittleEndian.PutUint64(b[8:16], st.inode)
	binary.LittleEndian.PutUint32(b[16:20], st.mode)
	// #nosec G115 -- Preserve the signed timestamp field as a bit pattern in the digest.
	binary.LittleEndian.PutUint64(b[20:28], uint64(st.ctime.Sec))
	// #nosec G115 -- Preserve the signed timestamp field as a bit pattern in the digest.
	binary.LittleEndian.PutUint64(b[28:36], uint64(st.ctime.Nsec))
	s.trace.Write(b[:])
}

func writePath(d hash.Hash, path string) {
	d.Write([]byte(path))
	d.Write([]byte{0})
}

func (s *compilerSelection) beginTrace() {
	s.trace = sha256.New()
	writePath(s.trace, s.driver)
}

func (s *compilerSelection) finishTrace() [32]byte {
	var digest [32]byte
	s.trace.Sum(digest[:0])
	s.trace = nil
	return digest
}

// Generated directories are recreated only from recorded inputs at
// replay time. While the real build is still live, reject a lookup that
// could see any non-recorded file in the temporary tree.
func (s *compilerSelection) privateCandidate(name string) bool {
	if !s.recording {
		return true
	}
	if !missingEntry(name + ".gch") {
		return false
	}
	// A relative header can climb from the package directory to
	// another location within the build. Compare the original spelling,
	// not just a cleaned path. After retirement, a path inside the build
	// can resolve only to one of the recorded regular files.
	cleaned := filepath.Clean(name)
	if !s.generated[cleaned] {
		return missingEntry(name)
	}
	return !strings.Contains(name, "/../") && name == cleaned
}

func (s *compilerSelection) carried(c compilerCall) bool {
	if s.invalid || c.Search == ([32]byte{}) || s.stamp != c.Search {
		return false
	}
	s.usedStamp = true
	return true
}

func (s *compilerSelection) requiresFence() bool { return s.usedStamp }
