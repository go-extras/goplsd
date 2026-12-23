package sourceview

import (
	"bytes"
	"cmp"
	"context"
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
// result has an empty setting if none is known. An error means that the time
// was not enough for all combinations.
func (v *View) explain(ctx context.Context, file string, content []byte) (*variant, error) {
	expression := buildConstraint(content)
	systems, architectures := otherPlatforms(file, content, expression)
	tags := tagVariants(v.Build.BuildTags, mentionedTags(expression))
	cgo := []bool{v.Build.CgoEnabled, !v.Build.CgoEnabled}
	// The first combinations differ least from the view.
	for _, group := range []struct {
		tags                   [][]string
		cgo                    []bool
		systems, architectures []string
	}{
		{tags: tags},
		{cgo: cgo},
		{tags: tags, architectures: architectures},
		{tags: tags, cgo: cgo, systems: systems},
		{tags: tags, cgo: cgo, systems: systems, architectures: architectures},
	} {
		if len(group.cgo) == 0 {
			group.cgo = cgo[:1]
		}
		if len(group.tags) == 0 {
			group.tags = [][]string{v.Build.BuildTags}
		}
		if len(group.systems) == 0 {
			group.systems = []string{v.Build.GOOS}
		}
		if len(group.architectures) == 0 {
			group.architectures = []string{v.Build.GOARCH}
		}
		target := v.Build
		for _, target.BuildTags = range group.tags {
			for _, target.CgoEnabled = range group.cgo {
				for _, target.GOOS = range group.systems {
					for _, target.GOARCH = range group.architectures {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
						if (&View{Build: target}).selected(file, content) {
							return &variant{build: target, setting: v.setting(target)}, nil
						}
					}
				}
			}
		}
	}
	return &variant{}, nil
}

// otherPlatforms returns the systems and architectures to try. If neither the
// constraint nor the name of a file has one, no other one selects it.
func otherPlatforms(file string, content []byte, expression constraint.Expr) (systems, architectures []string) {
	if expression == nil && bytes.Contains(content, []byte("+build")) {
		return knownSystems, knownArchitectures
	}
	mentioned := strings.FieldsFunc(strings.TrimSuffix(filepath.Base(file), ".go"), func(r rune) bool { return r == '_' })
	mentioned = append(mentioned, constraintTags(expression, nil)...)
	for _, tag := range mentioned {
		if tag == "unix" || slices.Contains(knownSystems, tag) {
			systems = knownSystems
		}
		if slices.Contains(knownArchitectures, tag) {
			architectures = knownArchitectures
		}
	}
	return systems, architectures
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

// buildConstraint returns the //go:build expression of a file, if it has one.
func buildConstraint(content []byte) constraint.Expr {
	for line := range strings.Lines(string(content)) {
		line = strings.TrimSpace(line)
		if constraint.IsGoBuild(line) {
			expression, err := constraint.Parse(line)
			if err != nil {
				return nil
			}
			return expression
		}
		if line != "" && !strings.HasPrefix(line, "//") && !strings.HasPrefix(line, "/*") && !strings.HasPrefix(line, "*") {
			break
		}
	}
	return nil
}

// mentionedTags returns the tags of a build constraint that a user can set.
func mentionedTags(expression constraint.Expr) []string {
	tags := slices.DeleteFunc(constraintTags(expression, nil), func(tag string) bool {
		return slices.Contains(knownSystems, tag) || slices.Contains(knownArchitectures, tag) || strings.HasPrefix(tag, "go1") ||
			slices.Contains([]string{"unix", "cgo", "gc", "gccgo", "hurd", "zos", "nacl"}, tag)
	})
	slices.Sort(tags)
	tags = slices.Compact(tags)
	return tags[:min(len(tags), maxVariedTags)]
}

func constraintTags(expression constraint.Expr, tags []string) []string {
	switch expression := expression.(type) {
	case *constraint.AndExpr:
		return constraintTags(expression.Y, constraintTags(expression.X, tags))
	case *constraint.OrExpr:
		return constraintTags(expression.Y, constraintTags(expression.X, tags))
	case *constraint.NotExpr:
		return constraintTags(expression.X, tags)
	case *constraint.TagExpr:
		return append(tags, expression.Tag)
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
