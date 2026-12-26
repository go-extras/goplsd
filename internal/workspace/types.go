// Package workspace resolves physical checkouts and their explicit Go builds.
package workspace

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/go-extras/goplsd/internal/project"
)

// DefaultDirectoryFilters returns gopls's directoryFilters default. It applies
// when neither the registration nor the profile sets directoryFilters; a list
// set by either replaces it, as a client setting does in gopls. Resolution
// writes the effective list into the profile settings, so gopls and the
// checkout inventory apply the same filters.
func DefaultDirectoryFilters() []string { return []string{"-**/node_modules"} }

// Runner executes a bounded, read-only tool command with explicit cwd and env.
type Runner func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error)

// Checkout keeps repository grouping separate from one physical incarnation.
type Checkout struct {
	ID                string `json:"id"`
	RepositoryID      string `json:"repositoryId,omitempty"`
	Root              string `json:"root"`
	OriginalRoot      string `json:"originalRoot"`
	GitDirectory      string `json:"gitDirectory,omitempty"`
	Generation        uint64 `json:"generation"`
	HEAD              string `json:"head,omitempty"`
	Branch            string `json:"branch,omitempty"`
	Bare              bool   `json:"bare,omitempty"`
	Detached          bool   `json:"detached,omitempty"`
	Locked            bool   `json:"locked,omitempty"`
	LockReason        string `json:"lockReason,omitempty"`
	Prunable          bool   `json:"prunable,omitempty"`
	PruneReason       string `json:"pruneReason,omitempty"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailableReason,omitempty"`
}

// Module identifies a source module and its selected directory.
type Module struct {
	LoaderDirectory string `json:"-"`
	Path            string `json:"path"`
	Directory       string `json:"directory"`
	GoMod           string `json:"goMod"`
	External        bool   `json:"external"`
}

// ResolvedProfile separates inspectable effective values from private inputs.
type ResolvedProfile struct {
	Name              string                     `json:"name"`
	Fingerprint       string                     `json:"fingerprint"`
	ShardKey          string                     `json:"shardKey"`
	ShardReason       string                     `json:"shardReason"`
	GoPath            string                     `json:"goPath"`
	GoVersion         string                     `json:"goVersion"`
	GOOS              string                     `json:"goos"`
	GOARCH            string                     `json:"goarch"`
	CGO               string                     `json:"cgo"`
	GOWORK            string                     `json:"gowork"`
	IndexTests        bool                       `json:"indexTests,omitempty"`
	Downloads         string                     `json:"downloads"`
	ModuleMode        string                     `json:"moduleMode"`
	BuildFlags        []string                   `json:"buildFlags,omitempty"`
	Settings          map[string]json.RawMessage `json:"settings,omitempty"`
	Environment       []string                   `json:"-"`
	GoDigest          string                     `json:"goDigest"`
	Configured        map[string]string          `json:"configured"`
	EnvironmentKeys   []string                   `json:"environmentKeys"`
	LaunchEnvironment []string                   `json:"-"`
}

// Context describes a build, not a loaded session. Ordinary source edits do
// not alter ID; configuration and physical checkout replacement do.
type Context struct {
	ID              string   `json:"id"`
	ProjectID       string   `json:"projectId"`
	ProjectRevision uint64   `json:"projectRevision"`
	Checkout        Checkout `json:"checkout"`
	Root            string   `json:"root"`
	WorkspaceFile   string   `json:"workspaceFile,omitempty"`
	// UnusedWorkspaceFile is a go.work file that the profile or an ancestor
	// directory selects, but that has no module of the root.
	UnusedWorkspaceFile string          `json:"unusedWorkspaceFile,omitempty"`
	VendorRoot          string          `json:"-"`
	WorkspaceMode       string          `json:"workspaceMode"`
	Modules             []Module        `json:"modules"`
	SourceRoots         []string        `json:"sourceRoots"`
	ExternalRoots       []string        `json:"externalRoots,omitempty"`
	EditRoots           []string        `json:"editRoots"`
	ExcludedRoots       []string        `json:"excludedRoots,omitempty"`
	ConfigurationFiles  []string        `json:"configurationFiles"`
	Revision            string          `json:"revision"`
	Profile             ResolvedProfile `json:"profile"`
	evidence            *resolutionEvidence
	// directGo is the version of the verified Go executable, or empty.
	directGo             string
	registrationDigest   string
	registrationRoot     string
	indexedWorkspace     bool
	session              bool // Resolved by ResolveSession.
	workspaceUsesSibling bool
}

// WorkspaceUsesSiblingCheckout reports when an indexed workspace resolved a
// declaration or source root inside another checkout of its Git repository.
func (c Context) WorkspaceUsesSiblingCheckout() bool { return c.workspaceUsesSibling }

// MatchesRegistration checks authorization for an already published snapshot.
// It does not claim that source files or the current toolchain still match it.
func (c Context) MatchesRegistration(p project.Project) bool {
	return p.Available && p.ID == c.ProjectID && p.Revision == c.ProjectRevision &&
		p.ResolvedRoot == c.registrationRoot && configDigest(p.Config) == c.registrationDigest
}

// HasDirectGoSDK reports whether indexed resolution verified the actual Go
// executable and its SDK defaults. Wrappers use ordinary resolution. The
// answer covers the SDK only: whether a binding keeps evidence for its later
// checks also depends on its workspace.
func (c Context) HasDirectGoSDK() bool {
	return c.directGo != "" && c.directGo == c.Profile.GoVersion
}

// Inspection returns a detached status view with arbitrary build inputs
// redacted. The operational profile remains private to the resolver and keeper.
func (p ResolvedProfile) Inspection() ResolvedProfile {
	p.Environment, p.LaunchEnvironment = nil, nil
	p.EnvironmentKeys = slices.Clone(p.EnvironmentKeys)
	p.Configured = maps.Clone(p.Configured)
	p.BuildFlags = make([]string, len(p.BuildFlags))
	for i := range p.BuildFlags {
		p.BuildFlags[i] = "<redacted>"
	}
	settings := make(map[string]json.RawMessage, len(p.Settings))
	for key := range p.Settings {
		settings[key] = json.RawMessage(`"<redacted>"`)
	}
	p.Settings = settings
	return p
}

// Inspection returns a context suitable for management and doctor output.
func (c Context) Inspection() Context {
	c.evidence = nil
	c.Profile = c.Profile.Inspection()
	c.Modules = slices.Clone(c.Modules)
	c.SourceRoots = slices.Clone(c.SourceRoots)
	c.ExternalRoots = slices.Clone(c.ExternalRoots)
	c.EditRoots = slices.Clone(c.EditRoots)
	c.ExcludedRoots = slices.Clone(c.ExcludedRoots)
	c.ConfigurationFiles = slices.Clone(c.ConfigurationFiles)
	return c
}
