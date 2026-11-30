package semanticindex

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

type discoveredInputs struct {
	order     []packageInput
	inputs    watch.Snapshot
	external  *externalWitness
	graph     [sha256.Size]byte
	workspace [sha256.Size]byte
}

func (e *Engine) discover(ctx context.Context, p publishRequest, prior *snapshot, builder *keyBuilder) (discoveredInputs, error) {
	stats := builder.stats
	environment := e.environment
	if p.inputs != nil {
		environment = freshMetadataEnvironment(environment)
	}
	start := time.Now()
	order, err := packageOrder(ctx, e.goPath, p.Root, environment, p.Tags, e.maxBytes, stats)
	if err != nil {
		return discoveredInputs{}, err
	}
	if len(order) == 0 {
		return discoveredInputs{}, errors.New("empty package graph")
	}
	stats.elapsed("discovery", start)
	discovery := discoveredInputs{order: order}
	if e.maxFiles <= 0 {
		return discovery, nil
	}
	if p.inputs != nil {
		start := time.Now()
		discovery.graph, err = graphDigest(order)
		stats.elapsed("metadata-fingerprint", start)
		if err != nil {
			return discoveredInputs{}, err
		}
	}
	alternates, err := alternateModuleInputs(builder, order, environment, e.maxFiles)
	if err != nil {
		return discoveredInputs{}, err
	}
	start = time.Now()
	if p.inputs != nil && prior != nil && prior.external != nil && p.goHeaders == prior.goHeaders && discovery.graph == prior.graph && slices.Equal(prior.tags, p.Tags) &&
		slices.Equal(alternates.directories, prior.external.options.GoCandidates) && slices.Equal(alternates.declarations, prior.external.alternateDeclarations) {
		// The complete metadata, including every selected path, agrees with
		// the prior build. The already pinned external scope covers it.
		observed, scanErr := watch.Scan(ctx, prior.external.options)
		if scanErr == nil && (!p.goHeaders || observed.Revision == prior.external.revision) {
			discovery.external = prior.external
			discovery.inputs = observed
			if observed.Revision != prior.external.revision {
				discovery.external = newExternalWitness(prior.external.options, observed.Revision)
				discovery.external.alternateDeclarations = alternates.declarations
			}
		}
	}
	if discovery.external == nil {
		discovery.external, discovery.inputs, err = externalInputs(ctx, p.Root, order, e.maxFiles, e.maxBytes, p.goHeaders, alternates)
	}
	stats.elapsed("external-inventory", start)
	if err != nil {
		return discoveredInputs{}, err
	}
	if discovery.external == nil {
		return discovery, nil
	}
	if p.inputs != nil {
		start := time.Now()
		discovery.workspace, err = builder.workspaceMetadataDigest()
		stats.elapsed("metadata-fingerprint", start)
		if err != nil {
			return discoveredInputs{}, err
		}
	}
	// Both input proofs and the full package graph agree with the prior
	// build. Publication still checks the inputs after analysis.
	if prior != nil && discovery.external == prior.external && discovery.workspace == prior.workspace {
		stats.MetadataMatches++
		return discovery, nil
	}
	confirmed, err := packageOrder(ctx, e.goPath, p.Root, environment, p.Tags, e.maxBytes, stats)
	if err != nil {
		return discoveredInputs{}, err
	}
	if !reflect.DeepEqual(order, confirmed) {
		return discoveredInputs{}, ErrInputsChanged
	}
	return discovery, nil
}

// An external witness retains only scan scope and revision. The file inventory
// is temporary and is used to verify the bytes actually read by the builder.
type externalWitness struct {
	options               watch.Options
	revision              string
	observations          *watch.Observation[bool]
	alternateDeclarations []string
}

func externalInputs(ctx context.Context, root string, order []packageInput, maxFiles int, maxBytes int64, goHeaders bool, alternates alternateInputs) (*externalWitness, watch.Snapshot, error) {
	deep, shallow, files := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, declaration := range alternates.declarations {
		files[declaration] = true
	}
	var selected []string
	for _, p := range order {
		if !watch.Within(root, p.Dir) {
			if len(p.EmbedPatterns) > 0 {
				deep[p.Dir] = true
			} else {
				shallow[p.Dir] = true
			}
			if goHeaders {
				for _, names := range [][]string{p.GoFiles, p.EmbedFiles, p.SFiles, p.SysoFiles} {
					for _, name := range names {
						selected = append(selected, filepath.Join(p.Dir, name))
					}
				}
			}
		}
		for m := p.Module; m != nil; m = m.Replace {
			if m.GoMod != "" && !watch.Within(root, m.GoMod) {
				files[m.GoMod] = true
			}
		}
	}
	if len(deep)+len(shallow)+len(files)+len(alternates.directories) == 0 {
		return nil, watch.Snapshot{}, nil
	}
	for dir := range deep {
		delete(shallow, dir)
	}
	options, err := watch.Pin(watch.Options{
		Roots: slices.Sorted(maps.Keys(deep)), ShallowRoots: slices.Sorted(maps.Keys(shallow)),
		Files: slices.Sorted(maps.Keys(files)), GoCandidates: alternates.directories, MaxFiles: maxFiles, MaxBytes: maxBytes, MaxRegistrations: 1,
	})
	if err != nil {
		return nil, watch.Snapshot{}, err
	}
	if goHeaders {
		options = options.WithUnselectedGoHeaders(selected)
	}
	snapshot, err := watch.Scan(ctx, options)
	if err != nil {
		return nil, watch.Snapshot{}, err
	}
	witness := newExternalWitness(options.FixGoHeaders(snapshot), snapshot.Revision)
	witness.alternateDeclarations = alternates.declarations
	return witness, snapshot, nil
}

func newExternalWitness(options watch.Options, revision string) *externalWitness {
	witness := &externalWitness{options: options, revision: revision}
	witness.observations = watch.NewObservation(witness.scan)
	return witness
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
			if current != nil && current.revision == candidate.revision && current.options.SamePinnedScope(candidate.options) &&
				slices.Equal(current.alternateDeclarations, candidate.alternateDeclarations) {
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
