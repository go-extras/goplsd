package userdaemon

import (
	"os"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestInstallPreservesDownloadQuarantine(t *testing.T) {
	t.Parallel()
	for _, quarantined := range []bool{false, true} {
		name := "local unsigned files"
		if quarantined {
			name = "downloaded files"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			fixture := newFixtureManager(t)
			m := fixture.manager
			value := []byte("0083;674a0000;goplsd-test;")
			if quarantined {
				for _, source := range []string{m.options.Executable, m.options.Backend, m.options.Manifest} {
					// #nosec G304 -- Every source is created in this test's
					// isolated temporary directory by newFixtureManager.
					file, err := os.OpenFile(source, os.O_RDWR, 0)
					c.Assert(err, qt.IsNil)
					setErr := unix.Fsetxattr(int(file.Fd()), "com.apple.quarantine", value, 0)
					closeErr := file.Close()
					c.Assert(setErr, qt.IsNil)
					c.Assert(closeErr, qt.IsNil)
				}
			}
			_, err := m.Install(t.Context())
			c.Assert(err, qt.IsNil)
			state, err := m.load()
			c.Assert(err, qt.IsNil)
			for _, name := range []string{"goplsd", "gopls", "backend.json"} {
				file, err := os.Open(m.binary(state.Active, name))
				c.Assert(err, qt.IsNil)
				actual := make([]byte, 1024)
				size, readErr := unix.Fgetxattr(int(file.Fd()), "com.apple.quarantine", actual)
				closeErr := file.Close()
				c.Assert(closeErr, qt.IsNil)
				if quarantined {
					c.Assert(readErr, qt.IsNil, qt.Commentf("installed %s lost quarantine", name))
					c.Assert(actual[:size], qt.DeepEquals, value)
				} else {
					c.Assert(readErr, qt.ErrorIs, unix.ENOATTR)
				}
			}
		})
	}
}

func TestQuarantineReadFailureIsNotTreatedAsAbsence(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	source, err := os.CreateTemp(t.TempDir(), "source")
	c.Assert(err, qt.IsNil)
	c.Assert(source.Close(), qt.IsNil)
	destination, err := os.CreateTemp(t.TempDir(), "destination")
	c.Assert(err, qt.IsNil)
	copyErr := copyDownloadQuarantine(source, destination)
	closeErr := destination.Close()
	c.Assert(copyErr, qt.ErrorIs, unix.EBADF)
	c.Assert(closeErr, qt.IsNil)
}
