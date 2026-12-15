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
	// storedGraph marks a discovery whose graph and input seed need no store update.
	storedGraph bool
	// exportListing is the background list for ordinary discovery without exports.
	exportListing *exportListing
}

func (e *Engine) discover(ctx context.Context, p publishRequest, prior *snapshot, builder *keyBuilder) (_ discoveredInputs, resultErr error) {
	stats := builder.stats
	if retained, ok, err := reuseSiblingMetadata(ctx, p, prior, builder); err != nil {
		return discoveredInputs{}, err
	} else if ok {
		stats.MetadataReuses++
		return retained, nil
	}
	if retained, ok := reuseMetadata(ctx, p, prior, builder); ok {
		stats.MetadataReuses++
		return retained, nil
	}
	if prior == nil && e.storesGraphs(p) {
		if discovery, ok, err := e.discoverFromStoredGraph(ctx, p, builder); ok {
			return discovery, err
		}
	}
	environment := e.environment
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
	exports := !e.deferExports(p, prior)
	bracketExports := exports && p.inputs != nil && p.goHeaders && e.maxFiles > 0
	start := time.Now()
	order, err := packageOrder(ctx, e.goPath, p.Root, environment, p.Tags, e.tests, e.maxBytes, stats, p.selection, p.inputs,
		exports && (!bracketExports || reuseObservation), nil)
	if err != nil {
		return discoveredInputs{}, err
	}
	if len(order) == 0 {
		return discoveredInputs{}, errors.New("empty package graph")
	}
	if !exports {
		stats.ExportsDeferred++
	}
	stats.elapsed("discovery", start)
	var cache *cacheQuery
	if !exports && !e.dryRunsExports(p) {
		cache = e.queryCache(ctx, p, order)
		defer cache.stop()
	}
	discovery := discoveredInputs{order: order}
	defer func() {
		if resultErr != nil && (prior == nil || discovery.external != prior.external) {
			discovery.external.close()
		}
	}()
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
	graphMatchesPrior := canReadPrior && discovery.graph == prior.graph
	if canReadPrior && !graphMatchesPrior && bracketExports && !reuseObservation && len(prior.metadata) != 0 {
		// The bootstrap omits archive paths. If its package and source
		// selection matches, the preceding scan covers the same scope.
		previousOrder, err := decodeStoredGraph(prior.metadata, e.maxBytes)
		graphMatchesPrior = err == nil && sameGraph(order, previousOrder)
	}
	if graphMatchesPrior &&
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
		var restart *storedExternalDigests
		if prior == nil && e.storesGraphs(p) {
			restart = &storedExternalDigests{}
		}
		discovery.external, discovery.inputs, err = externalInputs(ctx, builder.observes, p.selection, order, e.maxFiles, e.maxBytes,
			p.goHeaders, modules, len(discovery.metadata) != 0, &e.externalProofs, restart)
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
	checkedBeforeDiscovery := p.goHeaders && reuseObservation
	if bracketExports {
		if reuseObservation && discovery.external == prior.external && discovery.graph == prior.graph {
			// This listing was already bracketed by the caller's observation.
			if err := verifyObservedExports(ctx, stats, discovery.external, discovery.inputs); err != nil {
				return discoveredInputs{}, err
			}
			stats.MetadataMatches++
			return discovery, nil
		}
		complete, err := e.listObservedExports(ctx, p, stats, discovery.external, discovery.inputs, nil)
		if err == nil && !sameGraph(order, complete) {
			err = ErrInputsChanged
		}
		if err == nil {
			err = retainCompleteOrder(&discovery, complete, stats)
		}
		if err != nil {
			return discoveredInputs{}, err
		}
		return discovery, nil
	}
	if prior != nil && discovery.external == prior.external && (checkedBeforeDiscovery || discovery.workspace == prior.workspace) {
		stats.MetadataMatches++
		return discovery, nil
	}
	if p.inputs != nil && p.goHeaders {
		// The manager has already observed the checkout. The external scope
		// must also be observed before the authoritative export listing starts.
		if !exports {
			inCache := cache.take(order, stats)
			discovery.exportListing = e.listExports(ctx, p, discovery.external, discovery.inputs, order, inCache)
		}
		return discovery, nil
	}
	confirmed, err := packageOrder(ctx, e.goPath, p.Root, environment, p.Tags, e.tests, e.maxBytes, stats, p.selection, p.inputs, exports, nil)
	if err != nil {
		return discoveredInputs{}, err
	}
	if !reflect.DeepEqual(order, confirmed) {
		return discoveredInputs{}, ErrInputsChanged
	}
	if exports {
		if err := verifyObservedExports(ctx, stats, discovery.external, discovery.inputs); err != nil {
			return discoveredInputs{}, err
		}
	}
	return discovery, nil
}

// An external witness retains its package-key inventory for a private
// speculative successor. Publication still requires a new complete scan.
type externalWitness struct {
	options                watch.Options
	revision               string
	restartScope           [sha256.Size]byte
	inputs                 []byte
	inputFiles             int
	inputBytes             int64
	inputHashedBytes       int64
	inputAliases           bool
	maxFiles               int
	observations           *watch.Observation[watch.Snapshot]
	observedInputs         atomic.Pointer[watch.Snapshot]
	moduleFiles            []string
	observationScans       atomic.Int64
	observationHashedBytes atomic.Int64
	observationReusedBytes atomic.Int64
}

