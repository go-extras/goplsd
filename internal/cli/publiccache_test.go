package cli

import (
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/mod/module"
	"golang.org/x/mod/sumdb/dirhash"

	"github.com/go-extras/goplsd/internal/testmodule"
	"github.com/go-extras/goplsd/internal/userdaemon"
	"github.com/go-extras/goplsd/internal/watch"
)

const samplePublicModule = "github.com/goplsd-fixture/sample"

func offlineModule(t *testing.T) (string, string, string) {
	t.Helper()
	c := qt.New(t)
	proxy := testmodule.Proxy(t, samplePublicModule, map[string]string{"version.go": "package sample\nconst Version=1\n"})
	base := filepath.Join(proxy, samplePublicModule, "@v", testmodule.Version)
	zipSum, err := dirhash.HashZip(base+".zip", dirhash.Hash1)
	c.Assert(err, qt.IsNil)
	modSum, err := dirhash.Hash1([]string{"go.mod"}, func(string) (io.ReadCloser, error) {
		// #nosec G304 -- The local test proxy owns this go.mod.
		return os.Open(base + ".mod")
	})
	c.Assert(err, qt.IsNil)
	prefix := samplePublicModule + " " + testmodule.Version
	return watch.PathURI(proxy), "module example.test/launcher\n\ngo 1.26.11\n\nrequire " + prefix + "\n", prefix + " " + zipSum + "\n" + prefix + "/go.mod " + modSum + "\n"
}

func temporaryGoCache(t *testing.T) string {
	t.Helper()
	cache := t.TempDir()
	t.Setenv("GOMODCACHE", cache)
	t.Cleanup(func() {
		// Go extracts read-only directories. Restore owner write permission
		// inside this test's private cache before testing removes it.
		root, err := os.OpenRoot(cache)
		if err != nil {
			t.Error(err)
			return
		}
		err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				return root.Chmod(name, 0o700)
			}
			return err
		})
		if err != nil {
			t.Error(err)
		}
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	return cache
}

func TestPreparePublicModule(t *testing.T) {
	c := qt.New(t)
	sdk, err := exec.LookPath("go")
	c.Assert(err, qt.IsNil)
	proxy, mod, sums := offlineModule(t)
	t.Setenv("GOENV", "off")
	t.Setenv("GOPRIVATE", "")
	t.Setenv("GONOSUMDB", "")
	t.Setenv("GONOPROXY", "")
	t.Setenv("GOPROXY", "off")
	for _, tc := range []struct {
		name, checksums       string
		wantDownload, wantErr bool
	}{
		{name: "both pinned", checksums: sums, wantDownload: true},
		{name: "missing module checksum", checksums: strings.Split(sums, "\n")[1] + "\n"},
		{name: "missing go.mod checksum", checksums: strings.Split(sums, "\n")[0] + "\n"},
		{name: "corrupt checksum", checksums: strings.Join([]string{samplePublicModule + " v1.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", strings.Split(sums, "\n")[1], ""}, "\n"), wantErr: true},
		{name: "conflicting pins", checksums: sums + samplePublicModule + " v1.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			cache := temporaryGoCache(t)
			root := t.TempDir()
			c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte(mod), 0o600), qt.IsNil)
			c.Assert(os.WriteFile(filepath.Join(root, "go.sum"), []byte(tc.checksums), 0o600), qt.IsNil)
			err := prepareModules(t.Context(), root, sdk, proxy)
			if tc.wantErr {
				c.Assert(err, qt.IsNotNil)
				c.Check(err.Error(), qt.Not(qt.Contains), root)
				c.Check(err.Error(), qt.Not(qt.Contains), proxy)
				if tc.name == "corrupt checksum" {
					c.Check(err.Error(), qt.Contains, samplePublicModule+"@"+testmodule.Version)
				}
			} else {
				c.Assert(err, qt.IsNil)
			}
			c.Assert(regularFile(filepath.Join(cache, samplePublicModule+"@"+testmodule.Version, "version.go")), qt.Equals, tc.wantDownload)
			if tc.wantDownload {
				c.Assert(prepareModules(t.Context(), root, sdk, "off"), qt.IsNil)
			}
			files, err := os.ReadDir(root)
			c.Assert(err, qt.IsNil)
			c.Assert(files, qt.HasLen, 2)
			for name, want := range map[string]string{"go.mod": mod, "go.sum": tc.checksums} {
				// #nosec G304 -- Only the fixture's two files.
				got, err := os.ReadFile(filepath.Join(root, name))
				c.Assert(err, qt.IsNil)
				c.Check(string(got), qt.Equals, want)
			}
		})
	}
}

