//go:build goplsd_backend_qualification

package cache

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/internal/gocommand"
)

func TestGoplsdWorkspaceChecksumReadOnly(t *testing.T) {
	t.Setenv("GOPLSD_MCP_TOKEN_FILE", "qualification-only")
	root := t.TempDir()
	module := filepath.Join(root, "a")
	if err := os.Mkdir(module, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"go.work":   "go 1.27.0\nuse ./a\n",
		"a/go.mod":  "module example.test/readonly\n\ngo 1.27.0\nrequire golang.org/x/sys v0.48.0\n",
		"a/main.go": "package readonly\nimport _ \"golang.org/x/sys/cpu\"\n",
	} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	work := filepath.Join(root, "go.work")
	sum := work + ".sum"
	snapshot := &Snapshot{view: &View{viewDefinition: &viewDefinition{gowork: protocol.URIFromPath(work), typ: GoWorkView}}, files: newFileMap()}
	defer snapshot.files.destroy()
	var overlays map[string][]byte
	switch build := any(snapshot.buildOverlays).(type) {
	case func() map[string][]byte:
		overlays = build() // pristine upstream baseline
	case func() (map[string][]byte, error):
		var err error
		overlays, err = build()
		if err != nil {
			t.Fatal(err)
		}
	case func(...string) (map[string][]byte, error):
		var err error
		overlays, err = build("GOWORK=" + work)
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("unknown overlay contract")
	}
	path, cleanup, err := gocommand.WriteOverlays(overlays)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	goExecutable := os.Getenv("GOPLSD_QUALIFICATION_GO")
	if goExecutable == "" {
		t.Fatal("explicit qualification compiler required")
	}
	args := []string{"list", "-mod=readonly"}
	if path != "" {
		args = append(args, "-overlay="+path)
	}
	args = append(args, "./...")
	cmd := exec.CommandContext(t.Context(), goExecutable, args...)
	cmd.Dir = module
	cmd.Env = append(os.Environ(), "GOWORK="+work, "GOENV=off", "GOFLAGS=", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "GONOPROXY=none", "GOVCS=*:off")
	output, runErr := cmd.CombinedOutput()
	if _, err := os.Stat(sum); !os.IsNotExist(err) {
		t.Fatalf("workspace checksum mutation: go list created go.work.sum (runErr=%v)", runErr)
	}
	if runErr == nil || !strings.Contains(string(output), "part of the overlay") {
		t.Fatalf("expected explicit readonly overlay refusal: err=%v output=%s", runErr, output)
	}
	if content, exists := overlays[sum]; !exists || len(content) != 0 {
		t.Fatal("missing checksum file not protected")
	}
	t.Log("go list needs workspace checksums: explicit refusal; go.work.sum remains absent")
}
