package manager

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/watch"
)

type updatingFakeFactory struct {
	fakeFactory
	ack    func(context.Context, *fakeSession) (bool, error)
	notify func(context.Context, []watch.Event) error
}

type updatingFakeSession struct {
	*fakeSession
	factory *updatingFakeFactory
}

func (f *updatingFakeFactory) Open(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set) (Session, error) {
	base, err := f.fakeFactory.Open(ctx, spec, generation, subscriptions)
	if err != nil {
		return nil, err
	}
	s := base.(*fakeSession)
	content, err := os.ReadFile(filepath.Join(spec.Root, "edit.go"))
	if err != nil {
		s.completeClose()
		return nil, err
	}
	s.loaded = string(content)
	return &updatingFakeSession{s, f}, nil
}

func (s *updatingFakeSession) AcknowledgeSourceChanges(ctx context.Context, _ []watch.Event, _, _ watch.Snapshot) (bool, error) {
	return s.factory.ack(ctx, s.fakeSession)
}

func (s *updatingFakeSession) NotifyChanges(ctx context.Context, events []watch.Event) error {
	if s.factory.notify != nil {
		return s.factory.notify(ctx, events)
	}
	return nil
}

func verifyUpdateSignal(t *testing.T, ch <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(4 * time.Second):
		t.Fatalf("did not observe %s", name)
	}
}

func TestNativeDiskUpdateCancellationRetiresUnpublishedKeeper(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "native-save-cancel")
	file := filepath.Join(spec.Root, "edit.go")
	const before = "package fixture\nfunc Value() int { return 1 }\n"
	const change = "package fixture\nfunc Value() int { return 2 }\n"
	c.Assert(os.WriteFile(file, []byte(before), 0o600), qt.IsNil)
	factory := &updatingFakeFactory{}
	entered := make(chan struct{})
	factory.ack = func(ctx context.Context, old *fakeSession) (bool, error) {
		old.loaded = change
		close(entered)
		<-ctx.Done()
		// Native could have begun processing asynchronously before the keeper
		// received cancellation. This state is not safe to publish.
		return false, ctx.Err()
	}
	m := newTestManager(t, factory, nil)
	first := acquire(t, m, spec, "first")
	second := acquire(t, m, spec, "second")
	_, old, err := search(t, first)
	c.Assert(err, qt.IsNil)
	_, secondBefore, err := search(t, second)
	c.Assert(err, qt.IsNil)
	c.Assert(secondBefore.Identity, qt.Equals, old.Identity)
	oldSession := factory.snapshot().sessions[0]
	attemptedClose, releaseClose := make(chan struct{}), make(chan struct{})
	factory.mu.Lock()
	factory.onClose = func(ctx context.Context, session *fakeSession) error {
		if session == oldSession {
			if err := ctx.Err(); err != nil {
				return err
			}
			close(attemptedClose)
			select {
			case <-releaseClose:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		session.completeClose()
		return nil
	}
	factory.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	c.Assert(os.WriteFile(file, []byte(change), 0o600), qt.IsNil)
	type response struct {
		result *mcp.CallToolResult
		meta   Metadata
		err    error
	}
	canceled := make(chan response, 1)
	go func() {
		result, meta, err := first.CallTool(ctx, &mcp.CallToolParams{Name: "go_search"}, 0)
		canceled <- response{result, meta, err}
	}()
	verifyUpdateSignal(t, entered, "native acknowledgement")
	cancel()
	failed := <-canceled
	c.Assert(failed.result, qt.IsNil)
	c.Assert(failed.err, qt.IsNotNil)
	c.Assert(first.Metadata().Fresh, qt.IsFalse)
	c.Assert(factory.snapshot().opens, qt.Equals, 1)

	sibling := make(chan response, 1)
	go func() {
		result, meta, err := second.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_search"}, 0)
		sibling <- response{result, meta, err}
	}()
	verifyUpdateSignal(t, attemptedClose, "cleanup of the original keeper")
	c.Assert(factory.snapshot().opens, qt.Equals, 1)
	c.Assert(factory.snapshot().calls, qt.Equals, 2)
	close(releaseClose)
	actual := <-sibling
	c.Assert(actual.err, qt.IsNil)
	c.Assert(resultText(t, actual.result), qt.Equals, change)
	c.Assert(actual.meta.Identity.Generation, qt.Not(qt.Equals), old.Identity.Generation)
	c.Assert(actual.meta.Fresh, qt.IsTrue)
	c.Assert(factory.snapshot().opens, qt.Equals, 2)
	select {
	case <-oldSession.Done():
	default:
		t.Fatal("replacement admitted before the old keeper retired")
	}
}

func TestNativeDiskUpdateBeforePublicationRejectsNewerWrite(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "native-save-race")
	file := filepath.Join(spec.Root, "edit.go")
	const before = "package fixture\nfunc Value() int { return 1 }\n"
	const first = "package fixture\nfunc Value() int { return 2 }\n"
	const final = "package fixture\nfunc Value() int { return 3 }\n"
	c.Assert(os.WriteFile(file, []byte(before), 0o600), qt.IsNil)
	factory := &updatingFakeFactory{}
	entered, permit := make(chan struct{}), make(chan struct{})
	factory.ack = func(ctx context.Context, old *fakeSession) (bool, error) {
		old.loaded = first
		close(entered)
		select {
		case <-permit:
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	m := newTestManager(t, factory, nil)
	lease := acquire(t, m, spec, "reader")
	_, old, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(file, []byte(first), 0o600), qt.IsNil)
	type response struct {
		result *mcp.CallToolResult
		meta   Metadata
		err    error
	}
	ready := make(chan response, 1)
	go func() {
		result, meta, err := lease.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_search"}, 0)
		ready <- response{result, meta, err}
	}()
	verifyUpdateSignal(t, entered, "first native update")
	c.Assert(os.WriteFile(file, []byte(final), 0o600), qt.IsNil)
	close(permit)
	reply := <-ready
	c.Assert(reply.err, qt.IsNil)
	c.Assert(resultText(t, reply.result), qt.Equals, final)
	c.Assert(reply.meta.Fresh, qt.IsTrue)
	c.Assert(reply.meta.Identity.Generation, qt.Not(qt.Equals), old.Identity.Generation)
	c.Assert(factory.snapshot().opens, qt.Equals, 2)
}

func TestNativeDiskUpdateKeepsSingleAuthorityAcrossSweep(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "native-save-sweep")
	file := filepath.Join(spec.Root, "edit.go")
	const before = "package fixture\nfunc Value() int { return 1 }\n"
	const change = "package fixture\nfunc Value() int { return 2 }\n"
	c.Assert(os.WriteFile(file, []byte(before), 0o600), qt.IsNil)
	factory := &updatingFakeFactory{}
	factory.register = true
	var notifications int
	factory.notify = func(_ context.Context, events []watch.Event) error {
		notifications += len(events)
		return nil
	}
	expectBefore := before
	factory.ack = func(_ context.Context, session *fakeSession) (bool, error) {
		c.Assert(session.loaded, qt.Equals, expectBefore)
		data, err := os.ReadFile(file)
		c.Assert(err, qt.IsNil)
		session.loaded = string(data)
		return true, nil
	}
	m := newTestManager(t, factory, nil)
	first := acquire(t, m, spec, "first")
	second := acquire(t, m, spec, "second")
	_, current, err := search(t, first)
	c.Assert(err, qt.IsNil)
	for _, want := range []string{change, before, change, before} {
		c.Assert(os.WriteFile(file, []byte(want), 0o600), qt.IsNil)
		m.sweep()
		c.Assert(notifications, qt.Equals, 0)
		c.Assert(first.Metadata().Fresh, qt.IsFalse)
		result, next, err := search(t, first)
		c.Assert(err, qt.IsNil)
		c.Assert(resultText(t, result), qt.Equals, want)
		c.Assert(next.Identity, qt.Equals, current.Identity)
		c.Assert(next.Sequence > current.Sequence, qt.IsTrue)
		c.Assert(next.Fresh, qt.IsTrue)
		result, peer, err := search(t, second)
		c.Assert(err, qt.IsNil)
		c.Assert(resultText(t, result), qt.Equals, want)
		c.Assert(peer.Identity, qt.Equals, next.Identity)
		c.Assert(peer.Sequence, qt.Equals, next.Sequence)
		c.Assert(notifications, qt.Equals, 0)
		expectBefore = want
		current = next
	}
	c.Assert(factory.snapshot().opens, qt.Equals, 1)
}

