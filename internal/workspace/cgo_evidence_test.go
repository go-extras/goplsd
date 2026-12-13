package workspace

import (
	"context"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/project"
)

// Resolution reads no C input, so a profile that fixes CGO_ENABLED keeps the
// evidence that lets a warm check skip the Go commands. An automatic setting
// follows the Go command's search for a C compiler and is resolved again.
func TestExplicitCgoSettingKeepsResolutionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, cgo string
		evidence  bool
	}{
		{name: "off", cgo: "0", evidence: true},
		{name: "on", cgo: "1", evidence: true},
		{name: "automatic", cgo: "", evidence: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			r := testResolver(t)
			_, program := testDirectSDK(t, r)
			root := repository(t)
			p := registration(t, root)
			p.Profiles["default"] = project.Profile{Go: program, CGO: tc.cgo, GOWORK: "off",
				Env: map[string]string{"CC": "/nonexistent/goplsd-test/cc"}}
			goCalls := 0
			run := r.Run
			r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
				if executable == program {
					goCalls++
				}
				return run(ctx, executable, directory, environment, arguments)
			}
			// Hybrid and indexed bindings resolve this way and check the
			// resolution again before and after every native request.
			bound, err := r.ResolveIndexed(t.Context(), p, root, "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(bound.evidence != nil, qt.Equals, tc.evidence)
			for range 3 {
				goCalls = 0
				c.Assert(r.Revalidate(t.Context(), p, bound, "backend"), qt.IsNil)
				if tc.evidence {
					c.Assert(goCalls, qt.Equals, 0)
				} else {
					c.Assert(goCalls > 0, qt.IsTrue)
				}
			}
		})
	}
}
