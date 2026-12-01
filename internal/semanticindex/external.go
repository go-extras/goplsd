package semanticindex

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

type discoveredInputs struct {
	order     []packageInput
	inputs    watch.Snapshot
	external  *externalWitness
	graph     [sha256.Size]byte
	workspace [sha256.Size]byte
	metadata  []byte
}

func (e *Engine) discover(ctx context.Context, p publishRequest, prior *snapshot, builder *keyBuilder) (discoveredInputs, error) {
	stats := builder.stats
	if retained, ok := reuseMetadata(ctx, p, prior, builder); ok {
		stats.MetadataReuses++
		return retained, nil
	}
	environment := e.environment
	if p.inputs != nil {
		environment = freshMetadataEnvironment(environment)
	}
	canReadPrior := p.inputs != nil && prior != nil && prior.external != nil && p.goHeaders == prior.goHeaders && slices.Equal(prior.tags, p.Tags)
	var previousInputs watch.Snapshot
	var previousErr error
	reuseObservation := canReadPrior && p.observed.matches(prior)
	var scanTime time.Duration
	var priorScan sync.WaitGroup
	var stopPriorScan context.CancelFunc
	if canReadPrior && !reuseObservation && p.goHeaders && p.validate != nil {
		// Speculate on the pinned scope during the metadata load. Only a
		// matching graph, scope, and prior revision may consume this scan.
		var scanCtx context.Context
		scanCtx, stopPriorScan = context.WithCancel(ctx)
		priorScan.Go(func() {
			start := time.Now()
			previousInputs, previousErr = watch.Scan(scanCtx, prior.external.options)
			scanTime = time.Since(start)
		})
		defer func() { stopPriorScan(); priorScan.Wait() }()
	}
	share := e.reuse && prior == nil && p.inputs != nil && p.goHeaders && !p.inputAliases
	var before externalPreflight
	if share {
		before = e.checkExternalBeforeDiscovery(ctx, p)
		if err := ctx.Err(); err != nil {
			return discoveredInputs{}, err
		}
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
		if p.goHeaders && !p.inputAliases {
			if prior != nil && discovery.graph == prior.graph && len(prior.metadata) != 0 {
				discovery.metadata = prior.metadata
			} else {
				start := time.Now()
				discovery.metadata, err = retainMetadata(order)
				stats.elapsed("retain-metadata", start)
				if err != nil {
					discovery.metadata = nil
				}
			}
		}
	}
	modules, err := externalModuleScope(builder, order, environment, e.maxFiles)
	if err != nil {
		return discoveredInputs{}, err
	}
	start = time.Now()
	if canReadPrior && discovery.graph == prior.graph &&
		slices.Equal(modules.directories, prior.external.options.GoCandidates) && slices.Equal(modules.files, prior.external.moduleFiles) {
		// The complete metadata, including every selected path, agrees with
		// the prior build. The already pinned external scope covers it.
		switch {
		case reuseObservation:
			previousInputs = p.observed.inputs
			stats.ExternalReuses++
		case stopPriorScan != nil:
			priorScan.Wait()
			stats.StageNanos["prior-external-scan"] += int64(scanTime)
		default:
			previousInputs, previousErr = watch.Scan(ctx, prior.external.options)
		}
		if previousErr == nil && (!p.goHeaders || previousInputs.Revision == prior.external.revision) {
			discovery.external = prior.external
			discovery.inputs = previousInputs
			if previousInputs.Revision != prior.external.revision {
				discovery.external = newExternalWitness(prior.external.options, previousInputs, len(discovery.metadata) != 0)
				discovery.external.moduleFiles = modules.files
			}
		}
	}
	if discovery.external == nil {
		if stopPriorScan != nil {
			stopPriorScan()
			priorScan.Wait()
			previousInputs = watch.Snapshot{}
		}
		discovery.external, discovery.inputs, err = e.externalInputs(ctx, p.Root, order, e.maxFiles, e.maxBytes,
			p.goHeaders, modules, len(discovery.metadata) != 0, share, &before)
		if share && discovery.external != nil && discovery.external == e.publishingExternal {
			stats.ExternalReuses++
		}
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
	// Reused observations of both scopes precede Go discovery. The qualified
	// loader has just confirmed the same graph and scope between those
	// observations and the final publication proofs. Without that ordering,
	// reuse the first load only when the checkout also matches the prior build.
	if before.confirmed {
		stats.MetadataMatches++
		return discovery, nil
	}
	checkedBeforeDiscovery := p.goHeaders && reuseObservation
	if prior != nil && discovery.external == prior.external && (checkedBeforeDiscovery || discovery.workspace == prior.workspace) {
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

// An external witness retains its package-key inventory for a private
// speculative successor. Publication still requires a new complete scan.
type externalWitness struct {
	options                watch.Options
	revision               string
	inputs                 []byte
	inputFiles             int
	inputBytes             int64
	inputHashedBytes       int64
	inputAliases           bool
	maxFiles               int
	observations           *watch.Observation[watch.Snapshot]
	moduleFiles            []string
	observationScans       atomic.Int64
	observationHashedBytes atomic.Int64
	observationReusedBytes atomic.Int64
}

func (w *externalWitness) close() {
	if w != nil && w.observations != nil {
		w.observations.Close()
	}
}

func (e *Engine) externalInputs(ctx context.Context, root string, order []packageInput, maxFiles int, maxBytes int64, goHeaders bool,
	modules moduleInputScope, retain, share bool, before *externalPreflight,
) (*externalWitness, watch.Snapshot, error) {
	deep, shallow, files := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, name := range modules.files {
		files[name] = true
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
	if len(deep)+len(shallow)+len(files)+len(modules.directories) == 0 {
		return nil, watch.Snapshot{}, nil
	}
	for dir := range deep {
		delete(shallow, dir)
	}
	options, err := watch.Pin(watch.Options{
		Roots: slices.Sorted(maps.Keys(deep)), ShallowRoots: slices.Sorted(maps.Keys(shallow)),
		Files: slices.Sorted(maps.Keys(files)), GoCandidates: modules.directories, MaxFiles: maxFiles, MaxBytes: maxBytes, MaxRegistrations: 1,
	})
	if err != nil {
		return nil, watch.Snapshot{}, err
	}
	if goHeaders {
		options = options.WithUnselectedGoHeaders(selected)
	}
	if share {
		if witness := before.witness; witness != nil && slices.Equal(modules.files, witness.moduleFiles) && options.SamePinnedDiscoveryScope(witness.options) {
			observed, err := witness.observations.Observe(ctx)
			if err == nil && observed.Revision == witness.revision && !observed.HasAliases {
				before.confirmed = true
				return witness, observed, nil
			}
		}
		if witness := e.holdExternal(func(s *snapshot) bool {
			return slices.Equal(modules.files, s.external.moduleFiles) && options.SamePinnedDiscoveryScope(s.external.options)
		}); witness != nil {
			observed, err := witness.observations.Observe(ctx)
			if err == nil && observed.Revision == witness.revision && !observed.HasAliases {
				return witness, observed, nil
			}
			if err := ctx.Err(); err != nil {
				return nil, watch.Snapshot{}, err
			}
		}
	}
	snapshot, err := watch.Scan(ctx, options)
	if err != nil {
		return nil, watch.Snapshot{}, err
	}
	witness := newExternalWitness(options.FixGoHeaders(snapshot), snapshot, retain)
	witness.moduleFiles = modules.files
	return witness, snapshot, nil
}

func newExternalWitness(options watch.Options, inputs watch.Snapshot, retain bool) *externalWitness {
	witness := &externalWitness{options: options, revision: inputs.Revision, maxFiles: options.MaxFiles}
	if retain {
		if retained, err := retainExternalInputs(inputs); err == nil {
			witness.inputs = retained
			witness.inputFiles = len(inputs.Entries)
			witness.inputBytes = inputs.Bytes
			witness.inputHashedBytes = inputs.HashedBytes
			witness.inputAliases = inputs.HasAliases
		}
	}
	previous := inputs
	if len(witness.inputs) != 0 {
		if restored, err := restoreExternalInputs(witness.inputs, witness); err == nil {
			previous = restored
		}
	}
	witness.observations = watch.NewSnapshotObservation(witness.options, previous, func(observed watch.Snapshot) {
		witness.observationScans.Add(1)
		witness.observationHashedBytes.Add(observed.HashedBytes)
		witness.observationReusedBytes.Add(observed.ReusedBytes)
	})
	return witness
}

func (w *externalWitness) current(ctx context.Context) (bool, error) {
	if w == nil {
		return true, ctx.Err()
	}
	observed, err := w.observations.Observe(ctx)
	return err == nil && observed.Revision == w.revision, err
}

// Both sides begin after analysis, must succeed, and finish before the
// successor is visible. Cancellation only drops this caller's observation.
func verifySuccessor(ctx context.Context, external *externalWitness, checkout func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if external == nil {
		return checkout(ctx)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var job sync.WaitGroup
	job.Go(func() {
		current, err := external.current(ctx)
		if err == nil && !current {
			err = ErrInputsChanged
		}
		if err != nil {
			cancel(err)
		}
	})
	if err := checkout(ctx); err != nil {
		cancel(err)
	}
	job.Wait()
	return context.Cause(ctx)
}

type externalPreflight struct {
	witness   *externalWitness
	confirmed bool
}

// A fresh observation of a candidate scope can precede the Go command. The
// module digest only selects a candidate. The full planned scope and an
// independent external observation must still confirm it after discovery.
func (e *Engine) checkExternalBeforeDiscovery(ctx context.Context, p publishRequest) externalPreflight {
	declaration := p.inputs[filepath.Join(p.Root, "go.mod")].Digest
	if declaration == ([sha256.Size]byte{}) {
		return externalPreflight{}
	}
	witness := e.holdExternal(func(s *snapshot) bool {
		return s.goHeaders && s.moduleDigest == declaration && slices.Equal(p.Tags, s.tags)
	})
	if witness == nil {
		return externalPreflight{}
	}
	inputs, err := witness.observations.Observe(ctx)
	if err != nil || inputs.Revision != witness.revision || inputs.HasAliases {
		return externalPreflight{}
	}
	return externalPreflight{witness: witness}
}

// holdExternal pins a published witness until the serialized build either
// publishes its own generation or exits. It holds no lock during I/O.
func (e *Engine) holdExternal(matches func(*snapshot) bool) *externalWitness {
	e.mu.Lock()
	defer e.mu.Unlock()
	var selected *externalWitness
	var newest uint64
	for _, live := range e.checkouts {
		current := live.versions[live.current]
		if current == nil || current.number <= newest || current.external == nil {
			continue
		}
		witness := current.external
		if len(witness.inputs) != 0 && matches(current) {
			selected, newest = witness, current.number
		}
	}
	e.publishingExternal = selected
	return selected
}

func (e *Engine) releasePublishingExternal() {
	e.mu.Lock()
	defer e.mu.Unlock()
	witness := e.publishingExternal
	e.publishingExternal = nil
	e.closeExternalIfUnusedLocked(witness)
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
				slices.Equal(current.moduleFiles, candidate.moduleFiles) {
				if current != candidate {
					e.closeExternalIfUnusedLocked(candidate)
				}
				return current
			}
		}
	}
	return candidate
}

// externalReferencedLocked reports whether a published snapshot or an owned
// replacement handoff can still call the witness. The engine mutex is held.
func (e *Engine) externalReferencedLocked(candidate *externalWitness) bool {
	if candidate == nil {
		return false
	}
	if e.publishingExternal == candidate {
		return true
	}
	for _, live := range e.checkouts {
		for _, snapshot := range live.versions {
			if snapshot.external == candidate {
				return true
			}
		}
	}
	for snapshot := range e.handoffs {
		if snapshot.external == candidate {
			return true
		}
	}
	return false
}

func (e *Engine) closeExternalIfUnusedLocked(candidate *externalWitness) {
	if candidate != nil && !e.externalReferencedLocked(candidate) {
		candidate.close()
	}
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

// ExternalObservation carries successful immutable inputs for one published
// checkout generation. Reconciliation may reuse it before analysis, then it
// still observes the successor's complete inputs before publication.
type ExternalObservation struct {
	checkout    string
	generation  uint64
	witness     *externalWitness
	inputs      watch.Snapshot
	speculative bool
}

// SpeculativeExternalObservation permits retained predecessor fingerprints for
// a private candidate. Reconcile still verifies the entire external scope
// after candidate analysis and before publication.
func SpeculativeExternalObservation() ExternalObservation {
	return ExternalObservation{speculative: true}
}

func (o ExternalObservation) matches(prior *snapshot) bool {
	return o.witness != nil && o.witness == prior.external && o.checkout == prior.checkout &&
		o.generation == prior.number && o.inputs.Revision == prior.external.revision
}

// ObserveExternal checks the published scope and returns its reusable input
// inventory only when it matches the named generation.
func (e *Engine) ObserveExternal(ctx context.Context, checkout string, generation uint64, registeredAt time.Time) (bool, ExternalObservation, error) {
	snapshot, err := e.find(Query{Checkout: checkout, Generation: generation})
	if err != nil {
		return false, ExternalObservation{}, err
	}
	witness := snapshot.external
	if witness == nil {
		return true, ExternalObservation{}, ctx.Err()
	}
	inputs, err := witness.observations.ObserveRegistered(ctx, registeredAt)
	if err != nil || inputs.Revision != witness.revision {
		return false, ExternalObservation{}, err
	}
	return true, ExternalObservation{checkout: checkout, generation: generation, witness: witness, inputs: inputs}, nil
}
