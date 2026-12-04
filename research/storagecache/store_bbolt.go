package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"

	bolt "go.etcd.io/bbolt"
)

var (
	boltArtifacts  = []byte("artifacts")
	boltManifests  = []byte("manifests")
	boltReferences = []byte("references")
)

type boltStore struct{ db *bolt.DB }

func openBolt(directory string, create bool) (store, error) {
	if create {
		if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("bbolt store path already exists")
		}
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, err
		}
	}
	db, err := bolt.Open(filepath.Join(directory, "store.db"), 0o600, &bolt.Options{NoSync: false})
	if err != nil {
		return nil, err
	}
	value := &boltStore{db}
	if create {
		err = db.Update(func(tx *bolt.Tx) error {
			for _, name := range [][]byte{boltArtifacts, boltManifests, boltReferences} {
				if _, err := tx.CreateBucket(name); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return value, nil
}

func (s *boltStore) PutCorpus(data dataset) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		artifacts, refs, manifests := tx.Bucket(boltArtifacts), tx.Bucket(boltReferences), tx.Bucket(boltManifests)
		for _, artifact := range data.Artifacts {
			if err := artifacts.Put([]byte(artifact.Key), encodeEnvelope(artifact.Payload)); err != nil {
				return err
			}
			for symbol, values := range artifact.Refs {
				raw, err := encodeRefs(symbol, values)
				if err != nil {
					return err
				}
				if err := refs.Put(kvRefKey(symbol, artifact.Key), encodeEnvelope(raw)); err != nil {
					return err
				}
			}
		}
		for _, value := range expandedManifests(data) {
			raw, err := manifestRecord(value.Name, value.Keys)
			if err != nil {
				return err
			}
			if err := manifests.Put([]byte(value.Name), raw); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *boltStore) Artifact(key string) ([]byte, error) {
	var result []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		value := tx.Bucket(boltArtifacts).Get([]byte(key))
		if value == nil {
			return errNotFound
		}
		var err error
		result, err = decodeEnvelope(value)
		return err
	})
	return result, err
}

func (s *boltStore) Manifest(name string) ([]string, error) {
	var result []string
	err := s.db.View(func(tx *bolt.Tx) error {
		value := tx.Bucket(boltManifests).Get([]byte(name))
		if value == nil {
			return errNotFound
		}
		var err error
		result, err = decodeManifestRecord(value)
		return err
	})
	return result, err
}

func (s *boltStore) References(symbol string) ([]span, error) {
	var result []span
	err := s.db.View(func(tx *bolt.Tx) error {
		cursor := tx.Bucket(boltReferences).Cursor()
		prefix := kvRefPrefix(symbol)
		for key, value := cursor.Seek(prefix); key != nil && bytes.HasPrefix(key, prefix); key, value = cursor.Next() {
			payload, err := decodeEnvelope(value)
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

func (s *boltStore) PutManifest(name string, keys []string) error {
	raw, err := manifestRecord(name, keys)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(boltManifests).Put([]byte(name), raw) })
}

func (s *boltStore) DeleteManifest(name string) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(boltManifests).Delete([]byte(name)) })
}

func (s *boltStore) CorruptArtifact(key string) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(boltArtifacts).Put([]byte(key), []byte("corrupt")) })
}

func (s *boltStore) CrashUncommitted(name string, keys []string) {
	tx, err := s.db.Begin(true)
	if err != nil {
		crashStageFailure(err)
	}
	raw, err := manifestRecord(name, keys)
	if err != nil {
		crashStageFailure(err)
	}
	if err := tx.Bucket(boltManifests).Put([]byte(name), raw); err != nil {
		crashStageFailure(err)
	}
	os.Exit(91)
}

func (s *boltStore) Close() error { return s.db.Close() }
