package service

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/artifactstore"
	"github.com/go-extras/goplsd/internal/testdir"
)

// Only the file system failing lets the service run without the store; an
// owned store still stops the start.
func TestStartPersisterRefusesAnOwnedStore(t *testing.T) {
	c := qt.New(t)
	dir := artifactStoreDir(t)
	openTestPersister(t, t.Context(), dir)
	persister, closeStore, unavailable, err := startPersister(t.Context(), dir, "test-build", nil)
	c.Assert(err, qt.ErrorIs, artifactstore.ErrOwned)
	c.Assert(persister == nil && closeStore == nil && unavailable == "", qt.IsTrue)
}

func indexStatus(t *testing.T, s *Service) IndexStatus {
	t.Helper()
	response := s.Control(t.Context(), Request{Version: ProtocolVersion, Operation: "status"})
	if response.Error != nil {
		t.Fatal(response.Error)
	}
	status, ok := response.Result.(Status)
	if !ok {
		t.Fatalf("status result is %T", response.Result)
	}
	return status.Index
}

func TestStatusReportsAnUnavailableArtifactStore(t *testing.T) {
	c := qt.New(t)
	s, _ := testServiceConfigured(t, t.TempDir(), func(config *Config) {
		config.artifactStoreUnavailable = "database or disk is full (13)"
	})
	index := indexStatus(t, s)
	c.Assert(index.ArtifactStoreUnavailable, qt.Equals, "database or disk is full (13)")
	c.Assert(index.ArtifactStore, qt.IsNil)
	redacted, err := s.status(t.Context(), Request{}, true)
	c.Assert(err, qt.IsNil)
	c.Check(redacted.Index.ArtifactStoreUnavailable, qt.Equals, "unavailable")
}

// After a clean stop SQLite must create the WAL index again, which a full
// file system refuses. The service then starts without the store, logs why,
// and reports it in status. GOPLSD_TEST_SMALL_FILESYSTEM names a directory
// on a small file system that the test may fill, as for the artifactstore
// tests.
func TestServiceRunsWithoutTheStoreWhenTheFileSystemIsFull(t *testing.T) {
	c := qt.New(t)
	small := os.Getenv("GOPLSD_TEST_SMALL_FILESYSTEM")
	if small == "" {
		t.Skip("set GOPLSD_TEST_SMALL_FILESYSTEM to a directory on a small file system that the test may fill")
	}
	root, err := os.MkdirTemp(small, "service-")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(testdir.Remove(root), qt.IsNil) }) // #nosec G703 -- root is the test's own temporary directory.
	dir := filepath.Join(root, "store")
	c.Assert(makePrivateStoreTestDir(dir), qt.IsNil)
	ctx := t.Context()

	persister, closeStore, unavailable, err := startPersister(ctx, dir, "test-build", nil)
	c.Assert(err, qt.IsNil)
	c.Assert(persister, qt.IsNotNil)
	c.Assert(unavailable, qt.Equals, "")
	c.Assert(closeStore(), qt.IsNil)

	filler, err := os.Create(filepath.Join(root, "filler")) // #nosec G304 G703 -- the test owns root.
	c.Assert(err, qt.IsNil)
	for _, size := range []int{1 << 16, 1 << 12, 1} {
		chunk := make([]byte, size)
		for err = nil; err == nil; {
			_, err = filler.Write(chunk)
		}
		c.Assert(artifactstore.StorageFailure(err), qt.IsTrue, qt.Commentf("filler write: %v", err))
	}
	if err := filler.Close(); err != nil && !artifactstore.StorageFailure(err) {
		t.Fatal(err)
	}

	var log bytes.Buffer
	persister, closeStore, unavailable, err = startPersister(ctx, dir, "test-build", slog.New(slog.NewJSONHandler(&log, nil)))
	c.Assert(err, qt.IsNil)
	c.Assert(persister == nil && closeStore == nil, qt.IsTrue)
	c.Assert(unavailable, qt.Not(qt.Equals), "")
	t.Logf("artifactStoreUnavailable: %s", unavailable)
	c.Assert(log.String(), qt.Contains, "running without the artifact store")

	s, _ := testServiceConfigured(t, t.TempDir(), func(config *Config) { config.artifactStoreUnavailable = unavailable })
	c.Assert(indexStatus(t, s).ArtifactStoreUnavailable, qt.Equals, unavailable)
}
