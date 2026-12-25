package workspace

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gosdk"
	"github.com/go-extras/goplsd/internal/project"
)

const profileEvidenceLimit = 128

type profileResolution struct {
	profile   ResolvedProfile
	effective map[string]string
	sdk       *sdkEvidence
	compiler  compilerEvidence
}

// goInputs says how far a resolution can use earlier answers of the Go command.
type goInputs int

const (
	freshInputs   goInputs = iota // none
	sessionInputs                 // The caller checks the declarations itself.
	indexedInputs                 // The SDK also becomes evidence of the binding.
)

// compilerEvidence is the search for a C compiler that decides about cgo. The
// zero value stands for a profile in which nothing is searched.
type compilerEvidence struct {
	name, path string
	found      bool
}

// searchCompiler searches as the Go command does in a directory. Go also looks
// into the relative directories of PATH, and on Windows first of all into the
// current one. It does not use a compiler from there, and then has none.
func searchCompiler(name, path, root string) compilerEvidence {
	directories := filepath.SplitList(path)
	if runtime.GOOS == "windows" {
		directories = slices.Insert(directories, 0, ".")
	}
	evidence := compilerEvidence{name: name, path: path}
	for _, directory := range directories {
		usable := filepath.IsAbs(directory)
		if !usable {
			directory = filepath.Join(root, directory)
		}
		// With a directory in the name, LookPath does not search in PATH.
		if _, err := exec.LookPath(filepath.Join(directory, name)); err == nil {
			evidence.found = usable
			break
		}
	}
	return evidence
}

// same reports whether the Go command would decide in the same way in root.
func (e compilerEvidence) same(root string) bool {
	return e == compilerEvidence{} || e == searchCompiler(e.name, e.path, root)
}

func (r *Resolver) resolveProfile(ctx context.Context, root, name, backendIdentity string, configured project.Profile, use goInputs) (profileResolution, error) {
	if err := project.ValidateProfile(configured); err != nil {
		return profileResolution{}, err
	}
	environment := r.baseEnvironment()
	maps.Copy(environment, configured.Env)
	if err := project.ValidatePkgConfig(environment["PKG_CONFIG"]); err != nil {
		return profileResolution{}, err
	}
	goName := configured.Go
	if goName == "" {
		goName = r.goPath
	}
	if goName == "" {
		goName = "go"
	}
	selected, err := goExecutablePath(goName, environment)
	if err != nil {
		return profileResolution{}, contract.NewGoSDKError(contract.Identity{}, err)
	}
	// Resolve once per attachment. A version manager can switch a directory
	// link between the profile cache lookup and the first Go command.
	capture := func() (profileResolution, error) {
		return r.resolveProfileUncached(ctx, root, name, backendIdentity, configured, use, selected, goName, environment)
	}
	if use == freshInputs || use == indexedInputs && (configured.GOWORK != "off" || !fixesCgo(configured)) ||
		checksCompiler(configured, environment["GOFLAGS"]) {
		return capture()
	}
	searched := cmp.Or(configured.GOWORK, environment["GOWORK"]) == ""
	workspace := ""
	if searched {
		workspace = enclosingWorkspace(root)
	}
	// The key leaves out the root, and a hit takes the root's own go.mod. A
	// root without one selects a module above it, which only Go can find. In
	// the root of a workspace, no module is selected.
	module := ""
	if info, err := os.Lstat(filepath.Join(root, "go.mod")); err == nil && info.Mode().IsRegular() {
		module = filepath.Join(root, "go.mod")
	} else if workspace == "" || filepath.Dir(workspace) != root {
		return capture()
	}
	encoded, err := json.Marshal(struct {
		Name, Backend, Go, Workspace string
		Module                       bool
		Profile                      project.Profile
		Environment                  []string
	}{name, backendIdentity, selected, workspace, module != "", configured, environmentList(environment)})
	if err != nil {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, err)
	}
	key := hashStrings(string(encoded))
	return r.cachedProfileEvidence(ctx, key, root, module, func() (profileResolution, error) {
		result, err := capture()
		if searched && result.effective["GOWORK"] != workspace {
			result.sdk = nil // Go has a rule that the search here does not know.
		}
		return result, err
	})
}

