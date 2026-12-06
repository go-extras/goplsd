// Package testmodule creates offline Go module proxies for test fixtures.
package testmodule

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// Version is the version of each synthetic module.
const Version = "v1.0.0"

// Proxy writes one module to an owned local Go proxy and returns its directory.
func Proxy(t testing.TB, modulePath string, files map[string]string) string {
	t.Helper()
	return ProxyVersion(t, modulePath, Version, files)
}

// ProxyVersion writes a particular module version to an owned local Go proxy.
func ProxyVersion(t testing.TB, modulePath, version string, files map[string]string) string {
	t.Helper()
	proxy := t.TempDir()
	release := filepath.Join(proxy, filepath.FromSlash(modulePath), "@v")
	if err := os.MkdirAll(release, 0o700); err != nil {
		t.Fatal(err)
	}
	goMod := "module " + modulePath + "\n\ngo 1.26.11\n"
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	add := func(name, contents string) {
		t.Helper()
		entry, err := writer.Create(modulePath + "@" + version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(contents)); err != nil {
			t.Fatal(err)
		}
	}
	add("go.mod", goMod)
	for name, contents := range files {
		add(name, contents)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	info := `{"Version":"` + version + `","Time":"2026-01-01T00:00:00Z"}`
	for extension, contents := range map[string][]byte{".mod": []byte(goMod), ".info": []byte(info), ".zip": archive.Bytes()} {
		// #nosec G703 -- All release files are written under the fixture's owned temporary proxy.
		if err := os.WriteFile(filepath.Join(release, version+extension), contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return proxy
}
