package gocommandguard

import (
	"errors"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestPackageLoadNamesAToolchainThatIsTooOld(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, detail string
		want         contract.Code
	}{
		{
			name:   "go.work",
			detail: "go: go.work requires go >= 1.27.0 (running go 1.26.4; GOTOOLCHAIN=local)",
			want:   contract.CodeToolchainUnavailable,
		},
		{
			name:   "go.mod",
			detail: "go: go.mod requires go >= 1.99.0 (running go 1.27.5; GOTOOLCHAIN=local)",
			want:   contract.CodeToolchainUnavailable,
		},
		{
			name:   "dependency",
			detail: "go: example.com/dep@v1.0.0 requires go >= 1.99.0 (running go 1.27.5; GOTOOLCHAIN=local)",
			want:   contract.CodeToolchainUnavailable,
		},
		{
			// An automatic switch that cannot download keeps its own category.
			name: "automatic toolchain without downloads",
			detail: "go: downloading go1.27.0 (darwin/arm64)\n" +
				"go: download go1.27.0: golang.org/toolchain@v0.0.1-go1.27.0.darwin-arm64.zip: module lookup disabled by GOPROXY=off",
			want: contract.CodeModuleInputsUnavailable,
		},
		{
			name:   "ordinary load failure",
			detail: "pattern ./...: directory prefix . does not contain main module",
			want:   contract.CodeWorkspaceLoadFailed,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			err := PackageLoadError(test.detail, errors.New("load failed"))
			c.Assert(PackageLoadCode(err), qt.Equals, test.want)
		})
	}
}
