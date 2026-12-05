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

func configurationMatches(files []string, previous, current watch.Snapshot) bool {
	var directories []string
	for _, file := range files {
		path := filepath.Clean(file)
		before, beforeExists := previous.Entries[path]
		after, afterExists := current.Entries[path]
		if beforeExists != afterExists || beforeExists && !configurationFingerprintMatches(before, after) {
			return false
		}
		if beforeExists && before.Mode.IsDir() {
			directories = append(directories, path)
		}
	}
	for _, directory := range directories {
		for path, before := range previous.Entries {
			if path == directory || !watch.Within(directory, path) {
				continue
			}
			after, exists := current.Entries[path]
			if !exists || !configurationFingerprintMatches(before, after) {
				return false
			}
		}
		for path := range current.Entries {
			if path != directory && watch.Within(directory, path) {
				if _, exists := previous.Entries[path]; !exists {
					return false
				}
			}
		}
	}
	return true
}

func configurationFingerprintMatches(before, after watch.Fingerprint) bool {
	if before.Mode != after.Mode {
		return false
	}
	if before.Mode.IsDir() {
		return before.DirectoryIdentity == after.DirectoryIdentity
	}
	return before.Digest == after.Digest
}

func (m *Manager) entryIdentity(e *entry) contract.Identity {
	m.mu.Lock()
	defer m.mu.Unlock()
	return e.identity
}
