package semanticindex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
)

// dryRun collects existing compiler archives without compiling cache misses.
// The listing must still describe every outside target from the full graph.
func (l exportFileListing) dryRun(ctx context.Context, order []packageInput, targets map[string][]int) error {
	listed := make(map[string]string, len(targets))
	for _, arguments := range l.commands([]string{"list", "-n", "-deps", "-export", "-json=" + exportFields + ",Stale"}, order, targets) {
		stdout, err := runGoList(ctx, l.goPath, l.root, l.environment, arguments, l.maxBytes, l.stats, "go-list-export")
		if err != nil {
			return err
		}
		decoder := json.NewDecoder(stdout)
		for {
			var pkg struct {
				packageInput
				Stale bool
			}
			err := decoder.Decode(&pkg)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			indexes := targets[pkg.ImportPath]
			if len(indexes) == 0 {
				continue
			}
			for _, index := range indexes {
				if !l.sameIdentity(order[index], pkg.packageInput) {
					return ErrInputsChanged
				}
			}
			if err := validatePackageInput(pkg.packageInput); err != nil {
				return err
			}
			if pkg.Stale || !filepath.IsAbs(pkg.Export) {
				pkg.Export = ""
			}
			if prior, ok := listed[pkg.ImportPath]; ok && prior != pkg.Export {
				return ErrInputsChanged
			}
			listed[pkg.ImportPath] = pkg.Export
		}
	}
	cached := make(map[string]bool, len(targets))
	for _, pkg := range order {
		indexes := targets[pkg.ImportPath]
		if len(indexes) == 0 {
			continue
		}
		archive, ok := listed[pkg.ImportPath]
		if !ok {
			return ErrInputsChanged
		}
		// Packages arrive after their dependencies. An incomplete cached
		// closure must load from source to keep its import identities whole.
		if slices.ContainsFunc(pkg.Imports, func(path string) bool { return len(targets[path]) != 0 && !cached[path] }) {
			archive = ""
		}
		cached[pkg.ImportPath] = archive != ""
		for _, index := range indexes {
			order[index].Export, order[index].ExportPending = archive, false
		}
	}
	for _, ready := range cached {
		if !ready {
			l.stats.ExportsUncached++
		}
	}
	return nil
}
