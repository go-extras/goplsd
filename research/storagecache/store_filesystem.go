package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type filesystemStore struct{ root string }

func openFilesystem(root string, create bool) (store, error) {
	if create {
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("filesystem store path already exists: %s", root)
		}
		for _, child := range []string{"blobs", "manifests", "refs"} {
			if err := durableMkdirAll(filepath.Join(root, child), 0o700); err != nil {
				return nil, err
			}
		}
	}
	return &filesystemStore{root}, nil
}

func (s *filesystemStore) blobPath(key string) string {
	prefix := "00"
	if len(key) >= 2 {
		prefix = key[:2]
	}
	return filepath.Join(s.root, "blobs", prefix, key)
}

func (s *filesystemStore) manifestPath(name string) string {
	return filepath.Join(s.root, "manifests", name)
}

func (s *filesystemStore) refPath(symbol, artifact string) string {
	return filepath.Join(s.root, "refs", symbolKey(symbol), artifact)
}

func durableFile(path string, value []byte) error {
	if err := durableMkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".goplsd-storage-*")
	if err != nil {
		return err
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return err
	}
	if _, err := temporary.Write(value); err != nil {
		temporary.Close()
		return err
	}
	if err := errors.Join(temporary.Sync(), temporary.Close()); err != nil {
		return err
	}
	if err := os.Rename(temporaryName, path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

func durableMkdirAll(path string, mode os.FileMode) error {
	var missing []string
	for current := filepath.Clean(path); ; current = filepath.Dir(current) {
		if _, err := os.Stat(current); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append(missing, current)
		if filepath.Dir(current) == current {
			return errors.New("no existing parent directory")
		}
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], mode); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := syncDirectory(filepath.Dir(missing[i])); err != nil {
			return err
		}
	}
	return nil
}

func (s *filesystemStore) PutCorpus(data dataset) error {
	for _, artifact := range data.Artifacts {
		if err := durableFile(s.blobPath(artifact.Key), encodeEnvelope(artifact.Payload)); err != nil {
			return err
		}
		for symbol, refs := range artifact.Refs {
			raw, err := encodeRefs(symbol, refs)
			if err != nil {
				return err
			}
			if err := durableFile(s.refPath(symbol, artifact.Key), encodeEnvelope(raw)); err != nil {
				return err
			}
		}
	}
	for _, manifest := range expandedManifests(data) {
		if err := s.PutManifest(manifest.Name, manifest.Keys); err != nil {
			return err
		}
	}
	return nil
}

func (s *filesystemStore) Artifact(key string) ([]byte, error) {
	raw, err := os.ReadFile(s.blobPath(key)) // #nosec G304 -- key comes from the fixed corpus plan.
	if err != nil {
		return nil, err
	}
	return decodeEnvelope(raw)
}

func (s *filesystemStore) Manifest(name string) ([]string, error) {
	raw, err := os.ReadFile(s.manifestPath(name)) // #nosec G304 -- name comes from the benchmark protocol.
	if err != nil {
		return nil, err
	}
	return decodeManifestRecord(raw)
}

func (s *filesystemStore) References(symbol string) ([]span, error) {
	directory := filepath.Join(s.root, "refs", symbolKey(symbol))
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result []span
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(directory, entry.Name())) // #nosec G304 -- entries belong to the owned store.
		if err != nil {
			return nil, err
		}
		payload, err := decodeEnvelope(raw)
		if err != nil {
			return nil, err
		}
		refs, err := decodeRefs(payload, symbol)
		if err != nil {
			return nil, err
		}
		result = append(result, refs...)
	}
	return result, nil
}

func (s *filesystemStore) PutManifest(name string, keys []string) error {
	raw, err := manifestRecord(name, keys)
	if err != nil {
		return err
	}
	return durableFile(s.manifestPath(name), raw)
}

func (s *filesystemStore) DeleteManifest(name string) error {
	err := os.Remove(s.manifestPath(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(s.manifestPath(name)))
}

func (s *filesystemStore) CorruptArtifact(key string) error {
	return os.WriteFile(s.blobPath(key), []byte("corrupt"), 0o600)
}

func (s *filesystemStore) CrashUncommitted(name string, keys []string) {
	raw, err := manifestRecord(name, keys)
	if err != nil {
		crashStageFailure(err)
	}
	file, err := os.CreateTemp(filepath.Join(s.root, "manifests"), ".uncommitted-*")
	if err != nil {
		crashStageFailure(err)
	}
	if _, err := file.Write(raw); err != nil {
		crashStageFailure(err)
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		crashStageFailure(err)
	}
	os.Exit(91)
}

func (s *filesystemStore) Close() error { return nil }
