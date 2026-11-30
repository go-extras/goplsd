package semanticindex

import (
	"bytes"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	modpath "golang.org/x/mod/module"

	"github.com/go-extras/goplsd/internal/watch"
)

type alternateInputs struct {
	directories  []string
	declarations []string
}

type moduleLocation struct {
	root  string
	local bool
}

// The offline readonly loader requires a full module checksum before fetching
// a downloadable provider. Keep all such versions for a competing prefix,
// including cached versions outside the current build list. A replacement can
// supply the prefix from a different module path or a local directory.
func alternateModuleInputs(b *keyBuilder, order []packageInput, environment []string, maxFiles int) (alternateInputs, error) {
	if b.workspace == nil {
		return alternateInputs{}, nil
	}
	locations, err := moduleLocations(b, environment)
	if err != nil {
		return alternateInputs{}, err
	}
	directories := make(map[string]struct{})
	declarations := make(map[string]struct{})
	for _, pkg := range order {
		if pkg.Module == nil || modpath.CheckImportPath(pkg.ImportPath) != nil {
			continue
		}
		for prefix := pkg.ImportPath; prefix != "."; prefix = path.Dir(prefix) {
			// Consider distinct module paths. Only one version of the selected
			// module path can provide the package in any one build list.
			if prefix == pkg.Module.Path {
				continue
			}
			for _, source := range locations[prefix] {
				dir := filepath.Join(source.root, filepath.FromSlash(strings.TrimPrefix(strings.TrimPrefix(pkg.ImportPath, prefix), "/")))
				if dir == pkg.Dir {
					continue
				}
				directories[dir] = struct{}{}
				// A nested go.mod currently disqualifies a local provider. Its
				// removal can make existing package files visible to Go.
				if source.local {
					for parent := dir; parent != source.root && watch.Within(source.root, parent); parent = filepath.Dir(parent) {
						declarations[filepath.Join(parent, "go.mod")] = struct{}{}
					}
				}
				if len(directories)+len(declarations) > maxFiles {
					return alternateInputs{}, ErrInputBudget
				}
			}
		}
	}
	return alternateInputs{slices.Sorted(maps.Keys(directories)), slices.Sorted(maps.Keys(declarations))}, nil
}

func moduleLocations(b *keyBuilder, environment []string) (map[string][]moduleLocation, error) {
	var cache string
	for _, entry := range environment {
		if value, ok := strings.CutPrefix(entry, "GOMODCACHE="); ok {
			cache = value
		}
	}
	locations := make(map[string][]moduleLocation)
	addDownloaded := func(prefix, name, version string) {
		if !filepath.IsAbs(cache) || modpath.Check(name, version) != nil {
			return
		}
		name, err := modpath.EscapePath(name)
		if err != nil {
			return
		}
		version, err = modpath.EscapeVersion(version)
		if err == nil {
			locations[prefix] = append(locations[prefix], moduleLocation{root: filepath.Join(cache, filepath.FromSlash(name)+"@"+version)})
		}
	}
	sum := filepath.Join(b.root, "go.sum")
	if _, present := b.workspace[sum]; present && filepath.IsAbs(cache) {
		data, err := b.read(sum)
		if err != nil {
			return nil, err
		}
		b.checked[sum] = struct{}{}
		for line := range bytes.Lines(data) {
			fields := bytes.Fields(line)
			if len(fields) == 3 && bytes.HasPrefix(fields[2], []byte("h1:")) && !bytes.HasSuffix(fields[1], []byte("/go.mod")) {
				name := string(fields[0])
				addDownloaded(name, name, string(fields[1]))
			}
		}
	}
	mod := filepath.Join(b.root, "go.mod")
	data, err := b.read(mod)
	if err != nil {
		return nil, err
	}
	b.checked[mod] = struct{}{}
	declaration, err := modfile.Parse(mod, data, nil)
	if err != nil {
		return nil, err
	}
	for _, replacement := range declaration.Replace {
		if replacement.New.Version != "" {
			addDownloaded(replacement.Old.Path, replacement.New.Path, replacement.New.Version)
			continue
		}
		root := filepath.FromSlash(replacement.New.Path)
		if !filepath.IsAbs(root) {
			root = filepath.Join(b.root, root)
		}
		locations[replacement.Old.Path] = append(locations[replacement.Old.Path], moduleLocation{filepath.Clean(root), true})
	}
	return locations, nil
}
