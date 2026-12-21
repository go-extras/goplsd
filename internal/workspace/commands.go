package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gocommandguard"
	"github.com/go-extras/goplsd/internal/golaunch"
	"github.com/go-extras/goplsd/internal/gosdk"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
)

const commandLimit = 4 << 20

// Resolver captures launcher inputs once. Run and ReadFile can be replaced for
// fault tests before use; callers must not mutate them while operations are in
// flight.
type Resolver struct {
	goPath                string
	environment           []string
	Run                   Runner
	ReadFile              func(string) ([]byte, error)
	gitSetupUnavailable   atomic.Bool // The platform Git omitted a requested setup record.
	gitEvidenceMu         sync.Mutex
	gitEvidence           map[string]*gitEvidenceCacheEntry
	profileEvidenceMu     sync.Mutex
	profileEvidence       map[string]*profileEvidenceCacheEntry
	profileEvidenceHits   atomic.Uint64
	profileEvidenceMisses atomic.Uint64
}

type gitEvidenceCacheEntry struct {
	ready chan struct{}
	proof *gitEvidence
}

type profileEvidenceCacheEntry struct {
	ready  chan struct{}
	result profileResolution
	err    error
}

type Stats struct {
	ProfileEvidenceHits   uint64 `json:"profileEvidenceHits"`
	ProfileEvidenceMisses uint64 `json:"profileEvidenceMisses"`
	GitEvidenceEntries    int    `json:"gitEvidenceEntries"`
	GitEvidencePending    int    `json:"gitEvidencePending"`
	GitEvidenceQualified  int    `json:"gitEvidenceQualified"`
}

func (r *Resolver) Stats() Stats {
	r.gitEvidenceMu.Lock()
	gitEvidenceEntries := len(r.gitEvidence)
	var gitEvidencePending, gitEvidenceQualified int
	for _, entry := range r.gitEvidence {
		select {
		case <-entry.ready:
			if entry.proof != nil {
				gitEvidenceQualified++
			}
		default:
			gitEvidencePending++
		}
	}
	r.gitEvidenceMu.Unlock()
	return Stats{ProfileEvidenceHits: r.profileEvidenceHits.Load(), ProfileEvidenceMisses: r.profileEvidenceMisses.Load(),
		GitEvidenceEntries: gitEvidenceEntries, GitEvidencePending: gitEvidencePending, GitEvidenceQualified: gitEvidenceQualified}
}

func NewResolver(goPath string, environment []string) *Resolver {
	return &Resolver{goPath: goPath, environment: append([]string{}, environment...), Run: runCommand, ReadFile: os.ReadFile}
}

type boundedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buffer.Len() {
		return 0, errors.New("tool output exceeds its byte budget")
	}
	return b.buffer.Write(p)
}

// Go list -m writes one warning per unmatched module pattern, even on
// success. Allow the pattern and a bounded prefix and suffix for each
// such line. Other commands keep their ordinary diagnostic limit.
func diagnosticLimit(arguments []string) int {
	const base = 8 << 10
	if len(arguments) < 3 || arguments[0] != "list" || arguments[1] != "-m" {
		return base
	}
	extra := 0
	for i := len(arguments) - 1; i >= 2 && strings.HasSuffix(arguments[i], "/..."); i-- {
		extra += len(arguments[i]) + 64
	}
	// With 16 KiB of pattern arguments, even a list of the shortest
	// module names (a.b/...) fits the warning cap on Go 1.27.
	return base + min(extra, 128<<10)
}

func runCommand(parent context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	// #nosec G204 -- The executable is explicitly resolved; argv is never passed through a shell and only read-only Go/Git commands are constructed here.
	cmd := exec.CommandContext(ctx, executable, arguments...)
	cmd.Dir, cmd.Env = directory, append([]string{}, environment...)
	cmd.WaitDelay = time.Second
	stdout, stderr := &boundedBuffer{limit: commandLimit}, &boundedBuffer{limit: diagnosticLimit(arguments)}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := golaunch.Run(ctx, cmd); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		cause := fmt.Errorf("read-only tool command failed: %w", err)
		if len(arguments) != 0 && arguments[0] == "list" {
			return nil, gocommandguard.PackageLoadError(stderr.buffer.String(), cause)
		}
		return nil, cause
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return stdout.buffer.Bytes(), nil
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
	return findExecutable(name, environment, filepath.EvalSymlinks)
}

func goExecutablePath(name string, environment map[string]string) (string, error) {
	return findExecutable(name, environment, gosdk.Executable)
}

func findExecutable(name string, environment map[string]string, resolve func(string) (string, error)) (string, error) {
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
		resolved, err := resolve(path)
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

func fileDigest(ctx context.Context, path string, maxBytes int64) (digest string, err error) {
	root, err := safefs.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	hash, _, err := safefs.HashFile(ctx, root, filepath.Base(path), maxBytes)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash[:]), nil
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
