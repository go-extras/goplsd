//go:build goplsd_backend_qualification

package cache

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
)

func TestGoplsdChecksumInvocationModeAndBounds(t *testing.T) {
	t.Setenv("GOPLSD_MCP_TOKEN_FILE", "qualification-only")
	root := t.TempDir()
	work := filepath.Join(root, "go.work")
	sum := work + ".sum"
	if err := os.Mkdir(sum, 0700); err != nil {
		t.Fatal(err)
	}
	options := settings.DefaultOptions()
	options.Env = map[string]string{"GOWORK": "off"}
	view := &View{viewDefinition: &viewDefinition{gowork: protocol.URIFromPath(work), root: protocol.URIFromPath(root), typ: GoModView, folder: &Folder{Options: options}}}
	snapshot := &Snapshot{view: view, files: newFileMap()}
	defer snapshot.files.destroy()
	if _, err := snapshot.config(t.Context(), NoNetwork); err != nil {
		t.Fatal("GOWORK=off read ancestor checksum", err)
	}
	view.typ = GoWorkView
	options.Env["GOWORK"] = work
	invocation, cleanup, err := snapshot.GoCommandInvocation(NoNetwork, root, "list", nil, "GOWORK=off")
	if err != nil {
		t.Fatal("invocation override read ancestor checksum", err)
	}
	cleanup()
	if invocation.Overlay != "" {
		t.Fatal("disabled workspace got checksum overlay")
	}
	if _, err := snapshot.buildOverlays("GOWORK=" + work); err == nil {
		t.Fatal("active checksum directory accepted")
	}
	if err := os.Remove(sum); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(sum)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate((16 << 20) + 1); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := privateWorkspaceChecksum(sum); err == nil {
		t.Fatal("oversized checksum accepted")
	}
	want := []byte("exact workspace checksum bytes\n")
	if err := os.WriteFile(sum, want, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := privateWorkspaceChecksum(sum)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("existing checksum changed", err)
	}
	if err := os.Remove(sum); err != nil {
		t.Fatal(err)
	}
	got, err = privateWorkspaceChecksum(sum)
	if err != nil || len(got) != 0 {
		t.Fatal("missing checksum not protected", err)
	}
}
