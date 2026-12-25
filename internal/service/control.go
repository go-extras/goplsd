package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/hostusage"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/workspace"
)

type ProjectStatus struct {
	ID        string   `json:"id"`
	Name      string   `json:"name,omitempty"`
	Root      string   `json:"root,omitempty"`
	Revision  uint64   `json:"revision"`
	Available bool     `json:"available"`
	State     string   `json:"state"`
	Profiles  []string `json:"profiles,omitempty"`
}
type Status struct {
	InstanceID       string           `json:"instanceId,omitempty"`
	SchemaVersion    int              `json:"schemaVersion"`
	Backend          string           `json:"backend"`
	BackendProcesses any              `json:"backendProcesses,omitempty"`
	Projects         []ProjectStatus  `json:"projects"`
	NextOffset       int              `json:"nextOffset,omitempty"`
	Manager          manager.Status   `json:"manager"`
	Index            IndexStatus      `json:"index"`
	Workspace        workspace.Stats  `json:"workspace"`
	Removed          []RemovedContext `json:"removed"`
	Metrics          Metrics          `json:"metrics"`
	Editors          []editor.Info    `json:"editors,omitempty"`
	Runtime          RuntimeStatus    `json:"runtime"`
	StartedAt        time.Time        `json:"startedAt"`
	SampledAt        time.Time        `json:"sampledAt"`
	Processes        ProcessStatus    `json:"processes"`
	System           hostusage.System `json:"system"`
	// Worktrees names the checkouts of the listed contexts and editors. A
	// support bundle omits them.
	Worktrees []WorktreeStatus `json:"worktrees,omitempty"`
	// Access names a Go cache that the service cannot read.
	Access *contract.Failure `json:"access,omitempty"`
}
type Doctor struct {
	SchemaVersion int                `json:"schemaVersion"`
	Healthy       bool               `json:"healthy"`
	Backend       string             `json:"backend"`
	Context       *workspace.Context `json:"context,omitempty"`
	Error         *contract.Failure  `json:"error,omitempty"`
	Remediation   string             `json:"remediation,omitempty"`
	// Incomplete lists the packages that do not load. A project is healthy
	// while others do.
	Incomplete *contract.Incomplete `json:"incomplete,omitempty"`
	Policy     string               `json:"policy"`
}
type Detachment struct {
	Project        *project.Project  `json:"project,omitempty"`
	Committed      bool              `json:"committed"`
	Durability     string            `json:"durability"`
	AffectedLeases int               `json:"affectedLeases"`
	DetachedLeases int               `json:"detachedLeases"`
	Action         string            `json:"action"`
	DrainError     *contract.Failure `json:"drainError,omitempty"`
}

func (s *Service) Control(ctx context.Context, request Request) Response {
	response := Response{Version: ProtocolVersion}
	if request.Version != ProtocolVersion {
		response.Error = failureData(failure(contract.CodeInvalidConfiguration, nil))
		return response
	}
	if request.ExpectedInstance != "" && request.ExpectedInstance != s.config.InstanceID || request.Operation == "shutdown" && request.ExpectedInstance != s.config.InstanceID {
		response.Error = failureData(failure(contract.CodePermissionDenied, nil))
		return response
	}
	result, err := s.control(ctx, request)
	if err != nil {
		response.Error = failureData(err)
		// A published mutation cannot be reported as an ordinary failed CAS.
		// Keep its new revision and the independent retirement outcome visible.
		if _, committed := errors.AsType[*project.CommittedError](err); committed {
			response.Result = result
		}
		if outcome, ok := result.(Detachment); ok && outcome.Committed {
			response.Result = outcome
		}
		if conflict, ok := errors.AsType[*project.ConflictError](err); ok {
			details := conflict.Details()
			response.Conflict = &details
		}
		if selection, ok := errors.AsType[*bridge.SelectionError](err); ok {
			response.Choices = selection.Available
		}
		return response
	}
	response.Result = result
	return response
}

