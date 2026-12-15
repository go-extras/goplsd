package semanticindex

import (
	"context"
	"errors"
	"testing"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestRejectedReconciliationReusesCheckedFactsOnlyAfterValidation(t *testing.T) {
	root, engine := declarationTestIndex(t)
	store := NewPersister(newMemoryStore(), 2)
	engine.persister = store
	t.Cleanup(func() {
		engine.Close()
		if err := store.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	writeDeclarationFixture(t, root, "go.mod", "module example.test/retry\n\ngo 1.26.11\n")
	write := func(source string) { writeDeclarationFixture(t, root, "file.go", source) }
	observe := func() watch.Snapshot {
		t.Helper()
		inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
		if err != nil {
			t.Fatal(err)
		}
		return inputs
	}
	write("package fixture\nfunc Value() int { return 1 }\n")
	before := observe()
	first, err := engine.AttachObserved(t.Context(), "work", root, nil, before, false, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	write("package fixture\n\nfunc Value() int { return 2 }\n")
	after := observe()
	rejected := contract.NewError(contract.CodeNotReady, contract.Identity{}, nil)
	edit := func(validate watch.SnapshotValidation) (Publication, error) {
		return engine.Reconcile(t.Context(), "work", first.Generation, before, after, ExternalObservation{}, nil, validate)
	}
	if _, err := edit(func(context.Context, watch.SnapshotInputProof) error { return rejected }); !errors.Is(err, rejected) {
		t.Fatalf("reconcile error = %v, want %v", err, rejected)
	}
	if engine.checkouts["work"].current != first.Generation || engine.retry == nil {
		t.Fatal("the failed publication did not keep its checked work private")
	}
	validated := false
	published, err := edit(func(context.Context, watch.SnapshotInputProof) error {
		validated = true
		return nil
	})
	if err != nil || !validated || published.Work.TypeChecks != 0 || published.Work.Hits != 1 {
		t.Fatalf("retry: validated=%t, work=%+v, error=%v", validated, published.Work, err)
	}
	result, err := engine.Lookup(t.Context(), Query{Checkout: "work", Generation: published.Generation,
		File: "file.go", Offset: len("package fixture\n\nfunc ")}, false)
	if err != nil || len(result.Locations) != 1 || result.Locations[0].StartLine != 2 {
		t.Fatalf("published successor: locations=%+v, error=%v", result.Locations, err)
	}
}
