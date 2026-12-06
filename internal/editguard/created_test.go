package editguard

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

// Change builders for the documentChanges shape gopls produces for
// extract_to_new_file: edit the source, create a file, then fill it.
func textChange(uri string, version any, edits ...map[string]any) map[string]any {
	return map[string]any{"textDocument": map[string]any{"uri": uri, "version": version}, "edits": edits}
}

func insertAt(line, character int, text string) map[string]any {
	return replaceRange(line, character, line, character, text)
}

func replaceRange(startLine, startCharacter, endLine, endCharacter int, text string) map[string]any {
	return map[string]any{"range": map[string]any{
		"start": map[string]any{"line": startLine, "character": startCharacter},
		"end":   map[string]any{"line": endLine, "character": endCharacter},
	}, "newText": text}
}

func createChange(uri string, options map[string]any) map[string]any {
	change := map[string]any{"kind": "create", "uri": uri}
	if options != nil {
		change["options"] = options
	}
	return change
}

func documentChanges(t *testing.T, changes ...map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"documentChanges": changes})
	qt.New(t).Assert(err, qt.IsNil)
	return raw
}

func TestCreateThenEditValidatesProposedContent(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := reviewRoot(t)
	source := filepath.Join(root, "a.go")
	const sourceText = "package p\n\nfunc A() {}\n\nfunc B() {}\n"
	write(t, source, sourceText)
	existing := filepath.Join(root, "existing.go")
	write(t, existing, "package p\n")
	c.Assert(os.Mkdir(filepath.Join(root, "sub"), 0o700), qt.IsNil)
	requireSymlink(t, filepath.Join(root, "sub"), filepath.Join(root, "alias"))
	policy := policyFor(t, root)
	sourceURI, newURI, existingURI := watch.PathURI(source), watch.PathURI(filepath.Join(root, "b.go")), watch.PathURI(existing)
	removeB := textChange(sourceURI, 0, replaceRange(3, 0, 5, 0, ""))
	fill := insertAt(0, 0, "package p\n\nfunc B() {}\n")

	// The shape gopls sends: the created file has version 0 and one insertion.
	proposal, err := ValidateWorkspaceEdit(t.Context(), policy, documentChanges(t, removeB, createChange(newURI, nil), textChange(newURI, 0, fill)), nil)
	c.Assert(err, qt.IsNil)
	c.Assert(proposal.Preconditions, qt.HasLen, 2)
	c.Assert(proposal.Preconditions[0].URI, qt.Equals, sourceURI)
	c.Assert(proposal.Preconditions[0].Exists, qt.IsTrue)
	c.Assert(proposal.Preconditions[0].SHA256, qt.Not(qt.Equals), "")
	// The new file gets only the create's precondition that it is missing.
	c.Assert(proposal.Preconditions[1], qt.DeepEquals, Precondition{URI: newURI})

	for _, test := range []struct {
		name      string
		changes   []map[string]any
		documents map[string]Document
		code      contract.Code
	}{
		{name: "null version and several edits", changes: []map[string]any{
			createChange(newURI, nil),
			textChange(newURI, nil, insertAt(0, 0, "package p\n"), insertAt(0, 0, "// header\n")),
		}},
		{name: "later edit sees the earlier one", changes: []map[string]any{
			createChange(newURI, nil),
			textChange(newURI, nil, insertAt(0, 0, "package p\n")),
			textChange(newURI, nil, insertAt(1, 0, "func B() {}\n")),
		}},
		{name: "later edit beyond the earlier one", changes: []map[string]any{
			createChange(newURI, nil),
			textChange(newURI, nil, insertAt(0, 0, "package p\n")),
			textChange(newURI, nil, insertAt(2, 0, "func B() {}\n")),
		}, code: contract.CodeInvalidConfiguration},
		{name: "range in an empty file", changes: []map[string]any{
			createChange(newURI, nil),
			textChange(newURI, nil, insertAt(1, 0, "package p\n")),
		}, code: contract.CodeInvalidConfiguration},
		{name: "edit before create", changes: []map[string]any{
			textChange(newURI, nil, fill),
			createChange(newURI, nil),
		}, code: contract.CodeNotReady},
		{name: "editor version for the new file", changes: []map[string]any{
			createChange(newURI, nil),
			textChange(newURI, 3, fill),
		}, code: contract.CodeConflict},
		{name: "new file open in the editor", changes: []map[string]any{
			createChange(newURI, nil),
			textChange(newURI, 0, fill),
		}, documents: map[string]Document{newURI: {URI: newURI, Version: 1, Content: []byte("package p\n")}}, code: contract.CodeConflict},
		{name: "unknown annotation", changes: []map[string]any{
			createChange(newURI, nil),
			textChange(newURI, nil, map[string]any{"range": insertAt(0, 0, "")["range"], "newText": "package p\n", "annotationId": "missing"}),
		}, code: contract.CodeInvalidConfiguration},
		{name: "another spelling of the new file", changes: []map[string]any{
			createChange(watch.PathURI(filepath.Join(root, "sub", "b.go")), nil),
			textChange(watch.PathURI(filepath.Join(root, "alias", "b.go")), nil, fill),
		}, code: contract.CodeConflict},
		{name: "existing destination", changes: []map[string]any{
			createChange(existingURI, nil),
			textChange(existingURI, nil, fill),
		}, code: contract.CodeConflict},
		{name: "ignoreIfExists keeps the existing content", changes: []map[string]any{
			createChange(existingURI, map[string]any{"ignoreIfExists": true}),
			textChange(existingURI, nil, insertAt(1, 0, "func B() {}\n")),
		}},
		{name: "overwrite leaves an empty file", changes: []map[string]any{
			createChange(existingURI, map[string]any{"overwrite": true, "ignoreIfExists": true}),
			textChange(existingURI, nil, insertAt(1, 0, "func B() {}\n")),
		}, code: contract.CodeInvalidConfiguration},
		{name: "overwrite then fill", changes: []map[string]any{
			createChange(existingURI, map[string]any{"overwrite": true}),
			textChange(existingURI, nil, fill),
		}},
		{name: "rename is not a create", changes: []map[string]any{
			{"kind": "rename", "oldUri": existingURI, "newUri": newURI},
			textChange(newURI, nil, fill),
		}, code: contract.CodeConflict},
		{name: "delete after create", changes: []map[string]any{
			createChange(newURI, nil),
			textChange(newURI, nil, fill),
			{"kind": "delete", "uri": newURI},
		}, code: contract.CodeConflict},
		{name: "second create", changes: []map[string]any{
			createChange(newURI, nil),
			createChange(newURI, map[string]any{"overwrite": true}),
		}, code: contract.CodeConflict},
		{name: "invalid later source edit", changes: []map[string]any{
			createChange(newURI, nil),
			textChange(newURI, nil, fill),
			textChange(sourceURI, 0, replaceRange(9, 0, 9, 0, "")),
		}, code: contract.CodeInvalidConfiguration},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			proposal, err := ValidateWorkspaceEdit(t.Context(), policy, documentChanges(t, test.changes...), test.documents)
			if test.code == "" {
				c.Assert(err, qt.IsNil)
				c.Assert(proposal, qt.IsNotNil)
				return
			}
			assertCode(t, err, test.code)
			c.Assert(proposal, qt.IsNil)
		})
	}

	// Validation creates and changes nothing.
	for _, name := range []string{"b.go", filepath.Join("sub", "b.go")} {
		_, err := os.Lstat(filepath.Join(root, name))
		c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	}
	for path, want := range map[string]string{source: sourceText, existing: "package p\n"} {
		// #nosec G304 -- Read test-owned files to prove validation is read-only.
		content, err := os.ReadFile(path)
		c.Assert(err, qt.IsNil)
		c.Assert(string(content), qt.Equals, want)
	}
}

