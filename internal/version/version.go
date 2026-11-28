// Package version describes the executable without reading user configuration.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Release builds may set these values using go build -ldflags -X.
var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

// Info identifies the application and toolchain used to build it.
type Info struct {
	Version    string
	Revision   string
	SourceDate string
	GoVersion  string
	Platform   string
	Modified   bool
}

// Current reads the metadata embedded by the Go toolchain. Linker-supplied
// release metadata takes precedence over the checkout's revision and source
// timestamp. The source timestamp is not the time the binary was compiled.
func Current() Info {
	info := Info{
		Version:    version,
		Revision:   commit,
		SourceDate: date,
		GoVersion:  runtime.Version(),
		Platform:   runtime.GOOS + "/" + runtime.GOARCH,
	}
	build, ok := debug.ReadBuildInfo()
	if !ok {
		return info
	}
	if info.Version == "dev" && build.Main.Version != "" && build.Main.Version != "(devel)" {
		info.Version = build.Main.Version
	}
	for _, setting := range build.Settings {
		switch setting.Key {
		case "vcs.revision":
			if info.Revision == "unknown" {
				info.Revision = setting.Value
			}
		case "vcs.time":
			if info.SourceDate == "unknown" {
				info.SourceDate = setting.Value
			}
		case "vcs.modified":
			info.Modified = setting.Value == "true"
		}
	}
	return info
}

func (i Info) String() string {
	revision := i.Revision
	if i.Modified {
		revision += "+modified"
	}
	return fmt.Sprintf("goplsd %s (revision %s; source %s; %s; %s)",
		i.Version, revision, i.SourceDate, i.GoVersion, i.Platform)
}
