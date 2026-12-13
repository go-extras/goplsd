package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
)

// checkGo reports whether a session with environment runs goExecutable.
// The core runs the first go command on the PATH of a session's
// environment, as the fork's internal/gocommand resolves it; the profile
// puts its Go executable's directory first. A Go executable with another
// name, or a PATH that finds another go command first, would make the
// session use a different SDK than the profile selected.
func checkGo(identity contract.Identity, goExecutable string, environment []string) error {
	selected, err := resolveExecutable(goExecutable)
	if err != nil {
		return contract.NewGoSDKError(identity, err)
	}
	found, ok := sessionGo(environment)
	if !ok {
		return contract.NewError(contract.CodeInvalidConfiguration, identity,
			fmt.Errorf("the session's PATH has no go command; the profile selects %s", goExecutable))
	}
	if found, err = resolveExecutable(found); err != nil {
		return contract.NewGoSDKError(identity, err)
	}
	if found != selected {
		return contract.NewError(contract.CodeInvalidConfiguration, identity,
			fmt.Errorf("the session would run %s, but the profile selects %s", found, goExecutable))
	}
	return nil
}

// sessionGo returns the go command that the core runs for a session with
// environment: the first go command in an absolute directory of the last
// PATH entry. Keys are case-insensitive on Windows.
func sessionGo(environment []string) (string, bool) {
	var path string
	found := false
	for _, item := range environment {
		key, value, ok := strings.Cut(item, "=")
		if ok && (key == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(key, "PATH")) {
			path, found = value, true
		}
	}
	if !found {
		return "", false
	}
	name := "go"
	if runtime.GOOS == "windows" {
		name = "go.exe"
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0) {
			return candidate, true
		}
	}
	return "", false
}
