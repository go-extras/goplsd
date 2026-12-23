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
	"golang.org/x/mod/semver"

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
	Dir        string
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
	modules  []string
	requires map[string]requirements // by module root
	seen     map[string]bool
}

func newGapCollector(modules, environment []string) *gapCollector {
	c := &gapCollector{modules: modules, requires: make(map[string]requirements), seen: make(map[string]bool)}
	c.gaps.files = make(map[string]bool)
	var work string
	for _, entry := range environment {
		if value, ok := strings.CutPrefix(entry, "GOMODCACHE="); ok {
			c.gaps.cache = value
		}
		if value, ok := strings.CutPrefix(entry, "GOWORK="); ok {
			work = value
		}
	}
	if work != "" && work != "off" {
		// The modules of a workspace share one build list.
		shared := requirementsOf(modules, work)
		for _, root := range modules {
			c.requires[root] = shared
		}
		return c
	}
	for _, root := range modules {
		c.requires[root] = requirementsOf([]string{root}, "")
	}
	return c
}

// requirements has the source of each required module path. A replacement by a
// directory has no version.
type requirements map[string]module.Version

// requirementsOf selects the highest required version, as the Go command does.
// The go.mod file of a module lists its indirect requirements too.
func requirementsOf(modules []string, work string) requirements {
	selected := make(requirements)
	var replaces []*modfile.Replace
	if work != "" {
		// #nosec G304 -- Workspace resolution selected this file.
		if data, err := os.ReadFile(work); err == nil {
			if file, err := modfile.ParseWork(work, data, nil); err == nil {
				replaces = file.Replace // they take precedence
			}
		}
	}
	for _, root := range modules {
		// #nosec G304 -- Workspace resolution selected this module root.
		data, err := os.ReadFile(filepath.Join(root, "go.mod"))
		if err != nil {
			continue
		}
		file, err := modfile.Parse("go.mod", data, nil)
		if err != nil {
			continue
		}
		for _, require := range file.Require {
			if known, ok := selected[require.Mod.Path]; !ok || semver.Compare(known.Version, require.Mod.Version) < 0 {
				selected[require.Mod.Path] = require.Mod
			}
		}
		replaces = append(replaces, file.Replace...)
	}
	for path, version := range selected {
		for _, replace := range replaces {
			if replace.Old == version || replace.Old == (module.Version{Path: path}) {
				selected[path] = replace.New
				break
			}
		}
	}
	return selected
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
		path, line := c.locate(root, problem.Pos)
		if c.moduleOf(path) == "" {
			// The problem is in another module or has no position. Any change
			// in a dependent package can be the repair.
			c.watch(pkg.Dir)
		}
		// Every dependent package repeats the errors of its dependencies.
		key := path + ":" + strconv.Itoa(line) + "\x00" + problem.Err
		if c.seen[key] {
			continue
		}
		c.seen[key] = true
		described := c.describe(root, path, line, pkg, problem)
		if len(c.gaps.report.Problems) == maxGapProblems {
			c.gaps.report.OmittedProblems++
			continue
		}
		c.gaps.report.Problems = append(c.gaps.report.Problems, described)
	}
}

// locate returns the absolute file and the line of a problem.
func (c *gapCollector) locate(root, position string) (string, int) {
	name, line, ok := splitPosition(position)
	if !ok {
		return "", 0
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(root, name)
	}
	return name, line
}

// moduleOf is the root of the nearest module of the project with this file.
func (c *gapCollector) moduleOf(path string) string {
	var nearest string
	for _, root := range c.modules {
		if relative, err := filepath.Rel(root, path); path != "" && err == nil && filepath.IsLocal(relative) && len(root) > len(nearest) {
			nearest = root
		}
	}
	return nearest
}

func (c *gapCollector) watch(dir string) {
	if dir == "" || c.seen[dir] {
		return
	}
	c.seen[dir] = true
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".go") {
			c.gaps.files[filepath.Join(dir, entry.Name())] = true
		}
	}
}

func (c *gapCollector) describe(root, path string, line int, pkg listedPackage, listed listedError) contract.PackageProblem {
	problem := contract.PackageProblem{Package: pkg.ImportPath}
	if n := len(listed.ImportStack); n > 0 {
		problem.Package = listed.ImportStack[n-1]
	}
	if path != "" {
		c.gaps.files[path] = true
		if owner := c.moduleOf(path); owner != "" {
			relative, err := filepath.Rel(owner, path)
			if err == nil {
				problem.Position = filepath.ToSlash(relative) + ":" + strconv.Itoa(line)
			}
		}
		problem.Import = importAt(path, line)
	}
	required, declared := c.requires[root].find(problem.Import)
	known := required.Version != ""
	if known {
		problem.Module = required.String()
	}
	switch code := gocommandguard.PackageLoadCode(gocommandguard.PackageLoadError(listed.Err, nil)); {
	case code != contract.CodeModuleInputsUnavailable || problem.Import == "":
		problem.Reason = c.reason(root, listed.Err)
	case strings.Contains(listed.Err, "missing go.sum entry"):
		problem.Reason, problem.Repair = strings.TrimSpace("go.sum has no entry for its module "+problem.Module), "go mod tidy"
	case strings.Contains(listed.Err, "module lookup disabled") && known:
		problem.Reason = "its module " + problem.Module + " is not in the module cache"
		problem.Repair = "go mod download " + problem.Module
		c.gaps.absent = append(c.gaps.absent, required)
	case declared:
		problem.Reason = c.reason(root, listed.Err)
	default:
		problem.Reason, problem.Repair = "no module in go.mod provides it", "go mod tidy"
	}
	return problem
}

// find returns the module that provides an import path.
func (r requirements) find(path string) (module.Version, bool) {
	for prefix := path; prefix != "" && prefix != "."; {
		if version, ok := r[prefix]; ok {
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
	for _, other := range c.modules {
		text = strings.ReplaceAll(text, other+string(filepath.Separator), "")
	}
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
