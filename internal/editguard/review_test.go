package editguard

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

func reviewRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	qt.New(t).Assert(err, qt.IsNil)
	return root
}

// Use RawMessage for unrelated fields so a float64 round trip cannot silently
// round integers or reject the valid JSON exponent while preparing selectors.
func checkPreparedSelectors(t *testing.T, root, spelling string) {
	t.Helper()
	policy := policyFor(t, root)
	selectorFile := spelling + string(filepath.Separator) + "a.go"
	selectorFiles := []string{selectorFile, spelling + string(filepath.Separator) + "b.go"}
	canonicalFile := filepath.Join(root, "a.go")
	canonicalFiles := []string{canonicalFile, filepath.Join(root, "b.go")}
	other := json.RawMessage(`{"integer":9007199254740993,"huge":1e999,"negativeZero":-0,"path":"file:///outside/not-a-selector","nested":[null,false,{"x":true}]}`)
	rangeValue := json.RawMessage(`{"start":{"line":0,"character":0},"end":{"line":0,"character":0}}`)
	cases := []struct {
		name, tool, field string
		input, want       any
	}{
		{"diagnostic files", "go_diagnostics", "files", selectorFiles, canonicalFiles},
		{"workspace path", "go_workspace", "dir", spelling, root},
		{"workspace URI", "go_workspace", "dir", watch.PathURI(spelling), watch.PathURI(root)},
		{"reference location", "go_references", "location", map[string]any{"uri": watch.PathURI(selectorFile), "range": rangeValue, "future": other}, map[string]any{"uri": watch.PathURI(canonicalFile), "range": rangeValue, "future": other}},
	}
	cases = append(cases, struct {
		name, tool, field string
		input, want       any
	}{"path start", "go_call_hierarchy", "from_file", selectorFile, canonicalFile})
	for _, tool := range []string{"go_context", "go_file_context", "go_file_metadata", "go_file_diagnostics", "go_symbol_references", "go_rename_symbol", "go_call_hierarchy", "go_symbol_source"} {
		cases = append(cases, struct {
			name, tool, field string
			input, want       any
		}{tool, tool, "file", selectorFile, canonicalFile})
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			args := map[string]any{test.field: test.input, "future": other, "position": json.RawMessage(`18446744073709551615`), "optional": nil}
			original, err := json.Marshal(args)
			c.Assert(err, qt.IsNil)
			prepared, err := PrepareArguments(policy, test.tool, json.RawMessage(original))
			c.Assert(err, qt.IsNil)
			var fields map[string]json.RawMessage
			c.Assert(json.Unmarshal(prepared, &fields), qt.IsNil)
			want, err := json.Marshal(test.want)
			c.Assert(err, qt.IsNil)
			c.Assert(string(fields[test.field]), qt.Equals, string(want))
			c.Assert(string(fields["future"]), qt.Equals, string(other))
			c.Assert(string(fields["position"]), qt.Equals, "18446744073709551615")
			c.Assert(string(fields["optional"]), qt.Equals, "null")
			c.Assert(fields, qt.HasLen, len(args))
			after, err := json.Marshal(args)
			c.Assert(err, qt.IsNil)
			c.Assert(after, qt.DeepEquals, original)
		})
	}
}

func TestPrepareArgumentsCanonicalizesSelectorsAndPreservesRawFields(t *testing.T) {
	t.Parallel()
	root := reviewRoot(t)
	write(t, filepath.Join(root, "a.go"), "package p\n")
	write(t, filepath.Join(root, "b.go"), "package p\n")
	// Preserve the explicit dot component instead of letting filepath.Join clean
	// it before the production path receives the selector.
	checkPreparedSelectors(t, root, root+string(filepath.Separator)+".")
}

func TestPrepareArgumentsCanonicalizesAnAncestorAlias(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	base := reviewRoot(t)
	physical := filepath.Join(base, "physical")
	root := filepath.Join(physical, "checkout")
	c.Assert(os.MkdirAll(root, 0o700), qt.IsNil)
	write(t, filepath.Join(root, "a.go"), "package p\n")
	write(t, filepath.Join(root, "b.go"), "package p\n")
	alias := filepath.Join(base, "alias")
	requireSymlink(t, physical, alias)
	// This is the same ancestor relationship as /var -> /private/var on macOS.
	checkPreparedSelectors(t, root, filepath.Join(alias, "checkout"))
}

