package userdaemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/service"
)

var capturedGoEnvironmentKeys = []string{"GOPATH", "GOMODCACHE", "GOCACHE"}

func artifactStoreEnvironment(environ, previous []string, override *bool) []string {
	disabled := slices.Contains(previous, service.ArtifactStoreEnv+"=off")
	if override != nil {
		disabled = *override
	}
	if disabled {
		// Persist the broker setting in the existing environment field so a
		// rollback can still read the installation and ignore the setting.
		environ = setEnvironment(environ, service.ArtifactStoreEnv, "off")
		slices.Sort(environ)
	}
	return environ
}

// CaptureGoEnvironment resolves the documented launcher/cache settings once
// with the explicitly selected Go SDK. The resulting environment is safe to
// persist and use later with GOENV=off: arbitrary go env -w values, credentials,
// and the GOENV path itself are never copied.
func CaptureGoEnvironment(ctx context.Context, goExecutable string, environ []string) ([]string, error) {
	captured := CapturedEnvironment(environ)
	values := environmentValues(captured)
	for _, key := range capturedGoEnvironmentKeys {
		if value := values[key]; value != "" && !validCapturedGoPath(key, value) {
			return nil, fmt.Errorf("explicit %s path is invalid", key)
		}
	}
	probeEnvironment := slices.Clone(captured)
	if goenv := environmentValues(environ)["GOENV"]; goenv != "" {
		probeEnvironment = setEnvironment(probeEnvironment, "GOENV", goenv)
	}
	for key, value := range map[string]string{
		"GOTOOLCHAIN": "local", "GOTELEMETRY": "off", "GO111MODULE": "off", "GOWORK": "off",
		"GOFLAGS": "-mod=readonly", "GOPROXY": "off", "GOSUMDB": "off", "GONOPROXY": "none", "GOVCS": "*:off",
	} {
		probeEnvironment = setEnvironment(probeEnvironment, key, value)
	}
	data, err := probeExecutable(ctx, goExecutable, probeEnvironment, append([]string{"env", "-json"}, capturedGoEnvironmentKeys...)...)
	if err != nil {
		return nil, fmt.Errorf("read documented Go cache configuration: %w", err)
	}
	var configured map[string]string
	if err := json.Unmarshal([]byte(data), &configured); err != nil {
		return nil, errors.New("selected Go launcher returned invalid environment data")
	}
	for _, key := range capturedGoEnvironmentKeys {
		// The process environment is the explicit command-level override. The Go
		// command itself follows the same precedence over its per-user env file.
		if values[key] != "" {
			continue
		}
		value := configured[key]
		if !validCapturedGoPath(key, value) {
			return nil, fmt.Errorf("selected Go launcher returned an invalid %s path", key)
		}
		values[key] = value
	}
	result := make([]string, 0, len(values))
	for key, value := range values {
		result = append(result, key+"="+value)
	}
	slices.Sort(result)
	return result, nil
}

func validCapturedGoPath(key, value string) bool {
	if value == "" || len(value) > 8192 || strings.ContainsRune(value, 0) {
		return false
	}
	if key != "GOPATH" {
		return filepath.IsAbs(value)
	}
	for _, path := range filepath.SplitList(value) {
		if path == "" || !filepath.IsAbs(path) {
			return false
		}
	}
	return true
}

func environmentValues(environ []string) map[string]string {
	values := make(map[string]string, len(environ))
	for _, item := range environ {
		key, value, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		values[key] = value
	}
	return values
}

func setEnvironment(environ []string, key, value string) []string {
	for i, item := range environ {
		current, _, ok := strings.Cut(item, "=")
		if runtime.GOOS == "windows" {
			current = strings.ToUpper(current)
		}
		if ok && current == key {
			environ[i] = key + "=" + value
			return environ
		}
	}
	return append(environ, key+"="+value)
}
