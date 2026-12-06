package backend

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
)

const (
	PrivateVariant     = "v0.24.0-goplsd.4"
	PrivatePatchSHA256 = "8c96a272be5739d29cf0b841008bc779777c71b04d525f30e5e62f4dede6b8d9"
)

// Manifest binds an explicitly installed private backend to the pinned upstream
// and transport patch. It is build provenance and a change detector, not a
// signature against a compromised same-user installer.
type Manifest struct {
	Format            int    `json:"format"`
	Variant           string `json:"variant"`
	UpstreamVersion   string `json:"upstreamVersion"`
	UpstreamRevision  string `json:"upstreamRevision"`
	UpstreamModuleSum string `json:"upstreamModuleSum"`
	PatchSHA256       string `json:"patchSHA256"`
	BinarySHA256      string `json:"binarySHA256"`
	GoVersion         string `json:"goVersion"`
}

// InspectManagedExecutable accepts only the separately built, pinned private
// variant. Stock qualification remains unchanged and cannot silently opt in.
func InspectManagedExecutable(ctx context.Context, path, manifestPath string, environment []string) (*Executable, error) {
	ctx, cancel := context.WithTimeout(ctx, executableTimeout)
	defer cancel()
	if !filepath.IsAbs(path) || !filepath.IsAbs(manifestPath) {
		return nil, executableError(ctx, contract.CodeInvalidConfiguration, nil)
	}
	// #nosec G703 -- The explicit installed manifest is bounded and never executed.
	info, err := os.Lstat(manifestPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8192 || runtime.GOOS != "windows" && info.Mode().Perm()&0o022 != 0 {
		return nil, executableError(ctx, contract.CodeUnsupportedBackend, err)
	}
	// #nosec G304 G703 -- Opens only explicit provenance, then compares its inode
	// with Lstat and bounds the read before parsing it.
	file, err := os.Open(manifestPath)
	if err != nil {
		return nil, executableError(ctx, contract.CodeUnsupportedBackend, err)
	}
	opened, statErr := file.Stat()
	if statErr != nil || !sameFileState(info, opened) {
		closeErr := file.Close()
		return nil, executableError(ctx, contract.CodeUnsupportedBackend, errors.Join(statErr, closeErr))
	}
	data, readErr := io.ReadAll(io.LimitReader(file, 8193))
	closeErr := file.Close()
	// #nosec G703 -- Rechecks the same explicit provenance pathname after its
	// bounded read; changed or substituted files are rejected by identity.
	after, afterErr := os.Lstat(manifestPath)
	if readErr != nil || closeErr != nil || afterErr != nil || len(data) > 8192 || !sameFileState(opened, after) {
		return nil, executableError(ctx, contract.CodeUnsupportedBackend, errors.Join(readErr, closeErr, afterErr))
	}
	var manifest Manifest
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, executableError(ctx, contract.CodeUnsupportedBackend, err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, executableError(ctx, contract.CodeUnsupportedBackend, err)
	}
	release, err := LookupRelease(manifest.UpstreamVersion)
	if err != nil || manifest.Format != 1 || manifest.Variant != PrivateVariant || manifest.UpstreamRevision != release.SourceRevision || manifest.UpstreamModuleSum != release.ModuleSum || manifest.PatchSHA256 != PrivatePatchSHA256 {
		return nil, executableError(ctx, contract.CodeUnsupportedBackend, err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolve private backend executable: %w", executableError(ctx, contract.CodeUnsupportedBackend, err))
	}
	snapshot, build, err := readExecutable(ctx, resolved, true)
	if err != nil {
		return nil, fmt.Errorf("read private backend executable: %w", err)
	}
	if build == nil || build.Path != goplsModulePath || build.Main.Path != goplsModulePath || build.Main.Replace != nil || build.Main.Version != "(devel)" || hex.EncodeToString(snapshot.digest[:]) != manifest.BinarySHA256 {
		return nil, executableError(ctx, contract.CodeUnsupportedBackend, nil)
	}
	for _, dep := range build.Deps {
		if dep == nil || dep.Replace != nil {
			return nil, executableError(ctx, contract.CodeUnsupportedBackend, nil)
		}
	}
	executable := &Executable{path: resolved, release: release, digest: snapshot.digest, file: snapshot.file, private: true}
	output, err := probeVersion(ctx, resolved, environment)
	if err != nil {
		return nil, fmt.Errorf("query private backend version: %w", err)
	}
	if strings.TrimSpace(output) != goplsModulePath+" "+PrivateVariant {
		return nil, executableError(ctx, contract.CodeUnsupportedBackend, errors.New("private backend version mismatch"))
	}
	if err := executable.Verify(ctx, resolved); err != nil {
		return nil, fmt.Errorf("recheck private backend executable after the version probe: %w", err)
	}
	return executable, nil
}

// NewPrivate binds one epoch to its owner-generated authentication material.
// Callers own the token's private file and must rotate it for each new process.
func NewPrivate(epoch uint64, executable *Executable, token string) (*Adapter, error) {
	decoded, err := hex.DecodeString(token)
	if err != nil || len(decoded) != 32 || executable == nil || !executable.private {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	a, err := newAdapter(epoch, executable)
	if err != nil {
		return nil, err
	}
	a.credential = token
	a.discovery.private = true
	return a, nil
}
