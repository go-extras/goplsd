package feasibility

import (
	"errors"
	"testing"

	qt "github.com/frankban/quicktest"

	stock "github.com/go-extras/goplsd/internal/backend"
)

// The installer pin selects a matrix row; source/protocol qualification is owned
// by the production adapter, not duplicated in the experiment.
func validateBackendPin(release stock.Release, version string) error {
	if version == "" {
		return errors.New("GOPLSD_TEST_GOPLS_VERSION is required; use make feasibility or scripts/tools.py pin gopls")
	}
	if release.Version != version {
		return errors.New("configured backend pin does not match the inspected release")
	}
	return nil
}

func TestBackendPinMatchesQualifiedRelease(t *testing.T) {
	t.Parallel()
	release := stock.SupportedReleases()[0]
	tests := []struct {
		name    string
		version string
		want    string
	}{
		{name: "matching configured pin", version: release.Version},
		{name: "missing configured pin", want: ".*GOPLSD_TEST_GOPLS_VERSION is required.*"},
		{name: "different configured pin", version: "v9.8.7", want: ".*configured backend pin does not match.*"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			err := validateBackendPin(release, test.version)
			if test.want == "" {
				c.Assert(err, qt.IsNil)
			} else {
				c.Assert(err, qt.ErrorMatches, test.want)
			}
		})
	}
}