func TestPrepareArgumentsPreservesMalformedNativeSelectors(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := reviewRoot(t)
	path := filepath.Join(root, "a.go")
	write(t, path, "package p\n")
	policy := policyFor(t, root)
	mixedFiles, err := json.Marshal([]any{path, nil})
	c.Assert(err, qt.IsNil)
	cases := []struct {
		name, tool, input string
	}{
		{"null file", "go_file_context", `{"file":null}`},
		{"numeric file", "go_file_context", `{"file":9}`},
		{"boolean file", "go_file_context", `{"file":false}`},
		{"object file", "go_file_context", `{"file":{"path":"a.go"}}`},
		{"array file", "go_file_context", `{"file":["a.go"]}`},
		{"empty file of references", "go_symbol_references", `{"file":"","symbol":"T.M"}`},
		{"empty file of sources", "go_symbol_source", `{"file":"","symbols":["T.M"]}`},
		{"empty file of callers", "go_call_hierarchy", `{"file":"","from_file":"","symbol":"T.M"}`},
		{"null files", "go_diagnostics", `{"files":null}`},
		{"string files", "go_diagnostics", `{"files":"a.go"}`},
		{"null file element", "go_diagnostics", `{"files":[null]}`},
		{"mixed file elements", "go_diagnostics", `{"files":` + string(mixedFiles) + `}`},
		{"object file element", "go_diagnostics", `{"files":[{}]}`},
		{"null directory", "go_workspace", `{"dir":null}`},
		{"empty directory", "go_workspace", `{"dir":""}`},
		{"object directory", "go_workspace", `{"dir":{"path":"a.go"}}`},
		{"null location", "go_references", `{"location":null}`},
		{"numeric location", "go_references", `{"location":9}`},
		{"null location URI", "go_references", `{"location":{"uri":null,"line":0}}`},
		{"numeric location URI", "go_references", `{"location":{"uri":9,"line":0}}`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			prepared, err := PrepareArguments(policy, test.tool, json.RawMessage(test.input))
			c.Assert(err, qt.IsNil)
			var before, after map[string]json.RawMessage
			c.Assert(json.Unmarshal([]byte(test.input), &before), qt.IsNil)
			c.Assert(json.Unmarshal(prepared, &after), qt.IsNil)
			c.Assert(after, qt.DeepEquals, before)
		})
	}
}

func TestNativeReferenceURICompatibilityKeepsStrictScope(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	base := reviewRoot(t)
	root, outside := filepath.Join(base, "checkout"), filepath.Join(base, "outside")
	for _, directory := range []string{root, outside} {
		c.Assert(os.Mkdir(directory, 0o700), qt.IsNil)
		write(t, filepath.Join(directory, "a.go"), "package p\n")
	}
	policy := policyFor(t, root)
	canonicalURI := watch.PathURI(filepath.Join(root, "a.go"))
	twoSlashURI := strings.Replace(canonicalURI, "file:///", "file://", 1)
	rangeValue := json.RawMessage(`{"start":{"line":0,"character":0},"end":{"line":0,"character":0}}`)
	args := map[string]any{"location": map[string]any{"uri": twoSlashURI, "range": rangeValue}}
	prepared, err := PrepareArguments(policy, "go_references", args)
	c.Assert(err, qt.IsNil)
	var result struct {
		Location struct {
			URI string `json:"uri"`
		} `json:"location"`
	}
	c.Assert(json.Unmarshal(prepared, &result), qt.IsNil)
	c.Assert(result.Location.URI, qt.Equals, canonicalURI)
	_, err = watch.URIPath(twoSlashURI)
	assertCode(t, err, contract.CodeInvalidConfiguration)
	for _, uri := range []string{
		watch.PathURI(root) + "/%2e%2e/outside/a.go",
		strings.Replace(watch.PathURI(filepath.Join(outside, "a.go")), "file:///", "file://", 1),
	} {
		args["location"] = map[string]any{"uri": uri, "range": rangeValue}
		prepared, err = PrepareArguments(policy, "go_references", args)
		assertCode(t, err, contract.CodePermissionDenied)
		c.Assert(prepared, qt.IsNil)
	}
	// Structured edits retain the strict URI parser used by watches.
	raw := reviewWorkspaceEdit(t, twoSlashURI, []json.RawMessage{json.RawMessage(`{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":0}},"newText":""}`)}, false)
	_, err = ValidateWorkspaceEdit(t.Context(), policy, raw, nil)
	assertCode(t, err, contract.CodeInvalidConfiguration)
}

