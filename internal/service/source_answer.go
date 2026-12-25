package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"go/build"
	"go/version"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/sourceview"
	"github.com/go-extras/goplsd/internal/workspace"
)

// maxSourceAnswers bounds the work next to the load of a project. Another call
// waits for its turn.
const maxSourceAnswers = 2

// SourceTools returns the Go tools that SourceAnswer can answer.
func (*Service) SourceTools() []string { return sourceview.Tools() }

// Loaded reports whether a selection means a project that can answer already.
func (s *Service) Loaded(ctx context.Context, selection bridge.Selection) bool {
	root, err := project.CanonicalPath(selection.Root)
	if err != nil && selection.ContextID == "" {
		return false
	}
	contexts := s.manager.Status().Contexts
	var states []string
	for _, status := range contexts {
		if status.ContextID == selection.ContextID || selection.ContextID == "" && s.isContextOf(ctx, status.ContextID, root, selection.Profile) {
			states = append(states, loadedState(status))
		}
	}
	return anyLoaded(states)
}

// isContextOf reports whether a context belongs to a directory and a profile.
// Without a name, it is the default profile of the project.
func (s *Service) isContextOf(ctx context.Context, id, root, profile string) bool {
	s.mu.Lock()
	record, known := s.contexts[id]
	s.mu.Unlock()
	if !known || record.Context.Root != root {
		return false
	}
	if profile == "" {
		selected, err := s.registry.Get(ctx, record.Context.ProjectID)
		if err != nil {
			return false
		}
		profile = selected.DefaultProfile
	}
	return record.Context.Profile.Name == profile
}

// loadedState returns the state of a context, or "ready" for one that is only
// behind the files of the project. Its session is alive, and the next request
// tells it about the changes.
func loadedState(status manager.ContextStatus) string {
	if status.State == "degraded" && status.Registrations > 0 {
		return "ready"
	}
	return status.State
}

// anyLoaded reports whether one of the contexts of a directory is loaded and
// none of them loads. After a change of go.mod, the old one stays for a while.
func anyLoaded(states []string) bool {
	loads := []string{"creating", "initializing", "loading"}
	return (slices.Contains(states, "ready") || slices.Contains(states, "idle")) &&
		!slices.ContainsFunc(states, func(state string) bool { return slices.Contains(loads, state) })
}

// SourceAnswer answers a Go tool from the source files of a project that is
// not loaded. It needs the registration and the build of the project, but no
// inventory, index or engine, and it does not create a context.
func (s *Service) SourceAnswer(ctx context.Context, selection bridge.Selection, tool string, arguments json.RawMessage) (bridge.SourceAnswer, error) {
	finish, err := s.admitOperation(ctx)
	if err != nil {
		return bridge.SourceAnswer{}, err
	}
	defer finish()
	if selection.EditorSession != "" {
		return bridge.SourceAnswer{}, failure(contract.CodeInvalidConfiguration, nil)
	}
	select {
	case s.sourceSlots <- struct{}{}:
		defer func() { <-s.sourceSlots }()
	case <-ctx.Done():
		return bridge.SourceAnswer{}, ctx.Err()
	}
	target, err := s.selectResolution(ctx, selection)
	if err != nil {
		return bridge.SourceAnswer{}, err
	}
	if target == nil {
		return bridge.SourceAnswer{}, failure(contract.CodeUnavailableRoot, nil)
	}
	resolved, err := s.resolver.ResolveSession(ctx, target.project, target.root, target.profile, s.identity())
	if err != nil {
		return bridge.SourceAnswer{}, err
	}
	if selection.ContextID != "" && (resolved.ID != selection.ContextID || resolved.ProjectRevision != target.contextRevision) {
		return bridge.SourceAnswer{}, failure(contract.CodeStaleGeneration, nil)
	}
	view, err := s.sourceView(resolved)
	if err != nil {
		return bridge.SourceAnswer{}, err
	}
	answer, err := view.Call(ctx, tool, arguments)
	if errors.Is(err, sourceview.ErrNoAnswer) {
		return bridge.SourceAnswer{}, failure(contract.CodeNotReady, err)
	}
	return bridge.SourceAnswer{Text: answer.Text, CanMiss: answer.CanMiss, Failed: answer.Failed, Declared: answer.Declared, File: answer.File}, err
}

