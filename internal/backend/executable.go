package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

const (
	executableTimeout = 5 * time.Second
	maxExecutableSize = 256 << 20
	maxVersionOutput  = 8 << 10
	goplsModulePath   = "golang.org/x/tools/gopls"
)

var (
	errExecutableChanged  = errors.New("backend executable identity changed")
	errVersionOutputLimit = errors.New("backend version output exceeded its limit")
	errInvalidVersion     = errors.New("backend version output is not an exact supported release")
)

// Executable is an immutable identity established before launch. Its SHA-256 is
// a change detector, not an upstream signature. The process owner must call
// Verify immediately before launch and after its same-connection handshake;
// atomic process execution and OS endpoint ownership belong to supervision.
type Executable struct {
	path    string
	release Release
	digest  [sha256.Size]byte
	file    os.FileInfo
	private bool
}

// Private reports whether the explicitly qualified bearer-protected variant is selected.
func (e *Executable) Private() bool { return e.private }

// Path returns the absolute, symlink-resolved path selected during inspection.
// Paths are intentionally excluded from public error and status serialization.
func (e *Executable) Path() string { return e.path }

// Release returns a detached value from the supported compatibility matrix.
func (e *Executable) Release() Release { return e.release }

// SHA256 returns the inspected executable's byte identity as lowercase hex.
func (e *Executable) SHA256() string { return hex.EncodeToString(e.digest[:]) }

// InspectExecutable qualifies the selected executable's embedded module identity
// and reported release, then checks that its file and bytes stayed unchanged.
// It bounds both the whole inspection and version subprocess; output is never
// interpolated into a public error. A nil environment inherits the current
// process environment; a nonnil environment is copied for the version probe.
// It does not start a backend service.
func InspectExecutable(ctx context.Context, path string, environment []string) (*Executable, error) {
	ctx, cancel := context.WithTimeout(ctx, executableTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, executableError(ctx, contract.CodeBackendFailure, err)
	}
	if !filepath.IsAbs(path) {
		return nil, executableError(ctx, contract.CodeInvalidConfiguration, nil)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, executableError(ctx, contract.CodeBackendFailure, err)
	}
	snapshot, info, err := readExecutable(ctx, resolved, true)
	if err != nil {
		return nil, err
	}
	release, err := qualifyBuild(info)
	if err != nil {
		return nil, err
	}
	executable := &Executable{path: resolved, release: release, digest: snapshot.digest, file: snapshot.file}
	if err := executable.Verify(ctx, resolved); err != nil {
		return nil, err
	}
	output, err := probeVersion(ctx, resolved, environment)
	if err != nil {
		return nil, err
	}
	reported, err := parseVersionOutput(output)
	if err != nil || reported != release {
		return nil, executableError(ctx, contract.CodeUnsupportedBackend, errInvalidVersion)
	}
	if err := executable.Verify(ctx, path); err != nil {
		return nil, err
	}
	return executable, nil
}

// Verify rejects a changed executable even if its pathname or release string is
// unchanged. A same-file alias is accepted only while both the originally
// selected path and the reported path still name the inspected bytes and file.
func (e *Executable) Verify(ctx context.Context, reportedPath string) error {
	ctx, cancel := context.WithTimeout(ctx, executableTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return executableError(ctx, contract.CodeBackendFailure, err)
	}
	if e == nil || e.file == nil || !filepath.IsAbs(reportedPath) {
		return executableError(ctx, contract.CodeInvalidConfiguration, nil)
	}
	paths := []string{e.path}
	if reportedPath != e.path {
		paths = append(paths, reportedPath)
	}
	for _, path := range paths {
		snapshot, _, err := readExecutable(ctx, path, false)
		if err != nil {
			return err
		}
		if !os.SameFile(e.file, snapshot.file) || snapshot.digest != e.digest {
			return executableError(ctx, contract.CodeUnsupportedBackend, errExecutableChanged)
		}
	}
	return nil
}

type executableSnapshot struct {
	digest [sha256.Size]byte
	file   os.FileInfo
}

