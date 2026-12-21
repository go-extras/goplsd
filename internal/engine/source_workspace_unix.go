//go:build darwin || linux

package engine

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"
)

// Only the Linux traversal produces inventories for vendored workspaces.
// Reject an incomplete inventory, even for handoffs to the very same root.
func (v *sourceVerifier) verifyWorkspace(ctx context.Context, root, sdk, modcache string) ([32]byte, [32]byte, [32]byte, map[string][32]byte, bool) {
	sum, external, ok := v.verifyAll(ctx, sourceRoot{path: root, checkout: true, workspace: true}, sdk, modcache)
	return sum.inputs, sum.fence, external, sum.files, ok
}

// Bind each declaration to the same bytes as the checkout walk. In
// particular, joining the caller's go.work with a different go.mod or a
// concurrent replacement cannot qualify a list.
func (files sourceFiles) workspaceFile(ctx context.Context, root, name string) ([]byte, bool) {
	want, ok := files[name]
	if !ok {
		return nil, false
	}
	data, ok := readModuleSource(ctx, root, name)
	return data, ok && sha256.Sum256(data) == want
}

// Workspaces must consist entirely of physical modules in the same
// checkout. Even a replacement with no active packages must have a
// checked target. An alternative outside the tree could become selected
// without changing any of the files in the inventory.
func (files sourceFiles) selfContainedWorkspace(ctx context.Context, root string) bool {
	if _, ok := files["vendor/modules.txt"]; !ok {
		return false
	}
	for entry := range files {
		if name, target, link := strings.Cut(entry, "\x00"); link {
			dest := filepath.Join(filepath.Dir(name), target)
			_, regular := files[dest]
			_, dir := files[dest+"/"]
			if (!regular && !dir) || dest == ".git" {
				return false
			}
		}
	}
	b, ok := files.workspaceFile(ctx, root, "go.work")
	if !ok {
		return false
	}
	work, err := modfile.ParseWork("go.work", b, nil)
	if err != nil || len(work.Use) == 0 || len(work.Use) > 256 {
		return false
	}
	modules := make(map[string]bool, len(work.Use))
	for _, use := range work.Use {
		dir, ok := relativeWorkspaceDir(".", use.Path)
		if !ok || modules[dir] {
			return false
		}
		modules[dir] = true
	}
	contained := func(dir string, replacements []*modfile.Replace) bool {
		for _, rep := range replacements {
			if rep.New.Version != "" {
				continue
			}
			dest, ok := relativeWorkspaceDir(dir, rep.New.Path)
			if !ok || !modules[dest] {
				return false
			}
		}
		return true
	}
	if !contained(".", work.Replace) {
		return false
	}
	for dir := range modules {
		name := filepath.Join(dir, "go.mod")
		data, ok := files.workspaceFile(ctx, root, name)
		if !ok {
			return false
		}
		mod, err := modfile.Parse(name, data, nil)
		if err != nil || mod.Module == nil || !contained(dir, mod.Replace) {
			return false
		}
	}
	return true
}

func relativeWorkspaceDir(base, name string) (string, bool) {
	if name == "" || filepath.IsAbs(name) || strings.ContainsAny(name, ":\\") {
		return "", false
	}
	path := strings.TrimPrefix(name, "./")
	if filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", false
	}
	dir := filepath.Join(base, path)
	return dir, filepath.IsLocal(dir)
}
