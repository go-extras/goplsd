package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestStatusReportsClientsRequestsAndLastAnalysis(t *testing.T) {
	c := qt.New(t)
	m := newTestManager(t, &fakeFactory{}, nil)
	started := time.Now()
	spec := fixture(t, "one")
	first, second := acquire(t, m, spec, "client-b"), acquire(t, m, spec, "client-a")
	for _, lease := range []*Lease{first, second, second} {
		_, _, err := search(t, lease)
		c.Assert(err, qt.IsNil)
	}

	status := m.Status().Contexts[0]
	c.Assert(status.ClientIDs, qt.DeepEquals, []string{"client-a", "client-b"})
	c.Assert(status.Requests, qt.Equals, uint64(3))
	c.Assert(status.CreatedAt.Before(started), qt.IsFalse)
	c.Assert(status.AnalyzedAt.Before(status.CreatedAt), qt.IsFalse)
	c.Assert(status.FailedAt.IsZero(), qt.IsTrue)
	c.Assert(status.LastFailure, qt.IsNil)
	analyzed := status.AnalyzedAt

	// Reading an unchanged workspace is not another analysis; a change is.
	_, _, err := search(t, first)
	c.Assert(err, qt.IsNil)
	c.Assert(m.Status().Contexts[0].AnalyzedAt, qt.Equals, analyzed)
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)
	_, _, err = search(t, first)
	c.Assert(err, qt.IsNil)
	c.Assert(m.Status().Contexts[0].AnalyzedAt.After(analyzed), qt.IsTrue)
	// Reading the status is not a request.
	c.Assert(m.Status().Contexts[0].Requests, qt.Equals, uint64(5))
}

func TestStatusKeepsTheLastFailureAfterRecoveryAndClose(t *testing.T) {
	c := qt.New(t)
	fail := true
	f := &fakeFactory{onOpen: func(context.Context) error {
		if fail {
			return contract.NewError(contract.CodeWorkspaceLoadFailed, contract.Identity{}, errors.New("fixture"))
		}
		return nil
	}}
	m := newTestManager(t, f, nil)
	spec := fixture(t, "one")
	_, err := m.Acquire(t.Context(), spec, "client", 0)
	code(t, err, contract.CodeWorkspaceLoadFailed)
	projects := m.Status().Projects
	c.Assert(projects, qt.HasLen, 1)
	c.Assert(projects[0].ProjectID, qt.Equals, spec.ProjectID)
	c.Assert(projects[0].AnalyzedAt.IsZero(), qt.IsTrue)
	c.Assert(projects[0].LastFailure.Code, qt.Equals, contract.CodeWorkspaceLoadFailed)

	fail = false
	c.Assert(m.Remove(t.Context(), spec.Key), qt.IsNil)
	lease := acquire(t, m, spec, "client")
	c.Assert(m.Status().Contexts[0].Failure, qt.IsNil)
	c.Assert(lease.Release(), qt.IsNil)
	c.Assert(m.Remove(t.Context(), spec.Key), qt.IsNil)

	status := m.Status()
	c.Assert(status.Contexts, qt.HasLen, 0)
	c.Assert(status.Projects, qt.HasLen, 1)
	c.Assert(status.Projects[0].LastFailure.Code, qt.Equals, contract.CodeWorkspaceLoadFailed)
	c.Assert(status.Projects[0].AnalyzedAt.After(status.Projects[0].FailedAt), qt.IsTrue)
}

func TestProjectActivityIsBoundedAndIgnoresCancellation(t *testing.T) {
	c := qt.New(t)
	m := newTestManager(t, &fakeFactory{}, nil)
	at := time.Unix(1000, 0)
	m.mu.Lock()
	m.now = func() time.Time { return at }
	for i := range maxProjectActivity + 2 {
		at = at.Add(time.Second)
		m.recordAnalysisLocked(&entry{spec: Spec{ProjectID: fmt.Sprintf("project-%04d", i)}})
	}
	canceled := &entry{spec: Spec{ProjectID: "canceled"}, failure: contract.NewError(contract.CodeCancelled, contract.Identity{}, nil)}
	m.recordFailureLocked(canceled)
	canceled.failure = context.Canceled
	m.recordFailureLocked(canceled)
	late := &entry{failure: context.DeadlineExceeded}
	m.recordFailureLocked(late)
	m.now = time.Now
	m.mu.Unlock()

	projects := m.Status().Projects
	c.Assert(projects, qt.HasLen, maxProjectActivity)
	c.Assert(projects[0].ProjectID, qt.Equals, "project-0002")
	c.Assert(canceled.lastFailure, qt.IsNil)
	c.Assert(late.lastFailure.Code, qt.Equals, contract.CodeTimeout)
}

func TestStatusWithoutPathsOmitsDirectoryNames(t *testing.T) {
	c := qt.New(t)
	refused := contract.NewInventoryBudgetError(contract.Identity{}, []string{"private-name (90000 entries, 1 MiB)"}, nil).Data()
	status := Status{
		Contexts: []ContextStatus{{ContextID: "a", Failure: &refused, LastFailure: &refused}, {ContextID: "b"}},
		Projects: []ProjectActivity{{ProjectID: "p", LastFailure: &refused}},
	}
	without, err := json.Marshal(status.WithoutPaths())
	c.Assert(err, qt.IsNil)
	c.Assert(string(without), qt.Not(qt.Contains), "private-name")
	c.Assert(strings.Count(string(without), "directoryFilters"), qt.Equals, 3)
	// The status itself keeps them.
	c.Assert(status.Contexts[0].Failure.Message, qt.Contains, "private-name")
}
