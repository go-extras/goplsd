package engine

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/watch"
)

// A refusal from the keeper names the session's current generation, not
// the one the keeper was opened with.
func TestNotifyChangesReportsTheCurrentGeneration(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOPLSCACHE", fileCache(t))
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "off")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	factory, err := NewFactory(New(Options{Log: io.Discard}), t.TempDir(), 1)
	c.Assert(err, qt.IsNil)
	opened, err := factory.Open(ctx, factorySpec(t, writeWorktree(t, uniqueModule(sharedModule))), 1, nil)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(opened.Close(context.Background()), qt.IsNil) }()
	session, ok := opened.(*engineSession)
	c.Assert(ok, qt.IsTrue)
	session.mu.Lock()
	session.identity.Generation = 5
	session.mu.Unlock()

	events := make([]watch.Event, 5000)
	for i := range events {
		events[i] = watch.Event{URI: keeper.FileURI(filepath.Join(session.spec.Root, "a.go")), Type: 2}
	}
	err = session.NotifyChanges(ctx, events)
	failure, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue, qt.Commentf("%v", err))
	c.Assert(failure.Data().Identity.Generation, qt.Equals, uint64(5))
}
