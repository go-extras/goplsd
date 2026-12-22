package manager

import (
	"context"
	"errors"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

// maxProjectActivity bounds the outcomes kept for projects without a live
// context. The least recent one goes first.
const maxProjectActivity = 1024

// RecordAnalysis notes a verified analysis outside the manager's own
// contexts, such as an editor session.
func (m *Manager) RecordAnalysis(projectID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if activity := m.projectActivityLocked(projectID); activity != nil {
		activity.AnalyzedAt = m.now()
	}
}

// RecordFailure notes why a project's workspace could not be opened when the
// attempt never reached a context here. Failures that do not describe the
// workspace, such as cancellation or load, are ignored.
func (m *Manager) RecordFailure(projectID string, err error) {
	typed, ok := errors.AsType[*contract.Error](err)
	if !ok {
		return
	}
	data := typed.Data()
	switch data.Code {
	case contract.CodeInvalidConfiguration, contract.CodeUnavailableRoot, contract.CodeWorkspaceLoadFailed,
		contract.CodeCacheUnavailable, contract.CodeModuleInputsUnavailable, contract.CodeWorkspaceChecksumMissing,
		contract.CodeResourceExhausted, contract.CodeIndexProfile:
	default:
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if activity := m.projectActivityLocked(projectID); activity != nil {
		activity.FailedAt, activity.LastFailure = m.now(), &data
	}
}

func (m *Manager) recordAnalysisLocked(e *entry) {
	e.analyzed = m.now()
	if activity := m.projectActivityLocked(e.spec.ProjectID); activity != nil {
		activity.AnalyzedAt = e.analyzed
	}
}

// recordFailureLocked keeps e.failure as the last failure. A canceled call
// says nothing about the workspace, so it leaves the record alone.
func (m *Manager) recordFailureLocked(e *entry) {
	typed, ok := errors.AsType[*contract.Error](e.failure)
	if !ok {
		// Some callers pass their context's error on as it is.
		code := contract.CodeBackendFailure
		switch {
		case errors.Is(e.failure, context.Canceled):
			code = contract.CodeCancelled
		case errors.Is(e.failure, context.DeadlineExceeded):
			code = contract.CodeTimeout
		}
		typed = contract.NewError(code, e.identity, nil)
	}
	data := typed.Data()
	if data.Code == contract.CodeCancelled {
		return
	}
	e.failed, e.lastFailure = m.now(), &data
	if activity := m.projectActivityLocked(e.spec.ProjectID); activity != nil {
		activity.FailedAt, activity.LastFailure = e.failed, e.lastFailure
	}
}

func (m *Manager) projectActivityLocked(id string) *ProjectActivity {
	if id == "" {
		return nil
	}
	activity := m.projects[id]
	if activity == nil {
		if len(m.projects) >= maxProjectActivity {
			delete(m.projects, m.oldestActivityLocked())
		}
		activity = &ProjectActivity{ProjectID: id}
		m.projects[id] = activity
	}
	return activity
}

func (m *Manager) oldestActivityLocked() string {
	var oldest string
	var at time.Time
	for id, activity := range m.projects {
		last := activity.AnalyzedAt
		if activity.FailedAt.After(last) {
			last = activity.FailedAt
		}
		if oldest == "" || last.Before(at) || last.Equal(at) && id < oldest {
			oldest, at = id, last
		}
	}
	return oldest
}
