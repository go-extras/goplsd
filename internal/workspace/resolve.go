package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"go/version"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

type moduleVersion struct {
	Path    string
	Version string
}

type replacement struct {
	Old moduleVersion
	New moduleVersion
}

type moduleFile struct {
	Module  *moduleVersion
	Replace []replacement
	Go      string
}

type workFile struct {
	Use     []struct{ DiskPath string }
	Replace []replacement
	Go      string
}

// Resolve selects a checkout and Go build without creating contexts, downloading
// modules/toolchains, changing process globals, or rewriting Go configuration.
func (r *Resolver) Resolve(ctx context.Context, p project.Project, root, profileName, backendIdentity string) (Context, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	config, err := project.Validate(p.Config)
	if err != nil {
		return Context{}, err
	}
	p.Config = config
	if root == "" {
		root = p.ResolvedRoot
		if root == "" {
			root = p.Root
		}
	}
	root, err = project.CanonicalPath(root)
	if err != nil {
		return Context{}, failure(contract.CodeUnavailableRoot, err)
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return Context{}, failure(contract.CodeUnavailableRoot, err)
	}
	checkouts, err := r.Discover(ctx, p)
	if err != nil {
		return Context{}, err
	}
	var selected *Checkout
	for i := range checkouts {
		candidate := &checkouts[i]
		if candidate.Available && !candidate.Bare && Contains(candidate.Root, root) && (selected == nil || len(candidate.Root) > len(selected.Root)) {
			selected = candidate
		}
	}
	if selected == nil {
		return Context{}, failure(contract.CodeUnavailableRoot, nil)
	}
	if profileName == "" {
		profileName = config.DefaultProfile
	}
	configured, ok := config.Profiles[profileName]
	if !ok {
		return Context{}, failure(contract.CodeInvalidConfiguration, nil)
	}
	profile, effective, err := r.resolveProfile(ctx, root, profileName, backendIdentity, configured)
	if err != nil {
		return Context{}, err
	}
	resolved := Context{ProjectID: p.ID, ProjectRevision: p.Revision, Checkout: *selected, Root: root, Profile: profile, EditRoots: []string{selected.Root}}
	mode := configured.GOWORK
	if mode == "" {
		mode = configured.Env["GOWORK"]
	}
	if mode == "" {
		mode = environmentMap(r.environment)["GOWORK"]
	}
	switch {
	case mode == "off":
		resolved.WorkspaceMode = "off"
	case mode != "":
		resolved.WorkspaceMode = "explicit"
	default:
		resolved.WorkspaceMode = "automatic"
	}
	workspacePath := effective["GOWORK"]
	var modulePaths []string
	var workspaceReplacements []replacement
	var workspaceGo string
	defaultModuleMode := "readonly"
	declarations := map[string]string{}
	var auxiliaryPaths []string
	if workspacePath != "" && workspacePath != "off" {
		workspacePath, err = project.CanonicalPath(workspacePath)
		if err != nil {
			return Context{}, failure(contract.CodeWorkspaceLoadFailed, err)
		}
		resolved.WorkspaceFile = workspacePath
		resolved.ConfigurationFiles = append(resolved.ConfigurationFiles, workspacePath)
		var workspace workFile
		if err := r.declaration(ctx, profile, root, []string{"work", "edit", "-json", workspacePath}, &workspace, declarations); err != nil {
			return Context{}, err
		}
		if err := compatibleGo(workspace.Go, profile.GoVersion); err != nil {
			return Context{}, err
		}
		workspaceGo = workspace.Go
		vendor := filepath.Join(filepath.Dir(workspacePath), "vendor")
		auxiliaryPaths = append(auxiliaryPaths, workspacePath+".sum", vendor)
		if info, statErr := os.Stat(vendor); statErr == nil && info.IsDir() {
			canonical, canonicalErr := project.CanonicalPath(vendor)
			if canonicalErr != nil {
				return Context{}, failure(contract.CodeWorkspaceLoadFailed, canonicalErr)
			}
			resolved.SourceRoots = append(resolved.SourceRoots, canonical)
			if version.Compare("go"+workspace.Go, "go1.22") >= 0 {
				defaultModuleMode = "vendor"
			}
		}
		for _, use := range workspace.Use {
			path := use.DiskPath
			if !filepath.IsAbs(path) {
				path = filepath.Join(filepath.Dir(workspacePath), path)
			}
			canonical, err := project.CanonicalPath(path)
			if err != nil {
				return Context{}, failure(contract.CodeWorkspaceLoadFailed, err)
			}
			modulePaths = append(modulePaths, canonical)
		}
		workspaceReplacements = workspace.Replace
		if len(modulePaths) == 0 {
			return Context{}, failure(contract.CodeUnavailableRoot, nil)
		}
	} else {
		goMod := effective["GOMOD"]
		if goMod == "" || goMod == os.DevNull {
			return Context{}, failure(contract.CodeUnavailableRoot, nil)
		}
		if selected.GitDirectory != "" && !Contains(selected.Root, goMod) {
			return Context{}, failure(contract.CodeUnavailableRoot, errors.New("module discovery crossed a physical checkout boundary"))
		}
		modulePaths = []string{filepath.Dir(goMod)}
	}
	if len(modulePaths) > 1024 {
		return Context{}, failure(contract.CodeResourceExhausted, nil)
	}
	if len(uniquePaths(modulePaths)) != len(modulePaths) {
		return Context{}, failure(contract.CodeWorkspaceLoadFailed, errors.New("workspace repeats a module directory"))
	}
	seenModules := map[string]string{}
	localReplacements := map[string]string{}
	workspaceOverrides := map[string]replacement{}
	for _, replacement := range workspaceReplacements {
		workspaceOverrides[replacement.Old.Path+"\x00"+replacement.Old.Version] = replacement
	}
	for _, moduleRoot := range uniquePaths(modulePaths) {
		goMod := filepath.Join(moduleRoot, "go.mod")
		var module moduleFile
		if err := r.declaration(ctx, profile, root, []string{"mod", "edit", "-json", goMod}, &module, declarations); err != nil {
			return Context{}, err
		}
		if module.Module == nil || module.Module.Path == "" || seenModules[module.Module.Path] != "" {
			return Context{}, failure(contract.CodeWorkspaceLoadFailed, errors.New("workspace contains missing or duplicate module paths"))
		}
		if err := compatibleGo(module.Go, profile.GoVersion); err != nil {
			return Context{}, err
		}
		if workspaceGo != "" && module.Go != "" && version.Compare("go"+module.Go, "go"+workspaceGo) > 0 {
			return Context{}, failure(contract.CodeWorkspaceLoadFailed, errors.New("workspace Go version is older than a selected module"))
		}
		if resolved.WorkspaceFile == "" && version.Compare("go"+module.Go, "go1.14") >= 0 {
			if info, statErr := os.Stat(filepath.Join(moduleRoot, "vendor")); statErr == nil && info.IsDir() {
				defaultModuleMode = "vendor"
			}
		}
		seenModules[module.Module.Path] = moduleRoot
		external := !Contains(selected.Root, moduleRoot)
		resolved.Modules = append(resolved.Modules, Module{Path: module.Module.Path, Directory: moduleRoot, GoMod: goMod, External: external})
		resolved.SourceRoots = append(resolved.SourceRoots, moduleRoot)
		resolved.ConfigurationFiles = append(resolved.ConfigurationFiles, goMod)
		for _, replacement := range module.Replace {
			key := replacement.Old.Path + "\x00" + replacement.Old.Version
			_, overridden := workspaceOverrides[key]
			_, allVersions := workspaceOverrides[replacement.Old.Path+"\x00"]
			if overridden || allVersions || replacement.New.Version != "" {
				continue
			}
			path, err := replacementDirectory(moduleRoot, replacement.New.Path)
			if err != nil {
				return Context{}, err
			}
			if prior := localReplacements[key]; prior != "" && prior != path {
				return Context{}, failure(contract.CodeWorkspaceLoadFailed, errors.New("conflicting workspace module replacements"))
			}
			localReplacements[key] = path
		}
	}
	for _, replacement := range workspaceReplacements {
		if replacement.New.Version != "" {
			continue
		}
		path, err := replacementDirectory(filepath.Dir(workspacePath), replacement.New.Path)
		if err != nil {
			return Context{}, err
		}
		localReplacements[replacement.Old.Path+"\x00"+replacement.Old.Version] = path
	}
	for _, path := range localReplacements {
		goMod := filepath.Join(path, "go.mod")
		var module moduleFile
		if err := r.declaration(ctx, profile, root, []string{"mod", "edit", "-json", goMod}, &module, declarations); err != nil {
			return Context{}, err
		}
		if module.Module == nil || module.Module.Path == "" {
			return Context{}, failure(contract.CodeWorkspaceLoadFailed, nil)
		}
		if err := compatibleGo(module.Go, profile.GoVersion); err != nil {
			return Context{}, err
		}
		resolved.SourceRoots = append(resolved.SourceRoots, path)
		resolved.ConfigurationFiles = append(resolved.ConfigurationFiles, goMod)
	}
	resolved.SourceRoots = uniquePaths(resolved.SourceRoots)
	for _, path := range resolved.SourceRoots {
		if !Contains(selected.Root, path) {
			resolved.ExternalRoots = append(resolved.ExternalRoots, path)
		}
	}
	for _, permitted := range config.PermittedEditRoots {
		// Only an explicitly selected external source directory can gain edit
		// authority. A broad ancestor or unrelated configured path is rejected.
		found := false
		for _, external := range resolved.ExternalRoots {
			if Contains(external, permitted) {
				resolved.EditRoots = append(resolved.EditRoots, permitted)
				found = true
				break
			}
		}
		if !found && !Contains(selected.Root, permitted) {
			return Context{}, failure(contract.CodePermissionDenied, nil)
		}
	}
	resolved.EditRoots = uniquePaths(resolved.EditRoots)
	filters := append([]string{}, config.DirectoryFilters...)
	if value, exists := profile.Settings["directoryFilters"]; exists {
		var profileFilters []string
		if err := json.Unmarshal(value, &profileFilters); err != nil {
			return Context{}, failure(contract.CodeInvalidConfiguration, err)
		}
		// Profile entries are the more specific configuration and are applied
		// last; mandatory physical checkout boundaries are appended below.
		filters = append(filters, profileFilters...)
	}
	for _, checkout := range checkouts {
		if checkout.ID != selected.ID && Contains(selected.Root, checkout.Root) && checkout.Root != selected.Root {
			for _, source := range resolved.SourceRoots {
				if Contains(checkout.Root, source) {
					return Context{}, failure(contract.CodeInvalidConfiguration, errors.New("workspace source conflicts with an excluded physical checkout"))
				}
			}
			resolved.ExcludedRoots = append(resolved.ExcludedRoots, checkout.Root)
			if Contains(root, checkout.Root) {
				relative, err := filepath.Rel(root, checkout.Root)
				if err == nil {
					filters = append(filters, "-"+filepath.ToSlash(relative))
				}
			}
		}
	}
	if len(filters) > 0 {
		encoded, err := json.Marshal(filters)
		if err != nil {
			return Context{}, failure(contract.CodeInvalidConfiguration, err)
		}
		resolved.Profile.Settings["directoryFilters"] = encoded
	}
	resolved.ConfigurationFiles = uniquePaths(resolved.ConfigurationFiles)
	resolved.ExcludedRoots = uniquePaths(resolved.ExcludedRoots)
	sort.Slice(resolved.Modules, func(i, j int) bool { return resolved.Modules[i].Directory < resolved.Modules[j].Directory })
	moduleMode, err := project.ModuleMode(profile.BuildFlags, environmentMap(profile.Environment)["GOFLAGS"])
	if err != nil {
		return Context{}, err
	}
	if moduleMode == "" {
		moduleMode = defaultModuleMode
	}
	resolved.Profile.ModuleMode = moduleMode
	resolved.Profile.BuildFlags = append(resolved.Profile.BuildFlags, "-mod="+moduleMode)
	var revisions []string
	for _, path := range resolved.ConfigurationFiles {
		digest, err := fileDigest(path)
		if err != nil {
			return Context{}, failure(contract.CodeWorkspaceLoadFailed, err)
		}
		if digest != declarations[path] {
			return Context{}, failure(contract.CodeNotReady, errors.New("go configuration changed during resolution"))
		}
		revisions = append(revisions, path, digest)
	}
	settings, err := json.Marshal(resolved.Profile.Settings)
	if err != nil {
		return Context{}, failure(contract.CodeInvalidConfiguration, err)
	}
	resolved.Revision = hashStrings(append(revisions, strings.Join(resolved.ExcludedRoots, "\x00"), strings.Join(resolved.EditRoots, "\x00"), string(settings))...)
	resolved.Profile.Fingerprint = hashStrings(profile.Fingerprint, string(settings), strings.Join(resolved.Profile.BuildFlags, "\x00"))
	resolved.ID = "c-" + hashStrings(p.ID, selected.ID, root, profileName, resolved.WorkspaceMode, resolved.Profile.Fingerprint, resolved.Revision)[:40]
	resolved.ConfigurationFiles = uniquePaths(append(resolved.ConfigurationFiles, auxiliaryPaths...))
	return resolved, nil
}

