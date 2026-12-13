// Package cgocompiler finds the C compilers that a Go command would run for
// cgo, using only a profile's own environment.
package cgocompiler

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Program reads the first argument of a compiler command such as `go env CC`
// reports it, with the Go command's quoting rules: single and double quotes
// wrap a whole argument, with no escaping.
func Program(command string) string {
	const spaces = " \t\r\n"
	command = strings.TrimLeft(command, spaces)
	if command == "" {
		return ""
	}
	if quote := command[0]; quote == '\'' || quote == '"' {
		if end := strings.IndexByte(command[1:], quote); end >= 0 {
			return command[1 : end+1]
		}
		return ""
	}
	if end := strings.IndexAny(command, spaces); end >= 0 {
		return command[:end]
	}
	return command
}

// SearchPath returns the directories of the PATH variable in environment.
func SearchPath(environment []string) []string {
	var path string
	for _, item := range environment {
		if key, value, ok := strings.Cut(item, "="); ok && (key == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(key, "PATH")) {
			path = value
		}
	}
	return filepath.SplitList(path)
}

// Launcher resolves an absolute program, or a bare name in the absolute
// directories of search, checking executability in the host's Go runtime. It
// returns "" when the program is not found, and also for a relative path with
// a directory, which depends on the directory the compiler runs in.
func Launcher(name string, search []string) (string, fs.FileInfo) {
	check := func(candidate string) (string, fs.FileInfo) {
		launcher, err := exec.LookPath(candidate)
		if err != nil && runtime.GOOS == "windows" && filepath.Ext(candidate) == "" {
			// exec.LookPath reads this process's PATHEXT, but the Go command
			// runs with the profile environment, which has none, and so
			// tries the default extensions.
			for _, extension := range []string{".com", ".exe", ".bat", ".cmd"} {
				if launcher, err = exec.LookPath(candidate + extension); err == nil {
					break
				}
			}
		}
		if err != nil {
			return "", nil
		}
		info, err := os.Stat(launcher)
		if err != nil || !info.Mode().IsRegular() {
			return "", nil
		}
		return launcher, info
	}
	if filepath.IsAbs(name) {
		return check(name)
	}
	if filepath.Base(name) != name {
		return "", nil
	}
	for _, dir := range search {
		if !filepath.IsAbs(dir) {
			continue
		}
		if launcher, info := check(filepath.Join(dir, name)); launcher != "" {
			return launcher, info
		}
	}
	return "", nil
}

// Missing reports whether a program that Launcher can check is absent: an
// absolute path or a bare name, found in neither case. A relative path with a
// directory is never reported missing.
func Missing(name string, search []string) bool {
	if name == "" || !filepath.IsAbs(name) && filepath.Base(name) != name {
		return false
	}
	launcher, _ := Launcher(name, search)
	return launcher == ""
}
