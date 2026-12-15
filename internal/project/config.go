package project

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

// Validate normalizes a detached configuration before any durable mutation.
func Validate(config Config) (Config, error) {
	return validateConfig(config, true)
}

// ValidateStored checks an already approved snapshot without following edit
// grant paths again. Only Add or a revision-checked Update may approve a new
// canonical target. Runtime resolution separately refuses a substituted grant.
func ValidateStored(config Config) (Config, error) {
	return validateConfig(config, false)
}

func validateConfig(config Config, resolveGrants bool) (Config, error) {
	data, err := json.Marshal(config)
	if err != nil || len(data) > registryLimit/2 {
		return Config{}, registryError(contract.CodeInvalidConfiguration, err)
	}
	var copyOfConfig Config
	if err := json.Unmarshal(data, &copyOfConfig); err != nil {
		return Config{}, registryError(contract.CodeInvalidConfiguration, err)
	}
	config = copyOfConfig
	if config.Root == "" || strings.ContainsRune(config.Root, 0) {
		return Config{}, registryError(contract.CodeInvalidConfiguration, nil)
	}
	config.Root, err = filepath.Abs(config.Root)
	if err != nil {
		return Config{}, registryError(contract.CodeInvalidConfiguration, err)
	}
	if config.Name == "" {
		resolved, err := CanonicalPath(config.Root)
		if err != nil {
			return Config{}, registryError(contract.CodeInvalidConfiguration, err)
		}
		config.Name = filepath.Base(resolved)
	}
	if len(config.Name) > 256 || strings.ContainsRune(config.Name, 0) {
		return Config{}, registryError(contract.CodeInvalidConfiguration, nil)
	}
	if config.Discovery == "" {
		config.Discovery = "git"
	}
	if config.Discovery != "git" && config.Discovery != "none" {
		return Config{}, registryError(contract.CodeInvalidConfiguration, nil)
	}
	if config.Profiles == nil {
		config.Profiles = map[string]Profile{"default": {}}
	}
	if config.DefaultProfile == "" {
		config.DefaultProfile = "default"
	}
	if _, exists := config.Profiles[config.DefaultProfile]; !exists || len(config.Profiles) > 64 {
		return Config{}, registryError(contract.CodeInvalidConfiguration, nil)
	}
	for name, profile := range config.Profiles {
		if !validName(name) || ValidateProfile(profile) != nil {
			return Config{}, registryError(contract.CodeInvalidConfiguration, nil)
		}
		sort.Strings(profile.Tags)
		profile.Tags = slices.Compact(profile.Tags)
		config.Profiles[name] = profile
	}
	if !validFilters(config.DirectoryFilters) || len(config.PermittedEditRoots) > 1024 {
		return Config{}, registryError(contract.CodeInvalidConfiguration, nil)
	}
	for i, path := range config.PermittedEditRoots {
		if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) || !resolveGrants && filepath.Clean(path) != path {
			return Config{}, registryError(contract.CodeInvalidConfiguration, nil)
		}
		if resolveGrants {
			canonical, err := CanonicalPath(path)
			if err != nil {
				return Config{}, registryError(contract.CodeInvalidConfiguration, err)
			}
			config.PermittedEditRoots[i] = canonical
		}
	}
	sort.Strings(config.PermittedEditRoots)
	config.PermittedEditRoots = slices.Compact(config.PermittedEditRoots)
	data, err = json.Marshal(config)
	if err != nil || len(data) > registryLimit/2 {
		return Config{}, registryError(contract.CodeInvalidConfiguration, err)
	}
	return config, nil
}

// ValidateProfile restricts persisted environment to explicit Go build inputs.
func ValidateProfile(profile Profile) error {
	if profile.CGO != "" && profile.CGO != "0" && profile.CGO != "1" || len(profile.Env) > 32 || len(profile.BuildFlags) > 64 || len(profile.Tags) > 128 {
		return registryError(contract.CodeInvalidConfiguration, nil)
	}
	if len(profile.Go) > 8192 || strings.ContainsRune(profile.Go, 0) || profile.Go != "" && !filepath.IsAbs(profile.Go) {
		return registryError(contract.CodeInvalidConfiguration, nil)
	}
	if len(profile.GOWORK) > 8192 || strings.ContainsRune(profile.GOWORK, 0) || profile.GOWORK != "" && profile.GOWORK != "off" && !filepath.IsAbs(profile.GOWORK) {
		return registryError(contract.CodeInvalidConfiguration, nil)
	}
	if err := ValidatePkgConfig(profile.Env["PKG_CONFIG"]); err != nil {
		return err
	}
	for key, value := range profile.Env {
		if !GoEnvironmentKey(key) || len(value) > 8192 || strings.ContainsRune(value, 0) || key == "GOTOOLCHAIN" && value != "local" || key == "GOENV" && value != "off" {
			return registryError(contract.CodeInvalidConfiguration, nil)
		}
		if key == "CGO_ENABLED" && value != "0" && value != "1" || key == "GOWORK" && value != "" && value != "off" && !filepath.IsAbs(value) {
			return registryError(contract.CodeInvalidConfiguration, nil)
		}
		if key == "GOPROXY" {
			for _, proxy := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == '|' }) {
				u, err := url.Parse(proxy)
				if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
					return registryError(contract.CodeInvalidConfiguration, err)
				}
			}
		}
	}
	for _, tag := range profile.Tags {
		if !validName(tag) {
			return registryError(contract.CodeInvalidConfiguration, nil)
		}
	}
	for _, flag := range profile.BuildFlags {
		if len(flag) == 0 || len(flag) > 4096 || strings.ContainsRune(flag, 0) {
			return registryError(contract.CodeInvalidConfiguration, nil)
		}
	}
	if _, err := ModuleMode(profile.BuildFlags, profile.Env["GOFLAGS"]); err != nil {
		return err
	}
	for key, value := range profile.Settings {
		if key == "env" || key == "buildFlags" || !json.Valid(value) || len(key) > 128 {
			return registryError(contract.CodeInvalidConfiguration, nil)
		}
		if key == "fileWatcher" {
			var watcher string
			if json.Unmarshal(value, &watcher) != nil || watcher != "off" {
				return registryError(contract.CodeInvalidConfiguration, nil)
			}
		}
		if key == "directoryFilters" {
			var filters []string
			if json.Unmarshal(value, &filters) != nil || !validFilters(filters) {
				return registryError(contract.CodeInvalidConfiguration, nil)
			}
		}
	}
	return nil
}