func compatibleGo(required, selected string) error {
	if required != "" && (!version.IsValid("go"+required) || version.Compare("go"+required, selected) > 0) {
		return failure(contract.CodeWorkspaceLoadFailed, errors.New("declared Go version requires another toolchain; downloads are disabled"))
	}
	return nil
}

func (r *Resolver) declaration(ctx context.Context, profile ResolvedProfile, root string, arguments []string, result any, declarations map[string]string) error {
	path := arguments[len(arguments)-1]
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > commandLimit {
		return failure(contract.CodeWorkspaceLoadFailed, err)
	}
	before, err := fileDigest(path)
	if err != nil {
		return failure(contract.CodeWorkspaceLoadFailed, err)
	}
	if err := r.goJSON(ctx, profile, root, arguments, result); err != nil {
		return err
	}
	after, err := fileDigest(path)
	if err != nil || after != before {
		return failure(contract.CodeNotReady, err)
	}
	declarations[path] = before
	return nil
}

func replacementDirectory(base, target string) (string, error) {
	if !filepath.IsAbs(target) {
		target = filepath.Join(base, target)
	}
	path, err := project.CanonicalPath(target)
	if err != nil {
		return "", failure(contract.CodeWorkspaceLoadFailed, err)
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", failure(contract.CodeWorkspaceLoadFailed, err)
	}
	return path, nil
}

func (r *Resolver) goJSON(ctx context.Context, profile ResolvedProfile, root string, arguments []string, result any) error {
	data, err := r.command(ctx, profile.GoPath, root, profile.Environment, arguments)
	if err != nil {
		return failure(contract.CodeWorkspaceLoadFailed, err)
	}
	if err := json.Unmarshal(data, result); err != nil {
		return failure(contract.CodeWorkspaceLoadFailed, err)
	}
	return nil
}
