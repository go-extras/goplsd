package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/module"

	"github.com/go-extras/goplsd/internal/golaunch"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/userdaemon"
	"github.com/go-extras/goplsd/internal/workspace"
)

// Only the launcher has this option. Neither a workspace nor an MCP
// request can select a proxy, toolchain, credentials or command arguments.
func preparePublic(ctx context.Context, root, goPath string) error {
	return prepareModules(ctx, root, goPath, "https://proxy.golang.org")
}

func prepareModules(ctx context.Context, root, goPath, proxy string) (resultErr error) {
	pins, err := readPins(ctx, root)
	if err != nil {
		return errors.New("cannot establish project checksum pins")
	}
	if len(pins.required) == 0 {
		return nil
	}
	sdk, err := exec.LookPath(goPath)
	if err != nil || !filepath.IsAbs(sdk) {
		return errors.New("select an installed Go SDK with --go")
	}
	temp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil || !filepath.IsAbs(temp) || workspace.Contains(root, temp) {
		return errors.New("select a temporary directory outside the project")
	}
	dir, err := os.MkdirTemp(temp, "goplsd-modules-")
	if err != nil {
		return errors.New("cannot create a temporary module directory")
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			resultErr = errors.Join(resultErr, errors.New("cannot clean up the temporary module"))
		}
	}()
	cache, private, err := publicSettings(ctx, dir, sdk)
	if err != nil {
		return err
	}
	cache, err = project.CanonicalPath(cache)
	if err != nil || workspace.Contains(root, cache) {
		return errors.New("select a Go module cache outside the project")
	}
	missing, err := pins.missing(cache, private)
	if err != nil || len(missing) == 0 {
		return err
	}
	return pins.download(ctx, dir, sdk, cache, proxy, missing)
}

// The service resolves its cache with GOENV=off. Keep the more restrictive
// union of privacy patterns from that environment and the user's go env -w
// settings. Never use a cache override found only in the user settings file.
func publicSettings(ctx context.Context, dir, sdk string) (string, string, error) {
	cache, private, err := goPublicSettings(ctx, dir, sdk, append(os.Environ(), "GOENV=off"))
	if err != nil || os.Getenv("GOENV") == "off" {
		return cache, private, err
	}
	_, user, err := goPublicSettings(ctx, dir, sdk, os.Environ())
	if err != nil {
		return "", "", err
	}
	if private == "" {
		return cache, user, nil
	}
	if user == "" || private == user {
		return cache, private, nil
	}
	return cache, private + "," + user, nil
}

func goPublicSettings(ctx context.Context, dir, sdk string, environ []string) (string, string, error) {
	// #nosec G204 G702 -- Only the local launcher selects the absolute SDK.
	cmd := exec.CommandContext(ctx, sdk, "env", "-json", "GOMODCACHE", "GOPRIVATE", "GONOPROXY", "GONOSUMDB")
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	environ = append(environ, "GOFLAGS=-mod=readonly", "GO111MODULE=off", "GOWORK=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOVCS=*:off", "GOAUTH=off")
	cmd.Env = environ
	data, err := golaunch.Output(ctx, cmd)
	var cfg map[string]string
	if err != nil || json.Unmarshal(data, &cfg) != nil || !filepath.IsAbs(cfg["GOMODCACHE"]) {
		return "", "", errors.New("cannot determine the Go module cache and privacy settings")
	}
	var patterns []string
	for _, key := range []string{"GOPRIVATE", "GONOPROXY", "GONOSUMDB"} {
		raw, ok := cfg[key]
		if !ok {
			return "", "", errors.New("missing private module settings")
		}
		for pattern := range strings.SplitSeq(raw, ",") {
			if pattern == "" {
				continue
			}
			if _, err := path.Match(pattern, ""); err != nil || strings.TrimSpace(pattern) != pattern {
				return "", "", errors.New("invalid private module pattern")
			}
			patterns = append(patterns, pattern)
		}
	}
	return cfg["GOMODCACHE"], strings.Join(patterns, ","), nil
}

func (p modulePins) download(ctx context.Context, dir, sdk, cache, proxy string, modules []module.Version) error {
	var mod, sums strings.Builder
	mod.WriteString("module example.invalid/goplsd-cache\n\ngo 1.26.0\n")
	args := []string{"mod", "download", "-json"}
	for _, m := range modules {
		fmt.Fprintf(&mod, "require %s %s\n", m.Path, m.Version)
		fmt.Fprintf(&sums, "%s %s %s\n%s %s/go.mod %s\n", m.Path, m.Version, p.sums[m], m.Path, m.Version, p.sums[modKey(m)])
		args = append(args, m.String())
	}
	// #nosec G703 -- The launcher owns this private temporary module.
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod.String()), 0o600); err != nil {
		return errors.New("cannot create the temporary go.mod")
	}
	// #nosec G703 -- Only the selected checksums are copied into that module.
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), []byte(sums.String()), 0o600); err != nil {
		return errors.New("cannot create the temporary go.sum")
	}
	// #nosec G204 G702 -- Absolute SDK, canonical module versions, no shell.
	cmd := exec.CommandContext(ctx, sdk, args...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	cmd.Env = append(userdaemon.CapturedEnvironment(os.Environ()),
		"GOENV=off", "GOWORK=off", "GOFLAGS=", "GOAUTH=off", "GOTOOLCHAIN=local", "GOVCS=*:off",
		"GOMAXPROCS=2", "GOMODCACHE="+cache, "GOPROXY="+proxy, "GONOPROXY=none",
		"GOSUMDB=sum.golang.org "+proxy+"/sumdb/sum.golang.org")
	var output publicResult
	cmd.Stdout = &output
	err := golaunch.Run(ctx, cmd)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	decoder := json.NewDecoder(bytes.NewReader(output.data))
	pending := make(map[module.Version]bool, len(modules))
	for _, m := range modules {
		pending[m] = true
	}
	for range modules {
		var record struct {
			Path, Version, Sum, GoModSum, Error string
		}
		if decoder.Decode(&record) != nil {
			// A checksum mismatch can make the SDK exit before it writes a
			// JSON record. Name the only outstanding request when possible.
			if len(pending) == 1 {
				for m := range pending {
					return publicDownloadError(m)
				}
			}
			return errors.New("public dependency download failed; check the proxy and go.sum")
		}
		m := module.Version{Path: record.Path, Version: record.Version}
		if !pending[m] {
			return errors.New("unexpected module in public dependency response")
		}
		if record.Error != "" || record.Sum != p.sums[m] || record.GoModSum != p.sums[modKey(m)] {
			return publicDownloadError(m)
		}
		delete(pending, m)
	}
	if err != nil || !errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) {
		return errors.New("failed to verify public dependency downloads")
	}
	return nil
}

// Name only a requested public version on local stderr. The SDK's output
// can include paths and credentials.
func publicDownloadError(m module.Version) error {
	return fmt.Errorf("cannot verify %s; check its availability on the public proxy and its go.sum entries", m)
}

type publicResult struct{ data []byte }

func (w *publicResult) Write(b []byte) (int, error) {
	if len(b) > 1<<20-len(w.data) {
		return 0, errors.New("module response too large")
	}
	w.data = append(w.data, b...)
	return len(b), nil
}
