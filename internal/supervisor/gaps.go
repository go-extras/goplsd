package supervisor

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gocommandguard"
)

const (
	maxGapProblems = 20
	maxGapPackages = 20
	maxGapReason   = 300
)

// Gaps are the packages that the Go command could not load completely.
type Gaps struct {
	report contract.Incomplete
	files  map[string]bool // source files with a problem
	absent []module.Version
	cache  string // GOMODCACHE
	first  error  // the private diagnostic of the first problem
}

// Report describes the gaps for a user. It must not be changed.
func (g *Gaps) Report() *contract.Incomplete {
	if g == nil {
		return nil
	}
	return &g.report
}

// Mentions reports whether a change of the file can close a gap.
func (g *Gaps) Mentions(path string) bool { return g != nil && g.files[path] }

// Repaired reports whether a module that was absent is in the module cache
// now. A download changes nothing in the project itself.
func (g *Gaps) Repaired() bool {
	if g == nil {
		return false
	}
	for _, version := range g.absent {
		path, err := module.EscapePath(version.Path)
		if err != nil {
			continue
		}
		number, err := module.EscapeVersion(version.Version)
		if err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(g.cache, filepath.FromSlash(path)+"@"+number)); err == nil {
			return true
		}
	}
	return false
}

type listedError struct {
	ImportStack []string
	Pos         string
	Err         string
}

type listedPackage struct {
	ImportPath string
	Error      *listedError
	DepsErrors []listedError
	Incomplete bool
	CgoFiles   []string
}

func (p listedPackage) broken() bool {
	return p.Error != nil || len(p.DepsErrors) > 0 || p.Incomplete || p.ImportPath == ""
}

func (p listedPackage) problems() []listedError {
	if p.Error != nil {
		return append([]listedError{*p.Error}, p.DepsErrors...)
	}
	return p.DepsErrors
}

type gapCollector struct {
	gaps     Gaps
	requires map[string]module.Version // the source of each required module path
	seen     map[string]bool
}

func newGapCollector(modules, environment []string) *gapCollector {
	c := &gapCollector{requires: make(map[string]module.Version), seen: make(map[string]bool)}
	c.gaps.files = make(map[string]bool)
	for _, entry := range environment {
		if value, ok := strings.CutPrefix(entry, "GOMODCACHE="); ok {
			c.gaps.cache = value
		}
	}
	for _, root := range modules {
		// #nosec G304 -- Workspace resolution selected this module root.
		data, err := os.ReadFile(filepath.Join(root, "go.mod"))
		if err != nil {
			continue
		}
		file, err := modfile.ParseLax("go.mod", data, nil)
		if err != nil {
			continue
		}
		for _, require := range file.Require {
			c.requires[require.Mod.Path] = require.Mod
		}
		for _, replace := range file.Replace {
			if required, ok := c.requires[replace.Old.Path]; ok && (replace.Old.Version == "" || replace.Old.Version == required.Version) {
				c.requires[replace.Old.Path] = replace.New
			}
		}
	}
	return c
}

func (c *gapCollector) add(root string, pkg listedPackage) {
	c.gaps.report.Affected++
	if len(c.gaps.report.AffectedPackages) < maxGapPackages && pkg.ImportPath != "" {
		c.gaps.report.AffectedPackages = append(c.gaps.report.AffectedPackages, pkg.ImportPath)
	}
	if c.gaps.first == nil {
		detail := ""
		if problems := pkg.problems(); len(problems) > 0 {
			detail = problems[0].Err
		}
		c.gaps.first = packageDiagnostic("package metadata load failed", detail)
	}
	for _, problem := range pkg.problems() {
		// Every dependent package repeats the errors of its dependencies.
		key := problem.Pos + "\x00" + problem.Err
		if c.seen[key] {
			continue
		}
		c.seen[key] = true
		described := c.describe(root, pkg, problem)
		if len(c.gaps.report.Problems) == maxGapProblems {
			c.gaps.report.OmittedProblems++
			continue
		}
		c.gaps.report.Problems = append(c.gaps.report.Problems, described)
	}
}

func (c *gapCollector) describe(root string, pkg listedPackage, listed listedError) contract.PackageProblem {
	problem := contract.PackageProblem{Package: pkg.ImportPath}
	if n := len(listed.ImportStack); n > 0 {
		problem.Package = listed.ImportStack[n-1]
	}
	if name, line, ok := splitPosition(listed.Pos); ok {
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		c.gaps.files[path] = true
		if relative, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(relative) {
			problem.Position = filepath.ToSlash(relative) + ":" + strconv.Itoa(line)
		}
		problem.Import = importAt(path, line)
	}
	required, known := c.required(problem.Import)
	if known {
		problem.Module = required.String()
	}
	switch code := gocommandguard.PackageLoadCode(gocommandguard.PackageLoadError(listed.Err, nil)); {
	case code != contract.CodeModuleInputsUnavailable || problem.Import == "":
		problem.Reason = c.reason(root, listed.Err)
	case strings.Contains(listed.Err, "missing go.sum entry"):
		problem.Reason, problem.Repair = "go.sum has no entry for its module", "go mod tidy"
	case strings.Contains(listed.Err, "module lookup disabled") && known:
		problem.Reason = "its module " + problem.Module + " is not in the module cache"
		problem.Repair = "go mod download " + problem.Module
		c.gaps.absent = append(c.gaps.absent, required)
	default:
		problem.Reason, problem.Repair = "no module in go.mod provides it", "go mod tidy"
	}
	return problem
}

func (c *gapCollector) required(path string) (module.Version, bool) {
	for prefix := path; prefix != "" && prefix != "."; {
		if version, ok := c.requires[prefix]; ok && version.Version != "" {
			return version, true
		}
		index := strings.LastIndexByte(prefix, '/')
		if index < 0 {
			break
		}
		prefix = prefix[:index]
	}
	return module.Version{}, false
}

// reason keeps the words of the Go command, without the directory of the user.
func (c *gapCollector) reason(root, text string) string {
	text, _, _ = strings.Cut(strings.TrimSpace(text), "\n")
	text = strings.ReplaceAll(text, root+string(filepath.Separator), "")
	if c.gaps.cache != "" {
		text = strings.ReplaceAll(text, c.gaps.cache+string(filepath.Separator), "")
	}
	if text == "" {
		return "the Go command cannot load it"
	}
	if len(text) > maxGapReason {
		text = strings.ToValidUTF8(text[:maxGapReason], "") + "..."
	}
	return text
}

func splitPosition(position string) (string, int, bool) {
	fields := strings.Split(position, ":")
	for len(fields) > 1 {
		last := len(fields) - 1
		line, err := strconv.Atoi(fields[last])
		if err != nil {
			return "", 0, false
		}
		// The column follows the line.
		if _, err := strconv.Atoi(fields[last-1]); err == nil && last > 1 {
			fields = fields[:last]
			continue
		}
		return strings.Join(fields[:last], ":"), line, true
	}
	return "", 0, false
}

func importAt(path string, line int) string {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, path, nil, parser.ImportsOnly)
	if file == nil || err != nil && len(file.Imports) == 0 {
		return ""
	}
	for _, spec := range file.Imports {
		if files.Position(spec.Path.Pos()).Line == line {
			name, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return ""
			}
			return name
		}
	}
	return ""
}
