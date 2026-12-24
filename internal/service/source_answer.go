package service

import (
	"context"
	"encoding/json"
	"errors"
	"go/build"
	"go/version"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/sourceview"
	"github.com/go-extras/goplsd/internal/workspace"
)

// maxSourceAnswers bounds the work next to the load of a project. Another call
// waits for its turn.
const maxSourceAnswers = 2

// SourceTools returns the Go tools that SourceAnswer can answer.
func (*Service) SourceTools() []string { return sourceview.Tools() }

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
	return bridge.SourceAnswer{Text: answer.Text, CanMiss: answer.CanMiss}, err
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
	view.Serves = func(ctx context.Context, directory string) bool {
		return s.serves(ctx, resolved.Checkout.Root, directory)
	}
	for _, module := range resolved.Modules {
		view.Modules = append(view.Modules, sourceview.Module{Path: module.Path, Directory: filepath.Clean(module.Directory), GoMod: module.GoMod})
	}
	return view, nil
}

// serves reports whether a registration covers a directory next to a context.
// The checkout of the context has one, also if it is a linked worktree.
func (s *Service) serves(ctx context.Context, checkout, directory string) bool {
	if workspace.Contains(checkout, directory) {
		return true
	}
	projects, err := s.registry.Registrations(ctx)
	return err == nil && slices.ContainsFunc(projects, func(p project.Project) bool { return workspace.Contains(p.ResolvedRoot, directory) })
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
