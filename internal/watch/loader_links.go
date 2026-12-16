package watch

import (
	"maps"
	"path/filepath"
)

// Record the link itself, even when it points to an empty directory. The file
// aliases alone cannot distinguish a linked directory from a real directory
// containing links to the same files. Go's wildcard traversal can.
func (s *Snapshot) recordGoLink(path, target string) {
	if s.goLinks == nil {
		s.goLinks = make(map[string]string)
	}
	if seen, ok := s.goLinks[path]; ok && target != seen {
		target = ""
	}
	s.goLinks[path] = target
}

// CanRetainGoMetadata permits an in-memory package selection to survive an
// unrelated edit in this checkout. Only a direct link to an inventoried
// sibling directory qualifies. The general GoAliases restriction still
// applies to other checkouts and persisted graphs.
func (s Snapshot) CanRetainGoMetadata() bool {
	if !s.GoAliases {
		return true
	}
	if !s.HasAliases || len(s.goLinks) == 0 || len(s.Roots) == 0 {
		return false
	}
	for root, binding := range s.Roots {
		if root != binding.Physical {
			return false
		}
	}
	for path, target := range s.goLinks {
		if target == "" || !s.Entries[path].Mode.IsDir() || !s.Entries[target].Mode.IsDir() {
			return false
		}
	}
	return true
}

// SameGoLinks checks both the link layout and the files whose loader
// headers would be reused. Edits through either spelling need discovery.
func (s Snapshot) SameGoLinks(other Snapshot, changed map[string]struct{}) bool {
	if !s.SameFileLinks(other) || s.GoAliases != other.GoAliases {
		return false
	}
	if !s.GoAliases {
		return true
	}
	if !s.CanRetainGoMetadata() || !other.CanRetainGoMetadata() || !maps.Equal(s.goLinks, other.goLinks) {
		return false
	}
	if len(changed) == 0 {
		return true
	}
	// The names in both sets are inventory keys. Walking their parents
	// avoids comparing each changed file with every link in a large tree.
	linked := make(map[string]bool, 2*len(s.goLinks))
	for path, target := range s.goLinks {
		linked[path], linked[target] = true, true
	}
	for path := range changed {
		for {
			if linked[path] {
				return false
			}
			parent := filepath.Dir(path)
			if parent == path {
				break
			}
			path = parent
		}
	}
	return true
}
