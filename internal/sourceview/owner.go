package sourceview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/token"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/watch"
)

const (
	maxOwners     = 3  // packages with the same name that a hint describes
	maxOwnerNames = 40 // of one package or type
)

// owner is a package that a name begins with. An agent often knows the package
// or the type, but not the exact name in it.
type owner struct {
	importPath string
	declared   map[string]string // each symbol with its kind and place
	tests      map[string]bool   // those of test files
}

// owners collects what the packages and types declare that some names begin
// with.
type owners struct {
	view     *View
	meanings map[string][]string // of names that begin with an import of a file
	mu       sync.Mutex
	packages map[string]map[string]*owner // for each name by import path
	types    map[string]map[string]*owner // the packages with the type
	imported map[string]bool              // names that can mean a package of another module
}

// eachFile calls visit for the files of the build that keep selects. The calls
// can come from several goroutines.
type eachFile func(ctx context.Context, keep func(file string) bool, visit func(file string, content []byte)) error

func (v *View) newOwners(meanings map[string][]string) *owners {
	return &owners{view: v, meanings: meanings, packages: make(map[string]map[string]*owner), types: make(map[string]map[string]*owner), imported: make(map[string]bool)}
}

// cutQualifier splits lib.T.Method into lib and T.Method. The package can have
// its import path.
func cutQualifier(name string) (qualifier, own string, found bool) {
	start := strings.LastIndexByte(name, '/') + 1
	end := strings.IndexByte(name[start:], '.')
	if end <= 0 {
		return "", name, false
	}
	return name[:start+end], name[start+end+1:], true
}

// cut splits a name as cutQualifier does. If a file gives the package another
// name, the qualifier is the import path.
func (o *owners) cut(name string) (qualifier, own string, found bool) {
	if meant := o.meanings[name]; len(meant) != 0 {
		name = meant[0]
	}
	return cutQualifier(name)
}

// add takes the declarations of a file for the names that begin with its
// package or with a type of it.
func (o *owners) add(file string, content []byte, names []string) {
	importPath, ok := o.view.importPath(filepath.Dir(file))
	if !ok {
		return
	}
	names = slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		qualifier, _, qualified := o.cut(name)
		return !qualified || path.Base(importPath) != path.Base(qualifier) && !bytes.Contains(content, []byte(path.Base(qualifier)))
	})
	if len(names) == 0 {
		return
	}
	set := token.NewFileSet()
	syntax := parseSyntax(set, file, content, 0)
	if syntax == nil {
		return
	}
	all := symbols(syntax)
	o.mu.Lock()
	defer o.mu.Unlock()
	take := func(owned map[string]map[string]*owner, name string, s symbol) {
		if owned[name] == nil {
			owned[name] = make(map[string]*owner)
		}
		found := owned[name][importPath]
		if found == nil {
			found = &owner{importPath: importPath, declared: make(map[string]string), tests: make(map[string]bool)}
			owned[name][importPath] = found
		}
		found.declared[s.name] = fmt.Sprintf("%s (%s) %s", s.name, s.kind, o.view.position(file, set.PositionFor(s.at, false).Line))
		found.tests[s.name] = isTest(file)
	}
	for _, name := range names {
		qualifier, _, _ := o.cut(name)
		for _, spec := range syntax.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			_, own := o.view.packageDirectory(imported)
			o.imported[name] = o.imported[name] || err == nil && !own && (imported == qualifier || path.Base(imported) == qualifier || spec.Name != nil && spec.Name.Name == qualifier)
		}
		inPackage := qualifier == syntax.Name.Name || qualifier == importPath || strings.HasSuffix(importPath, "/"+qualifier)
		for _, s := range all {
			switch {
			case inPackage:
				take(o.packages, name, s)
			case s.name == qualifier || strings.HasPrefix(s.name, qualifier+"."):
				take(o.types, name, s)
			}
		}
	}
}

// of returns the packages that a name can mean. If there are none, these are
// the packages with the type that it can mean.
func (o *owners) of(name string) (found []*owner, inType bool) {
	if found = slices.Collect(maps.Values(o.packages[name])); len(found) == 0 {
		qualifier, _, _ := o.cut(name)
		found, inType = slices.Collect(maps.Values(o.types[name])), true
		// A method can have the name, or another file of the type is unreadable.
		found = slices.DeleteFunc(found, func(p *owner) bool { return p.declared[qualifier] == "" })
	}
	slices.SortFunc(found, func(a, b *owner) int { return strings.Compare(a.importPath, b.importPath) })
	return found, inType
}

// describe tells what the packages and types of a name declare in its place.
func (o *owners) describe(name string) string {
	found, inType := o.of(name)
	qualifier, own, _ := o.cut(name)
	if inType {
		own = name
	}
	if len(found) > maxOwners {
		paths := make([]string, len(found))
		for i, p := range found {
			paths[i] = strconv.Quote(p.importPath)
		}
		what := "are named"
		if inType {
			what = "declare"
		}
		return list(fmt.Sprintf("%d packages %s %s, but none declares %s:", len(found), what, qualifier, own), paths)
	}
	var text strings.Builder
	for _, p := range found {
		text.WriteString(p.instead(own, o.view.relativePaths()))
	}
	return text.String()
}

