package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/version"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/modfile"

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

type resolutionMode uint8

const (
	resolveFresh resolutionMode = iota
	resolveSession
	resolveIndexed
)

// Resolve selects a checkout and Go build without creating contexts, downloading
// modules/toolchains, changing process globals, or rewriting Go configuration.
func (r *Resolver) Resolve(ctx context.Context, p project.Project, root, profileName, backendIdentity string) (Context, error) {
	return r.resolve(ctx, p, root, profileName, backendIdentity, resolveFresh)
}

// ResolveSession can reuse verified inputs of Git and of the Go command during
// admission and in later checks. Each
// check still resolves the module graph and reads the current declarations.
func (r *Resolver) ResolveSession(ctx context.Context, p project.Project, root, profileName, backendIdentity string) (Context, error) {
	return r.resolve(ctx, p, root, profileName, backendIdentity, resolveSession)
}

// ResolveIndexed can retain evidence for repeated checks of a bound build.
func (r *Resolver) ResolveIndexed(ctx context.Context, p project.Project, root, profileName, backendIdentity string) (Context, error) {
	return r.resolve(ctx, p, root, profileName, backendIdentity, resolveIndexed)
}

func (r *Resolver) resolve(ctx context.Context, p project.Project, root, profileName, backendIdentity string, strategy resolutionMode) (Context, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	config, err := project.ValidateStored(p.Config)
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
	if profileName == "" {
		profileName = config.DefaultProfile
	}
	configured, ok := config.Profiles[profileName]
	use := freshInputs
	switch strategy {
	case resolveIndexed:
		use = indexedInputs
	case resolveSession:
		use = sessionInputs
	}
	var checkouts []Checkout
	reuseGit := strategy != resolveFresh && p.Discovery == "git"
	if reuseGit {
		checkouts, _ = r.cachedGitCheckouts(ctx, p, root)
	}
	discovered := checkouts == nil
	if checkouts == nil {
		checkouts, err = r.discover(ctx, p, checkoutScope{target: root, includeNested: true})
		if err != nil {
			return Context{}, err
		}
	}
	selected := deepestCheckout(checkouts, root)
	if selected == nil || !selected.Available {
		return Context{}, failure(contract.CodeUnavailableRoot, nil)
	}
	if reuseGit && discovered && selected.GitDirectory != "" {
		r.captureGitEvidence(ctx, p, root, checkouts)
	}
	if !ok {
		return Context{}, failure(contract.CodeInvalidConfiguration, nil)
	}
	named := configured.GOWORK
	configured, unused := r.workspaceFor(ctx, configured, root)
	build, err := r.resolveProfile(ctx, root, profileName, backendIdentity, configured, use)
	if err != nil {
		return Context{}, err
	}
	profile, effective, sdk := build.profile, build.effective, build.sdk
	profile.Configured["gowork"] = named
	resolved := Context{UnusedWorkspaceFile: unused, ProjectID: p.ID, ProjectRevision: p.Revision, Checkout: *selected, Root: root, Profile: profile,
		registrationDigest: configDigest(p.Config), registrationRoot: p.ResolvedRoot}
	resolved.session = strategy == resolveSession
	if use == sessionInputs {
		// Native sessions have no index manager to observe declarations.
		// Never give them the indexed binding's revalidation shortcut.
		sdk = nil
	}
	if sdk != nil {
		resolved.directGo = sdk.version
	}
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
	var moduleLoaderPaths map[string]string
	var workspaceReplacements []replacement
	var workspaceGo string
	var vendorRoot string
	var vendorGo string
	var workspaceDirectory string
	declarations := map[string]declarationProof{}
	var auxiliaryPaths []string
	if workspacePath != "" && workspacePath != "off" {
		// Relative uses, the checksum file and vendor are based on the path
		// passed to Go, even when the go.work entry itself is a symlink.
		loaderPath := workspacePath
		workspaceDirectory = filepath.Dir(loaderPath)
		auxiliaryPaths = append(auxiliaryPaths, workspacePath+".sum")
		workspacePath, err = project.CanonicalPath(workspacePath)
		if err != nil {
			return Context{}, failure(contract.CodeWorkspaceLoadFailed, err)
		}
		if loaderPath != workspacePath {
			auxiliaryPaths = append(auxiliaryPaths, loaderPath)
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
		workspaceGo, vendorGo = workspace.Go, workspace.Go
		vendorRoot = filepath.Join(workspaceDirectory, "vendor")
		auxiliaryPaths = append(auxiliaryPaths, vendorRoot)
		for _, use := range workspace.Use {
			path := use.DiskPath
			if !filepath.IsAbs(path) {
				path = filepath.Join(workspaceDirectory, path)
			}
			canonical, err := project.CanonicalPath(path)
			if err != nil {
				return Context{}, failure(contract.CodeWorkspaceLoadFailed, err)
			}
			modulePaths = append(modulePaths, canonical)
			if path != canonical {
				if moduleLoaderPaths == nil {
					moduleLoaderPaths = make(map[string]string)
				}
				moduleLoaderPaths[canonical] = path
				auxiliaryPaths = append(auxiliaryPaths, filepath.Join(path, "go.mod"))
			}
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
	var replacementModules []string
	// replacementPaths are the directories that go.work and go.mod name for
	// local replacements, selected or not.
	var replacementPaths []string
	for _, replacement := range workspaceReplacements {
		if replacement.New.Version == "" {
			replacementModules = append(replacementModules, replacement.Old.Path)
			path := filepath.FromSlash(replacement.New.Path)
			if !filepath.IsAbs(path) {
				path = filepath.Join(workspaceDirectory, path)
			}
			replacementPaths = append(replacementPaths, filepath.Clean(path))
		}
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
		if resolved.WorkspaceFile == "" {
			vendorRoot = filepath.Join(moduleRoot, "vendor")
			vendorGo = module.Go
			auxiliaryPaths = append(auxiliaryPaths, vendorRoot)
		}
		seenModules[module.Module.Path] = moduleRoot
		external := !Contains(selected.Root, moduleRoot)
		resolved.Modules = append(resolved.Modules, Module{Path: module.Module.Path, Directory: moduleRoot, GoMod: goMod,
			External: external, LoaderDirectory: moduleLoaderPaths[moduleRoot]})
		resolved.SourceRoots = append(resolved.SourceRoots, moduleRoot)
		resolved.ConfigurationFiles = append(resolved.ConfigurationFiles, goMod)
		auxiliaryPaths = append(auxiliaryPaths, filepath.Join(moduleRoot, "go.sum"))
		for _, replacement := range module.Replace {
			if replacement.New.Version == "" {
				replacementModules = append(replacementModules, replacement.Old.Path)
				path := filepath.FromSlash(replacement.New.Path)
				if !filepath.IsAbs(path) {
					path = filepath.Join(moduleRoot, path)
				}
				replacementPaths = append(replacementPaths, filepath.Clean(path))
			}
		}
	}
	moduleMode, err := project.ModuleMode(profile.BuildFlags, environmentMap(profile.Environment)["GOFLAGS"])
	if err != nil {
		return Context{}, err
	}
	automaticVendor := moduleMode == ""
	if automaticVendor {
		moduleMode, err = automaticModuleMode(ctx, vendorRoot, vendorGo, resolved.WorkspaceFile != "")
		if err != nil {
			return Context{}, err
		}
	}
	resolved.Profile.ModuleMode = moduleMode
	resolved.Profile.BuildFlags = append(resolved.Profile.BuildFlags, "-mod="+moduleMode)
	var localReplacements []string
	if moduleMode == "vendor" {
		resolved.VendorRoot = vendorRoot
		// Go uses the vendor tree even when local replacement directories no
		// longer exist. A dependency-free module needs no vendor directory;
		// retain its watch path so later creation is still observed.
		if _, statErr := os.Stat(vendorRoot); !errors.Is(statErr, os.ErrNotExist) {
			if statErr != nil {
				return Context{}, failure(contract.CodeWorkspaceLoadFailed, statErr)
			}
			vendor, err := replacementDirectory("", vendorRoot)
			if err != nil {
				return Context{}, err
			}
			resolved.VendorRoot = vendor
			resolved.SourceRoots = append(resolved.SourceRoots, vendor)
		}
	} else if len(replacementModules) > 0 {
		localReplacements, err = r.selectedLocalReplacements(ctx, resolved.Profile, root, replacementModules)
		if err != nil {
			return Context{}, err
		}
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
		auxiliaryPaths = append(auxiliaryPaths, filepath.Join(path, "go.sum"))
	}
	if len(replacementModules) > 0 && moduleMode != "vendor" {
		// The first query discovers declarations whose paths were not known in
		// advance. Once their digests are pinned, repeat selection inside the
		// before/final-digest interval to reject a graph changed by that gap.
		again, err := r.selectedLocalReplacements(ctx, resolved.Profile, root, replacementModules)
		if err != nil {
			return Context{}, failure(contract.CodeNotReady, err)
		}
		if !slices.Equal(localReplacements, again) {
			return Context{}, failure(contract.CodeNotReady, errors.New("selected replacement graph changed during resolution"))
		}
	}
	resolved.SourceRoots = uniquePaths(resolved.SourceRoots)
	for _, path := range resolved.SourceRoots {
		if !Contains(selected.Root, path) {
			resolved.ExternalRoots = append(resolved.ExternalRoots, path)
		}
	}
	if use == indexedInputs && resolved.WorkspaceFile != "" {
		resolved.indexedWorkspace = true
		if p.Discovery == "git" && (len(resolved.ExternalRoots) != 0 || !Contains(selected.Root, resolved.WorkspaceFile)) {
			roster, err := r.Discover(ctx, p)
			if err != nil {
				return Context{}, err
			}
			workspaceOwner := deepestCheckout(roster, resolved.WorkspaceFile)
			resolved.workspaceUsesSibling = workspaceOwner != nil && workspaceOwner.Root != selected.Root || slices.ContainsFunc(roster, func(other Checkout) bool {
				if other.Bare || other.Root == selected.Root {
					return false
				}
				return slices.ContainsFunc(resolved.ExternalRoots, func(path string) bool {
					return Contains(other.Root, path)
				})
			})
		}
	}
	resolved.EditRoots = []string{ownRepository(selected.Root, root, resolved.Modules)}
	for _, permitted := range config.PermittedEditRoots {
		canonical, err := project.CanonicalPath(permitted)
		if err != nil || canonical != permitted {
			return Context{}, failure(contract.CodePermissionDenied, errors.New("approved edit root was substituted; a revision-checked update is required"))
		}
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
		if !found {
			// It can be a repository of its own inside the checkout.
			resolved.EditRoots = append(resolved.EditRoots, permitted)
		}
	}
	resolved.EditRoots = uniquePaths(resolved.EditRoots)
	filters := append([]string{}, config.DirectoryFilters...)
	value, profileFilters := profile.Settings["directoryFilters"]
	if profileFilters {
		var configured []string
		if err := json.Unmarshal(value, &configured); err != nil {
			return Context{}, failure(contract.CodeInvalidConfiguration, err)
		}
		// Profile entries are the more specific configuration and are applied
		// last; mandatory physical checkout boundaries are appended below.
		filters = append(filters, configured...)
	}
	if len(config.DirectoryFilters) == 0 && !profileFilters {
		// gopls applies its default only while no list is set. Resolution
		// writes the default explicitly, so the checkout boundaries below
		// cannot replace it and the inventory filters what gopls filters.
		filters = append(filters, DefaultDirectoryFilters()...)
	}
	directory := belowProject(p, root)
	if directory != "." {
		filters = filtersBelow(filters, directory)
	}
	for _, checkout := range checkouts {
		if resolved.encloses(checkout) && slices.ContainsFunc(resolved.SourceRoots, func(source string) bool { return Contains(checkout.Root, source) }) {
			return Context{}, failure(contract.CodeInvalidConfiguration, errors.New("workspace source conflicts with an excluded physical checkout"))
		}
	}
	resolved.ExcludedRoots = resolved.exclusions(checkouts, filters)
	for _, excluded := range resolved.ExcludedRoots {
		if !Contains(root, excluded) {
			continue
		}
		if relative, err := filepath.Rel(root, excluded); err == nil {
			filters = append(filters, "-"+filepath.ToSlash(relative))
		}
	}
	if len(filters) > 0 || directory != "." {
		encoded, err := json.Marshal(filters)
		if err != nil {
			return Context{}, failure(contract.CodeInvalidConfiguration, err)
		}
		resolved.Profile.Settings["directoryFilters"] = encoded
	}
	resolved.ConfigurationFiles = uniquePaths(resolved.ConfigurationFiles)
	sort.Slice(resolved.Modules, func(i, j int) bool { return resolved.Modules[i].Directory < resolved.Modules[j].Directory })
	var revisions []string
	for _, path := range resolved.ConfigurationFiles {
		proof := declarations[path]
		if ok, err := proof.matches(ctx, r.ReadFile); err != nil {
			return Context{}, failure(contract.CodeWorkspaceLoadFailed, err)
		} else if !ok {
			return Context{}, failure(contract.CodeNotReady, errors.New("go configuration changed during resolution"))
		}
		revisions = append(revisions, path, proof.stamp)
	}
	if resolved.VendorRoot != "" {
		// A retargeted vendor alias changes the scope pinned by an attachment.
		revisions = append(revisions, "vendor", resolved.VendorRoot)
	}
	settings, err := json.Marshal(resolved.Profile.Settings)
	if err != nil {
		return Context{}, failure(contract.CodeInvalidConfiguration, err)
	}
	resolved.Revision = hashStrings(append(revisions, strings.Join(resolved.ExcludedRoots, "\x00"), strings.Join(resolved.EditRoots, "\x00"), string(settings))...)
	resolved.Profile.Fingerprint = hashStrings(profile.Fingerprint, string(settings), strings.Join(resolved.Profile.BuildFlags, "\x00"))
	resolved.ID = "c-" + hashStrings(p.ID, selected.ID, root, profileName, resolved.WorkspaceMode, resolved.Profile.Fingerprint, resolved.Revision)[:40]
	flags := effective["GOFLAGS"]
	// The manager observes the go.mod of every selected module, replacements
	// included, and the same declarations select the same replacements. A
	// linked replacement could be retargeted without changing any of them.
	readOnlyModule := (flags == "" || flags == "-mod=readonly") &&
		resolved.WorkspaceMode == "off" && resolved.WorkspaceFile == "" && moduleMode == "readonly" &&
		len(resolved.Modules) == 1 && effective["GOMOD"] == filepath.Join(root, "go.mod") &&
		len(resolved.ExternalRoots) == 0 && !linkedReplacement(replacementPaths, localReplacements)
	// With explicit vendor selection and all inputs inside this checkout, the
	// manager already observes every module declaration, go.work and vendor.
	vendoredWorkspace := (flags == "" || flags == "-mod=vendor") && !automaticVendor && moduleMode == "vendor" &&
		resolved.WorkspaceMode == "explicit" && configured.GOWORK == resolved.WorkspaceFile &&
		resolved.WorkspaceFile == filepath.Join(root, "go.work") && resolved.VendorRoot == filepath.Join(root, "vendor") &&
		slices.Contains(resolved.SourceRoots, resolved.VendorRoot) && len(moduleLoaderPaths) == 0 && len(resolved.ExternalRoots) == 0
	// Without vendor, Go selects modules from go.work, the go.mod of every
	// used module and selected local replacement, and the module cache. When
	// this root's own go.work and every one of those directories lie inside
	// the checkout and are reached without a link, the manager observes each
	// declaration and a changed one stales the binding; the checksum files
	// are observed configuration. Only an explicit read-only module mode
	// qualifies, because an automatic one would follow a new vendor tree.
	readOnlyWorkspace := (flags == "" || flags == "-mod=readonly") && !automaticVendor && moduleMode == "readonly" &&
		resolved.WorkspaceMode != "off" && (mode == "" || mode == resolved.WorkspaceFile) &&
		resolved.WorkspaceFile == filepath.Join(root, "go.work") && effective["GOWORK"] == resolved.WorkspaceFile &&
		len(moduleLoaderPaths) == 0 && len(resolved.ExternalRoots) == 0 && !linkedReplacement(replacementPaths, localReplacements)
	// Registration directory filters become resolved settings, but the
	// registration digest already binds their values to the warm context.
	// A read-only module or workspace may also take its filters from the
	// profile, which the same digest binds. Other settings can change what
	// gopls asks the Go command, so they still need complete resolution.
	settingsBound := len(configured.Settings) == 0 || (readOnlyModule || readOnlyWorkspace) && onlyDirectoryFilters(configured.Settings)
	if sdk != nil && (readOnlyModule || vendoredWorkspace || readOnlyWorkspace) &&
		len(config.PermittedEditRoots) == 0 && settingsBound {
		resolved.evidence = &resolutionEvidence{owner: r, sdk: *sdk, backend: backendIdentity,
			projectRoot: p.ResolvedRoot, config: configDigest(config)}
		resolved.evidence.git = r.captureGitEvidence(ctx, p, root, checkouts)
	}
	resolved.ConfigurationFiles = uniquePaths(append(resolved.ConfigurationFiles, auxiliaryPaths...))
	return resolved, nil
}

// ownRepository returns the innermost Git repository around the root of a
// context that has all its main modules, or the checkout. A registration of the
// checkout also serves the repositories inside it, but a session in one of them
// must not edit the others.
func ownRepository(checkout, root string, modules []Module) string {
	for dir := root; dir != checkout && Contains(checkout, dir); dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
			continue
		}
		if !slices.ContainsFunc(modules, func(module Module) bool { return !Contains(dir, module.Directory) }) {
			return dir
		}
	}
	return checkout
}

// encloses reports whether another checkout is below the selected one.
func (c Context) encloses(checkout Checkout) bool {
	return checkout.ID != c.Checkout.ID && checkout.Root != c.Checkout.Root && Contains(c.Checkout.Root, checkout.Root)
}

// exclusions returns the nested checkouts that need an exclusion in this
// context, in a fixed order. Exclusions are part of the context's identity.
//
// A checkout needs none in a directory whose name begins with a dot, because
// the Go command, gopls and the inventory skip such a directory unless an
// inclusion filter names it. Without this rule, each worktree that a coding
// agent adds or removes would load the project again.
func (c Context) exclusions(checkouts []Checkout, filters []string) []string {
	included := slices.ContainsFunc(filters, func(filter string) bool { return strings.HasPrefix(filter, "+") })
	var roots []string
	for _, checkout := range checkouts {
		if c.encloses(checkout) && (included || !c.hides(checkout.Root)) {
			roots = append(roots, checkout.Root)
		}
	}
	return uniquePaths(roots)
}

// hides reports whether a nested path is in a hidden directory, seen from the
// checkout and from every source root around the path.
func (c Context) hides(nested string) bool {
	hidden := func(root string) bool {
		relative, err := filepath.Rel(root, nested)
		return err == nil && slices.ContainsFunc(strings.Split(filepath.ToSlash(relative), "/"), func(name string) bool {
			return strings.HasPrefix(name, ".")
		})
	}
	return hidden(c.Checkout.Root) && !slices.ContainsFunc(c.SourceRoots, func(root string) bool {
		return Contains(root, nested) && !hidden(root)
	})
}

func compatibleGo(required, selected string) error {
	if required == "" {
		return nil
	}
	if !version.IsValid("go"+required) || !version.IsValid(selected) {
		return failure(contract.CodeWorkspaceLoadFailed, errors.New("declared or selected Go version is invalid"))
	}
	if version.Compare("go"+required, selected) > 0 {
		return failure(contract.CodeToolchainUnavailable, errors.New("declared Go version requires another toolchain; downloads are disabled"))
	}
	return nil
}

type declarationProof struct {
	path    string
	stamp   string
	content []byte
}

func (r *Resolver) declaration(ctx context.Context, profile ResolvedProfile, root string, arguments []string, result any, declarations map[string]declarationProof) error {
	path := arguments[len(arguments)-1]
	before, err := os.Stat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() > commandLimit {
		return failure(contract.CodeWorkspaceLoadFailed, err)
	}
	// #nosec G304 -- path is a canonical, selected Go declaration owned by the resolved workspace.
	data, err := r.ReadFile(path)
	if err != nil || len(data) > commandLimit {
		return failure(contract.CodeWorkspaceLoadFailed, err)
	}
	if err := parseDeclaration(path, data, result); err != nil {
		return err
	}
	after, err := os.Stat(path)
	if err != nil || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return failure(contract.CodeNotReady, err)
	}
	proof := declarationProof{path: path, stamp: declarationStampFromInfo(before)}
	if before.ModTime().After(time.Now().Add(-2 * time.Second)) {
		proof.content = slices.Clone(data)
	}
	if prior, seen := declarations[path]; seen && !prior.equal(proof) {
		return failure(contract.CodeNotReady, errors.New("go configuration changed during resolution"))
	}
	declarations[path] = proof
	return nil
}

