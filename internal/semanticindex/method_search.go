package semanticindex

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// methodSearch says which uses are references of a queried method. It
// reproduces the two searches of the pinned gopls, whose scopes differ.
//
// The cross-package search starts from the candidates: the package-level
// named types of workspace packages that correspond to the receiver of the
// queried method. A method that a candidate declares or embeds is a target.
// Its uses count in each workspace package that depends on a candidate's
// package or on the declaring package of the queried method. In the package
// that declares the target itself they count when that package has a
// candidate.
//
// The local search looks only at the declaring package of the queried method
// and its test variant. It compares each use there by the type that declares
// the used method, whether or not that method is a target. For a method of a
// dependency it has no package to search: references are uses in workspace
// packages.
type methodSearch struct {
	symbol string // the queried method
	// declares holds the variants of the declaring package that contain the
	// declaration of the method.
	declares map[string]struct{}
	// crossPackage is false for a method that gopls cannot name in another
	// package: an unexported one, one without an object path, and one
	// selected on an instance of a generic type.
	crossPackage bool
	targets      map[string]struct{}
	// candidates holds the packages that have a candidate, and dependents
	// those that depend on one of them or on a variant in declares.
	candidates, dependents map[string]struct{}
	// local holds the corresponding methods of each package that the local
	// search visits.
	local map[string]map[string]struct{}
}

// counts reports whether the uses of symbol in the named workspace package,
// whose canonical path is given, are references of the queried method
// without the local search.
func (m *methodSearch) counts(name, path, symbol string) bool {
	if !m.crossPackage {
		_, declares := m.declares[name]
		return declares && symbol == m.symbol
	}
	if symbol == m.symbol {
		return true
	}
	if _, target := m.targets[symbol]; !target {
		return false
	}
	scope := m.dependents
	if symbolPackage(symbol) == path {
		scope = m.candidates
	}
	_, searched := scope[name]
	return searched
}

// references returns the uses in the named package that are references of the
// queried method.
func (m *methodSearch) references(name, path string, facts factIndex) []Span {
	var result []Span
	for symbol := range m.targets {
		if m.counts(name, path, symbol) {
			result = append(result, facts.references(symbol)...)
		}
	}
	for symbol := range m.local[name] {
		if !m.counts(name, path, symbol) {
			result = append(result, facts.references(symbol)...)
		}
	}
	return result
}

// symbolPackage returns the canonical path of the package that declares the
// object that symbol names.
func symbolPackage(symbol string) string {
	path, _, _ := strings.Cut(symbol, "\x00")
	return path
}

// searchedPackage is a workspace package with facts.
type searchedPackage struct {
	name, path string
	facts      factIndex
	// method is the queried method in a variant of its declaring package.
	// The test files of a package can add methods to its types.
	method methodFact
}

