package manager

import (
	"path/filepath"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

type declaration struct {
	digest [32]byte
	exists bool
}

func declarations(files []string, snapshot watch.Snapshot) map[string]declaration {
	result := make(map[string]declaration, len(files))
	for _, file := range files {
		path := filepath.Clean(file)
		fingerprint, exists := snapshot.Entries[path]
		result[path] = declaration{digest: fingerprint.Digest, exists: exists}
	}
	return result
}

func declarationsMatch(e *entry, snapshot watch.Snapshot) bool {
	for path, expected := range e.declarations {
		fingerprint, exists := snapshot.Entries[path]
		if exists != expected.exists || exists && fingerprint.Digest != expected.digest {
			return false
		}
	}
	return true
}

func (m *Manager) entryIdentity(e *entry) contract.Identity {
	m.mu.Lock()
	defer m.mu.Unlock()
	return e.identity
}
