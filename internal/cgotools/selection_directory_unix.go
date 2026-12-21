//go:build darwin || linux

package cgotools

import (
	"context"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// A translation unit often searches thousands of names in a handful of
// include directories. Resolve the common prefix once per verification.
// Never keep an open directory between requests or clean away "..".
type searchDirectory struct {
	path      string
	names     []searchCandidate
	allAbsent bool
}

type searchCandidate struct {
	name string
	want lookupState
}

func groupLookups(lookups map[string]lookupState) []searchDirectory {
	byDir := make(map[string]int)
	groups := make([]searchDirectory, 0)
	for path, want := range lookups {
		dir, name := filepath.Split(path)
		i, ok := byDir[dir]
		if !ok {
			i = len(groups)
			byDir[dir] = i
			groups = append(groups, searchDirectory{path: dir, allAbsent: true})
		}
		g := &groups[i]
		g.allAbsent = g.allAbsent && want == (lookupState{})
		g.names = append(g.names, searchCandidate{name: name, want: want})
	}
	return groups
}

func (d *searchDirectory) current(ctx context.Context) (matched bool) {
	if ctx.Err() != nil {
		return false
	}
	if len(d.names) < 4 {
		for _, c := range d.names {
			got, ok := inspectLookup(d.path + c.name)
			if !ok || got != c.want {
				return false
			}
		}
		return true
	}
	fd, err := unix.Open(d.path, lookupOpenFlag|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err == unix.ENOENT && d.allAbsent
	}
	defer func() {
		if unix.Close(fd) != nil {
			matched = false
		}
	}()
	var before unix.Stat_t
	if unix.Fstat(fd, &before) != nil {
		return false
	}
	for _, c := range d.names {
		if ctx.Err() != nil || c.name == "" {
			return false
		}
		var st unix.Stat_t
		// Follow links exactly as the original stat of the full name did.
		err := unix.Fstatat(fd, c.name, &st, 0)
		if got, ok := observedLookup(st, err); !ok || got != c.want {
			return false
		}
	}
	// A successful relative walk must still refer to the live directory.
	var after unix.Stat_t
	return unix.Stat(d.path, &after) == nil && before.Dev == after.Dev && before.Ino == after.Ino && before.Ctim == after.Ctim
}