func (s *Service) control(ctx context.Context, request Request) (any, error) {
	switch request.Operation {
	case "shutdown":
		// Once the manager starts closing, admission must stay closed even
		// when draining exceeds the deadline. The process owner finishes
		// bounded cleanup after the reply has been sent.
		_, err := s.pauseAdmission(ctx)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.shutdownStarted = true
		s.mu.Unlock()
		if s.editors != nil {
			if err := s.editors.Close(ctx); err != nil {
				return nil, err
			}
		}
		if err := s.manager.Close(ctx); err != nil {
			return nil, err
		}
		return map[string]string{"action": "drained"}, nil
	case "mcp.select":
		return map[string]string{"action": "selected"}, s.answerLookup(request)
	case "project.add":
		if request.Config == nil {
			return nil, failure(contract.CodeInvalidConfiguration, nil)
		}
		add := s.registry.Add
		if request.Automatic {
			add = func(ctx context.Context, config project.Config) (project.Project, error) {
				return s.register(ctx, config, nil)
			}
		}
		p, err := add(ctx, *request.Config)
		return p.Redacted(), err
	case "project.list":
		projects, err := s.registry.List(ctx)
		for i := range projects {
			projects[i] = projects[i].Redacted()
		}
		return projects, err
	case "project.get":
		p, err := s.registry.Get(ctx, request.ID)
		return p.Redacted(), err
	case "project.update":
		if request.Config == nil {
			return nil, failure(contract.CodeInvalidConfiguration, nil)
		}
		p, err := s.registry.Update(ctx, request.ID, request.Revision, *request.Config)
		if _, committed := errors.AsType[*project.CommittedError](err); err != nil && !committed {
			return nil, err
		}
		return s.finishMutation(ctx, p, err, "configuration_changed")
	case "project.remove":
		p, err := s.registry.Remove(ctx, request.ID, request.Revision)
		if _, committed := errors.AsType[*project.CommittedError](err); err != nil && !committed {
			return nil, err
		}
		return s.finishMutation(ctx, p, err, "registration_removed")
	case "project.refresh":
		p, err := s.registry.Get(ctx, request.ID)
		if err != nil {
			return nil, err
		}
		checkouts, err := s.resolver.Discover(ctx, p)
		if err != nil {
			return nil, err
		}
		_, err = s.detach(ctx, p.ID, "discovery_refreshed")
		return checkouts, err
	case "context.list":
		return s.Choices(ctx, "")
	case "context.close":
		return map[string]string{"action": "drained"}, s.closeContext(ctx, request.ID)
	case "context.refresh":
		binding, err := s.Attach(ctx, bridge.Selection{ContextID: request.ID}, "management")
		if err != nil {
			return nil, err
		}
		lease, ok := binding.(*checkedBinding)
		if !ok {
			return nil, failure(contract.CodeUnknownContext, nil)
		}
		metadata, refreshErr := lease.lease.Refresh(ctx)
		return metadata, errors.Join(refreshErr, lease.Release())
	case "backend.restart":
		return map[string]string{"action": "drained"}, s.restartBackend(ctx, request.ID)
	case "editor.list":
		if s.editors == nil {
			return []editor.Info{}, nil
		}
		return s.editors.List(), nil
	case "backend.upgrade":
		if s.upgrade == nil {
			return nil, failure(contract.CodeUnsupportedBackend, nil)
		}
		return map[string]string{"action": "replaced"}, s.upgrade(ctx, request.Executable, request.Manifest)
	case "status":
		return s.status(ctx, request, false)
	case "support":
		return s.status(ctx, request, !request.IncludePaths)
	case "doctor":
		return s.doctor(ctx, request.Selection), nil
	case "access":
		return nil, s.Access(ctx, request.Selection)
	default:
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
}

func (s *Service) finishMutation(ctx context.Context, p project.Project, commitErr error, reason string) (Detachment, error) {
	leases, drainErr := s.detach(ctx, p.ID, reason)
	p = p.Redacted()
	outcome := Detachment{Project: &p, Committed: true, Durability: "confirmed", AffectedLeases: leases, Action: "drained"}
	if commitErr != nil {
		outcome.Durability = "unconfirmed"
	}
	if drainErr != nil {
		outcome.Action = "retiring"
		outcome.DrainError = failureData(drainErr)
	} else {
		outcome.DetachedLeases = leases
	}
	return outcome, errors.Join(commitErr, drainErr)
}

func (s *Service) status(ctx context.Context, request Request, redacted bool) (Status, error) {
	projects, err := s.registry.List(ctx)
	if err != nil {
		return Status{}, err
	}
	limit := request.Limit
	if limit == 0 {
		limit = 100
	}
	if request.Offset < 0 || limit < 1 || limit > 1000 || request.Offset > len(projects) {
		return Status{}, failure(contract.CodeInvalidConfiguration, nil)
	}
	result := Status{
		SchemaVersion: ProtocolVersion, InstanceID: s.config.InstanceID, Backend: s.identity(),
		Manager: s.manager.Status(), Index: s.index.status(), Workspace: s.resolver.Stats(), Metrics: s.observer.Snapshot(), Runtime: readRuntimeStatus(),
		Projects: []ProjectStatus{}, Removed: []RemovedContext{},
		StartedAt: s.started, SampledAt: time.Now(), Processes: s.processStatus(), System: hostusage.Host(),
	}
	if redacted {
		if result.Index.ArtifactStoreUnavailable != "" {
			result.Index.ArtifactStoreUnavailable = "unavailable"
		}
		result.Manager = result.Manager.WithoutPaths()
	}
	if err := s.Access(ctx, bridge.Selection{}); err != nil {
		if ctx.Err() != nil {
			return Status{}, err
		}
		result.Access = failureData(err)
		if redacted {
			without := result.Access.WithoutPaths()
			result.Access = &without
		}
	}
	if redacted {
		for i, item := range result.Manager.Contexts {
			if item.Incomplete != nil {
				// The names of packages, files and modules are private.
				result.Manager.Contexts[i].Incomplete = &contract.Incomplete{Packages: item.Incomplete.Packages, Affected: item.Incomplete.Affected}
			}
		}
	}
	if s.editors != nil && !redacted {
		result.Editors = s.editors.List()
	}
	if s.backendStatus != nil {
		result.BackendProcesses = s.backendStatus()
	}
	end := min(request.Offset+limit, len(projects))
	for _, p := range projects[request.Offset:end] {
		state := "registered"
		if !p.Available {
			state = "unavailable"
		}
		entry := ProjectStatus{ID: p.ID, Revision: p.Revision, Available: p.Available, State: state}
		if !redacted {
			entry.Name = p.Name
			entry.Root = p.ResolvedRoot
			entry.Profiles = profileNames(p)
		}
		result.Projects = append(result.Projects, entry)
	}
	if end < len(projects) {
		result.NextOffset = end
	}
	s.mu.Lock()
	result.Removed = slices.Clone(s.removed)
	s.mu.Unlock()
	if request.ID != "" {
		result.Manager.Contexts = slices.DeleteFunc(result.Manager.Contexts, func(c manager.ContextStatus) bool { return c.ContextID != request.ID })
		result.Removed = slices.DeleteFunc(result.Removed, func(c RemovedContext) bool { return c.ContextID != request.ID })
		if len(result.Manager.Contexts) == 0 && len(result.Removed) == 0 {
			s.mu.Lock()
			_, known := s.contexts[request.ID]
			s.mu.Unlock()
			if !known {
				return Status{}, failure(contract.CodeUnknownContext, nil)
			}
			result.Manager.Contexts = append(result.Manager.Contexts, manager.ContextStatus{ContextID: request.ID, State: "registered"})
		}
	}
	if !redacted {
		result.Worktrees = s.worktrees(result.Manager.Contexts, result.Editors)
	}
	return result, nil
}

func (s *Service) doctor(ctx context.Context, selection bridge.Selection) Doctor {
	result := Doctor{SchemaVersion: ProtocolVersion, Backend: s.identity(), Policy: "Read-only resolution: GOTOOLCHAIN=local, GOENV=off, GOPROXY=off, GOSUMDB=off; no package installation or backend activation."}
	if !pathRequested(selection) {
		result.Error = failureData(failure(contract.CodeInvalidConfiguration, nil))
		result.Remediation = "Select --root or --context to inspect a workspace."
		return result
	}
	// Without the access, each step below waits until the request ends.
	if err := s.Access(ctx, selection); err != nil {
		result.Error = failureData(err)
		return result
	}
	resolved, err := s.resolve(ctx, selection)
	if err != nil {
		result.Error = failureData(err)
		result.Remediation = remediation(err)
		return result
	}
	if resolved != nil {
		inspection := resolved.Inspection()
		result.Context = &inspection
		spec, specErr := contextSpec(*resolved)
		if specErr != nil {
			result.Error = failureData(specErr)
			result.Remediation = remediation(specErr)
			return result
		}
		diagnosis := supervisor.SessionSpec{
			Root: spec.Root, ModuleRoots: spec.ModuleRoots, Environment: spec.Environment,
			GoExecutable: spec.GoExecutable, Settings: spec.Configuration,
		}
		gaps, inspectErr := supervisor.InspectWorkspace(ctx, s.config.RuntimeDir, diagnosis)
		result.Incomplete = gaps.Report()
		if inspectErr != nil {
			result.Error = failureData(inspectErr)
			result.Remediation = remediation(inspectErr)
			return result
		}
	}
	result.Healthy = true
	if resolved == nil {
		result.Policy += " Inactive: the automatic launch directory is not a Go workspace."
	}
	return result
}
