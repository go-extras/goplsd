package semanticindex

import (
	"context"
	"errors"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestReleasePrunesObsoleteBaseAndRebasesAfterFullTurnover(t *testing.T) {
	originalA := binding{artifact: &artifact{key: "a"}, workspace: true}
	originalB := binding{artifact: &artifact{key: "b"}, workspace: true}
	editedA := binding{artifact: &artifact{key: "new-a"}, workspace: true}
	editedB := binding{artifact: &artifact{key: "new-b"}, workspace: true}
	base := packageSet{"a": originalA, "b": originalB}
	owner := &snapshot{packageSnapshot: packageSnapshot{base: base}, number: 1}
	pinned := &snapshot{packageSnapshot: packageSnapshot{base, packageSet{"a": editedA}}, number: 2}
	final := packageSet{"a": editedA, "b": editedB}
	changed := &snapshot{packageSnapshot: packageSnapshot{base, deltaFrom(base, final)}, number: 3}
	e := &Engine{buildSlot: make(chan struct{}, 1),
		base: base,
		checkouts: map[string]*checkout{
			"owner":   {current: 1, versions: map[uint64]*snapshot{1: owner}},
			"sibling": {current: 3, versions: map[uint64]*snapshot{2: pinned, 3: changed}},
		},
	}
	if err := e.Release(t.Context(), "owner", 1); err != nil {
		t.Fatal(err)
	}
	if len(e.base) != 1 || e.base["b"] != originalB || len(e.artifacts) != 3 || e.artifacts["a"] != nil {
		t.Fatalf("stale base or missing pinned data: base=%v, retained=%v", e.base, e.artifacts)
	}
	if pinned.base["a"] != originalA || pinned.delta["a"] != editedA {
		t.Fatal("release mutated a snapshot an in-flight query might still hold")
	}
	if err := e.Release(t.Context(), "sibling", 2); err != nil {
		t.Fatal(err)
	}
	view := e.checkouts["sibling"].versions[3]
	if len(view.delta) != 0 || len(e.artifacts) != 2 || view.base["a"] != editedA || view.base["b"] != editedB {
		t.Fatalf("turnover did not share a fresh base: base=%v, delta=%v, retained=%v", e.base, view.delta, e.artifacts)
	}
}

func TestReleaseKeepsRemovalInOlderReaderView(t *testing.T) {
	a := binding{artifact: &artifact{key: "a"}, workspace: true}
	b := binding{artifact: &artifact{key: "b"}, workspace: true}
	base := packageSet{"a": a, "b": b}
	removal := &snapshot{packageSnapshot: packageSnapshot{base, packageSet{"a": {}}}, number: 2}
	e := &Engine{buildSlot: make(chan struct{}, 1), base: base, checkouts: map[string]*checkout{
		"old":       {current: 1, versions: map[uint64]*snapshot{1: {number: 1}}},
		"remaining": {current: 2, versions: map[uint64]*snapshot{2: removal}},
	}}
	if err := e.Release(t.Context(), "old", 1); err != nil {
		t.Fatal(err)
	}
	got := e.checkouts["remaining"].versions[2]
	if len(got.delta) != 0 || len(got.base) != 1 || got.base["b"] != b || len(removal.delta) != 1 {
		t.Fatal("obsolete removal was retained or the reader's view was mutated")
	}
}

func TestReleaseClosesOnlyTheLastExternalWitnessReference(t *testing.T) {
	observer := watch.NewObservation(func(context.Context) (watch.Snapshot, error) {
		return watch.Snapshot{Revision: "current"}, nil
	})
	witness := &externalWitness{revision: "current", observations: observer}
	e := &Engine{buildSlot: make(chan struct{}, 1), checkouts: map[string]*checkout{
		"one": {current: 1, versions: map[uint64]*snapshot{1: {number: 1, external: witness}}},
		"two": {current: 2, versions: map[uint64]*snapshot{2: {number: 2, external: witness}}},
	}}
	if err := e.Release(t.Context(), "one", 1); err != nil {
		t.Fatal(err)
	}
	if current, err := witness.current(t.Context()); err != nil || !current {
		t.Fatalf("shared witness closed after first release: current=%v err=%v", current, err)
	}
	if err := e.Release(t.Context(), "two", 2); err != nil {
		t.Fatal(err)
	}
	if current, err := witness.current(t.Context()); current || !errors.Is(err, context.Canceled) {
		t.Fatalf("unused witness remained open: current=%v err=%v", current, err)
	}
}
