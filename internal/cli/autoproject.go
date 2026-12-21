package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/workspace"
)

// Only the local launcher can request registration or module downloads. Resolve
// the selection before reading stdin. The daemon still sees a normal --root
// attachment or a broker-only session, never an ambient permission to enroll
// paths supplied in roots/list or tool arguments.
func autoProject(ctx context.Context, opt options, selection *bridge.Selection, stderr io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	root, err := launchRoot(ctx, selection.CWD, home)
	if err != nil {
		return err
	}
	if root == "" {
		if selection.Multi {
			_, err := fmt.Fprintln(stderr, "goplsd: no unambiguous Go project here; use goplsd_contexts or select a module explicitly")
			return err
		}
		return errors.New("no unambiguous Go project here; start in a module directory or use --multi")
	}
	resolved, err := registerRoot(ctx, opt.runtimeDir, root)
	if err != nil {
		return err
	}
	selection.Root = resolved.root
	if opt.preparePublic {
		if !resolved.allowPreparation() {
			_, err := fmt.Fprintln(stderr, "goplsd: using the registered profile offline; prepare its custom module cache separately")
			return err
		}
		prepare, cancel := context.WithTimeout(ctx, time.Minute)
		err := preparePublic(prepare, root, opt.goPath)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A missing indirect or test-only dependency need not prevent
			// loading the selected packages. The ordinary offline check is
			// authoritative. Keep the selection even when it fails, so a
			// resilient connection can report and retry it.
			_, err = fmt.Fprintf(stderr, "goplsd: %v; trying the selected workspace offline\n", err)
			return err
		}
	}
	return nil
}

// launchRoot never leaves the current checkout. Workspace files take
// precedence over the nearest module. A checkout root without either marker
// may contain a single module in an immediate subdirectory.
func launchRoot(ctx context.Context, cwd, home string) (string, error) {
	start, err := project.CanonicalPath(cwd)
	if err != nil {
		return "", err
	}
	boundary, err := project.CanonicalPath(home)
	if err != nil {
		return "", err
	}
	var nearest string
	for dir := start; dir != boundary && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		marker, err := launchMarker(dir)
		if err != nil {
			return "", err
		}
		if marker == "go.work" {
			// A workspace may intentionally leave out a nested module. Do
			// not attach to its siblings or prepare their dependencies.
			if nearest != "" && !workspaceUses(ctx, filepath.Join(dir, marker), nearest) {
				return "", ctx.Err()
			}
			return dir, nil
		}
		if nearest == "" && marker == "go.mod" {
			nearest = dir
		}
		_, err = os.Lstat(filepath.Join(dir, ".git"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if nearest == "" && start == dir {
			return childModule(dir)
		}
		break
	}
	return nearest, nil
}

func launchMarker(dir string) (string, error) {
	for _, name := range []string{"go.work", "go.mod"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("automatic selection requires a regular %s", name)
		}
		return name, nil
	}
	return "", nil
}

func childModule(dir string) (string, error) {
	const limit = 256
	// #nosec G304 G703 -- Read a bounded number of entries from the launch directory.
	file, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	entries, err := file.ReadDir(limit + 1)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return "", err
	}
	if len(entries) > limit {
		return "", nil
	}
	var selected string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules" || name == "testdata" {
			continue
		}
		child := filepath.Join(dir, name)
		if _, err := os.Lstat(filepath.Join(child, ".git")); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		marker, err := launchMarker(child)
		if err != nil {
			return "", err
		}
		if marker == "" {
			continue
		}
		if selected != "" {
			return "", nil
		}
		selected = child
	}
	return selected, nil
}

type launchTarget struct {
	root    string
	profile project.Profile
}

// Project list redacts environment values. Do not guess whether a public
// download would respect a custom privacy rule or fill the right cache.
func (t launchTarget) allowPreparation() bool {
	for key := range t.profile.Env {
		switch key {
		case "GOENV", "GOPATH", "GOMODCACHE", "GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOPROXY", "GOSUMDB", "GOWORK":
			return false
		}
	}
	return t.profile.GOWORK == "" || t.profile.GOWORK == filepath.Join(t.root, "go.work")
}

func registerRoot(ctx context.Context, runtimeDir, root string) (launchTarget, error) {
	selected, err := registeredRoot(ctx, runtimeDir, root)
	if err != nil || selected.root != "" {
		return selected, err
	}
	// An automatic registration covers just this physical tree. It grants no
	// extra edit roots or discovery of other checkouts of the repository.
	cfg := project.Config{Root: root, Discovery: "none"}
	r, err := control(ctx, runtimeDir, service.Request{Version: service.ProtocolVersion, Operation: "project.add", Config: &cfg})
	if err != nil {
		return launchTarget{}, err
	}
	if r.Error == nil {
		return launchTarget{root: root}, nil
	}
	// Another client may have saved custom settings between list and add.
	// Never update a conflicting registration.
	if r.Conflict != nil {
		selected, err = registeredRoot(ctx, runtimeDir, root)
		if err != nil || selected.root != "" {
			return selected, err
		}
	}
	return launchTarget{}, fmt.Errorf("register Go project: %s: %s", r.Error.Code, r.Error.Message)
}

func registeredRoot(ctx context.Context, runtimeDir, root string) (launchTarget, error) {
	r, err := control(ctx, runtimeDir, service.Request{Version: service.ProtocolVersion, Operation: "project.list"})
	if err != nil {
		return launchTarget{}, err
	}
	if r.Error != nil {
		return launchTarget{}, fmt.Errorf("list Go projects: %s: %s", r.Error.Code, r.Error.Message)
	}
	var projects []project.Project
	if err := json.Unmarshal(r.Result, &projects); err != nil {
		return launchTarget{}, err
	}
	// Match the service's longest containing checkout rule, including linked
	// worktrees of an existing Git registration. Never attach at the main
	// checkout just because the selected directory is one of its worktrees.
	resolver := workspace.NewResolver("", os.Environ())
	var owner string
	var profile project.Profile
	for _, p := range projects {
		if p.ResolvedRoot == root {
			return launchTarget{root: root, profile: p.Profiles[p.DefaultProfile]}, nil
		}
		if p.Discovery == "none" && !workspace.Contains(p.ResolvedRoot, root) {
			continue
		}
		matches, err := resolver.DiscoverContaining(ctx, p, root)
		if err != nil {
			if workspace.Contains(p.ResolvedRoot, root) || ctx.Err() != nil {
				return launchTarget{}, err
			}
			continue
		}
		for _, m := range matches {
			if len(m.Root) > len(owner) {
				owner = m.Root
				profile = p.Profiles[p.DefaultProfile]
			}
		}
	}
	if owner == "" {
		return launchTarget{}, nil
	}
	if owner != root && filepath.IsAbs(profile.GOWORK) && workspaceUses(ctx, profile.GOWORK, root) {
		root = owner
	}
	return launchTarget{root: root, profile: profile}, nil
}
