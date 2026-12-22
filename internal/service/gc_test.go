package service

import (
	"context"
	"os"
	"runtime/debug"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/manager"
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

// Read the target while the shared service is running. On shutdown
// the previous implementation restored it, masking the override.
func TestSharedEnginePreservesGCTarget(t *testing.T) {
	c := qt.New(t)
	t.Setenv("PATH", os.Getenv("PATH"))
	t.Setenv("GOGC", "")
	c.Assert(os.Unsetenv("GOGC"), qt.IsNil)
	const target = 137
	previous := debug.SetGCPercent(target)
	t.Cleanup(func() { debug.SetGCPercent(previous) })

	dirs := newEditorFixtureDirs(t)
	config := Config{
		RuntimeDir: dirs.runtime, ConfigDir: dirs.config, Go: testGo(t),
		Environment: os.Environ(), Limits: manager.DefaultOptions(), DisableArtifactStore: true,
	}
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	done := make(chan error, 1)
	go func() { done <- RunEmbedded(ctx, config, true) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			c.Check(err, qt.IsNil)
		case <-time.After(5 * time.Second):
			t.Error("shared engine did not stop")
		}
	})
	waitService(t, ctx, dirs.runtime)
	c.Assert(debug.SetGCPercent(target), qt.Equals, target)
}
