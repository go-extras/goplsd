package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

// The answer needs a registered project, but it neither starts an engine nor
// creates a context.
func TestSourceAnswerLoadsNothing(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, factory := testService(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/partial\n\ngo 1.27\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc main() { fromTags() }\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "tagged.go"), []byte("//go:build special && go1.27\n\npackage main\n\nfunc fromTags() {}\n"), 0o600), qt.IsNil)
	arguments := json.RawMessage(`{"query":"fromTags"}`)
	_, err = s.SourceAnswer(t.Context(), bridge.Selection{Root: root}, "go_search", arguments)
	c.Assert(err, qt.IsNotNil)

	added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{Name: "partial", Root: root, Discovery: "none",
		DefaultProfile: "default", Profiles: map[string]project.Profile{"default": {BuildFlags: []string{"-tags=special"}}, "plain": {}}}})
	c.Assert(added.Error, qt.IsNil)
	answer, err := s.SourceAnswer(t.Context(), bridge.Selection{Root: root}, "go_search", arguments)
	c.Assert(err, qt.IsNil)
	c.Assert(answer.Text, qt.Equals, "Symbols that contain the query, the best first. Paths are relative to "+filepath.ToSlash(root)+"\n\tfromTags (function) tagged.go:5\n")
	c.Assert(answer.CanMiss, qt.Not(qt.Equals), "")
	answer, err = s.SourceAnswer(t.Context(), bridge.Selection{Root: root, Profile: "plain"}, "go_search", arguments)
	c.Assert(err, qt.IsNil)
	c.Assert(answer.Text, qt.Equals, "No symbols found.\n")

	_, err = s.SourceAnswer(t.Context(), bridge.Selection{Root: root}, "go_symbol_references", arguments)
	c.Assert(codeIs(err, contract.CodeNotReady), qt.IsTrue)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
	c.Assert(s.contexts, qt.HasLen, 0)

	// The ID of a context stands for one build of the project.
	known, err := s.resolve(t.Context(), bridge.Selection{Root: root})
	c.Assert(err, qt.IsNil)
	selected := bridge.Selection{ContextID: known.ID}
	_, err = s.SourceAnswer(t.Context(), selected, "go_search", arguments)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/renamed\n\ngo 1.27\n"), 0o600), qt.IsNil)
	_, err = s.SourceAnswer(t.Context(), selected, "go_search", arguments)
	c.Assert(codeIs(err, contract.CodeStaleGeneration), qt.IsTrue, qt.Commentf("%v", err))
	c.Assert(s.sourceSlots, qt.HasLen, 0)
}
