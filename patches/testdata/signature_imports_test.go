//go:build goplsd_backend_qualification

package server

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/protocol/command"
	"golang.org/x/tools/gopls/internal/settings"
)

// The wrapper records whether an invocation carries the marker that only the
// session's managed environment sets, then runs the real go command.
const goplsdGoWrapper = `package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func main() {
	if os.Getenv("GOPLSD_TEST_WRAPPED") != "" {
		fmt.Fprintln(os.Stderr, "go wrapper found itself through PATH")
		os.Exit(2)
	}
	if log, err := os.OpenFile(os.Getenv("GOPLSD_TEST_GO_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600); err == nil {
		fmt.Fprintf(log, "%s\t%s\n", os.Getenv("GOPLSD_TEST_MANAGED"), strings.Join(os.Args[1:], " "))
		log.Close()
	}
	command := exec.Command(os.Getenv("GOPLSD_TEST_REAL_GO"), os.Args[1:]...)
	command.Env = append(os.Environ(), "GOPLSD_TEST_WRAPPED=1")
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1)
	}
}
`

// goplsdRecordGoCommands puts the wrapper first in PATH and returns a reader
// of the recorded invocations as managed and unmanaged lines.
func goplsdRecordGoCommands(t *testing.T) func() (managed, unmanaged []string) {
	t.Helper()
	// A version-manager shim would look up go through PATH and find the
	// wrapper again, so the wrapper runs the binary of the selected GOROOT.
	goroot, err := exec.Command(cmp.Or(os.Getenv("GOPLSD_QUALIFICATION_GO"), "go"), "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	name := "go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	real := filepath.Join(strings.TrimSpace(string(goroot)), "bin", name)
	source, bin := t.TempDir(), t.TempDir()
	for name, contents := range map[string]string{"go.mod": "module example.test/gowrapper\n\ngo 1.22\n", "main.go": goplsdGoWrapper} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	build := exec.Command(real, "build", "-o", filepath.Join(bin, name), ".")
	build.Dir = source
	build.Env = append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local", "GOFLAGS=")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build go wrapper: %v\n%s", err, output)
	}
	log := filepath.Join(t.TempDir(), "go.log")
	t.Setenv("GOPLSD_TEST_GO_LOG", log)
	t.Setenv("GOPLSD_TEST_REAL_GO", real)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() (managed, unmanaged []string) {
		data, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(data)) {
			marker, invocation, _ := strings.Cut(strings.TrimRight(line, "\r\n"), "\t")
			if marker == "1" {
				managed = append(managed, invocation)
			} else {
				unmanaged = append(unmanaged, invocation)
			}
		}
		return managed, unmanaged
	}
}

type goplsdSignatureClient struct {
	protocol.ClientCloser
}

func (goplsdSignatureClient) PublishDiagnostics(context.Context, *protocol.PublishDiagnosticsParams) error {
	return nil
}
func (goplsdSignatureClient) LogMessage(context.Context, *protocol.LogMessageParams) error {
	return nil
}
func (goplsdSignatureClient) ShowMessage(context.Context, *protocol.ShowMessageParams) error {
	return nil
}
func (goplsdSignatureClient) ApplyEdit(context.Context, *protocol.ApplyWorkspaceEditParams) (*protocol.ApplyWorkspaceEditResult, error) {
	return &protocol.ApplyWorkspaceEditResult{FailureReason: "the fixture applies nothing"}, nil
}