func reviewWorkspaceEdit(t *testing.T, uri string, edits []json.RawMessage, documentChanges bool) json.RawMessage {
	t.Helper()
	var value any = map[string]any{"changes": map[string]any{uri: edits}}
	if documentChanges {
		value = map[string]any{"documentChanges": []any{map[string]any{"textDocument": map[string]any{"uri": uri, "version": nil}, "edits": edits}}}
	}
	raw, err := json.Marshal(value)
	qt.New(t).Assert(err, qt.IsNil)
	return raw
}

func TestTextEditsRequireExplicitRangeTextAndPositionFields(t *testing.T) {
	t.Parallel()
	root := reviewRoot(t)
	path := filepath.Join(root, "a.go")
	write(t, path, "package p\n")
	policy := policyFor(t, root)
	uri := watch.PathURI(path)
	valid := json.RawMessage(`{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":0}},"newText":""}`)
	for _, documentChanges := range []bool{false, true} {
		name := "changes"
		if documentChanges {
			name = "documentChanges"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("explicit zero and empty text", func(t *testing.T) {
				c := qt.New(t)
				proposal, err := ValidateWorkspaceEdit(t.Context(), policy, reviewWorkspaceEdit(t, uri, []json.RawMessage{valid}, documentChanges), nil)
				c.Assert(err, qt.IsNil)
				c.Assert(proposal.Preconditions, qt.HasLen, 1)
				c.Assert(proposal.Preconditions[0].URI, qt.Equals, uri)
			})
			for _, fields := range [][]string{{"range"}, {"newText"}, {"range", "start"}, {"range", "end"}, {"range", "start", "line"}, {"range", "start", "character"}, {"range", "end", "line"}, {"range", "end", "character"}} {
				for _, null := range []bool{false, true} {
					name := "missing "
					if null {
						name = "null "
					}
					t.Run(name+strings.Join(fields, "."), func(t *testing.T) {
						c := qt.New(t)
						var edit map[string]any
						c.Assert(json.Unmarshal(valid, &edit), qt.IsNil)
						parent := edit
						for _, field := range fields[:len(fields)-1] {
							child, ok := parent[field].(map[string]any)
							c.Assert(ok, qt.IsTrue)
							parent = child
						}
						last := fields[len(fields)-1]
						if null {
							parent[last] = nil
						} else {
							delete(parent, last)
						}
						malformed, err := json.Marshal(edit)
						c.Assert(err, qt.IsNil)
						proposal, err := ValidateWorkspaceEdit(t.Context(), policy, reviewWorkspaceEdit(t, uri, []json.RawMessage{malformed}, documentChanges), nil)
						assertCode(t, err, contract.CodeInvalidConfiguration)
						c.Assert(proposal, qt.IsNil)
					})
				}
			}
		})
	}
}

func TestTextEditsRespectSameStartInsertionOrdering(t *testing.T) {
	t.Parallel()
	root := reviewRoot(t)
	path := filepath.Join(root, "a.go")
	write(t, path, "abc\n")
	policy := policyFor(t, root)
	uri := watch.PathURI(path)
	insertion := json.RawMessage(`{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":0}},"newText":"prefix"}`)
	replacement := json.RawMessage(`{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":1}},"newText":"A"}`)
	for _, test := range []struct {
		name    string
		edits   []json.RawMessage
		allowed bool
	}{
		{"insertion before replacement", []json.RawMessage{insertion, replacement}, true},
		{"replacement before insertion", []json.RawMessage{replacement, insertion}, false},
		{"multiple insertions before replacement", []json.RawMessage{insertion, insertion, replacement}, true},
		{"insertion after same-start replacement", []json.RawMessage{insertion, replacement, insertion}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			proposal, err := ValidateWorkspaceEdit(t.Context(), policy, reviewWorkspaceEdit(t, uri, test.edits, false), nil)
			if test.allowed {
				c.Assert(err, qt.IsNil)
				c.Assert(proposal.Preconditions, qt.HasLen, 1)
			} else {
				assertCode(t, err, contract.CodeInvalidConfiguration)
				c.Assert(proposal, qt.IsNil)
			}
		})
	}
}

