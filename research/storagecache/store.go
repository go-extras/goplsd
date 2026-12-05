package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

var errNotFound = fs.ErrNotExist

const envelopeMagic = "GSC1"

type store interface {
	PutCorpus(dataset) error
	Artifact(string) ([]byte, error)
	Manifest(string) ([]string, error)
	References(string) ([]span, error)
	PutManifest(string, []string) error
	DeleteManifest(string) error
	CorruptArtifact(string) error
	CrashUncommitted(string, []string)
	Close() error
}

func openStore(name, directory string, create bool) (store, error) {
	switch name {
	case "sqlite-inline":
		return openSQLStore("sqlite", "inline", directory, create)
	case "sqlite-cas":
		return openSQLStore("sqlite", "cas", directory, create)
	case "duckdb-structured":
		return openSQLStore("duckdb", "structured", directory, create)
	case "duckdb-artifact":
		return openSQLStore("duckdb", "artifact", directory, create)
	case "pebble":
		return openPebble(directory, create)
	case "bbolt":
		return openBolt(directory, create)
	case "badger":
		return openBadger(directory, create)
	case "filesystem":
		return openFilesystem(directory, create)
	default:
		return nil, fmt.Errorf("unknown engine %q", name)
	}
}

func crashStageFailure(err error) {
	fmt.Fprintln(os.Stderr, "crash staging failed:", err)
	os.Exit(92)
}

var engineNames = []string{"sqlite-inline", "sqlite-cas", "duckdb-structured", "duckdb-artifact", "pebble", "bbolt", "badger", "filesystem"}

func encodeEnvelope(payload []byte) []byte {
	digest := sha256.Sum256(payload)
	result := make([]byte, len(envelopeMagic)+sha256.Size+len(payload))
	copy(result, envelopeMagic)
	copy(result[len(envelopeMagic):], digest[:])
	copy(result[len(envelopeMagic)+sha256.Size:], payload)
	return result
}

func decodeEnvelope(value []byte) ([]byte, error) {
	if len(value) < len(envelopeMagic)+sha256.Size || string(value[:len(envelopeMagic)]) != envelopeMagic {
		return nil, errors.New("invalid cache envelope")
	}
	payload := value[len(envelopeMagic)+sha256.Size:]
	digest := sha256.Sum256(payload)
	if !slices.Equal(value[len(envelopeMagic):len(envelopeMagic)+sha256.Size], digest[:]) {
		return nil, errors.New("cache artifact checksum mismatch")
	}
	return slices.Clone(payload), nil
}

func encodeManifest(keys []string) ([]byte, error) {
	copyKeys := slices.Clone(keys)
	slices.Sort(copyKeys)
	return json.Marshal(copyKeys)
}

func decodeManifest(raw []byte) ([]string, error) {
	var keys []string
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, err
	}
	return keys, nil
}

func encodeRefs(symbol string, refs []span) ([]byte, error) {
	return json.Marshal(struct {
		Symbol string `json:"symbol"`
		Refs   []span `json:"refs"`
	}{symbol, refs})
}

func decodeRefs(raw []byte, expected string) ([]span, error) {
	var value struct {
		Symbol string `json:"symbol"`
		Refs   []span `json:"refs"`
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	if value.Symbol != expected {
		return nil, errors.New("reference key collision")
	}
	return value.Refs, nil
}

func symbolKey(symbol string) string {
	digest := sha256.Sum256([]byte(symbol))
	return hex.EncodeToString(digest[:])
}

func kvArtifactKey(key string) []byte         { return []byte("a/" + key) }
func kvManifestKey(name string) []byte        { return []byte("m/" + name) }
func kvRefPrefix(symbol string) []byte        { return []byte("r/" + symbolKey(symbol) + "/") }
func kvRefKey(symbol, artifact string) []byte { return append(kvRefPrefix(symbol), artifact...) }

func directoryBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func writeJSON(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return os.WriteFile(path, raw, 0o600)
}

func readPlan(path string) (plan, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- explicit benchmark plan.
	if err != nil {
		return plan{}, err
	}
	var result plan
	if err := json.Unmarshal(raw, &result); err != nil {
		return plan{}, err
	}
	if result.Format != "goplsd-storage-plan-v1" || len(result.Artifacts) == 0 {
		return plan{}, errors.New("invalid storage benchmark plan")
	}
	return result, nil
}

func expandedManifests(data dataset) []manifest {
	result := slices.Clone(data.Manifests)
	var base []string
	for _, value := range data.Manifests {
		if value.Name == "base" {
			base = value.Keys
			break
		}
	}
	for i := 0; i < 10; i++ {
		result = append(result, manifest{fmt.Sprintf("restore-%02d", i), slices.Clone(base)})
	}
	result = append(result, manifest{"eleventh-identical", slices.Clone(base)})
	return result
}

func manifestRecord(name string, keys []string) ([]byte, error) {
	raw, err := encodeManifest(keys)
	if err != nil {
		return nil, err
	}
	return encodeEnvelope(raw), nil
}

func decodeManifestRecord(raw []byte) ([]string, error) {
	payload, err := decodeEnvelope(raw)
	if err != nil {
		return nil, err
	}
	return decodeManifest(payload)
}

func encodeSpanBinary(values []span) []byte {
	result := make([]byte, len(values)*20)
	for i, value := range values {
		for field, number := range value {
			binary.LittleEndian.PutUint32(result[i*20+field*4:], number)
		}
	}
	return result
}
