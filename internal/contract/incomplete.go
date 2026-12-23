package contract

import (
	"fmt"
	"strings"
)

// Incomplete describes a project in which some packages cannot be loaded
// completely. The other packages work without a limit.
type Incomplete struct {
	Packages int `json:"packages"` // all packages of the project
	Affected int `json:"affected"` // packages with a problem in themselves or in a dependency
	// AffectedPackages and Problems are bounded. The counts are exact.
	AffectedPackages []string         `json:"affectedPackages"`
	Problems         []PackageProblem `json:"problems"`
	OmittedProblems  int              `json:"omittedProblems,omitempty"`
}

// PackageProblem is one reason. It names files relative to their module.
type PackageProblem struct {
	Package  string `json:"package,omitempty"`  // the package with the problem
	Position string `json:"position,omitempty"` // file:line in it
	Import   string `json:"import,omitempty"`   // the import that cannot be resolved
	Module   string `json:"module,omitempty"`   // the required module and version, if go.mod names it
	Reason   string `json:"reason"`
	Repair   string `json:"repair,omitempty"` // a command that can solve it
}

func (p PackageProblem) String() string {
	where := p.Position
	if where == "" {
		where = p.Package
	}
	var text strings.Builder
	if where != "" {
		text.WriteString(where)
	}
	if p.Import != "" {
		fmt.Fprintf(&text, " imports %s", p.Import)
	}
	if text.Len() > 0 {
		text.WriteString(": ")
	}
	text.WriteString(p.Reason)
	if p.Repair != "" {
		fmt.Fprintf(&text, " (try %s)", p.Repair)
	}
	return text.String()
}

// Short says in one sentence that an answer can miss something.
func (i *Incomplete) Short() string {
	text := fmt.Sprintf("Incomplete project: %d of %d packages are not completely loaded, so results from them can be missing.", i.Affected, i.Packages)
	if len(i.Problems) > 0 && i.Problems[0].Import != "" {
		text += " Unresolved: " + i.Problems[0].Import
		if more := len(i.Problems) + i.OmittedProblems - 1; more > 0 {
			text += fmt.Sprintf(" and %d more", more)
		}
		text += "."
	}
	return text
}

// Explain adds the reasons and the packages that depend on them.
func (i *Incomplete) Explain() string {
	const shown = 5
	var text strings.Builder
	fmt.Fprintf(&text, "Incomplete project: %d of %d packages are not completely loaded, so results from them can be missing.", i.Affected, i.Packages)
	for n, problem := range i.Problems {
		if n == shown {
			break
		}
		text.WriteString("\n- " + problem.String())
	}
	if more := len(i.Problems) + i.OmittedProblems - shown; more > 0 {
		fmt.Fprintf(&text, "\n- and %d more problems", more)
	}
	if names := i.AffectedPackages; len(names) > 0 {
		names = names[:min(len(names), shown)]
		text.WriteString("\nAffected packages: " + strings.Join(names, ", "))
		if more := i.Affected - len(names); more > 0 {
			fmt.Fprintf(&text, " and %d more", more)
		}
	}
	return text.String()
}
