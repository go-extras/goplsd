package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/watch"
)

// refusingStore holds nothing and refuses every save, as a full disk does.
type refusingStore struct{}

var errStoreRefused = errors.New("no room left on the file system")

func (refusingStore) LoadArtifact(context.Context, string) ([]byte, bool, error) {
	return nil, false, nil
}

func (refusingStore) SaveArtifacts(context.Context, map[string][]byte) error { return errStoreRefused }

func (refusingStore) DiscardArtifact(context.Context, string) (bool, error) { return false, nil }

// When the last session of a profile shard closes, the pool drops the shard's
// engine, and the persister releases the refused artifacts it kept for that
// engine's retry instead of keeping them until it closes.
func TestIndexPoolReleasesKeptArtifactsWhenItDropsAnEngine(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	for name, text := range map[string]string{
		"go.mod":  "module example.test/kept\n\ngo 1.26.11\n",
		"kept.go": "package kept\n\nfunc Value() int { return 1 }\n",
	} {
		c.Assert(os.WriteFile(filepath.Join(root, name), []byte(text), 0o600), qt.IsNil)
	}
	inputs, err := watch.Scan(ctx, watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	persister := semanticindex.NewPersister(refusingStore{}, 4)
	pool, err := newIndexPool(manager.Options{MaxInitializations: 1}, persister)
	c.Assert(err, qt.IsNil)
	spec := manager.Spec{Key: "kept", ContextID: "kept", Root: root, ShardKey: indexedPrefix + "kept", GoExecutable: testGo(t),
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GO111MODULE=on", "GOWORK=off",
			"GOPROXY=off", "GOSUMDB=off", "CGO_ENABLED=0")}

	session, err := pool.open(ctx, spec, 1, inputs)
	c.Assert(err, qt.IsNil)
	c.Assert(session.Close(ctx), qt.IsNil)
	pool.mu.Lock()
	groups := len(pool.groups)
	pool.mu.Unlock()
	c.Assert(groups, qt.Equals, 0)

	// Close drains the queue, so the save has been refused by now, whether
	// before or after the engine was dropped.
	c.Assert(persister.Close(ctx), qt.IsNil)
	stats := persister.Stats()
	c.Assert(stats.Failed > 0, qt.IsTrue, qt.Commentf("%+v", stats))
	c.Assert(stats.RetryReleased, qt.Equals, stats.Failed, qt.Commentf("%+v", stats))
	c.Assert(stats.Pending, qt.Equals, int64(0))
}
