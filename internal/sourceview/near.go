package sourceview

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/watch"
)

// minNear is the length of a name in bytes. A shorter one is like too many.
const minNear = 3

// near collects the declarations that a name probably means if no file has
// exactly this name. The rules are those of the engine.
type near struct {
	folded    []place // the name in another case, or without its type
	elsewhere []place // exactly the name, but in another package
}

// add takes the declarations of a file.
func (n *near) add(file *sourceFile, importPath, name string) {
	qualifier, own, qualified := cutQualifier(name)
	pkg := file.syntax.Name.Name
	inPackage := qualified && (qualifier == pkg || qualifier == importPath || strings.HasSuffix(importPath, "/"+qualifier))
	inType := !strings.Contains(qualifier, "/") && token.IsExported(qualifier)
	for _, declared := range symbols(file.syntax) {
		wanted := name
		if inPackage {
			wanted = own
		}
		p := place{symbol: declared, sourceFile: file, importPath: importPath}
		switch {
		case strings.EqualFold(wanted, declared.name) || !strings.Contains(wanted, ".") && strings.EqualFold(wanted, lastName(declared.name)):
			n.folded = append(n.folded, p)
		case qualified && !inPackage && !inType && own == declared.name && !isTest(file.path):
			n.elsewhere = append(n.elsewhere, p)
		}
	}
}

// closest returns the few declarations to show. Those in the directory of the
// file of the call come first.
func (n *near) closest(file string) []place {
	for _, found := range [][]place{n.folded, n.elsewhere} {
		found = only(found, func(p place) bool { return file != "" && filepath.Dir(p.path) == filepath.Dir(file) })
		found = only(found, func(p place) bool { return !strings.Contains(p.name, ".") })
		if len(found) > maxSameName {
			return nil
		}
		if len(found) != 0 {
			slices.SortFunc(found, func(a, b place) int { return cmp.Or(cmp.Compare(a.path, b.path), cmp.Compare(a.at, b.at)) })
			return found
		}
	}
	return nil
}

// only returns the places that match, or all of them if none does.
func only(found []place, match func(place) bool) []place {
	matching := slices.DeleteFunc(slices.Clone(found), func(p place) bool { return !match(p) })
	if len(matching) == 0 {
		return found
	}
	return matching
}

// qualifiedName returns lib.T.Method.
func (p place) qualifiedName() string { return p.syntax.Name.Name + "." + p.name }

// insteadOf introduces the declarations that a partial answer has in place of
// a name. Outcome.instead reads it.
func insteadOf(name string, found []place) string {
	names := make([]string, len(found))
	for i, p := range found {
		names[i] = p.qualifiedName()
	}
	matches := "match is "
	if len(names) > 1 {
		matches = "matches are "
	}
	return fmt.Sprintf("There is no symbol %s in the workspace, as far as the source files show. The closest %s%s:\n", name, matches, strings.Join(names, ", "))
}

var closestMatches = regexp.MustCompile(`no symbol (\S+) in the workspace[^.\n]*\. The closest match(?:es are| is) ([^\n]+):`)

// instead returns the names that an answer has in place of some that do not
// exist.
func (o Outcome) instead() map[string][]string {
	found := make(map[string][]string)
	for _, text := range o.Texts {
		for _, match := range closestMatches.FindAllStringSubmatch(text, -1) {
			found[match[1]] = strings.Split(match[2], ", ")
		}
	}
	return found
}

// unfound is what the source files say about names that they do not declare.
type unfound struct {
	names  []string           // without a close match
	near   map[string][]place // for the others
	owners *owners

	// unclear reports that one of the names can belong to a dependency, which
	// only the loaded project knows.
	unclear bool
}

// notFound looks for what the absent names mean. The file of the call can be
// empty.
func (v *View) notFound(ctx context.Context, tree *sources, absent []string, file string, meanings map[string][]string) (unfound, error) {
	result := unfound{near: make(map[string][]place), owners: v.newOwners(meanings)}
	if len(absent) == 0 {
		return result, nil
	}
	var mu sync.Mutex
	nearby := make(map[string]*near)
	meant := make(map[string]string)
	for _, name := range absent {
		nearby[name], meant[name] = new(near), name
		if meaning := meanings[name]; len(meaning) != 0 {
			meant[name] = meaning[0]
		}
	}
	if err := tree.each(ctx, func(file watch.GoFile, content []byte) {
		if !v.selected(file.Path, content) {
			return
		}
		result.owners.add(file.Path, content, absent)
		importPath, ok := v.importPath(filepath.Dir(file.Path))
		folded := bytes.ToLower(content)
		wanted := slices.DeleteFunc(slices.Clone(absent), func(name string) bool {
			last := lastName(name)
			return len(last) < minNear || !bytes.Contains(folded, []byte(strings.ToLower(last)))
		})
		if !ok || len(wanted) == 0 {
			return
		}
		parsed := parse(file.Path, content)
		if parsed == nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, name := range wanted {
			nearby[name].add(parsed, importPath, meant[name])
		}
	}); err != nil {
		return unfound{}, err
	}
	for _, name := range absent {
		_, _, qualified := result.owners.cut(name)
		known, _ := result.owners.of(name)
		if qualified && (len(known) == 0 || result.owners.imported[name]) {
			result.unclear = true
			result.names = append(result.names, name)
			continue
		}
		if found := nearby[name].closest(file); len(found) != 0 {
			result.near[name] = found
			continue
		}
		result.names = append(result.names, name)
	}
	return result, nil
}

// text is the end of a partial answer without some names.
func (u unfound) text() string {
	if len(u.names) == 0 {
		return ""
	}
	return fmt.Sprintf(notInSources+"%s.\n", strings.Join(u.names, ", ")) + u.owners.describeAll(u.names, len(u.names)+len(u.near) > 1)
}
