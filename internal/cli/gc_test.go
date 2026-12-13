package cli

import (
	"runtime/debug"
	"testing"

	qt "github.com/frankban/quicktest"
)

// The rows change the process-wide target, so they run one after another.
func TestServiceGCTarget(t *testing.T) {
	for _, test := range []struct {
		name    string
		env     map[string]string
		applied bool
		want    int
	}{
		{name: "default", env: map[string]string{}, applied: true, want: serviceGCPercent},
		{name: "GOGC set by the user", env: map[string]string{"GOGC": "200"}, applied: false, want: 200},
		{name: "GOGC off", env: map[string]string{"GOGC": "off"}, applied: false, want: 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			previous := debug.SetGCPercent(200)
			c.Cleanup(func() { debug.SetGCPercent(previous) })
			applied := tuneServiceGC(func(key string) (string, bool) {
				value, ok := test.env[key]
				return value, ok
			})
			c.Assert(applied, qt.Equals, test.applied)
			c.Assert(debug.SetGCPercent(200), qt.Equals, test.want)
		})
	}
}