func readExecutable(ctx context.Context, path string, withBuildInfo bool) (executableSnapshot, *debug.BuildInfo, error) {
	var empty executableSnapshot
	if err := ctx.Err(); err != nil {
		return empty, nil, executableError(ctx, contract.CodeBackendFailure, err)
	}
	// #nosec G703 -- This is the explicit executable or its handshake-reported same-file candidate; neither is executed here.
	beforeOpen, err := os.Stat(path)
	if err != nil {
		return empty, nil, executableError(ctx, contract.CodeBackendFailure, err)
	}
	if !beforeOpen.Mode().IsRegular() || beforeOpen.Size() <= 0 || beforeOpen.Size() > maxExecutableSize {
		return empty, nil, executableError(ctx, contract.CodeUnsupportedBackend, nil)
	}
	// #nosec G304 G703 -- Reads the selected regular backend executable to verify bounded metadata and byte identity.
	file, err := os.Open(path)
	if err != nil {
		return empty, nil, executableError(ctx, contract.CodeBackendFailure, err)
	}
	snapshot, info, readErr := readExecutableFile(ctx, file, beforeOpen, withBuildInfo)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return empty, nil, executableError(ctx, contract.CodeUnsupportedBackend, errors.Join(readErr, closeErr))
	}
	// The open descriptor and the selected pathname must still identify the same
	// file after reading; atomic replacement must not pass a content-only test.
	// #nosec G703 -- Rechecks the explicit executable pathname after its bounded read.
	afterPath, err := os.Stat(path)
	if err != nil {
		return empty, nil, executableError(ctx, contract.CodeBackendFailure, err)
	}
	if !sameFileState(snapshot.file, afterPath) {
		return empty, nil, executableError(ctx, contract.CodeUnsupportedBackend, errExecutableChanged)
	}
	return snapshot, info, nil
}

func readExecutableFile(ctx context.Context, file *os.File, beforeOpen os.FileInfo, withBuildInfo bool) (executableSnapshot, *debug.BuildInfo, error) {
	var empty executableSnapshot
	before, err := file.Stat()
	if err != nil {
		return empty, nil, err
	}
	if !sameFileState(beforeOpen, before) {
		return empty, nil, errExecutableChanged
	}
	var info *debug.BuildInfo
	if withBuildInfo {
		info, err = buildinfo.Read(file)
		if err != nil {
			return empty, nil, err
		}
	}
	hash := sha256.New()
	buffer := make([]byte, 32<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return empty, nil, err
		}
		n, readErr := file.Read(buffer)
		total += int64(n)
		if total > maxExecutableSize {
			return empty, nil, errExecutableChanged
		}
		if _, err := hash.Write(buffer[:n]); err != nil {
			return empty, nil, err
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return empty, nil, readErr
		}
	}
	after, err := file.Stat()
	if err != nil {
		return empty, nil, err
	}
	if !sameFileState(before, after) || total != after.Size() {
		return empty, nil, errExecutableChanged
	}
	var digest [sha256.Size]byte
	copy(digest[:], hash.Sum(nil))
	return executableSnapshot{digest: digest, file: after}, info, nil
}

func sameFileState(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func qualifyBuild(info *debug.BuildInfo) (Release, error) {
	if info == nil || info.Path != goplsModulePath || info.Main.Path != goplsModulePath || info.Main.Replace != nil {
		return Release{}, contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
	}
	release, err := LookupRelease(info.Main.Version)
	if err != nil {
		return Release{}, err
	}
	if info.Main.Sum != release.ModuleSum {
		return Release{}, contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
	}
	for _, dependency := range info.Deps {
		if dependency == nil || dependency.Replace != nil {
			return Release{}, contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
		}
	}
	return release, nil
}

func parseVersionOutput(output string) (Release, error) {
	line := strings.TrimSuffix(output, "\n")
	line = strings.TrimSuffix(line, "\r")
	version, ok := strings.CutPrefix(line, goplsModulePath+" ")
	if !ok || len(output) > maxVersionOutput {
		return Release{}, contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, errInvalidVersion)
	}
	return LookupRelease(version)
}

