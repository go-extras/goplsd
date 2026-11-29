package workspace

import (
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestWindowsEnvironmentUsesCaseInsensitiveKeys(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r := NewResolver(`C:\sdk\bin\go.exe`, []string{`Path=C:\sdk\bin;C:\Windows\System32`, `SystemRoot=C:\Windows`, `GoOs=windows`, `private_token=hidden`})
	environment := r.baseEnvironment()
	c.Assert(environment["PATH"], qt.Equals, `C:\sdk\bin;C:\Windows\System32`)
	c.Assert(environment["SYSTEMROOT"], qt.Equals, `C:\Windows`)
	c.Assert(environment["GOOS"], qt.Equals, "windows")
	c.Assert(environment["PRIVATE_TOKEN"], qt.Equals, "")
	c.Assert(environmentMap([]string{"Path=first", "PATH=second"})["PATH"], qt.Equals, "second")
}