func (w *externalWitness) close() {
	if w != nil && w.observations != nil {
		w.observations.Close()
		w.observedInputs.Store(nil)
	}
}

// externalInputs observes what order selects beyond the checkout inventory.
func externalInputs(ctx context.Context, observed func(string) bool, selection Workspace, order []packageInput, maxFiles int, maxBytes int64, goHeaders bool,
	modules moduleInputScope, retain bool, proofs *watch.SharedShallowProofs, restart *storedExternalDigests,
) (*externalWitness, watch.Snapshot, error) {
	deep, shallow, files := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, name := range modules.files {
		files[name] = true
	}
	var selected []string
	for _, p := range order {
		if !observed(p.Dir) {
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
			if m.GoMod != "" && !observed(m.GoMod) {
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
	scope := watch.Options{
		Roots: slices.Sorted(maps.Keys(deep)), ShallowRoots: slices.Sorted(maps.Keys(shallow)),
		Files: slices.Sorted(maps.Keys(files)), GoCandidates: modules.directories, MaxFiles: maxFiles, MaxBytes: maxBytes, MaxRegistrations: 1,
	}
	// Only a local dependency in the checkout can hold a link that the
	// checkout covers. Other scopes stay free of the checkout root, so that
	// sibling worktrees can share their observations.
	if selection.CheckoutRoot != "" && slices.ContainsFunc(slices.Concat(scope.Roots, scope.ShallowRoots), func(dir string) bool {
		return watch.Within(selection.CheckoutRoot, dir)
	}) {
		scope.LinkRoot, scope.LinkExcludedRoots = selection.CheckoutRoot, selection.ExcludedRoots
	}
	options, err := watch.Pin(scope.WithSharedShallowProofs(proofs))
	if err != nil {
		return nil, watch.Snapshot{}, err
	}
	if goHeaders {
		options = options.WithUnselectedGoHeaders(selected)
	}
	var restartScope [sha256.Size]byte
	if restart != nil {
		restartScope = options.RestartShallowScope()
	}
	var snapshot watch.Snapshot
	if restartScope != ([sha256.Size]byte{}) && restart.scope == restartScope {
		seed := restart.restore(maxFiles)
		snapshot, err = watch.ScanWithRestartShallowDigests(ctx, options, seed.Entries, restartScope)
	} else {
		snapshot, err = watch.Scan(ctx, options)
	}
	if err != nil {
		return nil, watch.Snapshot{}, err
	}
	options, snapshot = options.FixGoHeaders(snapshot)
	witness := newExternalWitness(options, snapshot, retain)
	witness.moduleFiles = modules.files
	if restartScope != ([sha256.Size]byte{}) && !snapshot.HasAliases && options.RestartShallowScope() == restartScope {
		witness.restartScope = restartScope
	}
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
	witness.rememberInputs(previous)
	witness.observations = watch.NewSnapshotObservation(witness.options, previous, func(observed watch.Snapshot) {
		witness.rememberInputs(observed)
		witness.observationScans.Add(1)
		witness.observationHashedBytes.Add(observed.HashedBytes)
		witness.observationReusedBytes.Add(observed.ReusedBytes)
	})
	return witness
}

// The observer owns the immutable map. Private builds may borrow its entries
// for the original witness, and must verify the live inputs before publication.
func (w *externalWitness) rememberInputs(s watch.Snapshot) {
	if len(w.inputs) == 0 || w.inputAliases || s.HasAliases || s.Revision != w.revision ||
		s.Bytes != w.inputBytes || len(s.Entries) != w.inputFiles {
		w.observedInputs.Store(nil)
		return
	}
	w.observedInputs.Store(&watch.Snapshot{Revision: w.revision, Entries: s.Entries,
		Bytes: w.inputBytes, HashedBytes: w.inputHashedBytes})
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

// SpeculativeExternalObservation pins the predecessor's dependency inputs for
// a private checkout-only candidate. The manager proves the checkout before
// publication; a changed build configuration replaces the entire context and
// performs a fresh dependency observation during attachment.
func SpeculativeExternalObservation() ExternalObservation {
	return ExternalObservation{speculative: true}
}

func (o ExternalObservation) matches(prior *snapshot) bool {
	return o.witness != nil && o.witness == prior.external && o.checkout == prior.checkout &&
		o.generation == prior.number && o.inputs.Revision == prior.external.revision
}

// ObserveExternal checks the published scope and returns its reusable input
// inventory only when it matches the named generation.
func (e *Engine) ObserveExternal(ctx context.Context, checkout string, generation uint64) (bool, ExternalObservation, error) {
	snapshot, err := e.find(Query{Checkout: checkout, Generation: generation})
	if err != nil {
		return false, ExternalObservation{}, err
	}
	witness := snapshot.external
	if witness == nil {
		return true, ExternalObservation{}, ctx.Err()
	}
	inputs, err := witness.observations.Observe(ctx)
	if err != nil || inputs.Revision != witness.revision {
		return false, ExternalObservation{}, err
	}
	return true, ExternalObservation{checkout: checkout, generation: generation, witness: witness, inputs: inputs}, nil
}
