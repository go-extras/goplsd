package semanticindex

import (
	"context"
	"crypto/sha256"
	"maps"
	"slices"

	"github.com/go-extras/goplsd/internal/watch"
)

// An external witness retains only scan scope and revision. The file inventory
// is temporary and is used to verify the bytes actually read by the builder.
type externalWitness struct {
	options  watch.Options
	revision string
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
	return &externalWitness{options: options, revision: snapshot.Revision}, snapshot, nil
}

func (w *externalWitness) current(ctx context.Context) (bool, error) {
	if w == nil {
		return true, ctx.Err()
	}
	snapshot, err := watch.Scan(ctx, w.options)
	return err == nil && w.revision == snapshot.Revision, err
}

func (b *keyBuilder) verifyExternal(path string, data []byte) error {
	if b.external == nil || watch.Within(b.root, path) {
		return nil
	}
	entry, ok := b.external[path]
	if !ok || sha256.Sum256(data) != entry.Digest {
		return ErrInputsChanged
	}
	return nil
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