// instead lists the declarations of a package, or of the type in it that the
// name begins with. Similar names come first, with their places.
func (p *owner) instead(own, relativePaths string) string {
	subject, member := "It", ""
	if typeName, _, isMember := strings.Cut(own, "."); isMember && p.declared[typeName] != "" {
		subject, member = typeName, typeName+"."
	}
	var all, others []string
	for name := range p.declared {
		if member == "" || strings.HasPrefix(name, member) {
			all = append(all, name)
		}
	}
	similar := closest(slices.Clone(all), own)
	for _, name := range all {
		short := strings.TrimPrefix(name, member)
		if !strings.Contains(short, ".") && !p.tests[name] && !slices.Contains(similar, name) {
			others = append(others, short)
		}
	}
	slices.SortFunc(others, func(a, b string) int {
		if token.IsExported(a) != token.IsExported(b) {
			if token.IsExported(a) {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	text := fmt.Sprintf("The package %q %s %q.\n", p.importPath, declaresNo, own)
	for i, name := range similar {
		similar[i] = p.declared[name]
	}
	text += list(subject+" declares these symbols with a similar name. "+relativePaths, similar)
	also := ""
	if len(similar) != 0 {
		also = "also "
	}
	if len(others) == 0 {
		return text
	}
	more := ""
	if len(others) > maxOwnerNames {
		more = fmt.Sprintf(" and %d more", len(others)-maxOwnerNames)
		others = others[:maxOwnerNames]
	}
	return text + fmt.Sprintf("%s %sdeclares: %s%s.\n", subject, also, strings.Join(others, ", "), more)
}

// ownersOf reads the files that can declare what the names begin with. Most
// packages have the name of their directory. It reads these first, and the
// others only for names without such a package.
func (v *View) ownersOf(ctx context.Context, names []string, meanings map[string][]string, each eachFile) (*owners, error) {
	found := v.newOwners(meanings)
	names = slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		_, _, qualified := found.cut(name)
		return !qualified
	})
	likely := func(file string) bool {
		return slices.ContainsFunc(names, func(name string) bool {
			qualifier, _, _ := found.cut(name)
			return filepath.Base(filepath.Dir(file)) == path.Base(qualifier)
		})
	}
	for _, keep := range []func(string) bool{likely, func(string) bool { return true }} {
		if len(names) == 0 {
			break
		}
		if err := each(ctx, keep, func(file string, content []byte) { found.add(file, content, names) }); err != nil {
			return nil, err
		}
		names = slices.DeleteFunc(names, func(name string) bool { return len(found.packages[name]) != 0 })
	}
	return found, nil
}

// inOwners tells what the packages and types of names declare that the engine
// does not know. Without the time for it, the answer has only the error.
func (l *LeftOut) inOwners(ctx context.Context, read Read, wanted missing, several bool) (string, error) {
	names := wanted.names
	if len(names) == 0 || !l.complete {
		return "", nil
	}
	limited, cancel := context.WithTimeout(ctx, maxElsewhereTime)
	defer cancel()
	found, err := l.view.ownersOf(limited, names, wanted.meanings(), func(ctx context.Context, keep func(string) bool, visit func(string, []byte)) error {
		var files []string
		for file, known := range l.files {
			if known.out == nil && keep(file) {
				files = append(files, file)
			}
		}
		return read(ctx, files, visit)
	})
	if err != nil {
		if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = nil
		}
		return "", err
	}
	return found.describeAll(names, several), nil
}

func (o *owners) describeAll(names []string, several bool) string {
	var text strings.Builder
	for _, name := range names {
		hint := o.describe(name)
		if hint != "" && several {
			hint = name + ": " + hint
		}
		text.WriteString(hint)
	}
	return text.String()
}

// notFound is the end of a partial answer without some names. It returns an
// empty text if none of the names has an answer and one of them can belong to
// a dependency, which only the loaded project knows.
func (v *View) notFound(ctx context.Context, tree *sources, absent []string, meanings map[string][]string, none bool) (string, error) {
	if len(absent) == 0 {
		return "", nil
	}
	found := v.newOwners(meanings)
	if err := tree.each(ctx, func(file watch.GoFile, content []byte) {
		if v.selected(file.Path, content) {
			found.add(file.Path, content, absent)
		}
	}); err != nil {
		return "", err
	}
	if none && slices.ContainsFunc(absent, func(name string) bool {
		_, _, qualified := found.cut(name)
		known, _ := found.of(name)
		return qualified && (len(known) == 0 || found.imported[name])
	}) {
		return "", nil
	}
	return fmt.Sprintf(notInSources+"%s.\n", strings.Join(absent, ", ")) + found.describeAll(absent, len(absent) > 1), nil
}
