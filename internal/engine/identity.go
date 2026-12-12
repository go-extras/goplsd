package engine

import (
	"runtime/debug"
)

// Identity names the engine in backend identities and status: the version
// of the gopls core that this binary embeds, with its fork replacement.
func Identity() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "embedded"
	}
	for _, dep := range info.Deps {
		if dep.Path != "golang.org/x/tools/gopls" {
			continue
		}
		if dep.Replace != nil {
			return "embedded:" + dep.Replace.Path + "@" + dep.Replace.Version
		}
		return "embedded:" + dep.Path + "@" + dep.Version
	}
	return "embedded"
}

// Identity names this factory's engine; see the package-level Identity.
func (f *Factory) Identity() string { return Identity() }
