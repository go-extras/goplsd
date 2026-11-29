package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

const commandLimit = 4 << 20

// Resolver captures launcher inputs once. Run can be replaced for command-fault
// tests before use; callers must not mutate it while operations are in flight.
type Resolver struct {
	goPath      string
	environment []string
	Run         Runner
}

func NewResolver(goPath string, environment []string) *Resolver {
	return &Resolver{goPath: goPath, environment: append([]string{}, environment...), Run: runCommand}
}

type boundedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, errors.New("tool output exceeds its byte budget")
	}
	return b.Buffer.Write(p)
}

func runCommand(parent context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	// #nosec G204 -- The executable is explicitly resolved; argv is never passed through a shell and only read-only Go/Git commands are constructed here.
	cmd := exec.CommandContext(ctx, executable, arguments...)
	cmd.Dir, cmd.Env = directory, append([]string{}, environment...)
	cmd.WaitDelay = time.Second
	stdout, stderr := &boundedBuffer{limit: commandLimit}, &boundedBuffer{limit: 8192}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("read-only tool command failed: %w", err)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return stdout.Bytes(), nil
}

func (r *Resolver) command(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := r.Run(ctx, executable, directory, append([]string{}, environment...), arguments)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(data) > commandLimit {
		return nil, errors.New("tool output exceeds its byte budget")
	}
	return data, err
}

func failure(code contract.Code, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		code = contract.CodeTimeout
	case errors.Is(err, context.Canceled):
		code = contract.CodeCancelled
	}
	return contract.NewError(code, contract.Identity{}, err)
}

func environmentMap(environment []string) map[string]string {
	result := map[string]string{}
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if ok && key != "" {
			if runtime.GOOS == "windows" {
				key = strings.ToUpper(key)
			}
			result[key] = value
		}
	}
	return result
}

func environmentList(environment map[string]string) []string {
	result := make([]string, 0, len(environment))
	for key, value := range environment {
		result = append(result, key+"="+value)
	}
	sort.Strings(result)
	return result
}

func (r *Resolver) baseEnvironment() map[string]string {
	result := map[string]string{}
	for key, value := range environmentMap(r.environment) {
		switch key {
		case "PATH", "HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "TMP", "TEMP", "TMPDIR", "SystemRoot", "SYSTEMROOT", "WINDIR", "LANG", "LC_ALL":
			result[key] = value
		default:
			if project.GoEnvironmentKey(key) {
				result[key] = value
			}
		}
	}
	// Discovery and attachment never start downloads or consult mutable GOENV.
	result["GOTOOLCHAIN"], result["GOENV"] = "local", "off"
	result["GOPROXY"], result["GOSUMDB"] = "off", "off"
	result["GONOPROXY"], result["GOVCS"] = "none", "*:off"
	result["GIT_TERMINAL_PROMPT"], result["GIT_OPTIONAL_LOCKS"] = "0", "0"
	return result
}

func executablePath(name string, environment map[string]string) (string, error) {
	if name == "" {
		return "", errors.New("executable is not configured")
	}
	candidates := []string{name}
	if !filepath.IsAbs(name) {
		if strings.ContainsAny(name, "/\\") {
			return "", errors.New("relative executable paths are unsupported")
		}
		candidates = nil
		for _, directory := range filepath.SplitList(environment["PATH"]) {
			if !filepath.IsAbs(directory) {
				continue
			}
			candidates = append(candidates, filepath.Join(directory, name))
		}
	}
	for _, path := range candidates {
		if runtime.GOOS == "windows" && filepath.Ext(path) == "" {
			path += ".exe"
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			continue
		}
		info, err := os.Stat(resolved)
		if err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0) {
			return resolved, nil
		}
	}
	return "", errors.New("configured executable is unavailable")
}

func hashStrings(values ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(values, "\x00") + "\x00"))
	return hex.EncodeToString(hash[:])
}

func fileDigest(path string) (digest string, err error) {
	// #nosec G304 -- Callers pass a canonical, explicitly selected Go executable or a resolved configuration file.
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 256<<20 {
		return "", errors.New("selected file is not regular or exceeds its byte budget")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, (256<<20)+1))
	if err != nil {
		return "", err
	}
	after, err := file.Stat()
	if err != nil || n > 256<<20 || n != info.Size() || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return "", errors.New("selected file changed while hashing")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// Contains reports lexical containment of canonical paths; callers resolve
// symlinks before using it as a routing or authorization boundary.
func Contains(root, path string) bool {
	if runtime.GOOS == "windows" {
		root, path = strings.ToLower(root), strings.ToLower(path)
	}
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

func uniquePaths(paths []string) []string {
	seen := map[string]bool{}
	result := []string{}
	for _, path := range paths {
		if path != "" && !seen[path] {
			seen[path] = true
			result = append(result, path)
		}
	}
	sort.Strings(result)
	return result
}