// TestGoplsdChangeSignatureUsesManagedImports covers every entry point that
// reaches golang.ChangeSignature in the pinned backend: the change_signature
// command, the unusedparams fix, lazy code-action resolution, and a rename of
// the func keyword to a new signature. Each must remove the parameter from the
// unsaved declaring buffer and from a saved caller, drop the import that became
// unused, keep an import whose package name differs from its path, and start
// no Go command outside the session's managed environment.
func TestGoplsdChangeSignatureUsesManagedImports(t *testing.T) {
	recorded := goplsdRecordGoCommands(t)
	t.Setenv("GOPLSD_MCP_TOKEN_FILE", "managed-fixture")
	ctx := t.Context()
	options := settings.DefaultOptions()
	options.Env = map[string]string{"GOENV": "off", "GOTOOLCHAIN": "local", "GOWORK": "off", "GOPROXY": "off",
		"GOFLAGS": "-mod=readonly", "GOPACKAGESDRIVER": "off", "GOPLSD_TEST_MANAGED": "1"}
	options.CodeActionResolveOptions = []string{"edit"}
	s := New(cache.NewSession(ctx, cache.New(nil)), goplsdSignatureClient{}, options).(*server)
	s.state = serverInitialized
	t.Cleanup(func() {
		if err := s.Shutdown(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, contents string) protocol.DocumentURI {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		return protocol.URIFromPath(path)
	}
	const header = "package fixture\n\nimport (\n\t\"bytes\"\n\n\t\"example.test/signature/other\"\n)\n\n" +
		"func Target(unused *bytes.Buffer, value renamed.Value, kept int) int {\n\treturn int(value) + kept\n}\n"
	write("go.mod", "module example.test/signature\n\ngo 1.26.11\n")
	write("other/other.go", "package renamed\n\ntype Value int\n")
	declaring := write("declaring.go", header)
	caller := write("caller.go", "package fixture\n\nfunc Caller() int {\n\treturn Target(nil, 1, 2)\n}\n")
	unsaved := header + "\nfunc local() int {\n\treturn Target(nil, 3, 4)\n}\n"

	folder, err := s.newFolder(ctx, protocol.URIFromPath(root), "signature", s.Options())
	if err != nil {
		t.Fatal(err)
	}
	_, _, release, err := s.session.NewView(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := s.session.DidModifyFiles(ctx, []file.Modification{{URI: declaring, Action: file.Open,
		Version: 7, LanguageID: "go", Text: []byte(unsaved)}}); err != nil {
		t.Fatal(err)
	}

	unusedRange := protocol.Range{Start: protocol.Position{Line: 8, Character: 12}, End: protocol.Position{Line: 8, Character: 18}}
	funcRange := protocol.Range{Start: protocol.Position{Line: 8, Character: 0}, End: protocol.Position{Line: 8, Character: 4}}
	location := protocol.Location{URI: declaring, Range: unusedRange}
	want := map[protocol.DocumentURI]string{
		declaring: "package fixture\n\nimport (\n\trenamed \"example.test/signature/other\"\n)\n\n" +
			"func Target(value renamed.Value, kept int) int {\n\treturn int(value) + kept\n}\n" +
			"\nfunc local() int {\n\treturn Target(3, 4)\n}\n",
		caller: "package fixture\n\nfunc Caller() int {\n\treturn Target(1, 2)\n}\n",
	}
	before := map[protocol.DocumentURI]string{declaring: unsaved, caller: "package fixture\n\nfunc Caller() int {\n\treturn Target(nil, 1, 2)\n}\n"}
	encode := func(value any) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	execute := func(name string, args any) func() (*protocol.WorkspaceEdit, error) {
		return func() (*protocol.WorkspaceEdit, error) {
			result, err := s.ExecuteCommand(ctx, &protocol.ExecuteCommandParams{Command: name, Arguments: []json.RawMessage{encode(args)}})
			if err != nil {
				return nil, err
			}
			edit, _ := result.(*protocol.WorkspaceEdit)
			return edit, nil
		}
	}
	entries := []struct {
		name string
		run  func() (*protocol.WorkspaceEdit, error)
	}{
		{"change_signature command", execute(command.ChangeSignature.String(), command.ChangeSignatureArgs{Location: location,
			NewParams: []command.ChangeSignatureParam{{OldIndex: 1}, {OldIndex: 2}}, ResolveEdits: true})},
		{"unusedparams fix", execute(command.ApplyFix.String(), command.ApplyFixArgs{Fix: "unusedparams", Location: location, ResolveEdits: true})},
		{"lazy code action", func() (*protocol.WorkspaceEdit, error) {
			actions, err := s.CodeAction(ctx, &protocol.CodeActionParams{TextDocument: protocol.TextDocumentIdentifier{URI: declaring},
				Range: unusedRange, Context: protocol.CodeActionContext{Only: []protocol.CodeActionKind{settings.RefactorRewriteRemoveUnusedParam}}})
			if err != nil || len(actions) != 1 || actions[0].Data == nil || actions[0].Edit != nil {
				t.Fatalf("remove-parameter code action = %+v, %v; want one lazy action", actions, err)
			}
			resolved, err := s.ResolveCodeAction(ctx, &actions[0])
			if err != nil {
				return nil, err
			}
			return resolved.Edit, nil
		}},
		{"signature rename", func() (*protocol.WorkspaceEdit, error) {
			return s.Rename(ctx, &protocol.RenameParams{TextDocument: protocol.TextDocumentIdentifier{URI: declaring},
				Position: funcRange.Start, Range: funcRange, NewName: "func(value renamed.Value, kept int) int"})
		}},
	}
	for _, entry := range entries {
		edit, err := entry.run()
		if _, unmanaged := recorded(); len(unmanaged) > 0 {
			t.Fatalf("%s started an unmanaged go command: %q", entry.name, unmanaged)
		}
		if err != nil || edit == nil {
			t.Fatalf("%s = %v, %v; want a workspace edit", entry.name, edit, err)
		}
		got := make(map[protocol.DocumentURI]string)
		for _, change := range edit.DocumentChanges {
			if change.TextDocumentEdit == nil {
				t.Fatalf("%s returned a resource operation: %+v", entry.name, change)
			}
			document := change.TextDocumentEdit.TextDocument
			if wantVersion := map[protocol.DocumentURI]int32{declaring: 7}[document.URI]; document.Version != wantVersion {
				t.Fatalf("%s: %s version = %d, want %d", entry.name, document.URI, document.Version, wantVersion)
			}
			after, _, err := protocol.ApplyEdits(protocol.NewMapper(document.URI, []byte(before[document.URI])), protocol.AsTextEdits(change.TextDocumentEdit.Edits))
			if err != nil {
				t.Fatalf("%s: %v", entry.name, err)
			}
			got[document.URI] = string(after)
		}
		for uri, text := range want {
			if got[uri] != text {
				t.Errorf("%s: %s =\n%s\nwant\n%s", entry.name, filepath.Base(uri.Path()), got[uri], text)
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s changed %d files, want %d", entry.name, len(got), len(want))
		}
	}
	if managed, _ := recorded(); len(managed) == 0 {
		t.Fatal("the go wrapper recorded no managed invocation; the fixture did not observe the backend's go commands")
	}
}
