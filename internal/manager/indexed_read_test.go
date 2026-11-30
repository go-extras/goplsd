package manager

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestConcurrentIndexedReadersRecheckGenerationAfterSave(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-concurrent")
	spec.Indexed = true
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	f := &fakeFactory{onCall: func(ctx context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nativeResult(s.loaded), nil
	}}
	m := newTestManager(t, f, nil)
	first, second := acquire(t, m, spec, "first"), acquire(t, m, spec, "second")
	before := first.Metadata()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	type outcome struct {
		result   *mcp.CallToolResult
		metadata Metadata
		err      error
	}
	request := &mcp.CallToolParams{Name: "goplsd_index_definition"}
	result := make(chan outcome, 1)
	go func() {
		answer, metadata, err := first.CallTool(ctx, request, 0)
		result <- outcome{answer, metadata, err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the old reader did not start")
	}
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)
	answer, latest, err := second.CallTool(ctx, request, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "changed")
	c.Assert(latest.Identity.Generation > before.Identity.Generation, qt.IsTrue)
	c.Assert(m.Status().Active, qt.Equals, 1) // The first reader remains charged.
	close(release)
	select {
	case late := <-result:
		c.Assert(late.err, qt.IsNil)
		c.Assert(resultText(t, late.result), qt.Equals, "changed")
		c.Assert(late.metadata.Identity, qt.Equals, latest.Identity)
	case <-ctx.Done():
		t.Fatal("the old reader did not finish its retry")
	}
	c.Assert(f.snapshot().opens, qt.Equals, 2)
	c.Assert(m.Status().Active, qt.Equals, 0)
}

func TestRetiringIndexJoinsCanceledDetachedReader(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-retire")
	spec.Indexed = true
	started, interrupted, unblock := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	f := &fakeFactory{onCall: func(ctx context.Context, _ *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		close(started)
		<-ctx.Done()
		close(interrupted)
		<-unblock
		return nil, ctx.Err()
	}}
	m := newTestManager(t, f, nil)
	t.Cleanup(release)
	lease := acquire(t, m, spec, "reader")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	answer := make(chan error, 1)
	go func() {
		_, _, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
		answer <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("indexed read did not start")
	}
	removed := make(chan error, 1)
	go func() { removed <- m.Remove(ctx, spec.Key) }()
	select {
	case <-interrupted:
	case <-ctx.Done():
		t.Fatal("removing the context did not cancel its reader")
	}
	c.Assert(m.Status().Closing, qt.Equals, 1)
	c.Assert(f.snapshot().closes, qt.Equals, 0)
	release()
	select {
	case err := <-answer:
		c.Assert(err, qt.IsNotNil)
	case <-ctx.Done():
		t.Fatal("reader did not finish")
	}
	select {
	case err := <-removed:
		c.Assert(err, qt.IsNil)
	case <-ctx.Done():
		t.Fatal("retirement did not join the reader")
	}
	c.Assert(f.snapshot().closes, qt.Equals, 1)
	c.Assert(m.Status().Closing, qt.Equals, 0)
}
