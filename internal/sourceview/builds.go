package sourceview

import (
	"cmp"
	"go/build"
	"go/build/constraint"
	"math/bits"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Common targets come first, so that a file for every Unix system is explained
// with Linux.
var (
	knownSystems = []string{"linux", "darwin", "windows", "freebsd", "netbsd", "openbsd", "dragonfly", "solaris", "illumos", "aix",
		"android", "ios", "js", "wasip1", "plan9"}
	knownArchitectures = []string{"amd64", "arm64", "386", "arm", "wasm", "riscv64", "ppc64le", "ppc64", "s390x", "loong64",
		"mips", "mipsle", "mips64", "mips64le"}
)

// maxVariedTags bounds the combinations of build tags that explain a file.
const maxVariedTags = 6

// A variant is a build that differs from the one of the view.
type variant struct {
	build build.Context
	// setting describes the difference as the settings of a Go command, such as
	// "GOOS=linux" or "-tags=integration".
	setting string
}

// explain finds a build that selects a file which the view leaves out. The
// result has an empty setting if none is known.
func (v *View) explain(file string, content []byte) *variant {
	selects := func(target build.Context) bool { return (&View{Build: target}).selected(file, content) }
	try := func(system, architecture string, cgo bool, tags []string) (*variant, bool) {
		target := v.Build
		target.GOOS, target.GOARCH, target.CgoEnabled, target.BuildTags = system, architecture, cgo, tags
		if !selects(target) {
			return nil, false
		}
		return &variant{build: target, setting: v.setting(target)}, true
	}
	system, architecture, cgo, tags := v.Build.GOOS, v.Build.GOARCH, v.Build.CgoEnabled, v.Build.BuildTags
	varied := tagVariants(tags, mentionedTags(content))
	for _, tags := range varied {
		if found, ok := try(system, architecture, cgo, tags); ok {
			return found
		}
	}
	if found, ok := try(system, architecture, !cgo, tags); ok {
		return found
	}
	for _, other := range knownArchitectures {
		if found, ok := try(system, other, cgo, tags); ok {
			return found
		}
	}
	for _, tags := range varied {
		for _, cgo := range []bool{cgo, !cgo} {
			for _, other := range knownSystems {
				if found, ok := try(other, architecture, cgo, tags); ok {
					return found
				}
			}
		}
	}
	for _, otherSystem := range knownSystems {
		for _, other := range knownArchitectures {
			if found, ok := try(otherSystem, other, cgo, tags); ok {
				return found
			}
		}
	}
	return &variant{}
}

func (v *View) setting(target build.Context) string {
	var settings []string
	if target.GOOS != v.Build.GOOS {
		settings = append(settings, "GOOS="+target.GOOS)
	}
	if target.GOARCH != v.Build.GOARCH {
		settings = append(settings, "GOARCH="+target.GOARCH)
	}
	if target.CgoEnabled != v.Build.CgoEnabled {
		value := "0"
		if target.CgoEnabled {
			value = "1"
		}
		settings = append(settings, "CGO_ENABLED="+value)
	}
	if !slices.Equal(target.BuildTags, v.Build.BuildTags) {
		settings = append(settings, "-tags="+strings.Join(target.BuildTags, ","))
	}
	return strings.Join(settings, " ")
}

// mentionedTags returns the tags of a build constraint that a user can set.
func mentionedTags(content []byte) (tags []string) {
	for line := range strings.Lines(string(content)) {
		line = strings.TrimSpace(line)
		if constraint.IsGoBuild(line) {
			expression, err := constraint.Parse(line)
			if err != nil {
				return nil
			}
			tags = collectTags(expression, nil)
			break
		}
		if line != "" && !strings.HasPrefix(line, "//") && !strings.HasPrefix(line, "/*") && !strings.HasPrefix(line, "*") {
			break
		}
	}
	slices.Sort(tags)
	tags = slices.Compact(tags)
	return tags[:min(len(tags), maxVariedTags)]
}

func collectTags(expression constraint.Expr, tags []string) []string {
	switch expression := expression.(type) {
	case *constraint.AndExpr:
		return collectTags(expression.Y, collectTags(expression.X, tags))
	case *constraint.OrExpr:
		return collectTags(expression.Y, collectTags(expression.X, tags))
	case *constraint.NotExpr:
		return collectTags(expression.X, tags)
	case *constraint.TagExpr:
		tag := expression.Tag
		if !slices.Contains(knownSystems, tag) && !slices.Contains(knownArchitectures, tag) && !strings.HasPrefix(tag, "go1") &&
			!slices.Contains([]string{"unix", "cgo", "gc", "gccgo", "hurd", "zos", "nacl"}, tag) {
			return append(tags, tag)
		}
	}
	return tags
}

// tagVariants returns the lists of tags that differ from the current one in
// some of the mentioned tags, starting with the smallest difference.
func tagVariants(current, mentioned []string) [][]string {
	changes := make([]uint, 1<<len(mentioned))
	for i := range changes {
		changes[i] = uint(i) // #nosec G115 -- the index is below 1<<maxVariedTags.
	}
	slices.SortStableFunc(changes, func(a, b uint) int { return cmp.Compare(bits.OnesCount(a), bits.OnesCount(b)) })
	variants := make([][]string, 0, len(changes))
	for _, change := range changes {
		tags := slices.Clone(current)
		for i, tag := range mentioned {
			if change&(1<<i) == 0 {
				continue
			}
			if index := slices.Index(tags, tag); index >= 0 {
				tags = slices.Delete(tags, index, index+1)
			} else {
				tags = append(tags, tag)
			}
		}
		variants = append(variants, tags)
	}
	return variants
}

// packageFile reports whether "./..." looks at the directory and the name of a
// file. The caller checks for nested modules.
func (v *View) packageFile(file string) bool {
	if name := filepath.Base(file); !strings.HasSuffix(name, ".go") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return false
	}
	module, ok := v.module(filepath.Dir(file))
	if !ok {
		return false
	}
	relative, err := filepath.Rel(module.Directory, filepath.Dir(file))
	return err == nil && !slices.ContainsFunc(strings.Split(path.Clean(filepath.ToSlash(relative)), "/"), func(name string) bool {
		return name == "testdata" || name == "vendor" || name != "." && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_"))
	})
}