func TestResourceOperationsAllowOrdinaryMissingDestinations(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := reviewRoot(t)
	source := filepath.Join(root, "a.go")
	write(t, source, "package p\n")
	policy := policyFor(t, root)
	sourceURI, missingURI := watch.PathURI(source), watch.PathURI(filepath.Join(root, "missing.go"))
	for _, test := range []struct {
		name, operation string
		preconditions   int
	}{
		{"create", fmt.Sprintf(`{"kind":"create","uri":%q}`, missingURI), 1},
		{"rename", fmt.Sprintf(`{"kind":"rename","oldUri":%q,"newUri":%q}`, sourceURI, missingURI), 2},
		{"optional delete", fmt.Sprintf(`{"kind":"delete","uri":%q,"options":{"ignoreIfNotExists":true}}`, missingURI), 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			proposal, err := ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(`{"documentChanges":[`+test.operation+`]}`), nil)
			c.Assert(err, qt.IsNil)
			c.Assert(proposal.Preconditions, qt.HasLen, test.preconditions)
			missing := false
			for _, precondition := range proposal.Preconditions {
				if precondition.URI == missingURI {
					missing = true
					c.Assert(precondition.Exists, qt.IsFalse)
					c.Assert(precondition.SHA256, qt.Equals, "")
				}
			}
			c.Assert(missing, qt.IsTrue)
		})
	}
	_, err := os.Lstat(filepath.Join(root, "missing.go"))
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	// #nosec G304 -- Read the test-owned source to prove proposal validation is read-only.
	content, err := os.ReadFile(source)
	c.Assert(err, qt.IsNil)
	c.Assert(string(content), qt.Equals, "package p\n")
}

func TestResourceOperationsRejectLiveAndDanglingFinalSymlinks(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := reviewRoot(t)
	source, target := filepath.Join(root, "source.go"), filepath.Join(root, "target.go")
	write(t, source, "package source\n")
	write(t, target, "package target\n")
	policy := policyFor(t, root)
	// Capture ordinary files first. A symlink to a captured referent must still
	// be rejected as a named resource endpoint, not rewritten to that referent.
	for _, test := range []struct{ name, target string }{{"live", target}, {"dangling", filepath.Join(root, "absent.go")}} {
		t.Run(test.name, func(t *testing.T) {
			link := filepath.Join(root, test.name+".go")
			requireSymlink(t, test.target, link)
			linkURI, sourceURI := watch.PathURI(link), watch.PathURI(source)
			missingURI := watch.PathURI(filepath.Join(root, "renamed.go"))
			for _, operation := range []string{
				fmt.Sprintf(`{"kind":"create","uri":%q,"options":{"overwrite":true}}`, linkURI),
				fmt.Sprintf(`{"kind":"delete","uri":%q,"options":{"ignoreIfNotExists":true}}`, linkURI),
				fmt.Sprintf(`{"kind":"rename","oldUri":%q,"newUri":%q}`, linkURI, missingURI),
				fmt.Sprintf(`{"kind":"rename","oldUri":%q,"newUri":%q,"options":{"overwrite":true}}`, sourceURI, linkURI),
			} {
				proposal, err := ValidateWorkspaceEdit(t.Context(), policy, json.RawMessage(`{"documentChanges":[`+operation+`]}`), nil)
				assertCode(t, err, contract.CodeUnsupportedBackend)
				qt.New(t).Assert(proposal, qt.IsNil)
			}
			info, err := os.Lstat(link)
			c := qt.New(t)
			c.Assert(err, qt.IsNil)
			c.Assert(info.Mode()&os.ModeSymlink, qt.Equals, os.ModeSymlink)
		})
	}
	// #nosec G304 -- Read the test-owned referent to prove rejected operations did not modify it.
	content, err := os.ReadFile(target)
	c.Assert(err, qt.IsNil)
	c.Assert(string(content), qt.Equals, "package target\n")
}