func probeVersion(ctx context.Context, path string, environment []string) (string, error) {
	boundedCtx, cancel := context.WithTimeout(ctx, executableTimeout)
	defer cancel()
	output := &versionOutput{cancel: cancel, limit: maxVersionOutput}
	// #nosec G204 G702 -- The caller explicitly selected this build-qualified executable; the sole argument is fixed and no shell is used.
	cmd := exec.CommandContext(boundedCtx, path, "version")
	cmd.Env = slices.Clone(environment)
	tracePath := os.Getenv("GOPLSD_TEST_VERSION_INITTRACE")
	trace := tracePath != "" && strings.EqualFold(path, tracePath)
	if trace {
		// Keep stdout and stderr on the same os/exec pipe. Package markers
		// can be larger than the version response and are filtered below.
		output.limit += 64 << 10
		env := cmd.Environ()
		var flags string
		for _, setting := range env {
			key, value, _ := strings.Cut(setting, "=")
			if strings.EqualFold(key, "GODEBUG") {
				flags = value
			}
		}
		cmd.Env = append(env, "GODEBUG="+strings.TrimPrefix(flags+",inittrace=1", ","))
	}
	cmd.Stdout, cmd.Stderr = output, output
	cmd.WaitDelay = time.Second
	runErr := cmd.Run()
	var initCount int
	var initLast string
	if trace {
		initCount, initLast = output.removeInitTrace()
	}
	probeError := func(ctx context.Context, err error) error {
		failure := executableError(ctx, contract.CodeBackendFailure, err)
		if !errors.Is(err, context.DeadlineExceeded) {
			return failure
		}
		pid := 0
		if cmd.Process != nil {
			pid = cmd.Process.Pid
		}
		versionSeen := bytes.Contains(output.buffer.Bytes(), []byte(goplsModulePath+" "+PrivateVariant))
		return fmt.Errorf("version probe diagnostic pid=%d output_bytes=%d version_seen=%t run_error=%T inittrace=%t init_count=%d init_last=%q: %w",
			pid, output.buffer.Len(), versionSeen, runErr, trace, initCount, initLast, failure)
	}
	if err := ctx.Err(); err != nil {
		return "", probeError(ctx, err)
	}
	if output.exceeded {
		return "", contract.NewError(contract.CodeResourceExhausted, contract.Identity{}, errVersionOutputLimit)
	}
	if err := boundedCtx.Err(); err != nil {
		return "", probeError(boundedCtx, err)
	}
	if runErr != nil {
		return "", contract.NewError(contract.CodeBackendFailure, contract.Identity{}, runErr)
	}
	return output.buffer.String(), nil
}

type versionOutput struct {
	mu       sync.Mutex
	buffer   bytes.Buffer
	exceeded bool
	cancel   context.CancelFunc
	limit    int
}

func (w *versionOutput) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	remaining := w.limit - w.buffer.Len()
	if len(data) > remaining {
		w.exceeded = true
		w.cancel()
		return 0, errVersionOutputLimit
	}
	return w.buffer.Write(data)
}

func (w *versionOutput) removeInitTrace() (count int, last string) {
	var version bytes.Buffer
	for line := range bytes.Lines(w.buffer.Bytes()) {
		marker, prefix := bytes.CutPrefix(line, []byte("init "))
		name, timing, split := bytes.Cut(marker, []byte(" @"))
		if prefix && split && len(name) > 0 && len(name) <= 150 && bytes.HasSuffix(timing, []byte(" allocs\n")) &&
			bytes.IndexFunc(name, func(r rune) bool {
				return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-", r))
			}) < 0 {
			count++
			last = string(name)
			continue
		}
		version.Write(line)
	}
	w.buffer = version
	w.exceeded = w.exceeded || version.Len() > maxVersionOutput
	return count, last
}

func executableError(ctx context.Context, code contract.Code, cause error) error {
	if err := ctx.Err(); err != nil {
		cause = err
		code = contract.CodeCancelled
		if errors.Is(err, context.DeadlineExceeded) {
			code = contract.CodeTimeout
		}
	}
	return contract.NewError(code, contract.Identity{}, cause)
}