// searchMethod finds the methods that correspond to the method that symbol
// names, and the packages where their uses count. from is the workspace
// package that contains the queried identifier, and instantiated says that
// the identifier selects the method of an instance of a generic type. The
// result is nil when symbol names no method, or an instance of a method that
// a dependency without facts declares: only the uses of symbol itself count
// then. The search fails with ErrUnsupported when the index cannot prove the
// result of the pinned gopls.
func (s *snapshot) searchMethod(ctx context.Context, symbol, from string, instantiated bool) (*methodSearch, error) {
	search := &methodSearch{
		symbol: symbol, declares: make(map[string]struct{}), targets: map[string]struct{}{symbol: {}},
		candidates: make(map[string]struct{}), local: make(map[string]map[string]struct{}),
	}
	declaringPath := symbolPackage(symbol)
	var packages, declaring []searchedPackage
	var withoutFacts []string
	declared := make(map[string]methodFact)
	s.eachPackage(func(name string, pkg binding) bool {
		unit := searchedPackage{name: name, path: pkg.canonicalPath(name), facts: pkg.artifact.facts}
		if unit.facts == nil {
			if unit.path == declaringPath {
				withoutFacts = append(withoutFacts, name)
			}
			return ctx.Err() == nil
		}
		declares := false
		if unit.path == declaringPath {
			if unit.method, declares = unit.facts.methodFacts().method(symbol); declares {
				declared[name] = unit.method
				search.declares[name] = struct{}{}
			}
		}
		if pkg.workspace {
			packages = append(packages, unit)
			if declares {
				declaring = append(declaring, unit)
			}
		}
		return ctx.Err() == nil
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(declared) == 0 {
		// The index keeps no facts of a dependency that it loads from its
		// compiler export.
		if instantiated || !methodSymbol(symbol) {
			return nil, nil
		}
		fact, err := s.dependencyMethod(ctx, symbol)
		if err != nil {
			return nil, err
		}
		declared[declaringPath] = fact
	}
	if _, ordinary := declared[declaringPath]; ordinary {
		// A variant that exists only for the tests of another package has
		// the files of the ordinary package. It may have no facts.
		for _, name := range withoutFacts {
			search.declares[name] = struct{}{}
		}
	}
	method := s.methodSeenFrom(from, declaringPath, declared)
	search.crossPackage = !instantiated && !strings.Contains(symbol, localSymbol) && method.descriptor.exported()
	reason := firstMethodRefusal(method.descriptor.refusal, method.receiver.refusal)
	var undecided map[string]methodRefusal
	if reason == methodSupported {
		undecided, reason = search.findCandidates(ctx, method, packages, declaring)
	}
	if reason == methodSupported && search.crossPackage {
		roots := maps.Clone(search.candidates)
		maps.Copy(roots, search.declares)
		search.dependents = s.imports.dependents(roots)
	}
	if reason == methodSupported {
		reason = search.searchDeclaring(declaring)
	}
	if reason == methodSupported {
		reason = search.undecidedCandidates(packages, undecided)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reason != methodSupported {
		return nil, fmt.Errorf("%w: method correspondence cannot prove %s", ErrUnsupported, reason)
	}
	return search, nil
}

// methodSeenFrom returns the method as the package from sees it: in the test
// variant of the declaring package when from is that variant or depends on
// it, and otherwise in the ordinary package. Only a method of a test file has
// no ordinary package. The other variants have the files of the ordinary one.
func (s *snapshot) methodSeenFrom(from, path string, declared map[string]methodFact) methodFact {
	variant := path + " [" + path + ".test]"
	augmented, tested := declared[variant]
	ordinary, found := declared[path]
	if !found {
		if tested {
			return augmented
		}
		return declared[slices.Min(slices.Collect(maps.Keys(declared)))]
	}
	if tested && from != path {
		_, depends := s.imports.dependents(map[string]struct{}{variant: {}})[from]
		if depends || from == variant {
			return augmented
		}
	}
	return ordinary
}

// findCandidates collects the targets and the packages that have a
// candidate. For a method without a cross-package search the targets only
// say which interface uses of the declaring package a candidate covers, so
// it skips the methods that this package does not use, and an undecided
// candidate covers nothing.
//
// A candidate may select the queried method itself, through embedding. It
// adds no target, so when the index cannot decide it, the result may still be
// certain. findCandidates returns the packages of such candidates.
func (m *methodSearch) findCandidates(ctx context.Context, method methodFact, packages, declaring []searchedPackage) (map[string]methodRefusal, methodRefusal) {
	undecided := make(map[string]methodRefusal)
	for _, pkg := range packages {
		if ctx.Err() != nil {
			break
		}
		var accepts func(string) bool
		if !m.crossPackage {
			accepts = func(symbol string) bool { return usedIn(declaring, symbol) }
		}
		found := pkg.facts.methodFacts().candidates(method, accepts)
		for _, symbol := range found.symbols {
			m.targets[symbol] = struct{}{}
		}
		if !m.crossPackage {
			continue
		}
		if found.refusal != methodSupported {
			return nil, found.refusal
		}
		if len(found.symbols) != 0 {
			m.candidates[pkg.name] = struct{}{}
		} else if found.undecidedSelected != methodSupported {
			undecided[pkg.name] = found.undecidedSelected
		}
	}
	return undecided, methodSupported
}

func usedIn(packages []searchedPackage, symbol string) bool {
	for _, pkg := range packages {
		if len(pkg.facts.references(symbol)) != 0 {
			return true
		}
	}
	return false
}

// searchDeclaring performs the local search in the variants of the declaring
// package.
func (m *methodSearch) searchDeclaring(declaring []searchedPackage) methodRefusal {
	// A type parameter or a function-local type makes its methods targets of
	// the local search, so a use through it needs no other candidate.
	covered := maps.Clone(m.targets)
	var accepts func(string) bool
	if !m.crossPackage {
		accepts = func(symbol string) bool { return usedIn(declaring, symbol) }
	}
	for _, pkg := range declaring {
		if reason := firstMethodRefusal(pkg.method.descriptor.refusal, pkg.method.receiver.refusal); reason != methodSupported {
			return reason
		}
		found, reason := pkg.facts.methodFacts().localCorresponding(pkg.method, accepts)
		if reason != methodSupported {
			return reason
		}
		m.addLocal(pkg.name, found)
		for _, symbol := range found {
			covered[symbol] = struct{}{}
		}
	}
	for _, pkg := range declaring {
		methods := pkg.facts.methodFacts()
		counted := func(symbol string) bool { return m.counts(pkg.name, pkg.path, symbol) }
		found, reason := methods.interfaceUseTargets(pkg.method, covered, counted)
		if reason != methodSupported {
			return reason
		}
		m.addLocal(pkg.name, found)
		found, reason = methods.concreteUseTargets(pkg.method, counted)
		if reason != methodSupported {
			return reason
		}
		m.addLocal(pkg.name, found)
		found, reason = methods.declaredCorresponding(pkg.method, func(symbol string) bool {
			return !counted(symbol) && len(pkg.facts.references(symbol)) != 0
		})
		if reason != methodSupported {
			return reason
		}
		m.addLocal(pkg.name, found)
	}
	return methodSupported
}

func (m *methodSearch) addLocal(name string, symbols []string) {
	if m.local[name] == nil {
		m.local[name] = make(map[string]struct{})
	}
	for _, symbol := range symbols {
		m.local[name][symbol] = struct{}{}
	}
}

// undecidedCandidates returns the refusal of a package in undecided when the
// result depends on it: the package uses a target that it declares, and
// without a candidate there those uses do not count.
func (m *methodSearch) undecidedCandidates(packages []searchedPackage, undecided map[string]methodRefusal) methodRefusal {
	for _, pkg := range packages {
		reason := undecided[pkg.name]
		if reason == methodSupported {
			continue
		}
		for symbol := range m.targets {
			_, local := m.local[pkg.name][symbol]
			if symbolPackage(symbol) == pkg.path && !local && !m.counts(pkg.name, pkg.path, symbol) && len(pkg.facts.references(symbol)) != 0 {
				return reason
			}
		}
	}
	return methodSupported
}
