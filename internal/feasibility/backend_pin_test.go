package feasibility

import (
	"errors"
	"fmt"
	"runtime/debug"
	"testing"

	qt "github.com/frankban/quicktest"
)

// This checksum qualifies the source revision and native protocol expectations
// audited for S02. It is evidence, not another configured version pin. A new
// tools/versions.env pin must requalify this baseline before the fixture passes.
const auditedBackendSum = "h1:nPO/LffYa4sP62Ueuema5PPnZPGaZjGl+vZGvbTek4g="

func validateBackendBuild(info *debug.BuildInfo, version string) error {
	if version == "" {
		return errors.New("GOPLSD_TEST_GOPLS_VERSION is required; use make feasibility or scripts/tools.py pin gopls")
	}
	if info.Main.Path != "golang.org/x/tools/gopls" || info.Main.Version != version || info.Main.Replace != nil {
		return fmt.Errorf("expected stock gopls %s, got %+v", version, info.Main)
	}
	if info.Main.Sum != auditedBackendSum {
		return fmt.Errorf("gopls %s module checksum %q has not been qualified: revalidate the release source and protocol expectations before updating the S02 baseline", version, info.Main.Sum)
	}
	return nil
}

func TestBackendBuildQualification(t *testing.T) {
	const configuredVersion = "v1.2.3"
	tests := []struct {
		name    string
		version string
		module  debug.Module
		want    string
	}{
		{
			name:    "configured version and audited source",
			version: configuredVersion,
			module:  debug.Module{Path: "golang.org/x/tools/gopls", Version: configuredVersion, Sum: auditedBackendSum},
		},
		{
			name:   "missing configured version",
			module: debug.Module{Path: "golang.org/x/tools/gopls", Version: configuredVersion, Sum: auditedBackendSum},
			want:   ".*GOPLSD_TEST_GOPLS_VERSION is required.*",
		},
		{
			name:    "binary does not match configured pin",
			version: "v9.8.7",
			module:  debug.Module{Path: "golang.org/x/tools/gopls", Version: configuredVersion, Sum: auditedBackendSum},
			want:    "expected stock gopls v9.8.7.*",
		},
		{
			name:    "wrong module",
			version: configuredVersion,
			module:  debug.Module{Path: "example.com/fork", Version: configuredVersion, Sum: auditedBackendSum},
			want:    "expected stock gopls.*",
		},
		{
			name:    "replacement module",
			version: configuredVersion,
			module:  debug.Module{Path: "golang.org/x/tools/gopls", Version: configuredVersion, Sum: auditedBackendSum, Replace: &debug.Module{Path: "example.com/fork"}},
			want:    "expected stock gopls.*",
		},
		{
			name:    "changed source requires renewed qualification",
			version: configuredVersion,
			module:  debug.Module{Path: "golang.org/x/tools/gopls", Version: configuredVersion, Sum: "unreviewed source"},
			want:    ".*revalidate the release source and protocol expectations.*",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := qt.New(t)
			err := validateBackendBuild(&debug.BuildInfo{Main: tt.module}, tt.version)
			if tt.want == "" {
				c.Assert(err, qt.IsNil)
			} else {
				c.Assert(err, qt.ErrorMatches, tt.want)
			}
		})
	}
}
