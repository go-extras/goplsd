package semanticindex

import (
	"slices"
)

// importGraph records which packages of a snapshot import which. It keeps
// only the workspace packages and the packages that depend on one, because a
// search never asks who imports anything else. Packages are named by their
// import path in the Go command's listing, so a package and its test variants
// are separate. It is immutable, and snapshots with equal graphs share one.
type importGraph struct {
	names []string // sorted
	// The importers of names[i] are importers[offsets[i]:offsets[i+1]].
	offsets   []int32
	importers []int32
}

// newImportGraph reads the imports of a listing that names each package after
// its dependencies, as the Go command does.
func newImportGraph(order []packageInput) *importGraph {
	importers := make(map[string][]string)
	for _, pkg := range order {
		imported := make([]string, 0, len(pkg.Imports)+len(pkg.ImportMap))
		for _, name := range pkg.Imports {
			imported = append(imported, effectiveImport(pkg, name))
		}
		for _, name := range pkg.ImportMap {
			imported = append(imported, name)
		}
		imported = slices.DeleteFunc(imported, func(name string) bool {
			_, kept := importers[name]
			return !kept
		})
		if pkg.DepOnly && len(imported) == 0 {
			continue
		}
		importers[pkg.ImportPath] = nil
		slices.Sort(imported)
		for _, name := range slices.Compact(imported) {
			importers[name] = append(importers[name], pkg.ImportPath)
		}
	}
	graph := &importGraph{names: make([]string, 0, len(importers)), offsets: make([]int32, 1, len(importers)+1)}
	for name := range importers {
		graph.names = append(graph.names, name)
	}
	slices.Sort(graph.names)
	for _, name := range graph.names {
		start := len(graph.importers)
		for _, importer := range importers[name] {
			graph.importers = append(graph.importers, graph.node(importer))
		}
		slices.Sort(graph.importers[start:])
		graph.offsets = append(graph.offsets, int32(len(graph.importers))) // #nosec G115 -- A listing has far fewer imports than an int32 holds.
	}
	return graph
}

// node returns the position of a package, or -1 when the graph leaves it out.
func (g *importGraph) node(name string) int32 {
	at, found := slices.BinarySearch(g.names, name)
	if !found {
		return -1
	}
	return int32(at) // #nosec G115 -- A listing has far fewer packages than an int32 holds.
}

// dependents returns the packages that import one of the named packages,
// directly or through other packages. A named package is among them only when
// it depends on another one.
func (g *importGraph) dependents(names map[string]struct{}) map[string]struct{} {
	if g == nil {
		return nil
	}
	var pending, reached []int32
	for name := range names {
		if node := g.node(name); node >= 0 {
			pending = append(pending, node)
		}
	}
	seen := make([]bool, len(g.names))
	for len(pending) != 0 {
		node := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, importer := range g.importers[g.offsets[node]:g.offsets[node+1]] {
			if !seen[importer] {
				seen[importer] = true
				reached = append(reached, importer)
				pending = append(pending, importer)
			}
		}
	}
	result := make(map[string]struct{}, len(reached))
	for _, node := range reached {
		result[g.names[node]] = struct{}{}
	}
	return result
}

func (g *importGraph) equal(other *importGraph) bool {
	return slices.Equal(g.names, other.names) && slices.Equal(g.offsets, other.offsets) && slices.Equal(g.importers, other.importers)
}

// shareImports returns the graph of a published snapshot that equals
// candidate, or candidate. The engine mutex is held.
func (e *Engine) shareImports(candidate *importGraph) *importGraph {
	for _, live := range e.checkouts {
		for _, snapshot := range live.versions {
			if snapshot.imports != nil && snapshot.imports.equal(candidate) {
				return snapshot.imports
			}
		}
	}
	return candidate
}
