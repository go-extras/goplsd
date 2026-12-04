package main

import (
	"bytes"
	"errors"
	"os"

	"github.com/cockroachdb/pebble/v2"
)

type pebbleStore struct{ db *pebble.DB }

func openPebble(directory string, create bool) (store, error) {
	if create {
		if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("pebble store path already exists")
		}
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, err
		}
	}
	db, err := pebble.Open(directory, &pebble.Options{})
	if err != nil {
		return nil, err
	}
	return &pebbleStore{db}, nil
}

func (s *pebbleStore) PutCorpus(data dataset) error {
	batch := s.db.NewBatch()
	defer batch.Close()
	for _, artifact := range data.Artifacts {
		if err := batch.Set(kvArtifactKey(artifact.Key), encodeEnvelope(artifact.Payload), nil); err != nil {
			return err
		}
		for symbol, refs := range artifact.Refs {
			raw, err := encodeRefs(symbol, refs)
			if err != nil {
				return err
			}
			if err := batch.Set(kvRefKey(symbol, artifact.Key), encodeEnvelope(raw), nil); err != nil {
				return err
			}
		}
	}
	for _, value := range expandedManifests(data) {
		raw, err := manifestRecord(value.Name, value.Keys)
		if err != nil {
			return err
		}
		if err := batch.Set(kvManifestKey(value.Name), raw, nil); err != nil {
			return err
		}
	}
	return batch.Commit(pebble.Sync)
}

func (s *pebbleStore) get(key []byte) ([]byte, error) {
	raw, closer, err := s.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	result := bytes.Clone(raw)
	return result, closer.Close()
}

func (s *pebbleStore) Artifact(key string) ([]byte, error) {
	raw, err := s.get(kvArtifactKey(key))
	if err != nil {
		return nil, err
	}
	return decodeEnvelope(raw)
}

func (s *pebbleStore) Manifest(name string) ([]string, error) {
	raw, err := s.get(kvManifestKey(name))
	if err != nil {
		return nil, err
	}
	return decodeManifestRecord(raw)
}

func (s *pebbleStore) References(symbol string) ([]span, error) {
	prefix := kvRefPrefix(symbol)
	upper := append(bytes.Clone(prefix), 0xff)
	iterator, err := s.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upper})
	if err != nil {
		return nil, err
	}
	defer iterator.Close()
	var result []span
	for iterator.First(); iterator.Valid() && bytes.HasPrefix(iterator.Key(), prefix); iterator.Next() {
		payload, err := decodeEnvelope(iterator.Value())
		if err != nil {
			return nil, err
		}
		refs, err := decodeRefs(payload, symbol)
		if err != nil {
			return nil, err
		}
		result = append(result, refs...)
	}
	return result, iterator.Error()
}

func (s *pebbleStore) PutManifest(name string, keys []string) error {
	raw, err := manifestRecord(name, keys)
	if err != nil {
		return err
	}
	return s.db.Set(kvManifestKey(name), raw, pebble.Sync)
}

func (s *pebbleStore) DeleteManifest(name string) error {
	return s.db.Delete(kvManifestKey(name), pebble.Sync)
}

func (s *pebbleStore) CorruptArtifact(key string) error {
	return s.db.Set(kvArtifactKey(key), []byte("corrupt"), pebble.Sync)
}

func (s *pebbleStore) CrashUncommitted(name string, keys []string) {
	batch := s.db.NewBatch()
	raw, err := manifestRecord(name, keys)
	if err != nil {
		crashStageFailure(err)
	}
	if err := batch.Set(kvManifestKey(name), raw, nil); err != nil {
		crashStageFailure(err)
	}
	os.Exit(91)
}

func (s *pebbleStore) Close() error { return s.db.Close() }
