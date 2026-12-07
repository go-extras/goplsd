package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/go-extras/goplsd/internal/artifactstore"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/semanticindex"
)

// ArtifactStoreEnv accepts off to disable the default store in a broker.
const ArtifactStoreEnv = "GOPLSD_ARTIFACT_STORE"

// artifactQueueDepth bounds the publications waiting to be saved. A full
// queue drops a batch; its packages are type-checked after the next restart.
const artifactQueueDepth = 64

// retainedNamespaces is how many databases of other goplsd builds the store
// directory keeps besides those in use, so that going back to a previous
// build or switching between two does not start cold. Every build has its
// own database, so without a bound each upgrade would leave one behind.
const retainedNamespaces = 2

// The bounds of one build's database. When the service opens it, a payload
// not saved or read for artifactMaxAge goes, and then the payloads used
// longest ago until the rest fit artifactMaxBytes; every save keeps within
// artifactMaxBytes the same way. Each changed package leaves its previous
// payload behind, so without them the database would grow with every edit.
// Variables so tests can lower them.
var (
	artifactMaxAge         = 14 * 24 * time.Hour
	artifactMaxBytes int64 = 1 << 30
)

// errUnidentifiedExecutable means the service cannot tell which file holds
// the program it runs, so it cannot name the build that writes artifacts.
var errUnidentifiedExecutable = errors.New("cannot identify the running executable")

// artifactStore adapts the SQLite store to the semantic engine.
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

func (a artifactStore) DiscardArtifact(ctx context.Context, key string) (bool, error) {
	return a.store.RemoveArtifact(ctx, key)
}

func configuredPersister(ctx context.Context, config Config) (*semanticindex.Persister, func() error, string, error) {
	if config.DisableArtifactStore {
		return nil, nil, "", nil
	}
	if config.ArtifactStore != "" {
		return openPersister(ctx, config.ArtifactStore, config.Logger)
	}
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") || slices.Contains(config.Environment, ArtifactStoreEnv+"=off") {
		return nil, nil, "", nil
	}
	dir := filepath.Join(config.RuntimeDir, "artifacts")
	if err := localipc.Prepare(dir); err != nil {
		return nil, nil, storeUnavailable(config.Logger, err), nil
	}
	persister, closeStore, unavailable, err := openPersister(ctx, dir, config.Logger)
	if err != nil && ctx.Err() == nil {
		// An inaccessible or damaged cache must not stop a default startup.
		return nil, nil, storeUnavailable(config.Logger, err), nil
	}
	return persister, closeStore, unavailable, err
}

// openPersister opens the artifact store in dir for the
// service, as startPersister does. The namespace is the digest of the
// running executable, because an artifact key does not cover the goplsd
// build that extracted its facts.
func openPersister(ctx context.Context, dir string, logger *slog.Logger) (*semanticindex.Persister, func() error, string, error) {
	namespace, err := executableNamespace()
	if err != nil {
		return nil, nil, "", fmt.Errorf("identify the executable for the artifact store: %w", err)
	}
	return startPersister(ctx, dir, namespace, logger)
}

// startPersister opens the store as openPersisterIn does. When the file
// system has no room for the store, as artifactstore.StorageFailure
// reports, it returns
// no persister and the reason, and the service runs without the store: the
// store only saves work, and after a clean stop SQLite must create the WAL
// index again, so a full disk would otherwise keep the service from
// starting at all. Any other failure, such as another service owning the
// store, is returned.
func startPersister(ctx context.Context, dir, namespace string, logger *slog.Logger) (*semanticindex.Persister, func() error, string, error) {
	persister, closeStore, err := openPersisterIn(ctx, dir, namespace, logger)
	if artifactstore.StorageFailure(err) {
		return nil, nil, storeUnavailable(logger, err), nil
	}
	return persister, closeStore, "", err
}

func storeUnavailable(logger *slog.Logger, err error) string {
	if logger != nil {
		logger.Warn("running without the artifact store", "error", err)
	}
	return err.Error()
}

func openPersisterIn(ctx context.Context, dir, namespace string, logger *slog.Logger) (*semanticindex.Persister, func() error, error) {
	store, err := artifactstore.Open(ctx, dir, namespace)
	if err != nil {
		return nil, nil, fmt.Errorf("open the artifact store: %w", err)
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	// A database that cannot be removed now is tried again at the next
	// start; it does not stop this build from using its own.
	removed, err := store.PruneNamespaces(ctx, retainedNamespaces)
	if len(removed) > 0 {
		names := make([]string, len(removed))
		for i, path := range removed {
			names[i] = filepath.Base(path)
		}
		logger.Info("removed artifact databases of other builds", "databases", names)
	}
	if err != nil {
		logger.Warn("could not remove artifact databases of other builds", "error", err)
	}
	store.SetMaxBytes(artifactMaxBytes)
	pruned, err := store.PrunePayloads(ctx, artifactMaxAge, artifactMaxBytes)
	if err != nil {
		logger.Warn("could not remove unused artifacts", "error", err)
	} else if pruned.Removed > 0 {
		logger.Info("removed unused artifacts", "artifacts", pruned.Removed, "bytes", pruned.RemovedBytes,
			"keptBytes", pruned.KeptBytes, "fileBytes", pruned.FileBytes)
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
