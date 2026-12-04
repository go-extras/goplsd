package main

import (
	"bytes"
	"errors"
	"os"

	badger "github.com/dgraph-io/badger/v4"
)

type badgerStore struct{ db *badger.DB }

func openBadger(directory string, create bool) (store, error) {
	if create {
		if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("badger store path already exists")
		}
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, err
		}
	}
	options := badger.DefaultOptions(directory).WithLogger(nil).WithSyncWrites(true)
	db, err := badger.Open(options)
	if err != nil {
		return nil, err
	}
	return &badgerStore{db}, nil
}

func (s *badgerStore) PutCorpus(data dataset) error {
	batch := s.db.NewWriteBatch()
	defer batch.Cancel()
	for _, artifact := range data.Artifacts {
		if err := batch.Set(kvArtifactKey(artifact.Key), encodeEnvelope(artifact.Payload)); err != nil {
			return err
		}
		for symbol, refs := range artifact.Refs {
			raw, err := encodeRefs(symbol, refs)
			if err != nil {
				return err
			}
			if err := batch.Set(kvRefKey(symbol, artifact.Key), encodeEnvelope(raw)); err != nil {
				return err
			}
		}
	}
	for _, value := range expandedManifests(data) {
		raw, err := manifestRecord(value.Name, value.Keys)
		if err != nil {
			return err
		}
		if err := batch.Set(kvManifestKey(value.Name), raw); err != nil {
			return err
		}
	}
	return batch.Flush()
}

func badgerValue(tx *badger.Txn, key []byte) ([]byte, error) {
	item, err := tx.Get(key)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	return item.ValueCopy(nil)
}

func (s *badgerStore) Artifact(key string) ([]byte, error) {
	var raw []byte
	err := s.db.View(func(tx *badger.Txn) error { var err error; raw, err = badgerValue(tx, kvArtifactKey(key)); return err })
	if err != nil {
		return nil, err
	}
	return decodeEnvelope(raw)
}

func (s *badgerStore) Manifest(name string) ([]string, error) {
	var raw []byte
	err := s.db.View(func(tx *badger.Txn) error { var err error; raw, err = badgerValue(tx, kvManifestKey(name)); return err })
	if err != nil {
		return nil, err
	}
	return decodeManifestRecord(raw)
}

func (s *badgerStore) References(symbol string) ([]span, error) {
	var result []span
	err := s.db.View(func(tx *badger.Txn) error {
		options := badger.DefaultIteratorOptions
		options.Prefix = kvRefPrefix(symbol)
		iterator := tx.NewIterator(options)
		defer iterator.Close()
		for iterator.Rewind(); iterator.Valid(); iterator.Next() {
			key := iterator.Item().Key()
			if !bytes.HasPrefix(key, options.Prefix) {
				break
			}
			raw, err := iterator.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			payload, err := decodeEnvelope(raw)
			if err != nil {
				return err
			}
			refs, err := decodeRefs(payload, symbol)
			if err != nil {
				return err
			}
			result = append(result, refs...)
		}
		return nil
	})
	return result, err
}

func (s *badgerStore) PutManifest(name string, keys []string) error {
	raw, err := manifestRecord(name, keys)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *badger.Txn) error { return tx.Set(kvManifestKey(name), raw) })
}

func (s *badgerStore) DeleteManifest(name string) error {
	return s.db.Update(func(tx *badger.Txn) error { return tx.Delete(kvManifestKey(name)) })
}

func (s *badgerStore) CorruptArtifact(key string) error {
	return s.db.Update(func(tx *badger.Txn) error { return tx.Set(kvArtifactKey(key), []byte("corrupt")) })
}

func (s *badgerStore) CrashUncommitted(name string, keys []string) {
	tx := s.db.NewTransaction(true)
	raw, err := manifestRecord(name, keys)
	if err != nil {
		crashStageFailure(err)
	}
	if err := tx.Set(kvManifestKey(name), raw); err != nil {
		crashStageFailure(err)
	}
	os.Exit(91)
}

func (s *badgerStore) Close() error { return s.db.Close() }