// enclosingWorkspace returns the go.work file that the Go command finds from a
// directory if nothing selects one, or "".
func enclosingWorkspace(dir string) string {
	for {
		name := filepath.Join(dir, "go.work")
		if info, err := os.Stat(name); err == nil && !info.IsDir() {
			return name
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func (r *Resolver) resolveProfileUncached(ctx context.Context, root, name, backendIdentity string, configured project.Profile,
	use goInputs, selected, goName string, environment map[string]string) (profileResolution, error) {
	// Both resolution and analysis have an explicit offline policy in M1.
	environment["GOTOOLCHAIN"], environment["GOENV"] = "local", "off"
	environment["GOPROXY"], environment["GOSUMDB"] = "off", "off"
	environment["GONOPROXY"], environment["GOVCS"] = "none", "*:off"
	if err := validateCacheEnvironment(environment); err != nil {
		return profileResolution{}, err
	}
	if _, err := project.ModuleMode(configured.BuildFlags, environment["GOFLAGS"]); err != nil {
		return profileResolution{}, err
	}
	for key, value := range map[string]string{"GOOS": configured.GOOS, "GOARCH": configured.GOARCH, "CGO_ENABLED": configured.CGO, "GOWORK": configured.GOWORK} {
		if value != "" {
			environment[key] = value
		}
	}
	if value := environment["GOWORK"]; value != "" && value != "off" && !filepath.IsAbs(value) {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, nil)
	}
	// The proof concerns the Go command, which reads sources the same way for
	// every target and workspace.
	var sdk *sdkEvidence
	if !checksCompiler(configured, environment["GOFLAGS"]) {
		sdk = captureSDK(ctx, selected, goName, environment["PATH"])
	}
	probeEnvironment := maps.Clone(environment)
	// Verify the SDK independently of broken project declarations. Analysis
	// below still runs in the selected root with its actual workspace policy.
	probeEnvironment["GO111MODULE"], probeEnvironment["GOWORK"], probeEnvironment["GOFLAGS"] = "off", "off", ""
	data, err := r.command(ctx, selected, filepath.Dir(selected), environmentList(probeEnvironment), []string{"env", "-json", "GOROOT", "GOVERSION"})
	if err != nil {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, err)
	}
	var first map[string]string
	if err := json.Unmarshal(data, &first); err != nil || !filepath.IsAbs(first["GOROOT"]) || !strings.HasPrefix(first["GOVERSION"], "go1.") {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, err)
	}
	first["GOROOT"], err = gosdk.Root(first["GOROOT"])
	if err != nil {
		return profileResolution{}, contract.NewGoSDKError(contract.Identity{}, err)
	}
	goPath, err := goExecutablePath(filepath.Join(first["GOROOT"], "bin", "go"), environment)
	if err != nil {
		return profileResolution{}, contract.NewGoSDKError(contract.Identity{}, err)
	}
	environment["GOROOT"] = first["GOROOT"]
	environment["PATH"] = filepath.Dir(goPath) + string(filepath.ListSeparator) + environment["PATH"]
	data, err = r.command(ctx, goPath, root, environmentList(environment), []string{"env", "-json", "GOROOT", "GOVERSION", "GOOS", "GOARCH", "GOAMD64", "GOARM64", "CGO_ENABLED", "GOWORK", "GOMOD", "GOPATH", "GOMODCACHE", "GOCACHE", "GOFLAGS", "GOTOOLCHAIN", "GOHOSTOS", "GOHOSTARCH", "CC"})
	if err != nil {
		return profileResolution{}, failure(contract.CodeWorkspaceLoadFailed, err)
	}
	var effective map[string]string
	if err := json.Unmarshal(data, &effective); err != nil || effective["GOVERSION"] != first["GOVERSION"] || effective["GOROOT"] != first["GOROOT"] || effective["GOOS"] == "" || effective["GOARCH"] == "" {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, err)
	}
	compiler, known := cgoDecision(root, environment, effective)
	for _, key := range []string{"GOOS", "GOARCH", "CGO_ENABLED", "GOPATH", "GOMODCACHE", "GOCACHE", "GOFLAGS"} {
		environment[key] = effective[key]
	}
	delete(environment, "GOAMD64")
	delete(environment, "GOARM64")
	if feature := project.ArchitectureFeatureKey(effective["GOARCH"]); feature != "" {
		if value := effective[feature]; value != "" {
			if normalized, ok := project.NormalizeArchitectureFeature(effective["GOARCH"], value); ok {
				value = normalized
			}
			environment[feature] = value
		}
	}
	if err := validateCacheEnvironment(environment); err != nil {
		return profileResolution{}, err
	}
	// Preserve an explicit off value; go env reports an empty auto selection
	// distinctly from a discovered workspace file.
	if effective["GOWORK"] != "" {
		environment["GOWORK"] = effective["GOWORK"]
	} else {
		// Freeze the resolved selection for this keeper. Management resolution
		// chooses a new context if an ancestor workspace later appears.
		environment["GOWORK"] = "off"
	}
	var digest string
	if sdk != nil && sdk.program == goPath && sdk.root == first["GOROOT"] && sdk.version == first["GOVERSION"] && sdk.sameInputs(ctx) {
		digest = sdk.executable
	} else {
		sdk = nil
		digest, err = fileDigest(ctx, goPath, sdkExecutableLimit)
		if err != nil {
			return profileResolution{}, failure(contract.CodeInvalidConfiguration, err)
		}
	}
	settings := map[string]json.RawMessage{}
	for key, value := range configured.Settings {
		settings[key] = append(json.RawMessage(nil), value...)
	}
	tags := append([]string{}, configured.Tags...)
	sort.Strings(tags)
	flags := append([]string{}, configured.BuildFlags...)
	if len(tags) > 0 {
		flags = append(flags, "-tags="+strings.Join(tags, ","))
	}
	launch := maps.Clone(environment)
	// Build target and workspace settings are explicitly supplied per LSP view.
	// The process sees a stable host environment independent of first attachment.
	for _, key := range []string{"GOOS", "GOARCH", "GOAMD64", "GOARM64", "CGO_ENABLED", "GOWORK", "GOFLAGS"} {
		delete(launch, key)
	}
	launch["GOWORK"] = "off"
	encoded, err := json.Marshal(struct {
		Go, Backend string
		Environment []string
		Flags       []string
		Settings    map[string]json.RawMessage
		IndexTests  bool
	}{digest, backendIdentity, environmentList(environment), flags, settings, configured.IndexTests})
	if err != nil {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, err)
	}
	keys := make([]string, 0, len(environment))
	for key := range environment {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	profile := ResolvedProfile{
		Name: name, Fingerprint: hashStrings(string(encoded)),
		ShardKey:    hashStrings(backendIdentity, digest, strings.Join(environmentList(launch), "\x00")),
		ShardReason: "same qualified backend, verified Go executable, and process launcher/cache environment; target, workspace, flags, and analysis settings belong to each keeper",
		GoPath:      goPath, GoVersion: effective["GOVERSION"], GoDigest: digest,
		GOOS: effective["GOOS"], GOARCH: effective["GOARCH"], CGO: effective["CGO_ENABLED"], GOWORK: effective["GOWORK"], IndexTests: configured.IndexTests, Downloads: "disabled",
		Environment: environmentList(environment), LaunchEnvironment: environmentList(launch), EnvironmentKeys: keys, Settings: settings, BuildFlags: flags,
		Configured: map[string]string{"go": configured.Go, "goos": configured.GOOS, "goarch": configured.GOARCH, "cgo": configured.CGO, "gowork": configured.GOWORK,
			"indexTests": strconv.FormatBool(configured.IndexTests)},
	}
	if profile.GOWORK == "" && environment["GOWORK"] == "off" {
		profile.GOWORK = "off"
	}
	if backendIdentity == "" {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, errors.New("backend identity is required for profile compatibility"))
	}
	result := profileResolution{profile: profile, effective: effective, sdk: sdk, compiler: compiler}
	if use == freshInputs || use == indexedInputs && !fixesCgo(configured) || !known {
		result.sdk = nil
	}
	return result, nil
}

