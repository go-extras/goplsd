package userdaemon

import (
	"context"
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/backend"
)

func qualifySnapshot(ctx context.Context, options Options) (Snapshot, error) {
	var snapshot Snapshot
	paths := map[string]string{"goplsd": options.Executable, "Go launcher": options.Go}
	if !options.Engine {
		paths["backend"] = options.Backend
		paths["backend manifest"] = options.Manifest
	}
	for name, path := range paths {
		if !filepath.IsAbs(path) {
			return snapshot, fmt.Errorf("%s requires an absolute path", name)
		}
	}
	before, err := digestFile(ctx, options.Executable)
	if err != nil {
		return snapshot, err
	}
	// buildinfo inspects bytes without executing unrecognized programs. Explicit
	// local selection is the trust decision; this is identity, not a signature.
	build, err := buildinfo.ReadFile(options.Executable)
	if err != nil || build.Path != "github.com/go-extras/goplsd/cmd/goplsd" || build.Main.Path != "github.com/go-extras/goplsd" {
		return snapshot, fmt.Errorf("replacement is not a goplsd Go executable: %w", errors.Join(err, errors.New("build identity mismatch")))
	}
	settings := make(map[string]string)
	for _, setting := range build.Settings {
		settings[setting.Key] = setting.Value
	}
	if settings["GOOS"] != runtime.GOOS || settings["GOARCH"] != runtime.GOARCH {
		return snapshot, errors.New("replacement target does not match this operating system and architecture")
	}
	if !options.Engine {
		if _, err := backend.InspectManagedExecutable(ctx, options.Backend, options.Manifest, options.Environment); err != nil {
			return snapshot, err
		}
	}
	version, err := probeExecutable(ctx, options.Executable, options.Environment, "version")
	if err != nil {
		return snapshot, err
	}
	if !strings.HasPrefix(version, "goplsd ") {
		return snapshot, errors.New("replacement has invalid version output")
	}
	if options.Engine {
		if _, err := probeExecutable(ctx, options.Executable, options.Environment, "daemon", "run", "--check-engine-install"); err != nil {
			return snapshot, fmt.Errorf("selected goplsd does not support installed engine mode: %w", err)
		}
	}
	goVersion, err := probeExecutable(ctx, options.Go, append(options.Environment, "GOTOOLCHAIN=local", "GOENV=off"), "version")
	if err != nil {
		return snapshot, fmt.Errorf("configured Go launcher is unavailable: %w", err)
	}
	if !strings.HasPrefix(goVersion, "go version go") {
		return snapshot, errors.New("configured Go launcher has invalid version output")
	}
	snapshot.DaemonSHA256, err = digestFile(ctx, options.Executable)
	if err != nil {
		return snapshot, err
	}
	if snapshot.DaemonSHA256 != before {
		return snapshot, errors.New("replacement daemon changed during qualification")
	}
	if options.Engine {
		snapshot.BackendSHA256 = engineBackendDigest
		snapshot.ManifestSHA256 = engineManifestDigest
		if options.SharePackages {
			snapshot.ManifestSHA256 = sharedEngineManifestDigest
		}
	} else {
		snapshot.BackendSHA256, err = digestFile(ctx, options.Backend)
		if err != nil {
			return snapshot, err
		}
		snapshot.ManifestSHA256, err = digestFile(ctx, options.Manifest)
		if err != nil {
			return snapshot, err
		}
	}
	snapshot.ID = snapshot.identity()
	snapshot.Version = strings.TrimSpace(version)
	return snapshot, nil
}

func probeExecutable(parent context.Context, path string, environment []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	// #nosec G204 G702 -- The caller explicitly selects this local executable;
	// daemon build identity and the pinned backend manifest are inspected first.
	command := exec.CommandContext(ctx, path, args...)
	command.Env = environment
	command.Dir = filepath.Dir(path)
	command.WaitDelay = time.Second
	output := &boundedOutput{}
	command.Stdout, command.Stderr = output, output
	if err := command.Run(); err != nil {
		return "", err
	}
	return string(output.data), nil
}

func selectedOptions(options Options) (Options, error) {
	switch {
	case options.Engine && (options.Backend != "" || options.Manifest != ""):
		return options, errors.New("daemon install/update --engine does not use --backend or --backend-manifest")
	case !options.Engine && options.SharePackages:
		return options, errors.New("--share-packages requires --engine")
	case !options.Engine && (options.Backend == "" || options.Manifest == ""):
		return options, errors.New("install/update requires --backend and --backend-manifest, or --engine")
	}
	if options.Executable == "" {
		path, err := os.Executable()
		if err != nil {
			return options, err
		}
		options.Executable = path
	}
	if options.Go == "" {
		options.Go = "go"
	}
	path, err := exec.LookPath(options.Go)
	if err != nil {
		return options, fmt.Errorf("configured Go SDK launcher is unavailable: %w", err)
	}
	options.Go, err = filepath.Abs(path)
	if err != nil {
		return options, err
	}
	for _, path := range []*string{&options.Executable, &options.Backend, &options.Manifest} {
		if *path == "" {
			continue
		}
		absolute, err := filepath.Abs(*path)
		if err != nil {
			return options, err
		}
		*path = absolute
	}
	if options.Environment == nil {
		options.Environment = os.Environ()
	}
	return options, nil
}