func (p declarationProof) equal(other declarationProof) bool {
	return p.path == other.path && p.stamp == other.stamp && bytes.Equal(p.content, other.content)
}

func (p declarationProof) matches(ctx context.Context, readFile func(string) ([]byte, error)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	before, err := os.Stat(p.path)
	if err != nil {
		return false, err
	}
	if !before.Mode().IsRegular() || before.Size() > commandLimit || declarationStampFromInfo(before) != p.stamp {
		return false, nil
	}
	if p.content == nil {
		return true, nil
	}
	data, err := readFile(p.path)
	if err != nil {
		return false, err
	}
	after, err := os.Stat(p.path)
	if err != nil {
		return false, err
	}
	return declarationStampFromInfo(after) == p.stamp && bytes.Equal(data, p.content), nil
}

func parseDeclaration(path string, data []byte, result any) error {
	switch target := result.(type) {
	case *moduleFile:
		parsed, err := modfile.Parse(path, data, nil)
		if err != nil {
			return failure(contract.CodeWorkspaceLoadFailed, err)
		}
		*target = moduleFile{}
		if parsed.Module != nil {
			target.Module = &moduleVersion{Path: parsed.Module.Mod.Path, Version: parsed.Module.Mod.Version}
		}
		if parsed.Go != nil {
			target.Go = parsed.Go.Version
		}
		for _, replacement := range parsed.Replace {
			target.Replace = append(target.Replace, replacementFromModfile(replacement))
		}
		return nil
	case *workFile:
		parsed, err := modfile.ParseWork(path, data, nil)
		if err != nil {
			return failure(contract.CodeWorkspaceLoadFailed, err)
		}
		*target = workFile{}
		if parsed.Go != nil {
			target.Go = parsed.Go.Version
		}
		for _, use := range parsed.Use {
			target.Use = append(target.Use, struct{ DiskPath string }{DiskPath: use.Path})
		}
		for _, replacement := range parsed.Replace {
			target.Replace = append(target.Replace, replacementFromModfile(replacement))
		}
		return nil
	default:
		return failure(contract.CodeWorkspaceLoadFailed, errors.New("unsupported Go declaration target"))
	}
}

func replacementFromModfile(value *modfile.Replace) replacement {
	return replacement{Old: moduleVersion{Path: value.Old.Path, Version: value.Old.Version},
		New: moduleVersion{Path: value.New.Path, Version: value.New.Version}}
}

func declarationStampFromInfo(info os.FileInfo) string {
	return strconv.FormatInt(info.Size(), 10) + ":" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
}

// onlyDirectoryFilters reports whether profile settings hold directory
// filters and nothing else.
func onlyDirectoryFilters(settings map[string]json.RawMessage) bool {
	_, ok := settings["directoryFilters"]
	return ok && len(settings) == 1
}

// linkedReplacement reports whether a declared path leads to a selected
// replacement directory through a link or another spelling.
func linkedReplacement(declared, selected []string) bool {
	return slices.ContainsFunc(declared, func(path string) bool {
		canonical, err := project.CanonicalPath(path)
		return err == nil && canonical != path && slices.Contains(selected, canonical)
	})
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
