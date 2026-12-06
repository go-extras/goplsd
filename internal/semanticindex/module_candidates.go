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

type moduleInputScope struct {
	directories []string
	files       []string
}

type moduleLocation struct {
	root       string
	cacheEntry string
}

// The offline readonly loader requires a full module checksum before fetching
// a downloadable provider. Keep all such versions for a competing prefix,
// including cached versions outside the current build list. A replacement can
// supply the prefix from a different module path or a local directory. Record
// the download state for the selected modules and for competing providers.
func externalModuleScope(b *keyBuilder, order []packageInput, environment []string, maxFiles int) (moduleInputScope, error) {
	// Vendor selection has no competing module-cache providers. The workspace
	// mapping is checked independently by the loader and publisher.
	if b.workspace == nil || b.vendorRoot != "" {
		return moduleInputScope{}, nil
	}
	var cache string
	for _, entry := range environment {
		if value, ok := strings.CutPrefix(entry, "GOMODCACHE="); ok {
			cache = value
		}
	}
	locations, err := moduleLocations(b, cache)
	if err != nil {
		return moduleInputScope{}, err
	}
	directories := make(map[string]struct{})
	files := make(map[string]struct{})
	selected := make(map[modpath.Version]struct{})
	addCacheFiles := func(entry string) {
		files[entry+".partial"] = struct{}{}
		files[entry+".ziphash"] = struct{}{}
	}
	for _, pkg := range order {
		if pkg.Module == nil || modpath.CheckImportPath(pkg.ImportPath) != nil {
			continue
		}
		actual := pkg.Module
		for actual.Replace != nil {
			actual = actual.Replace
		}
		if actual.Version != "" {
			version := modpath.Version{Path: actual.Path, Version: actual.Version}
			if _, seen := selected[version]; !seen {
				selected[version] = struct{}{}
				if source, ok := downloadedModule(cache, actual.Path, actual.Version); ok {
					addCacheFiles(source.cacheEntry)
				}
				if len(directories)+len(files) > maxFiles {
					return moduleInputScope{}, ErrInputBudget
				}
			}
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
				if source.cacheEntry == "" {
					for parent := dir; parent != source.root && watch.Within(source.root, parent); parent = filepath.Dir(parent) {
						files[filepath.Join(parent, "go.mod")] = struct{}{}
					}
				} else {
					addCacheFiles(source.cacheEntry)
				}
			}
		}
		if len(directories)+len(files) > maxFiles {
			return moduleInputScope{}, ErrInputBudget
		}
	}
	return moduleInputScope{slices.Sorted(maps.Keys(directories)), slices.Sorted(maps.Keys(files))}, nil
}

// Go checks the extraction marker and the archive checksum even when the
// package files are already extracted and the archive itself is absent.
func downloadedModule(cache, name, version string) (moduleLocation, bool) {
	if !filepath.IsAbs(cache) || modpath.Check(name, version) != nil {
		return moduleLocation{}, false
	}
	name, err := modpath.EscapePath(name)
	if err != nil {
		return moduleLocation{}, false
	}
	version, err = modpath.EscapeVersion(version)
	if err != nil {
		return moduleLocation{}, false
	}
	name = filepath.FromSlash(name)
	return moduleLocation{
		root:       filepath.Join(cache, name+"@"+version),
		cacheEntry: filepath.Join(cache, "cache", "download", name, "@v", version),
	}, true
}

func moduleLocations(b *keyBuilder, cache string) (map[string][]moduleLocation, error) {
	locations := make(map[string][]moduleLocation)
	addDownloaded := func(prefix, name, version string) {
		if source, ok := downloadedModule(cache, name, version); ok {
			locations[prefix] = append(locations[prefix], source)
		}
	}
	readSums := func(sum string) error {
		if _, present := b.workspace[sum]; !present || !filepath.IsAbs(cache) {
			return nil
		}
		data, err := b.read(sum)
		if err != nil {
			return err
		}
		b.checked[sum] = struct{}{}
		for line := range bytes.Lines(data) {
			fields := bytes.Fields(line)
			if len(fields) == 3 && bytes.HasPrefix(fields[2], []byte("h1:")) && !bytes.HasSuffix(fields[1], []byte("/go.mod")) {
				name := string(fields[0])
				addDownloaded(name, name, string(fields[1]))
			}
		}
		return nil
	}
	addReplacements := func(dir string, replacements []*modfile.Replace) {
		for _, replacement := range replacements {
			if replacement.New.Version != "" {
				addDownloaded(replacement.Old.Path, replacement.New.Path, replacement.New.Version)
				continue
			}
			root := filepath.FromSlash(replacement.New.Path)
			if !filepath.IsAbs(root) {
				root = filepath.Join(dir, root)
			}
			locations[replacement.Old.Path] = append(locations[replacement.Old.Path], moduleLocation{root: filepath.Clean(root)})
		}
	}
	roots := []string{b.root}
	if b.workspaceFile != "" {
		roots = b.moduleRoots
		data, err := b.read(b.workspaceDeclaration)
		if err != nil {
			return nil, err
		}
		b.checked[b.workspaceDeclaration] = struct{}{}
		declaration, err := modfile.ParseWork(b.workspaceDeclaration, data, nil)
		if err != nil {
			return nil, err
		}
		if len(declaration.Use) != len(roots) {
			return nil, ErrInputsChanged
		}
		matched := make([]bool, len(roots))
		for _, use := range declaration.Use {
			dir := filepath.FromSlash(use.Path)
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(filepath.Dir(b.workspaceFile), dir)
			}
			physical, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return nil, ErrInputsChanged
			}
			position := slices.IndexFunc(roots, func(root string) bool { return sameModuleDirectory(root, physical) })
			if position < 0 || matched[position] {
				return nil, ErrInputsChanged
			}
			matched[position] = true
		}
		addReplacements(filepath.Dir(b.workspaceFile), declaration.Replace)
		if err := readSums(b.workspaceFile + ".sum"); err != nil {
			return nil, err
		}
	}
	for _, root := range roots {
		if err := readSums(filepath.Join(root, "go.sum")); err != nil {
			return nil, err
		}
		mod := filepath.Join(root, "go.mod")
		data, err := b.read(mod)
		if err != nil {
			return nil, err
		}
		b.checked[mod] = struct{}{}
		declaration, err := modfile.Parse(mod, data, nil)
		if err != nil {
			return nil, err
		}
		addReplacements(root, declaration.Replace)
	}
	return locations, nil
}
