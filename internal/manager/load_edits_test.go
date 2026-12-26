package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

// noticeFactory opens keeper sessions that record the files they are told
// about.
type noticeFactory struct {
	keeperFactory
	loaded   func() error // runs after the session has registered its watches
	noticeMu sync.Mutex
	notices  []string
}

func newNoticeFactory(onOpen func(context.Context) error) *noticeFactory {
	return &noticeFactory{fakeFactory: &fakeFactory{register: true, onOpen: onOpen}}
}

func (f *noticeFactory) Open(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set) (Session, error) {
	session, err := f.keeperFactory.Open(ctx, spec, generation, subscriptions)
	if err != nil {
		return nil, err
	}
	if f.loaded != nil {
		if err := f.loaded(); err != nil {
			return nil, err
		}
	}
	keeper, ok := session.(*keeperSession)
	if !ok {
		return nil, errors.New("keeper factory returned an unexpected session")
	}
	return &noticeSession{keeperSession: keeper, notices: f}, nil
}

func (f *noticeFactory) told(name string) int {
	f.noticeMu.Lock()
	defer f.noticeMu.Unlock()
	count := 0
	for _, notice := range f.notices {
		if notice == name {
			count++
		}
	}
	return count
}

type noticeSession struct {
	*keeperSession
	notices *noticeFactory
}

func (s *noticeSession) NotifyChanges(_ context.Context, events []watch.Event) error {
	s.notices.noticeMu.Lock()
	defer s.notices.noticeMu.Unlock()
	for _, event := range events {
		file, err := watch.URIPath(event.URI)
		if err != nil {
			return err
		}
		s.notices.notices = append(s.notices.notices, filepath.Base(file))
	}
	return nil
}

// SettleLoad is part of the same record.
func (s *noticeSession) SettleLoad(_ context.Context, before, after watch.Snapshot) {
	s.notices.noticeMu.Lock()
	defer s.notices.noticeMu.Unlock()
	s.notices.notices = append(s.notices.notices, fmt.Sprintf("settled, unchanged %t", before.Revision == after.Revision))
}

// SameSnapshotInputs compares the headers, as a session with cgo does.
func (*noticeSession) SameSnapshotInputs(before, after watch.Snapshot) bool {
	for path, entry := range after.Entries {
		if filepath.Ext(path) == ".h" && !entry.SameContent(before.Entries[path]) {
			return false
		}
	}
	return true
}

func TestEditDuringLoad(t *testing.T) {
	for _, test := range []struct {
		name   string
		file   string
		before string
		opens  int // A change that a session cannot take needs another load.
	}{
		{name: "changed source", file: "work.go", before: "package fixture\n", opens: 1},
		{name: "new source", file: "work.go", opens: 1},
		{name: "text file", file: "notes.txt", opens: 1},
		{name: "module file", file: "go.mod", before: "module fixture\n", opens: 2},
		{name: "embedded file", file: "page.html", before: "old", opens: 2},
		{name: "cgo input", file: "size.h", before: "#define SIZE 1\n", opens: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			spec := fixture(t, "edited")
			spec.ConfigurationFiles = []string{filepath.Join(spec.Root, "go.mod")}
			write := func(name, text string) error {
				return os.WriteFile(filepath.Join(spec.Root, name), []byte(text), 0o600)
			}
			c.Assert(write("page.go", "package fixture\n\nimport _ \"embed\"\n\n//go:embed page.html\nvar page string\n"), qt.IsNil)
			if test.before != "" {
				c.Assert(write(test.file, test.before), qt.IsNil)
			}
			var once sync.Once
			f := newNoticeFactory(func(context.Context) (err error) {
				once.Do(func() { err = write(test.file, test.before+"// edited\n") })
				return err
			})
			m := newTestManager(t, f, nil)
			lease := acquire(t, m, spec, "agent")
			c.Assert(f.snapshot().opens, qt.Equals, test.opens)
			kept := test.opens == 1
			c.Assert(f.told(test.file) > 0, qt.Equals, kept)
			c.Assert(lease.Metadata().Fresh, qt.Equals, !kept)

			for range 2 {
				_, metadata, err := search(t, lease)
				c.Assert(err, qt.IsNil)
				c.Assert(metadata.Fresh, qt.IsTrue)
				c.Assert(f.snapshot().opens, qt.Equals, test.opens)
				c.Assert(f.reconciled(), qt.Equals, 2-test.opens)
			}
		})
	}
}

// A session that loaded what another one has found learns that a file differs
// before it learns about the edit itself.
func TestLoadIsSettledBeforeItsEdits(t *testing.T) {
	for name, want := range map[string][]string{
		"unchanged": {"settled, unchanged true"},
		"edited":    {"settled, unchanged false", "work.go"},
	} {
		t.Run(name, func(t *testing.T) {
			c := qt.New(t)
			spec := fixture(t, name)
			f := newNoticeFactory(func(context.Context) error {
				if len(want) == 1 {
					return nil
				}
				return os.WriteFile(filepath.Join(spec.Root, "work.go"), []byte("package fixture\n"), 0o600)
			})
			acquire(t, newTestManager(t, f, nil), spec, "agent")
			f.noticeMu.Lock()
			defer f.noticeMu.Unlock()
			c.Assert(f.notices, qt.DeepEquals, want)
		})
	}
}

// A session can know a file that was created during its load and is gone at the
// first request. The files then look the same as before the load.
func TestEditDuringLoadIsUndone(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "undone")
	file := filepath.Join(spec.Root, "work.go")
	f := newNoticeFactory(nil)
	f.loaded = func() error { return os.WriteFile(file, []byte("package fixture\n"), 0o600) }
	m := newTestManager(t, f, nil)
	lease := acquire(t, m, spec, "agent")
	told := f.told("work.go")
	c.Assert(told > 0, qt.IsTrue)

	c.Assert(os.Remove(file), qt.IsNil)
	_, metadata, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(metadata.Fresh, qt.IsTrue)
	c.Assert(f.snapshot().opens, qt.Equals, 1)
	c.Assert(f.reconciled(), qt.Equals, 1)
	c.Assert(f.told("work.go") > told, qt.IsTrue)
}

// Without a client, a project that was edited during its load is kept, and is
// not reported as current.
func TestLoadAheadDuringEdits(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "ahead")
	edits := 0
	f := newNoticeFactory(func(context.Context) error {
		edits++
		return os.WriteFile(filepath.Join(spec.Root, "work.go"), slices.Repeat([]byte("// edit\n"), edits), 0o600)
	})
	m := newTestManager(t, f, nil)
	ahead, err := m.AcquireAhead(t.Context(), spec, "hook", 1)
	c.Assert(err, qt.IsNil)
	c.Assert(ahead.Release(), qt.IsNil)
	contexts := m.Status().Contexts
	c.Assert(contexts, qt.HasLen, 1)
	c.Assert(contexts[0].State, qt.Equals, "degraded")
	c.Assert(contexts[0].Fresh, qt.IsFalse)

	lease := acquire(t, m, spec, "agent")
	_, metadata, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(metadata.Fresh, qt.IsTrue)
	c.Assert(f.snapshot().opens, qt.Equals, 1)
}
