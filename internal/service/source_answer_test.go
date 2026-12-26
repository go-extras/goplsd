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

	outline := json.RawMessage(`{"file":"tagged.go"}`)
	answer, err = s.SourceAnswer(t.Context(), bridge.Selection{Root: root, Profile: "plain"}, "go_symbol_source", outline)
	c.Assert(err, qt.IsNil)
	c.Assert(answer.Text, qt.Contains, "selected with -tags=special\n\t5 func fromTags()\n")
	c.Assert(answer.CanMiss, qt.Equals, "")
	c.Assert(answer.Failed, qt.IsFalse)
	answer, err = s.SourceAnswer(t.Context(), bridge.Selection{Root: root}, "go_symbol_source", json.RawMessage(`{"file":"absent.go"}`))
	c.Assert(err, qt.IsNil)
	c.Assert(answer.Failed, qt.IsTrue)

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

// An answer tells an agent to use dir only if that works.
func TestSourceAnswerNamesServedModules(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	checkout, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(checkout, name) }
	c.Assert(os.Mkdir(in(".git"), 0o700), qt.IsNil)
	for _, name := range []string{"app", "tool", "lib"} {
		c.Assert(os.Mkdir(in(name), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(in(name), "go.mod"), []byte("module example.com/"+name+"\n\ngo 1.27\n"), 0o600), qt.IsNil)
	}
	for _, name := range []string{"tool", "lib"} {
		c.Assert(os.WriteFile(filepath.Join(in(name), "lint.go"), []byte("package "+name+"\n\nfunc Lint() {}\n"), 0o600), qt.IsNil)
	}
	register := func(root string) {
		added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: root, Discovery: "none"}})
		c.Assert(added.Error, qt.IsNil)
	}
	search := func() string {
		answer, err := s.SourceAnswer(t.Context(), bridge.Selection{Root: in("app")}, "go_search", json.RawMessage(`{"query":"Lint"}`))
		c.Assert(err, qt.IsNil)
		return answer.Text
	}
	const served = "Set dir to ask about one of them:\n\t"
	const foreign = "run `goplsd project add --root DIRECTORY` to ask about them:\n\t"
	const has = "\n\t\thas Lint (function) lint.go:3\n"
	register(in("app"))
	c.Check(search(), qt.Contains, foreign+in("lib")+has+"\t"+in("tool")+has)
	c.Check(search(), qt.Not(qt.Contains), served)
	register(in("tool"))
	c.Check(search(), qt.Contains, served+in("tool")+has)
	c.Check(search(), qt.Contains, foreign+in("lib")+has)
	register(checkout)
	c.Check(search(), qt.Contains, served+in("lib")+has+"\t"+in("tool")+has)
	c.Check(search(), qt.Not(qt.Contains), foreign)
}
