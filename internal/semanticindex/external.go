package semanticindex

import (
	"context"
	"maps"
	"slices"

	"github.com/go-extras/goplsd/internal/watch"
)

// An external witness retains only scan scope and revision. The file inventory
// is temporary and is used to verify the bytes actually read by the builder.
type externalWitness struct {
	options      watch.Options
	revision     string
	observations *watch.Observation[bool]
}

func externalInputs(ctx context.Context, root string, order []packageInput, maxFiles int, maxBytes int64) (*externalWitness, watch.Snapshot, error) {
	deep, shallow, files := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range order {
		if !watch.Within(root, p.Dir) {
			if len(p.EmbedPatterns) > 0 {
				deep[p.Dir] = true
			} else {
				shallow[p.Dir] = true
			}
		}
		for m := p.Module; m != nil; m = m.Replace {
			if m.GoMod != "" && !watch.Within(root, m.GoMod) {
				files[m.GoMod] = true
			}
		}
	}
	if len(deep)+len(shallow)+len(files) == 0 {
		return nil, watch.Snapshot{}, nil
	}
	for dir := range deep {
		delete(shallow, dir)
	}
	options, err := watch.Pin(watch.Options{
		Roots: slices.Sorted(maps.Keys(deep)), ShallowRoots: slices.Sorted(maps.Keys(shallow)),
		Files: slices.Sorted(maps.Keys(files)), MaxFiles: maxFiles, MaxBytes: maxBytes, MaxRegistrations: 1,
	})
	if err != nil {
		return nil, watch.Snapshot{}, err
	}
	snapshot, err := watch.Scan(ctx, options)
	if err != nil {
		return nil, watch.Snapshot{}, err
	}
	witness := &externalWitness{options: options, revision: snapshot.Revision}
	witness.observations = watch.NewObservation(witness.scan)
	return witness, snapshot, nil
}

func (w *externalWitness) current(ctx context.Context) (bool, error) {
	if w == nil {
		return true, ctx.Err()
	}
	return w.observations.Observe(ctx)
}

func (w *externalWitness) scan(ctx context.Context) (bool, error) {
	snapshot, err := watch.Scan(ctx, w.options)
	return err == nil && w.revision == snapshot.Revision, err
}

// shareWitness runs under the engine mutex. Snapshots share equivalent pinned
// authorities for their lifetime, including the verification worker's queue.
func (e *Engine) shareWitness(candidate *externalWitness) *externalWitness {
	if candidate == nil {
		return nil
	}
	for _, live := range e.checkouts {
		for _, snapshot := range live.versions {
			current := snapshot.external
			if current != nil && current.revision == candidate.revision && current.options.SamePinnedScope(candidate.options) {
				return current
			}
		}
	}
	return candidate
}

// Current validates the external inputs of a published generation. The caller
// separately verifies the selected checkout and its configuration.
func (e *Engine) Current(ctx context.Context, checkout string, generation uint64) (bool, error) {
	snapshot, err := e.find(Query{Checkout: checkout, Generation: generation})
	if err != nil {
		return false, err
	}
	return snapshot.external.current(ctx)
}