func TestCreateThenEditKeepsRootsSizeAndCancellation(t *testing.T) {
	t.Parallel()
	root, sibling := reviewRoot(t), reviewRoot(t)
	existing := filepath.Join(root, "existing.go")
	write(t, existing, "package p\n"+strings.Repeat("/", 600)+"\n")
	policy := policyFor(t, root)
	policy.MaxBytes = 1000
	escaped := watch.PathURI(filepath.Join(sibling, "b.go"))
	existingURI := watch.PathURI(existing)
	for _, test := range []struct {
		name    string
		changes []map[string]any
		code    contract.Code
	}{
		{"destination outside the edit roots", []map[string]any{
			createChange(escaped, nil),
			textChange(escaped, nil, insertAt(0, 0, "package p\n")),
		}, contract.CodePermissionDenied},
		// Each step fits the byte limit; the proposed file does not.
		{"proposed file over the byte limit", []map[string]any{
			createChange(existingURI, map[string]any{"ignoreIfExists": true}),
			textChange(existingURI, nil, insertAt(2, 0, strings.Repeat("x", 500))),
		}, contract.CodeResourceExhausted},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			raw := documentChanges(t, test.changes...)
			c.Assert(len(raw) < policy.MaxBytes, qt.IsTrue)
			proposal, err := ValidateWorkspaceEdit(t.Context(), policy, raw, nil)
			assertCode(t, err, test.code)
			c.Assert(proposal, qt.IsNil)
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		c := qt.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		newURI := watch.PathURI(filepath.Join(root, "b.go"))
		proposal, err := ValidateWorkspaceEdit(ctx, policy, documentChanges(t, createChange(newURI, nil), textChange(newURI, 0, insertAt(0, 0, "package p\n"))), nil)
		assertCode(t, err, contract.CodeCancelled)
		c.Assert(proposal, qt.IsNil)
	})
}