func validFilters(filters []string) bool {
	if len(filters) > 1024 {
		return false
	}
	for _, filter := range filters {
		if len(filter) < 1 || len(filter) > 4096 || filter[0] != '-' && filter[0] != '+' || strings.ContainsRune(filter, 0) {
			return false
		}
		path := strings.TrimSuffix(filter[1:], "/")
		if filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, "../") || strings.HasPrefix(path, `..\`) {
			return false
		}
	}
	return true
}

// ValidatePkgConfig requires a single program that can be resolved once
// for the profile. A directory-relative launcher can vary by package.
func ValidatePkgConfig(value string) error {
	if value == "" {
		return nil // Let the selected Go command supply its default.
	}
	args, err := SplitGoFlags(value)
	if err != nil || len(args) != 1 || args[0] == "" {
		return registryError(contract.CodeInvalidConfiguration, err)
	}
	name := args[0]
	if !filepath.IsAbs(name) && (filepath.Base(name) != name || name == "." || name == "..") {
		return registryError(contract.CodeInvalidConfiguration, nil)
	}
	return nil
}

// GoEnvironmentKey is shared by profile validation and captured environment selection.
func GoEnvironmentKey(key string) bool {
	switch key {
	case "GOOS", "GOARCH", "GOAMD64", "GOARM64", "CGO_ENABLED", "GOFLAGS", "GOWORK", "GOTOOLCHAIN", "GOENV", "GOPATH", "GOMODCACHE", "GOCACHE", "GOPROXY", "GOSUMDB", "GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOVCS", "CC", "CXX", "FC", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS",
		"PKG_CONFIG", "PKG_CONFIG_PATH", "PKG_CONFIG_LIBDIR", "PKG_CONFIG_SYSROOT_DIR":
		return true
	default:
		return false
	}
}

func validName(name string) bool {
	if len(name) == 0 || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// CanonicalPath resolves existing symlink prefixes while preserving a missing
// suffix, so an unmounted registration can remain in durable configuration.
func CanonicalPath(path string) (string, error) {
	return canonicalPath(path, 40)
}

func canonicalPath(path string, remainingLinks int) (string, error) {
	if remainingLinks == 0 {
		return "", fs.ErrInvalid
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if safefs.IsDirectPath(abs) {
		return abs, nil
	}
	var suffix []string
	current := abs
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for _, part := range slices.Backward(suffix) {
				resolved = filepath.Join(resolved, part)
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		// EvalSymlinks stops at a missing target. Preserve the target of a
		// dangling alias instead of incorrectly treating the alias as a literal
		// missing directory; removable roots may reappear after registration.
		// #nosec G703 -- Resolve only the caller-selected absolute path's existing prefix; no contents are read or mutated.
		info, statErr := os.Lstat(current)
		if statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			target, linkErr := os.Readlink(current)
			if linkErr != nil {
				return "", linkErr
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(current), target)
			}
			for _, part := range slices.Backward(suffix) {
				target = filepath.Join(target, part)
			}
			return canonicalPath(target, remainingLinks-1)
		}
		if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
			return "", statErr
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		suffix = append(suffix, filepath.Base(current))
		current = parent
	}
}

func samePath(a, b string) bool { return pathKey(a) == pathKey(b) }

func pathKey(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

func ensureDirectory(path string) error {
	// Reject a substituted symlink in any existing component. Permissions of
	// ancestors such as /tmp are not the leaf configuration directory's policy.
	var chain []string
	for current := path; ; current = filepath.Dir(current) {
		chain = append(chain, current)
		if filepath.Dir(current) == current {
			break
		}
	}
	sort.Slice(chain, func(i, j int) bool { return len(chain[i]) < len(chain[j]) })
	for _, current := range chain {
		// #nosec G703 -- This absolute path is the explicitly selected registry directory; every existing component is checked for symlink/type substitution below.
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			if err := mkdirPrivate(current); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			// #nosec G703 -- Recheck the just-created component of the selected registry directory before proceeding.
			info, err = os.Lstat(current)
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("configuration directory has an invalid path component")
		}
		if current == path {
			if err := privateInfo(info, true); err != nil {
				return err
			}
			if err := privateDirectory(current); err != nil {
				return err
			}
		}
	}
	return nil
}

func openPrivate(root *os.Root, name string, flags int) (file *os.File, err error) {
	before, err := root.Lstat(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := privateInfo(before, false); err != nil {
			return nil, err
		}
		before, err = materializeInfo(root, name, before)
		if err != nil {
			return nil, err
		}
	}
	file, err = openFile(root, name, flags)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err == nil {
		err = privateInfo(after, false)
	}
	if err == nil {
		err = privateOpenedFile(file)
	}
	if err == nil && before != nil && !os.SameFile(before, after) {
		err = errors.New("configuration file changed during open")
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}
