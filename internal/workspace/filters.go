package workspace

import (
	"os"
	slashpath "path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/project"
)

// belowProject returns the path of root in the directory of its project, with
// slashes. The project's settings are for that directory, but another module of
// the project has a context of its own. In a linked worktree, it is the
// counterpart of the project's directory.
func belowProject(p project.Project, root string) string {
	base := p.ResolvedRoot
	registered, checkout := CheckoutOf(base), CheckoutOf(root)
	if registered != "" && checkout != "" && registered != checkout {
		if info, err := os.Lstat(filepath.Join(checkout, ".git")); err == nil && info.Mode().IsRegular() {
			if relative, err := filepath.Rel(registered, base); err == nil {
				base = filepath.Join(checkout, relative)
			}
		}
	}
	if base == "" || !Contains(base, root) {
		return "."
	}
	relative, err := filepath.Rel(base, root)
	if err != nil {
		return "."
	}
	return filepath.ToSlash(relative)
}

// filtersBelow returns directory filters for a directory below the one that
// they are written for. A filter can select this directory itself, a part of
// it, or nothing in it.
func filtersBelow(filters []string, directory string) []string {
	below := []string{}
	for _, filter := range filters {
		operator, pattern := filter[:1], strings.Trim(filepath.ToSlash(filter[1:]), "/")
		rests, all := patternBelow(pattern, strings.Split(directory, "/"))
		if all {
			below = below[:0] // No earlier filter matters.
			if operator == "-" {
				below = append(below, operator)
			}
			continue
		}
		for _, rest := range rests {
			below = append(below, operator+rest)
		}
	}
	return below
}

// patternBelow returns what is left of a pattern after the names of a
// directory. A pattern that ends before selects everything in the directory.
func patternBelow(pattern string, names []string) (rests []string, all bool) {
	if pattern == "" {
		return nil, true
	}
	elements := strings.Split(pattern, "/")
	matches := func(at int, name string) bool {
		matched, err := slashpath.Match(elements[at], name)
		return err == nil && matched || elements[at] == name
	}
	positions := []int{0}
	for _, name := range names {
		var next []int
		for _, at := range positions {
			if elements[at] == "**" {
				next = append(next, at)
				at++
			}
			if at == len(elements) || matches(at, name) && at+1 == len(elements) {
				return nil, true
			}
			if matches(at, name) {
				next = append(next, at+1)
			}
		}
		slices.Sort(next)
		positions = slices.Compact(next)
	}
	for _, at := range positions {
		rests = append(rests, strings.Join(elements[at:], "/"))
	}
	return rests, false
}
