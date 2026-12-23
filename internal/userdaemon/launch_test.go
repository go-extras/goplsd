package userdaemon

import (
	"context"
	"io"
	"os"
	"runtime"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestLaunch(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("launchd is for macOS")
	}
	for _, test := range []struct {
		name, script string
		stop         bool // after the script has written a line
		code         int
		err          string
	}{
		{name: "success", script: "echo ready"},
		{name: "exit code", script: "echo ready; exit 3", code: 3},
		{name: "killed", script: "echo ready; kill -9 $$", err: "the service ended: signal: killed"},
		{name: "graceful stop", script: "trap 'exit 4' TERM; echo ready; while :; do sleep 0.01; done", stop: true, code: 4},
		{name: "graceful success", script: "trap 'exit 0' TERM; echo ready; while :; do sleep 0.01; done", stop: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			output, stdout, err := os.Pipe()
			c.Assert(err, qt.IsNil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			read := make(chan error, 1)
			go func() {
				_, err := io.ReadFull(output, make([]byte, len("ready\n")))
				if test.stop {
					cancel()
				}
				read <- err
			}()
			code, err := Launch(ctx, []string{"/bin/sh", "-c", test.script}, stdout, io.Discard)
			if test.err != "" {
				c.Assert(err, qt.ErrorMatches, test.err)
			} else {
				c.Assert(err, qt.IsNil)
			}
			c.Assert(code, qt.Equals, test.code)
			c.Assert(<-read, qt.IsNil)
			c.Assert(stdout.Close(), qt.IsNil)
			c.Assert(output.Close(), qt.IsNil)
		})
	}
}

func TestLaunchNeedsAProgram(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	for _, command := range [][]string{nil, {"goplsd"}, {"/does/not/exist"}} {
		_, err := Launch(t.Context(), command, io.Discard, io.Discard)
		c.Assert(err, qt.IsNotNil)
	}
}
