package cli

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/version"
)

func TestReadStatusCreatesNoRuntimeDirectory(t *testing.T) {
	c := qt.New(t)
	missing := filepath.Join(t.TempDir(), "run")
	_, err := readStatus(t.Context(), missing)
	c.Assert(err, qt.IsNotNil)
	_, err = os.Lstat(missing)
	c.Assert(os.IsNotExist(err), qt.IsTrue)
}

func TestRedirectPageIsPrivateAndTemporary(t *testing.T) {
	c := qt.New(t)
	var page redirectPage
	path, err := page.create(`http://127.0.0.1:1/#code=a"b`)
	c.Assert(err, qt.IsNil)
	info, err := os.Stat(path)
	c.Assert(err, qt.IsNil)
	if runtime.GOOS != "windows" {
		c.Assert(info.Mode().Perm(), qt.Equals, os.FileMode(0o600))
	}
	// #nosec G304 -- the test created this file.
	data, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Contains, "url=http://127.0.0.1:1/#code=a&#34;b")
	c.Assert(page.remove(), qt.IsNil)
	_, err = os.Stat(filepath.Dir(path))
	c.Assert(os.IsNotExist(err), qt.IsTrue)

	// Someone followed the printed link first, so no file is needed.
	path, err = page.create("http://127.0.0.1:1/#code=c")
	c.Assert(err, qt.IsNil)
	c.Assert(path, qt.Equals, "")
	c.Assert(page.remove(), qt.IsNil)
}

func TestDashboardPrintsItsLinkAndStops(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	var stderr strings.Builder
	stdout := writerFunc(func(data []byte) (int, error) {
		c.Check(string(data), qt.Matches, `(?s)http://127\.0\.0\.1:\d+/#code=[A-Za-z0-9_-]{40,}\n.*Ctrl\+C.*`)
		cancel()
		return len(data), nil
	})
	code := RunContext(ctx, []string{"dashboard", "--runtime-dir", filepath.Join(t.TempDir(), "run")}, strings.NewReader(""), stdout, &stderr, version.Info{})
	c.Assert(code, qt.Equals, exitOK, qt.Commentf("%s", stderr.String()))
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(data []byte) (int, error) { return f(data) }
