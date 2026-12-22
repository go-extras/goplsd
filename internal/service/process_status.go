package service

import (
	"cmp"
	"path/filepath"
	"slices"

	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/hostusage"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/supervisor"
)

// ProcessStatus separates the processes that make up the service. Every
// project shares the daemon, so its memory is never split between them.
type ProcessStatus struct {
	Daemon hostusage.Current `json:"daemon"`
	// Backends is empty with the embedded engine, which runs in the daemon.
	Backends []supervisor.BackendUsage `json:"backends"`
	// Helpers sums the Go and Git commands running at this moment. It is
	// null where the platform cannot list them.
	Helpers *hostusage.Children `json:"helpers"`
}

// WorktreeStatus names the checkout and profile behind a context ID.
type WorktreeStatus struct {
	ContextID string `json:"contextId"`
	ProjectID string `json:"projectId"`
	// Name is the last element of the checkout path.
	Name    string `json:"name"`
	Root    string `json:"root"`
	Branch  string `json:"branch,omitempty"`
	Profile string `json:"profile"`
}

func (s *Service) processStatus() ProcessStatus {
	result := ProcessStatus{Daemon: hostusage.Self(), Backends: []supervisor.BackendUsage{}}
	var helpers hostusage.Children
	var ok bool
	if s.backendUsage != nil {
		result.Backends, helpers, ok = s.backendUsage()
	} else {
		helpers, ok = hostusage.RunningChildren(nil)
	}
	if ok {
		result.Helpers = &helpers
	}
	return result
}

// worktrees reads the remembered resolution of each context. It resolves
// nothing and leaves the last-use times alone, so that watching the service
// keeps no context alive.
func (s *Service) worktrees(contexts []manager.ContextStatus, editors []editor.Info) []WorktreeStatus {
	wanted := make(map[string]bool, len(contexts)+len(editors))
	for _, status := range contexts {
		wanted[status.ContextID] = true
	}
	for _, info := range editors {
		wanted[info.ContextID] = true
	}
	var result []WorktreeStatus
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range wanted {
		record, ok := s.contexts[id]
		if !ok {
			continue
		}
		resolved := record.Context
		root := resolved.Checkout.Root
		if root == "" {
			root = resolved.Root
		}
		result = append(result, WorktreeStatus{ContextID: id, ProjectID: resolved.ProjectID, Name: filepath.Base(root),
			Root: root, Branch: resolved.Checkout.Branch, Profile: resolved.Profile.Name})
	}
	slices.SortFunc(result, func(a, b WorktreeStatus) int { return cmp.Compare(a.ContextID, b.ContextID) })
	return result
}