func TestPrivateAndReplacedModulesStayOffline(t *testing.T) {
	c := qt.New(t)
	sdk, err := exec.LookPath("go")
	c.Assert(err, qt.IsNil)
	proxy, mod, sums := offlineModule(t)
	t.Setenv("GOPRIVATE", "")
	t.Setenv("GONOPROXY", "")
	t.Setenv("GONOSUMDB", "")
	for _, tc := range []struct {
		name, setting, extra string
	}{
		{name: "private", setting: "GOPRIVATE=github.com/goplsd-*"},
		{name: "no proxy", setting: "GONOPROXY=github.com/goplsd-fixture"},
		{name: "no sum database", setting: "GONOSUMDB=github.com/*/sample"},
		{name: "local replacement", extra: "\nreplace " + samplePublicModule + " => ../elsewhere\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			cache := temporaryGoCache(t)
			file := filepath.Join(t.TempDir(), "goenv")
			c.Assert(os.WriteFile(file, []byte(tc.setting+"\n"), 0o600), qt.IsNil)
			t.Setenv("GOENV", file)
			root := t.TempDir()
			c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte(mod+tc.extra), 0o600), qt.IsNil)
			c.Assert(os.WriteFile(filepath.Join(root, "go.sum"), []byte(sums), 0o600), qt.IsNil)
			c.Assert(prepareModules(t.Context(), root, sdk, proxy), qt.IsNil)
			_, err := os.Stat(filepath.Join(cache, "cache", "download"))
			c.Assert(err, qt.ErrorIs, os.ErrNotExist)
		})
	}
}

func TestWorkspaceModulePins(t *testing.T) {
	c := qt.New(t)
	_, mod, sums := offlineModule(t)
	root := t.TempDir()
	app := filepath.Join(root, "app")
	c.Assert(os.Mkdir(app, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.26.11\nuse ./app\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.work.sum"), []byte(sums), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(app, "go.mod"), []byte(mod), 0o600), qt.IsNil)
	pins, err := readPins(t.Context(), root)
	c.Assert(err, qt.IsNil)
	want := module.Version{Path: samplePublicModule, Version: testmodule.Version}
	missing, err := pins.missing(t.TempDir(), "")
	c.Assert(err, qt.IsNil)
	c.Assert(missing, qt.DeepEquals, []module.Version{want})
	c.Assert(os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.26.11\nuse ./app\nuse ../other\n"), 0o600), qt.IsNil)
	_, err = readPins(t.Context(), root)
	c.Assert(err, qt.IsNotNil)
	c.Assert(os.Mkdir(filepath.Join(root, "sibling"), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "sibling", "go.mod"), []byte("module "+samplePublicModule+"\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.26.11\nuse ./app\nuse ./sibling\n"), 0o600), qt.IsNil)
	pins, err = readPins(t.Context(), root)
	c.Assert(err, qt.IsNil)
	missing, err = pins.missing(t.TempDir(), "")
	c.Assert(err, qt.IsNil)
	c.Assert(missing, qt.HasLen, 0)
}

func TestPreparePublicUsesServiceCacheAndPrivatePatterns(t *testing.T) {
	c := qt.New(t)
	sdk, err := exec.LookPath("go")
	c.Assert(err, qt.IsNil)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	file := filepath.Join(base, "goenv")
	c.Assert(os.WriteFile(file, []byte("GOMODCACHE="+filepath.Join(base, "from-file")+"\nGOPRIVATE=github.com/file-only\n"), 0o600), qt.IsNil)
	t.Setenv("GOENV", file)
	t.Setenv("GOPATH", base)
	t.Setenv("GOMODCACHE", "")
	t.Setenv("GONOPROXY", "github.com/env-only")
	t.Setenv("GOPRIVATE", "")
	t.Setenv("GONOSUMDB", "")
	for _, tc := range []struct {
		name, explicit, want string
	}{
		{name: "cache from go env", want: "from-file"},
		{name: "launcher override", explicit: filepath.Join(base, "from-env"), want: "from-env"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			t.Setenv("GOMODCACHE", tc.explicit)
			// Both serve and daemon install capture these values before
			// workspace resolution disables the mutable Go environment file.
			serviceEnv, err := userdaemon.CaptureGoEnvironment(t.Context(), sdk, os.Environ())
			c.Assert(err, qt.IsNil)
			cache, private, err := publicSettings(t.Context(), base, sdk)
			c.Assert(err, qt.IsNil)
			c.Check(cache, qt.Equals, filepath.Join(base, tc.want))
			c.Check(serviceEnv, qt.Contains, "GOMODCACHE="+cache)
			c.Check(module.MatchPrefixPatterns(private, "github.com/file-only/repo"), qt.IsTrue)
			c.Check(module.MatchPrefixPatterns(private, "github.com/env-only/repo"), qt.IsTrue)
		})
	}
}
