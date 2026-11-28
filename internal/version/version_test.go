package version_test

import (
	"runtime"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/version"
)

func TestVersionIdentity(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	info := version.Info{
		Version: "v0.1.0", Revision: "abc123", SourceDate: "2026-11-28T00:00:00Z",
		GoVersion: "go1.27.4", Platform: "linux/amd64", Modified: true,
	}
	c.Assert(info.String(), qt.Contains, "goplsd v0.1.0")
	c.Assert(info.String(), qt.Contains, "abc123+modified")
	c.Assert(info.String(), qt.Contains, "source 2026-11-28T00:00:00Z")
	c.Assert(info.String(), qt.Contains, "go1.27.4; linux/amd64")
	info.Modified = false
	c.Assert(info.String(), qt.Not(qt.Contains), "+modified")
}

func TestCurrentBuildIdentity(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	info := version.Current()
	c.Assert(info.Version, qt.Not(qt.Equals), "")
	c.Assert(info.Revision, qt.Not(qt.Equals), "")
	c.Assert(info.SourceDate, qt.Not(qt.Equals), "")
	c.Assert(info.GoVersion, qt.Equals, runtime.Version())
	c.Assert(info.Platform, qt.Equals, runtime.GOOS+"/"+runtime.GOARCH)
}
