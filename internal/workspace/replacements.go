package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/module"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gocommandguard"
)

type listedModule struct {
	Path    string
	Version string
	Dir     string
	Replace *listedModule
	Error   *struct{ Err string }
}

// selectedLocalReplacements delegates minimal-version selection and workspace
// override semantics to the selected SDK. Merely declaring a replacement does
// not make it part of the build graph or grant access to its directory.
func (r *Resolver) selectedLocalReplacements(ctx context.Context, profile ResolvedProfile, root string, modules []string) (_ []string, err error) {
	overlay, cleanup, err := gocommandguard.WorkspaceChecksumOverlay(ctx, "", profile.Environment)
	if err != nil {
		return nil, failure(contract.CodeWorkspaceLoadFailed, err)
	}
	defer func() { err = errors.Join(err, cleanup()) }()
	arguments := append([]string{"list", "-m", "-json"}, profile.BuildFlags...)
	// Do not let -e in GOFLAGS or profile flags suppress command-level graph
	// errors, such as a requirement update forbidden by readonly mode.
	arguments = append(arguments, "-e=false", "-mod=readonly")
	if overlay != "" {
		arguments = append(arguments, "-overlay="+overlay)
		arguments = append(arguments, workspaceReplacementPatterns(modules)...)
	} else {
		arguments = append(arguments, "all")
	}
	data, err := r.command(ctx, profile.GoPath, root, profile.Environment, arguments)
	if err != nil {
		return nil, failure(gocommandguard.PackageLoadCode(err), err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	var paths []string
	for count := 0; ; count++ {
		var listed listedModule
		if err := decoder.Decode(&listed); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, failure(contract.CodeWorkspaceLoadFailed, err)
		}
		if count >= 16384 {
			return nil, failure(contract.CodeResourceExhausted, nil)
		}
		if listed.Error != nil || listed.Replace != nil && listed.Replace.Error != nil {
			return nil, failure(contract.CodeWorkspaceLoadFailed, errors.New("selected module graph is unavailable in the offline profile"))
		}
		if listed.Replace == nil || listed.Replace.Version != "" {
			continue
		}
		if !filepath.IsAbs(listed.Replace.Dir) {
			return nil, failure(contract.CodeWorkspaceLoadFailed, errors.New("selected local replacement has no available directory"))
		}
		path, err := replacementDirectory("", listed.Replace.Dir)
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return uniquePaths(paths), nil
}

// In a workspace, listing all modules asks Go to record checksums for unrelated
// go.mod files that happen to be cached. A pattern still selects from the full
// build list, but limits metadata queries. The /... suffix matches the module
// itself and allows zero matches for an unused replace. A literal name would
// make Go fail on that case.
func workspaceReplacementPatterns(modules []string) []string {
	// Keep unusual names out of the command line and bound the size of argv.
	// Fall back to the full query rather than dropping a declaration.
	const maxBytes = 16 << 10
	if len(modules) == 0 || slices.Contains(modules, "") {
		return []string{"all"}
	}
	patterns := uniquePaths(modules)
	size := 0
	for i, path := range patterns {
		size += len(path) + len("/...") + 1
		if size > maxBytes || module.CheckPath(path) != nil || strings.Contains(path, "...") {
			return []string{"all"}
		}
		patterns[i] = path + "/..."
	}
	return patterns
}
