package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/go-extras/goplsd/internal/artifactstore"
	"github.com/go-extras/goplsd/internal/semanticindex"
)

// artifactQueueDepth bounds the publications waiting to be saved. A full
// queue drops a batch; its packages are type-checked after the next restart.
const artifactQueueDepth = 64

// errUnidentifiedExecutable means the service cannot tell which file holds
// the program it runs, so it cannot name the build that writes artifacts.
var errUnidentifiedExecutable = errors.New("cannot identify the running executable")

// artifactStore adapts the experimental SQLite store to the semantic engine.
type artifactStore struct{ store *artifactstore.Store }

func (a artifactStore) LoadArtifact(ctx context.Context, key string) ([]byte, bool, error) {
	payload, err := a.store.Artifact(ctx, key)
	if errors.Is(err, artifactstore.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return payload, true, nil
}

func (a artifactStore) SaveArtifacts(ctx context.Context, payloads map[string][]byte) error {
	return a.store.PutArtifacts(ctx, payloads)
}

// openPersister opens the experimental artifact store in dir and starts
// saving into it. The namespace is the digest of the running executable,
// because an artifact key does not cover the goplsd build that extracted
// its facts. The returned function waits for queued saves, up to a bound,
// and closes the store.
func openPersister(ctx context.Context, dir string) (*semanticindex.Persister, func() error, error) {
	namespace, err := executableNamespace()
	if err != nil {
		return nil, nil, fmt.Errorf("identify the executable for the artifact store: %w", err)
	}
	return openPersisterIn(ctx, dir, namespace)
}

func openPersisterIn(ctx context.Context, dir, namespace string) (*semanticindex.Persister, func() error, error) {
	store, err := artifactstore.Open(ctx, dir, namespace)
	if err != nil {
		return nil, nil, fmt.Errorf("open the experimental artifact store: %w", err)
	}
	persister := semanticindex.NewPersister(artifactStore{store}, artifactQueueDepth)
	return persister, func() error {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return errors.Join(persister.Close(closeCtx), store.Close())
	}, nil
}

// executableNamespace digests the file of the running program. The path
// from os.Executable is not enough: an upgrade can replace it while an older
// daemon still runs, and that daemon would then save its artifacts under the
// new build's namespace.
func executableNamespace() (_ string, err error) {
	file, err := openRunningExecutable()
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