// cgoDecision returns what the Go command searched to decide about cgo. It
// uses cgo for the platform of the host if CC is set or if it finds its default
// compiler. The second result is false if it decided in another way.
func cgoDecision(root string, environment, effective map[string]string) (compiler compilerEvidence, known bool) {
	if value := environment["CGO_ENABLED"]; value == "0" || value == "1" || environment["CC"] != "" {
		return compilerEvidence{}, true
	}
	if effective["GOOS"] != effective["GOHOSTOS"] || effective["GOARCH"] != effective["GOHOSTARCH"] {
		return compilerEvidence{}, effective["CGO_ENABLED"] == "0"
	}
	compiler = searchCompiler(effective["CC"], environment["PATH"], root)
	return compiler, compiler.found == (effective["CGO_ENABLED"] == "1")
}

func (r *Resolver) cachedProfileEvidence(ctx context.Context, key, root, module string, capture func() (profileResolution, error)) (profileResolution, error) {
	for {
		r.profileEvidenceMu.Lock()
		entry := r.profileEvidence[key]
		if entry == nil {
			r.profileEvidenceMisses.Add(1)
			if len(r.profileEvidence) >= profileEvidenceLimit {
				r.profileEvidenceMu.Unlock()
				return capture()
			}
			if r.profileEvidence == nil {
				r.profileEvidence = make(map[string]*profileEvidenceCacheEntry)
			}
			entry = &profileEvidenceCacheEntry{ready: make(chan struct{})}
			r.profileEvidence[key] = entry
			r.profileEvidenceMu.Unlock()
			result, err := capture()
			r.profileEvidenceMu.Lock()
			entry.result, entry.err = cloneProfileResolution(result), err
			close(entry.ready)
			if err != nil || result.sdk == nil {
				delete(r.profileEvidence, key)
			}
			r.profileEvidenceMu.Unlock()
			return result, err
		}
		ready := entry.ready
		r.profileEvidenceMu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
			return profileResolution{}, ctx.Err()
		}
		if entry.err == nil && entry.result.sdk != nil && hasSDKTools(entry.result.sdk.root) && entry.result.sdk.sameInputs(ctx) && entry.result.compiler.same(root) {
			r.profileEvidenceHits.Add(1)
			result := cloneProfileResolution(entry.result)
			if module != "" {
				result.effective["GOMOD"] = module
			}
			// A cache can disappear with its volume.
			return result, validateCacheEnvironment(environmentMap(result.profile.Environment))
		}
		r.profileEvidenceMu.Lock()
		if r.profileEvidence[key] == entry {
			delete(r.profileEvidence, key)
		}
		r.profileEvidenceMu.Unlock()
	}
}