func (s *Service) sourceView(resolved workspace.Context) (*sourceview.View, error) {
	spec, err := contextSpec(resolved)
	if err != nil {
		return nil, err
	}
	environment := make(map[string]string)
	for _, setting := range resolved.Profile.Environment {
		key, value, _ := strings.Cut(setting, "=")
		environment[key] = value
	}
	tags, err := project.EffectiveBuildTags(resolved.Profile.BuildFlags, environment["GOFLAGS"])
	if err != nil {
		return nil, err
	}
	target := build.Default
	target.GOOS, target.GOARCH = resolved.Profile.GOOS, resolved.Profile.GOARCH
	target.CgoEnabled, target.BuildTags = resolved.Profile.CGO == "1", tags
	target.ReleaseTags = releaseTags(resolved.Profile.GoVersion)
	// The other tool tags of the service describe its own processor.
	target.ToolTags = slices.DeleteFunc(slices.Clone(target.ToolTags), func(tag string) bool { return !strings.HasPrefix(tag, "goexperiment.") })
	target.ToolTags = append(target.ToolTags, project.ArchitectureTags(target.GOARCH, environment[project.ArchitectureFeatureKey(target.GOARCH)])...)
	view := &sourceview.View{Root: resolved.Root, WorkspaceFile: resolved.WorkspaceFile, Build: target,
		Filters: spec.Filters, ExcludedRoots: spec.ExcludedRoots, MaxFiles: s.config.Limits.MaxFiles}
	view.Served = s.served
	for _, module := range resolved.Modules {
		view.Modules = append(view.Modules, sourceview.Module{Path: module.Path, Directory: filepath.Clean(module.Directory), GoMod: module.GoMod})
	}
	return view, nil
}

// served returns those of the modules of a checkout that a call can select with
// dir. It follows the rules of targetsOf. All of them are in the same checkouts
// of a Git project, so it asks Git only once for them.
func (s *Service) served(ctx context.Context, modules []string) []string {
	projects, err := s.registry.Registrations(ctx)
	if err != nil {
		return nil
	}
	type question struct{ project, directory string }
	type answer struct {
		checkouts []workspace.Checkout
		err       error
	}
	var mu sync.Mutex
	known := make(map[question]answer)
	discover := func(ctx context.Context, p project.Project, directory string) ([]workspace.Checkout, error) {
		if p.Discovery != "git" {
			return s.resolver.DiscoverContaining(ctx, p, directory)
		}
		if directory != p.ResolvedRoot {
			directory = cmp.Or(workspace.CheckoutOf(directory), directory)
		}
		asked := question{p.ID, directory}
		mu.Lock()
		found, ok := known[asked]
		mu.Unlock()
		if !ok {
			found.checkouts, found.err = s.resolver.DiscoverContaining(ctx, p, directory)
			mu.Lock()
			known[asked] = found
			mu.Unlock()
		}
		return slices.Clone(found.checkouts), found.err
	}
	var served []string
	for _, module := range modules {
		owner, checkout, root, err := owner(ctx, projects, module, discover)
		if err == nil && owner != nil && (workspace.Contains(root, module) || moduleIn(checkout, module) != "") {
			served = append(served, module)
		}
	}
	return served
}

// releaseTags lists go1.1 up to the language version of the Go command.
func releaseTags(goVersion string) []string {
	_, minor, ok := strings.Cut(version.Lang(goVersion), "go1.")
	last, err := strconv.Atoi(minor)
	if !ok || err != nil || last > 1000 {
		return build.Default.ReleaseTags
	}
	tags := make([]string, 0, last)
	for release := 1; release <= last; release++ {
		tags = append(tags, "go1."+strconv.Itoa(release))
	}
	return tags
}
