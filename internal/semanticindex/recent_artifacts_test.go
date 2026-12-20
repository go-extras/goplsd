package semanticindex

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

// A switch changes both the exported API and the position of F. Releasing
// the old generation after every switch makes it impossible to borrow its
// answers from a still-live snapshot.
func TestMemoryOnlyBranchSwitches(t *testing.T) {
	c := qt.New(t)
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	const (
		first  = "package base\nfunc F() int { return 1 }\n"
		second = "package base\nfunc G() int { return 2 }\nfunc F() int { return 1 }\n"
		third  = "package base\nfunc H() int { return 3 }\n\nfunc F() int { return 1 }\n"
		user   = "package use%d\nimport \"example.test/toggle/base\"\nvar V = base.F()\n"
	)
	writeDeclarationFixture(t, root, "go.mod", "module example.test/toggle\n\ngo 1.27.5\n")
	writeDeclarationFixture(t, root, "base/base.go", first)
	for i := range 8 {
		writeDeclarationFixture(t, root, fmt.Sprintf("use%d/use.go", i), fmt.Sprintf(user, i))
	}
	engine := persistEngine(t, nil)
	pub, err := engine.Attach(ctx, "toggle", root, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(pub.Work.TypeChecks, qt.Equals, 9)
	for i, step := range []struct {
		source string
		line   int
		checks int
	}{
		{second, 2, 9},
		{first, 1, 0},
		{second, 2, 0},
		{first, 1, 0},
		{third, 3, 9},
	} {
		writeDeclarationFixture(t, root, "base/base.go", step.source)
		prior := pub.Generation
		pub, err = engine.Update(ctx, "toggle", prior, nil)
		c.Assert(err, qt.IsNil)
		c.Assert(engine.Release(ctx, "toggle", prior), qt.IsNil)
		answer, err := engine.Lookup(ctx, Query{
			Checkout: "toggle", Generation: pub.Generation,
			File: "use0/use.go", Offset: strings.Index(fmt.Sprintf(user, 0), "F()"),
		}, false)
		c.Assert(err, qt.IsNil)
		c.Assert(answer.Locations, qt.DeepEquals, []Span{{
			File: "base/base.go", StartLine: step.line, StartColumn: 5, EndLine: step.line, EndColumn: 6,
		}})
		c.Assert(pub.Work.TypeChecks, qt.Equals, step.checks, qt.Commentf("switch %d", i+1))
		c.Assert(pub.Work.Hits, qt.Equals, 9-step.checks)
		c.Assert(pub.Work.RecentHits, qt.Equals, 9-step.checks)
		c.Assert(engine.Ownership().RecentArtifacts, qt.Equals, 9)
		c.Assert(pub.Work.StoreHits, qt.Equals, 0)
	}
	c.Assert(engine.Ownership().RecentHits, qt.Equals, 27)
	c.Assert(engine.Release(ctx, "toggle", pub.Generation), qt.IsNil)
	c.Assert(engine.Ownership().RecentArtifacts, qt.Equals, 0)
	writeDeclarationFixture(t, root, "base/base.go", first)
	pub, err = engine.Attach(ctx, "toggle", root, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(pub.Work.TypeChecks, qt.Equals, 9)
	c.Assert(engine.Release(ctx, "toggle", pub.Generation), qt.IsNil)
}

func TestRecentArtifactsFollowTheLiveSet(t *testing.T) {
	c := qt.New(t)
	var recent recentArtifacts
	live := map[string]*artifact{"x": {key: "x"}, "y": {key: "y"}}
	old := &artifact{key: "a"}
	recent.keepDropped(map[string]*artifact{
		"x": live["x"], "a": old, "pending": {exportPending: true}, "compiler": {compilerExport: "file"},
	}, live)
	c.Assert(recent.byKey, qt.HasLen, 1)
	c.Assert(recent.byKey["a"], qt.Equals, old)
	recent.keepDropped(map[string]*artifact{"b": {key: "b"}}, live)
	recent.forgetLive(map[string]*artifact{"a": old})
	c.Assert(recent.order, qt.DeepEquals, []string{"b"})
	c.Assert(recent.byKey["a"], qt.IsNil)
	recent.keepDropped(map[string]*artifact{"a": old}, live)
	c.Assert(recent.order, qt.DeepEquals, []string{"b", "a"})
	recent.keepDropped(nil, map[string]*artifact{"x": live["x"]})
	c.Assert(recent.byKey, qt.HasLen, 1)
	c.Assert(recent.byKey["a"], qt.Equals, old)
	c.Assert(recent.order, qt.DeepEquals, []string{"a"})
	recent.keepDropped(live, nil)
	c.Assert(recent.byKey, qt.IsNil)
	c.Assert(recent.order, qt.IsNil)
}

func TestRecentArtifactsHaveAnAbsoluteLimit(t *testing.T) {
	c := qt.New(t)
	var recent recentArtifacts
	live, dropped := make(map[string]*artifact), make(map[string]*artifact)
	for i := range maxRecentArtifacts + 1 {
		key := fmt.Sprint(i)
		live[key] = &artifact{key: key}
		dropped["old"+key] = &artifact{key: "old" + key}
	}
	recent.keepDropped(dropped, live)
	c.Assert(recent.byKey, qt.HasLen, maxRecentArtifacts)
	c.Assert(recent.order, qt.HasLen, maxRecentArtifacts)
	oldest := recent.order[0]
	recent.keepDropped(map[string]*artifact{"next": {key: "next"}}, live)
	c.Assert(recent.byKey, qt.HasLen, maxRecentArtifacts)
	c.Assert(recent.order, qt.HasLen, maxRecentArtifacts)
	c.Assert(recent.byKey[oldest], qt.IsNil)
	c.Assert(recent.byKey["next"].key, qt.Equals, "next")
}

func TestRecentArtifactsRequireMemoryOnlyReuse(t *testing.T) {
	for _, test := range []struct {
		name  string
		reuse bool
		store bool
	}{
		{name: "store", store: true, reuse: true},
		{name: "reuse disabled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			var persister *Persister
			if test.store {
				persister = NewPersister(newMemoryStore(), 4)
				defer closePersister(t, persister)
			}
			ctx := t.Context()
			root, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			writeDeclarationFixture(t, root, "go.mod", "module example.test/toggle\n\ngo 1.27.5\n")
			writeDeclarationFixture(t, root, "fixture.go", "package fixture\nfunc F() {}\n")
			engine := persistEngine(t, persister)
			engine.reuse = test.reuse
			first, err := engine.Attach(ctx, "workspace", root, nil)
			c.Assert(err, qt.IsNil)
			writeDeclarationFixture(t, root, "fixture.go", "package fixture\nfunc G() {}\n")
			second, err := engine.Update(ctx, "workspace", first.Generation, nil)
			c.Assert(err, qt.IsNil)
			c.Assert(engine.Release(ctx, "workspace", first.Generation), qt.IsNil)
			c.Assert(engine.Ownership().ArtifactEntries, qt.Equals, 1)
			c.Assert(engine.Ownership().RecentArtifacts, qt.Equals, 0)
			c.Assert(engine.Release(ctx, "workspace", second.Generation), qt.IsNil)
		})
	}
}

func TestRecentArtifactsSurviveRejectedSuccessor(t *testing.T) {
	c := qt.New(t)
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	const first = "package fixture\nfunc F() {}\n"
	writeDeclarationFixture(t, root, "go.mod", "module example.test/toggle\n\ngo 1.27.5\n")
	writeDeclarationFixture(t, root, "fixture.go", first)
	engine := persistEngine(t, nil)
	original, err := engine.Attach(ctx, "workspace", root, nil)
	c.Assert(err, qt.IsNil)
	writeDeclarationFixture(t, root, "fixture.go", "package fixture\nfunc G() {}\n")
	changed, err := engine.Update(ctx, "workspace", original.Generation, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(engine.Release(ctx, "workspace", original.Generation), qt.IsNil)
	writeDeclarationFixture(t, root, "fixture.go", first)
	inputs, err := watch.Scan(ctx, watch.Options{Roots: []string{root}, MaxFiles: 10, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	reconcile := func(validation error) (Publication, error) {
		return engine.Reconcile(ctx, "workspace", changed.Generation, watch.Snapshot{}, inputs, ExternalObservation{},
			nil, func(context.Context, watch.SnapshotInputProof) error { return validation })
	}
	_, err = reconcile(ErrInputsChanged)
	c.Assert(err, qt.ErrorIs, ErrInputsChanged)
	c.Assert(engine.Ownership().RecentArtifacts, qt.Equals, 1)
	c.Assert(engine.Ownership().RecentHits, qt.Equals, 0)
	returned, err := reconcile(nil)
	c.Assert(err, qt.IsNil)
	c.Assert(returned.Work.RecentHits, qt.Equals, 1)
	c.Assert(returned.Work.TypeChecks, qt.Equals, 0)
	c.Assert(engine.Release(ctx, "workspace", returned.Generation), qt.IsNil)
}
