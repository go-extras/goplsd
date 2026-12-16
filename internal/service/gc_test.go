package service

import (
	"os"
	"runtime/debug"
	"testing"

	qt "github.com/frankban/quicktest"
)

// The rows change the process-wide target, so they run one after another.
func TestServiceGCTarget(t *testing.T) {
	for _, test := range []struct {
		name string
		env  string
		want int
	}{
		{name: "default", want: serviceGCPercent},
		{name: "GOGC set by the user", env: "300", want: 200},
		{name: "GOGC off", env: "off", want: 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			t.Setenv("GOGC", test.env)
			if test.env == "" {
				c.Assert(os.Unsetenv("GOGC"), qt.IsNil)
			}
			previous := debug.SetGCPercent(200)
			c.Cleanup(func() { debug.SetGCPercent(previous) })
			restore := TuneServiceGC()
			c.Check(debug.SetGCPercent(300), qt.Equals, test.want)
			debug.SetGCPercent(test.want)
			restore()
			c.Assert(debug.SetGCPercent(200), qt.Equals, 200)
		})
	}
}