func TestNativeDiskUpdateRetainsLatestUnchangedObservation(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "native-save-unchanged")
	file := filepath.Join(spec.Root, "edit.go")
	const source = "package fixture\nfunc Value() int { return 1 }\n"
	c.Assert(os.WriteFile(file, []byte(source), 0o600), qt.IsNil)
	factory := &updatingFakeFactory{}
	factory.register = true
	factory.ack = func(_ context.Context, _ *fakeSession) (bool, error) {
		t.Fatal("an unchanged semantic revision should not require a disk transition")
		return false, nil
	}
	m := newTestManager(t, factory, nil)
	lease := acquire(t, m, spec, "reader")
	_, before, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	m.mu.Lock()
	previous := lease.entry.inventory.Entries[file]
	m.mu.Unlock()
	var empty watch.Fingerprint
	if previous.ReuseIdentity == empty.ReuseIdentity {
		t.Skip("filesystem lacks a reusable file identity")
	}

	temp := filepath.Join(spec.Root, ".atomic-save")
	c.Assert(os.WriteFile(temp, []byte(source), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(temp, previous.Modified, previous.Modified), qt.IsNil)
	c.Assert(os.Rename(temp, file), qt.IsNil)
	result, after, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, result), qt.Equals, source)
	c.Assert(after.Identity, qt.Equals, before.Identity)
	c.Assert(after.Revision, qt.Equals, before.Revision)
	m.mu.Lock()
	current := lease.entry.inventory.Entries[file]
	m.mu.Unlock()
	c.Assert(current.Digest, qt.Equals, previous.Digest)
	c.Assert(current.ReuseIdentity, qt.Not(qt.Equals), previous.ReuseIdentity)
	c.Assert(factory.snapshot().opens, qt.Equals, 1)
}
