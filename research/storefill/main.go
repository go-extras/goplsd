// Command storefill fills a broker's artifact store with filler payloads, so
// that a sustained-edit run starts with the store at its payload limit and
// every save of the run must first evict. It is a measurement aid for issue
// #122, not part of the product.
//
// The store is named after the broker executable, as the service names it.
// The filler keys are never asked for by the engine and no root names them,
// and they are all used before the run starts, so the store evicts them
// before any payload of the run. The tool prints the database it filled; a
// run that leaves a second database in the directory used another name.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/go-extras/goplsd/internal/artifactstore"
)

// payloadsPerSave bounds each transaction, as the engine saves in batches.
const payloadsPerSave = 64

type result struct {
	Namespace    string `json:"namespace"`
	Database     string `json:"database"`
	Payloads     int    `json:"payloads"`
	PayloadBytes int64  `json:"payloadBytes"`
	FileBytes    int64  `json:"fileBytes"`
}

func main() {
	dir := flag.String("dir", "", "absolute private artifact store directory")
	executable := flag.String("executable", "", "broker executable whose store to fill")
	total := flag.Int64("bytes", 1<<30, "filler payload bytes to write")
	size := flag.Int("payload-bytes", 64<<10, "bytes in each filler payload")
	flag.Parse()
	if *dir == "" || *executable == "" || *total <= 0 || *size <= 0 {
		flag.Usage()
		os.Exit(2)
	}
	namespace, err := executableNamespace(*executable)
	if err == nil {
		var filled result
		filled, err = fill(context.Background(), *dir, namespace, *total, *size)
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(filled)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "storefill:", err)
		os.Exit(1)
	}
}

// executableNamespace returns the store namespace of the executable at path.
// It must match internal/service.executableNamespace.
func executableNamespace(path string) (_ string, err error) {
	file, err := os.Open(path) // #nosec G304 -- The caller names the broker to measure.
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return "goplsd-executable-sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

// fill writes total bytes of random payloads of size bytes each, the last
// one shorter if needed, into the store for namespace in dir.
func fill(ctx context.Context, dir, namespace string, total int64, size int) (_ result, err error) {
	store, err := artifactstore.Open(ctx, dir, namespace)
	if err != nil {
		return result{}, err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	filled := result{Namespace: namespace}
	batch := make(map[string][]byte, payloadsPerSave)
	for filled.PayloadBytes < total {
		payload := make([]byte, min(int64(size), total-filled.PayloadBytes))
		if _, err := rand.Read(payload); err != nil {
			return result{}, err
		}
		batch[fmt.Sprintf("storefill/%09d", filled.Payloads)] = payload
		filled.Payloads++
		filled.PayloadBytes += int64(len(payload))
		if len(batch) == payloadsPerSave || filled.PayloadBytes == total {
			if err := store.PutArtifacts(ctx, batch); err != nil {
				return result{}, err
			}
			clear(batch)
		}
	}
	// The bounds the service applies when it opens the store remove nothing
	// that was just written within total; the result reports what stays.
	pruned, err := store.PrunePayloads(ctx, 14*24*time.Hour, total)
	if err != nil {
		return result{}, err
	}
	if pruned.Removed != 0 || pruned.KeptBytes != total {
		return result{}, fmt.Errorf("store holds %d payload bytes after filling %d", pruned.KeptBytes, total)
	}
	filled.FileBytes = pruned.FileBytes
	sum := sha256.Sum256([]byte(namespace))
	filled.Database = filepath.Join(dir, "artifacts-"+hex.EncodeToString(sum[:8])+".db")
	return filled, nil
}