func cloneProfileResolution(value profileResolution) profileResolution {
	result := value
	result.effective = maps.Clone(value.effective)
	profile := value.profile
	profile.BuildFlags = slices.Clone(profile.BuildFlags)
	profile.Environment = slices.Clone(profile.Environment)
	profile.LaunchEnvironment = slices.Clone(profile.LaunchEnvironment)
	profile.EnvironmentKeys = slices.Clone(profile.EnvironmentKeys)
	profile.Configured = maps.Clone(profile.Configured)
	profile.Settings = maps.Clone(profile.Settings)
	result.profile = profile
	if value.sdk != nil {
		sdk := *value.sdk
		result.sdk = &sdk
	}
	return result
}

// fixesCgo reports whether a profile has an explicit CGO_ENABLED. go env and the
// module graph then do not depend on the C compiler or its inputs, which the
// keeper observes for analysis. Without one, Go enables cgo only when it finds a
// C compiler, so the result can change with the directories in PATH.
func fixesCgo(configured project.Profile) bool {
	return configured.CGO == "0" || configured.CGO == "1"
}

// checksCompiler reports whether resolving a profile reads the C toolchain
// itself. An -asan flag makes go list check the version of $(go env CC), so the
// evidence of the SDK cannot stand for the resolution.
func checksCompiler(configured project.Profile, goflags string) bool {
	for _, flag := range append(strings.Fields(goflags), configured.BuildFlags...) {
		name, _, _ := strings.Cut(strings.TrimLeft(flag, "-"), "=")
		if name == "asan" {
			return true
		}
	}
	return false
}
