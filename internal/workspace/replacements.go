package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"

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
func (r *Resolver) selectedLocalReplacements(ctx context.Context, profile ResolvedProfile, root string) (_ []string, err error) {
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
	}
	arguments = append(arguments, "all")
	data, err := r.command(ctx, profile.GoPath, root, profile.Environment, arguments)
	if err != nil {
		return nil, failure(gocommandguard.PackageLoadCode(err), err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	var paths []string
	for count := 0; ; count++ {
		var module listedModule
		if err := decoder.Decode(&module); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, failure(contract.CodeWorkspaceLoadFailed, err)
		}
		if count >= 16384 {
			return nil, failure(contract.CodeResourceExhausted, nil)
		}
		if module.Error != nil || module.Replace != nil && module.Replace.Error != nil {
			return nil, failure(contract.CodeWorkspaceLoadFailed, errors.New("selected module graph is unavailable in the offline profile"))
		}
		if module.Replace == nil || module.Replace.Version != "" {
			continue
		}
		if !filepath.IsAbs(module.Replace.Dir) {
			return nil, failure(contract.CodeWorkspaceLoadFailed, errors.New("selected local replacement has no available directory"))
		}
		path, err := replacementDirectory("", module.Replace.Dir)
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return uniquePaths(paths), nil
}
