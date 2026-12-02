package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

type profileResolution struct {
	profile   ResolvedProfile
	effective map[string]string
	sdk       *sdkEvidence
}

func (r *Resolver) resolveProfile(ctx context.Context, root, name, backendIdentity string, configured project.Profile, retainEvidence bool) (profileResolution, error) {
	if err := project.ValidateProfile(configured); err != nil {
		return profileResolution{}, err
	}
	environment := r.baseEnvironment()
	maps.Copy(environment, configured.Env)
	// Both resolution and analysis have an explicit offline policy in M1.
	environment["GOTOOLCHAIN"], environment["GOENV"] = "local", "off"
	environment["GOPROXY"], environment["GOSUMDB"] = "off", "off"
	environment["GONOPROXY"], environment["GOVCS"] = "none", "*:off"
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
	goName := configured.Go
	if goName == "" {
		goName = r.goPath
	}
	if goName == "" {
		goName = "go"
	}
	selected, err := executablePath(goName, environment)
	if err != nil {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, err)
	}
	var sdk *sdkEvidence
	if retainEvidence && configured.GOWORK == "off" && configured.GOOS == "linux" && configured.GOARCH == "amd64" && configured.CGO == "0" {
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
	goPath, err := executablePath(filepath.Join(first["GOROOT"], "bin", "go"), environment)
	if err != nil {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, err)
	}
	environment["GOROOT"] = first["GOROOT"]
	environment["PATH"] = filepath.Dir(goPath) + string(filepath.ListSeparator) + environment["PATH"]
	data, err = r.command(ctx, goPath, root, environmentList(environment), []string{"env", "-json", "GOROOT", "GOVERSION", "GOOS", "GOARCH", "CGO_ENABLED", "GOWORK", "GOMOD", "GOPATH", "GOMODCACHE", "GOCACHE", "GOFLAGS", "GOTOOLCHAIN"})
	if err != nil {
		return profileResolution{}, failure(contract.CodeWorkspaceLoadFailed, err)
	}
	var effective map[string]string
	if err := json.Unmarshal(data, &effective); err != nil || effective["GOVERSION"] != first["GOVERSION"] || effective["GOROOT"] != first["GOROOT"] || effective["GOOS"] == "" || effective["GOARCH"] == "" {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, err)
	}
	for _, key := range []string{"GOOS", "GOARCH", "CGO_ENABLED", "GOPATH", "GOMODCACHE", "GOCACHE", "GOFLAGS"} {
		environment[key] = effective[key]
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
	digest, err := fileDigest(ctx, goPath, sdkExecutableLimit)
	if err != nil {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, err)
	}
	if sdk != nil && (sdk.program != goPath || sdk.root != first["GOROOT"] || sdk.version != first["GOVERSION"] ||
		sdk.executable != digest || !sdk.sameDefaults(ctx)) {
		sdk = nil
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
	for _, key := range []string{"GOOS", "GOARCH", "CGO_ENABLED", "GOWORK", "GOFLAGS"} {
		delete(launch, key)
	}
	launch["GOWORK"] = "off"
	encoded, err := json.Marshal(struct {
		Go, Backend string
		Environment []string
		Flags       []string
		Settings    map[string]json.RawMessage
	}{digest, backendIdentity, environmentList(environment), flags, settings})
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
		GOOS: effective["GOOS"], GOARCH: effective["GOARCH"], CGO: effective["CGO_ENABLED"], GOWORK: effective["GOWORK"], Downloads: "disabled",
		Environment: environmentList(environment), LaunchEnvironment: environmentList(launch), EnvironmentKeys: keys, Settings: settings, BuildFlags: flags,
		Configured: map[string]string{"go": configured.Go, "goos": configured.GOOS, "goarch": configured.GOARCH, "cgo": configured.CGO, "gowork": configured.GOWORK},
	}
	if profile.GOWORK == "" && environment["GOWORK"] == "off" {
		profile.GOWORK = "off"
	}
	if backendIdentity == "" {
		return profileResolution{}, failure(contract.CodeInvalidConfiguration, errors.New("backend identity is required for profile compatibility"))
	}
	return profileResolution{profile: profile, effective: effective, sdk: sdk}, nil
}