func TestEditTargetsRefuseGitFilesDotSegmentsAndCaseAliases(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := reviewRoot(t)
	source := filepath.Join(root, "a.go")
	write(t, source, "package p\n")
	for _, directory := range []string{filepath.Join(".git", "hooks"), "sub", filepath.Join("deep", "inner")} {
		c.Assert(os.MkdirAll(filepath.Join(root, directory), 0o700), qt.IsNil)
	}
	write(t, filepath.Join(root, ".git", "config"), "[core]\n")
	write(t, filepath.Join(root, "deep", "b.go"), "package p\n")
	requireSymlink(t, filepath.Join(root, "deep", "inner"), filepath.Join(root, "link"))
	policy := policyFor(t, root)
	sourceURI := watch.PathURI(source)
	fill := insertAt(0, 0, "#!/bin/sh\n")
	createAndFill := func(uri string) []map[string]any {
		return []map[string]any{createChange(uri, nil), textChange(uri, 0, fill)}
	}
	// URIs are built by hand where a path helper would clean the segments.
	raw := func(relative string) string { return watch.PathURI(root) + "/" + relative }
	for _, test := range []struct {
		name      string
		changes   []map[string]any
		documents map[string]Document
		code      contract.Code
	}{
		{"hook created and filled", createAndFill(raw(".git/hooks/pre-commit")), nil, contract.CodePermissionDenied},
		{"source renamed into a hook", []map[string]any{{"kind": "rename", "oldUri": sourceURI, "newUri": raw(".git/hooks/pre-commit")}}, nil, contract.CodePermissionDenied},
		{"gitdir file in a subdirectory", []map[string]any{createChange(raw("sub/.git"), nil)}, nil, contract.CodePermissionDenied},
		{"existing Git configuration", []map[string]any{textChange(raw(".git/config"), nil, insertAt(0, 0, "x"))}, nil, contract.CodePermissionDenied},
		{"Git directory in another case", createAndFill(raw(".GIT/hooks/pre-commit")), nil, contract.CodePermissionDenied},
		{"Git directory with a trailing dot", createAndFill(raw(".git./hooks/pre-commit")), nil, contract.CodePermissionDenied},
		// The kernel resolves link/.. to deep, so the editor would open the
		// existing deep/b.go while the check saw a missing b.go.
		{"parent segment through a link", []map[string]any{createChange(raw("link/../b.go"), nil), textChange(raw("b.go"), 0, fill)}, nil, contract.CodeInvalidConfiguration},
		{"parent segment in a text edit", []map[string]any{textChange(raw("deep/../a.go"), nil, insertAt(0, 0, "x"))}, nil, contract.CodeInvalidConfiguration},
		{"encoded parent segment", []map[string]any{createChange(raw("link/%2e%2e/b.go"), nil)}, nil, contract.CodeInvalidConfiguration},
		{"current-directory segment", []map[string]any{createChange(raw("./c.go"), nil)}, nil, contract.CodeInvalidConfiguration},
		{"buffer open under another case", createAndFill(raw("b.go")),
			map[string]Document{raw("B.go"): {URI: raw("B.go"), Version: 1, Content: []byte("package p\n")}}, contract.CodeConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			proposal, err := ValidateWorkspaceEdit(t.Context(), policy, documentChanges(t, test.changes...), test.documents)
			assertCode(t, err, test.code)
			c.Assert(proposal, qt.IsNil)
		})
	}
	// An ordinary new file next to the Git directory is still accepted.
	proposal, err := ValidateWorkspaceEdit(t.Context(), policy, documentChanges(t, createAndFill(raw("c.go"))...), nil)
	c.Assert(err, qt.IsNil)
	c.Assert(proposal.Preconditions, qt.DeepEquals, []Precondition{{URI: raw("c.go")}})
	for _, name := range []string{filepath.Join(".git", "hooks", "pre-commit"), filepath.Join("sub", ".git"), "b.go", "c.go"} {
		_, err := os.Lstat(filepath.Join(root, name))
		c.Assert(err, qt.ErrorIs, os.ErrNotExist, qt.Commentf("%s", name))
	}
}
