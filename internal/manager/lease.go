package manager

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

// Lease retains a keeper for one downstream client and owns a distinct native
// MCP connection. Release is idempotent and cancels only this client's work.
type Lease struct {
	manager     *Manager
	entry       *entry
	clientID    string
	ahead       bool // no client holds it
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	client      Client
	identity    contract.Identity
	released    bool
	releaseOnce sync.Once
	releaseErr  error
}

func (l *Lease) closeClient() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.client == nil {
		return nil
	}
	err := l.client.Close()
	l.client = nil
	l.identity = contract.Identity{}
	return err
}

func (l *Lease) Release() error {
	l.releaseOnce.Do(func() {
		l.cancel()
		l.mu.Lock()
		l.released = true
		l.mu.Unlock()
		l.releaseErr = l.closeClient()
		m, e := l.manager, l.entry
		m.mu.Lock()
		delete(e.leases, l)
		e.use(m.now(), l.ahead)
		if len(e.leases) == 0 && e.state == "ready" {
			e.state = "idle"
		}
		m.mu.Unlock()
	})
	return l.releaseErr
}

func (l *Lease) Metadata() Metadata {
	m := l.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	e := l.entry
	return Metadata{Identity: e.identity, Sequence: e.sequence, Revision: e.inventory.Revision,
		Fresh: e.fresh, Snapshot: e.snapshotToken, ProfileKey: e.spec.ProfileKey, OriginClient: l.clientID}
}

// Incomplete describes the packages of the project that did not load
// completely. It is nil for a complete project.
func (l *Lease) Incomplete() *contract.Incomplete {
	l.manager.mu.Lock()
	defer l.manager.mu.Unlock()
	return l.entry.incompleteLocked()
}

func (e *entry) incompleteLocked() *contract.Incomplete {
	if partial, ok := e.session.(PartialSession); ok {
		return partial.Incomplete()
	}
	return nil
}

func (l *Lease) native(ctx context.Context) (Client, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.ctx.Err() != nil {
		return nil, requestError(ctx, l.identity, contract.CodeStaleGeneration, nil)
	}
	m, e := l.manager, l.entry
	m.mu.Lock()
	session, identity := e.session, e.identity
	m.mu.Unlock()
	if session == nil {
		return nil, requestError(ctx, identity, contract.CodeNotReady, nil)
	}
	if l.client != nil && l.identity == identity {
		return l.client, nil
	}
	if l.client != nil {
		if err := l.client.Close(); err != nil {
			return nil, err
		}
		l.client = nil
	}
	client, err := session.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		closeErr := client.Close()
		return nil, requestError(ctx, identity, contract.CodeCancelled, errors.Join(ctx.Err(), closeErr))
	}
	l.client = client
	l.identity = identity
	return client, nil
}

// begin covers admission, refresh, native work and final validation with one
// deadline. The caller must keep finish alive through native result handling.
func (l *Lease) begin(parent context.Context, bytes int64, minSequence uint64, usePublished, cohort bool, snapshot string) (context.Context, Client, Metadata, func(context.Context) error, func(), error) {
	return l.beginOperation(parent, bytes, minSequence, usePublished, cohort, snapshot, true)
}

func (l *Lease) beginOperation(parent context.Context, bytes int64, minSequence uint64, usePublished, cohort bool, snapshot string, connect bool) (context.Context, Client, Metadata, func(context.Context) error, func(), error) {
	ctx, client, metadata, joinCohort, finish, err := l.startOperation(parent, bytes, minSequence, usePublished, cohort, snapshot, connect)
	if failure, ok := errors.AsType[*contract.Error](err); ok && failure.Data().Code == contract.CodeCancelled && l.ctx.Err() != nil {
		// The end of the lease has canceled the request before its work began.
		// The caller could not tell this from its own cancellation, and would
		// not attach again.
		err = requestError(parent, l.Metadata().Identity, contract.CodeStaleGeneration, nil)
	}
	return ctx, client, metadata, joinCohort, finish, err
}

func (l *Lease) startOperation(parent context.Context, bytes int64, minSequence uint64, usePublished, cohort bool, snapshot string, connect bool) (context.Context, Client, Metadata, func(context.Context) error, func(), error) {
	m, e := l.manager, l.entry
	if l.ctx.Err() != nil {
		return nil, nil, Metadata{}, nil, nil, requestError(parent, l.Metadata().Identity, contract.CodeStaleGeneration, nil)
	}
	ctx, cancel := context.WithTimeout(parent, m.options.RequestTimeout)
	stop := context.AfterFunc(l.ctx, cancel)
	cleanup := func() { stop(); cancel() }
	var permit *permit
	var err error
	if cohort {
		permit, err = m.admitCohortLane(ctx, l.clientID, bytes, e)
	} else {
		permit, err = m.admitLane(ctx, l.clientID, bytes, e)
	}
	if err != nil {
		cleanup()
		return nil, nil, Metadata{}, nil, nil, err
	}
	m.mu.Lock()
	if m.entries[e.spec.Key] != e || m.closed || e.ctx.Err() != nil || m.draining[e.spec.ShardKey] {
		identity := e.identity
		m.mu.Unlock()
		permit.release()
		err := requestError(ctx, identity, contract.CodeStaleGeneration, nil)
		cleanup()
		return nil, nil, Metadata{}, nil, nil, err
	}
	published := usePublished && e.fresh && e.sequence >= minSequence && e.session != nil && e.session.Identity() == e.identity
	if published {
		select {
		case <-e.session.Done():
			published = false
		default:
		}
	}
	if snapshot != "" && (!published || !e.spec.Indexed || snapshot != e.snapshotToken) {
		identity := e.identity
		m.mu.Unlock()
		permit.release()
		err := requestError(ctx, identity, contract.CodeStaleGeneration, nil)
		cleanup()
		return nil, nil, Metadata{}, nil, nil, err
	}
	e.active++
	e.requests++
	m.mu.Unlock()
	detached := false
	finish := func() {
		m.mu.Lock()
		e.active--
		e.use(m.now(), false)
		m.mu.Unlock()
		permit.release()
		cleanup()
		if detached {
			e.indexedReaders.Done()
		}
	}
	if !published {
		if err := m.refresh(ctx, e); err != nil {
			finish()
			return nil, nil, Metadata{}, nil, nil, err
		}
	}
	metadata := l.Metadata()
	if metadata.Sequence < minSequence {
		err := requestError(ctx, metadata.Identity, contract.CodeNotReady, nil)
		finish()
		return nil, nil, Metadata{}, nil, nil, err
	}
	var client Client
	if connect {
		client, err = l.native(ctx)
		if err != nil {
			finish()
			return nil, nil, Metadata{}, nil, nil, err
		}
	}
	if usePublished && e.spec.Indexed {
		// Add before releasing the lane. Retirement owns that lane before
		// joining readers and no new reader can start after removal.
		e.indexedReaders.Add(1)
		detached = true
		permit.leaveLane()
		if cohort {
			// Immutable indexed lookups retain bounded pending and byte budgets,
			// but do not serialize behind the native-work execution budget. Let a
			// simultaneous cohort reach its one checkout proof before any member
			// can start a second observation wave.
			permit.leaveExecution()
		}
	}
	joinCohort := func(wait context.Context) error {
		return permit.joinCohort(wait)
	}
	return ctx, client, metadata, joinCohort, finish, nil
}

func (m *Manager) refresh(ctx context.Context, e *entry) error {
	snapshot, err := m.scan(ctx, e)
	if err != nil {
		m.markDegraded(e, err)
		return err
	}
	return m.refreshObserved(ctx, e, snapshot, nil, nil, false)
}

func (m *Manager) refreshObserved(ctx context.Context, e *entry, snapshot watch.Snapshot, observed SnapshotReconcile, inspect func(context.Context, SnapshotLookup), exact bool) error {
	if !declarationsMatch(e, snapshot) {
		err := requestError(ctx, m.entryIdentity(e), contract.CodeStaleGeneration, nil)
		m.markDegraded(e, err)
		return err
	}
	m.mu.Lock()
	session, subscriptions := e.session, e.subscriptions
	healthy := session != nil && subscriptions != nil && session.Identity() == e.identity
	previousInputs := e.inventory
	previous, settled := previousInputs.Revision, !e.unsettled
	options := e.watchOptions
	m.mu.Unlock()
	if healthy {
		_, _, degraded := subscriptions.Status()
		healthy = !degraded
		select {
		case <-session.Done():
			healthy = false
		default:
		}
	}
	if inspect == nil && healthy && settled && (snapshot.Revision == previous || sameInputs(ctx, &e.spec, session, subscriptions, options, previousInputs, snapshot)) {
		current, err := snapshotCurrent(ctx, session)
		if err != nil {
			m.markDegraded(e, err)
			return err
		}
		if current {
			// The pure Go engine has performed no I/O since the complete
			// admission scan. Use it for both admission and subscriptions.
			// Other backends still observe after checking external inputs.
			observed := snapshot
			if local, ok := session.(interface{ CheckoutOnly() bool }); e.spec.Indexed || !ok || !local.CheckoutOnly() {
				observed, err = m.scan(ctx, e)
				if err != nil {
					m.markDegraded(e, err)
					return err
				}
			}
			if err := subscriptions.PollSnapshot(ctx, observed, session.NotifyChanges); err != nil {
				m.countWatchFailure()
				m.markDegraded(e, err)
				return err
			}
			m.mu.Lock()
			// This confirms an earlier analysis. It counts as a new one only
			// when it ends a failure.
			if e.failure != nil {
				m.recordAnalysisLocked(e)
			}
			e.fresh = true
			e.failure = nil
			e.state = "ready"
			m.mu.Unlock()
			return nil
		}
	}
	sourceOnly := configurationMatches(e.spec.ConfigurationFiles, previousInputs, snapshot)
	// A keeper reloads package metadata only for Go and module files, so it
	// keeps a go:embed result after the file that a pattern selects appears,
	// disappears or changes. The indexed reconciler lists embed inputs itself.
	if sourceOnly && !e.spec.Indexed && watch.EmbeddedInputChanged(ctx, options, previousInputs, snapshot) {
		sourceOnly = false
	}
	m.mu.Lock()
	e.fresh = false
	e.state = "loading"
	e.loading = m.now()
	m.mu.Unlock()
	// Revoke admission for delayed old-result deliveries before observing the
	// existing pins. Their transport-owned releases remain the completion fence.
	if err := m.waitDeliveries(ctx, e); err != nil {
		return err
	}
	m.mu.Lock()
	e.sequence++
	if session != nil && !healthy {
		m.restarts++
	}
	leases := make([]*Lease, 0, len(e.leases))
	for lease := range e.leases {
		leases = append(leases, lease)
	}
	m.mu.Unlock()
	if session != nil && subscriptions != nil {
		// Deliver negotiated watch events even though the conservative freshness
		// policy reconstructs the keeper rather than inventing a flush RPC. The
		// snapshot covers the pinned scope, and later changes fail the validation.
		if err := subscriptions.PollSnapshot(ctx, snapshot, session.NotifyChanges); err != nil {
			m.countWatchFailure()
			if ctx.Err() != nil {
				// The caller has given up. The next request delivers the same
				// events, so the session does not need a new load.
				err = requestError(ctx, m.entryIdentity(e), contract.CodeCancelled, ctx.Err())
				m.markDegraded(e, err)
				return err
			}
			healthy = false
		}
	}
	var failures []error
	for _, lease := range leases {
		if err := lease.closeClient(); err != nil {
			failures = append(failures, err)
		}
	}
	if healthy && sourceOnly && len(failures) == 0 {
		if observed != nil {
			if err := m.reconcileSnapshot(ctx, e, session, observed, snapshot, inspect, exact); !errors.Is(err, ErrReplaceSession) {
				return err
			}
		}
		if reconciler, ok := session.(SnapshotReconciler); ok {
			reconcile := reconciler.ReconcileSnapshot
			if observer, ok := session.(SnapshotObserver); ok {
				// A refresh after a failed load still holds the predecessor. Proving
				// its external inputs lets the successor reuse the package graph.
				// Without that proof the ordinary reconciler loads a new one.
				if current, observed, err := observer.ObserveSnapshot(ctx); err == nil && current && observed != nil {
					reconcile = observed
				}
			}
			if err := m.reconcileSnapshot(ctx, e, session, reconcile, snapshot, inspect, exact); !errors.Is(err, ErrReplaceSession) {
				return err
			}
		}
	}
	if subscriptions != nil {
		subscriptions.Close()
	}
	closed := session == nil
	if session != nil {
		select {
		case <-session.Done():
			closed = true
		default:
			if err := session.Close(ctx); err != nil {
				failures = append(failures, err)
			}
			select {
			case <-session.Done():
				closed = true
			default:
			}
		}
	}
	m.mu.Lock()
	e.subscriptions = nil
	if closed {
		e.session = nil
	}
	m.mu.Unlock()
	if !closed && len(failures) == 0 {
		failures = append(failures, requestError(ctx, e.identity, contract.CodeNotReady, nil))
	}
	if len(failures) > 0 {
		err := requestError(ctx, e.identity, contract.CodeBackendFailure, errors.Join(failures...))
		m.markDegraded(e, err)
		return err
	}
	if err := m.build(ctx, e); err != nil {
		m.markDegraded(e, err)
		return err
	}
	m.mu.Lock()
	unsettled := e.unsettled
	m.mu.Unlock()
	if unsettled {
		return m.refresh(ctx, e)
	}
	return nil
}

// sameInputs reports whether the answers of a session do not depend on what has
// changed between two observations, such as a log file.
func sameInputs(ctx context.Context, spec *Spec, session Session, subscriptions *watch.Set, options watch.Options, before, after watch.Snapshot) bool {
	proof, ok := session.(SnapshotInputEquivalence)
	// GoCandidates contribute provider state to the revision outside Entries.
	if !ok || len(options.GoCandidates) != 0 || !proof.SameSnapshotInputs(before, after) {
		return false
	}
	return spec.Indexed || subscriptions != nil && subscriptions.Unrelated(before, after) &&
		configurationMatches(spec.ConfigurationFiles, before, after) &&
		!watch.EmbeddedInputChanged(ctx, options, before, after)
}

func (m *Manager) reconcileSnapshot(ctx context.Context, e *entry, session Session, reconcile SnapshotReconcile, before watch.Snapshot, inspect func(context.Context, SnapshotLookup), exact bool) error {
	select {
	case m.initializing <- struct{}{}:
		defer func() { <-m.initializing }()
	case <-ctx.Done():
		return requestError(ctx, m.entryIdentity(e), contract.CodeCancelled, ctx.Err())
	}
	m.mu.Lock()
	previous := e.identity
	previousInputs, subscriptions := e.inventory, e.subscriptions
	m.nextGeneration++
	generation := m.nextGeneration
	m.mu.Unlock()
	var after watch.Snapshot
	validate := func(ctx context.Context, proof watch.SnapshotInputProof) error {
		var err error
		if e.indexedInventory != nil {
			// Enroll after the private build so an earlier proof cannot be
			// used for publication. The journal can prove an unchanged scope.
			after, err = e.indexedInventory.Observe(ctx)
		} else {
			after, err = watch.ScanReuse(ctx, e.watchOptions, before)
		}
		if err != nil {
			return err
		}
		if !declarationsMatch(e, after) {
			return requestError(ctx, previous, contract.CodeStaleGeneration, nil)
		}
		if before.Revision != after.Revision {
			same := false
			if e.spec.Indexed {
				same = !exact && proof != nil && len(e.watchOptions.GoCandidates) == 0 && proof(before, after)
			} else {
				same = sameInputs(ctx, &e.spec, session, subscriptions, e.watchOptions, before, after)
			}
			if !same {
				var cause error
				if configurationMatches(e.spec.ConfigurationFiles, before, after) {
					cause = errSourceChanged
				}
				return requestError(ctx, previous, contract.CodeNotReady, cause)
			}
			// The index and its source maps are bound to the build inventory.
			// The second scan proved its Go inputs are still current.
			after = before
		}
		return nil
	}
	if err := reconcile(ctx, generation, previousInputs, before, inspect, validate); err != nil {
		if !errors.Is(err, ErrReplaceSession) {
			m.markDegraded(e, err)
		}
		return err
	}
	identity := session.Identity()
	if identity.ContextID != previous.ContextID || identity.Generation != generation || identity.BackendEpoch != previous.BackendEpoch {
		err := requestError(ctx, previous, contract.CodeStaleGeneration, nil)
		m.markDegraded(e, err)
		return err
	}
	// The standalone recovery qualification holds this exact boundary after
	// the successor has passed validation and before its identity is published.
	if err := waitSuccessorPublication(e.ctx, identity); err != nil {
		m.markDegraded(e, err)
		return err
	}
	// The acceptance hold outlives this operation's deadline. A released
	// operation must still obey its original publication budget.
	if err := ctx.Err(); err != nil {
		m.markDegraded(e, err)
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e.identity = identity
	if m.entries[e.spec.Key] != e || m.closed || e.ctx.Err() != nil {
		return requestError(ctx, identity, contract.CodeStaleGeneration, nil)
	}
	e.inventory = after
	e.snapshotToken = rand.Text()
	e.fresh = true
	e.unsettled = false
	e.failure = nil
	e.state = "ready"
	e.use(m.now(), false)
	m.recordAnalysisLocked(e)
	return nil
}

func (m *Manager) markDegraded(e *entry, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.fresh = false
	e.state = "degraded"
	e.failure = err
	m.freshnessFailures++
	m.recordFailureLocked(e)
}

func snapshotCurrent(ctx context.Context, session Session) (bool, error) {
	if verifier, ok := session.(SnapshotFreshness); ok {
		return verifier.SnapshotCurrent(ctx)
	}
	return true, nil
}

func (l *Lease) accept(ctx context.Context, metadata Metadata, result any) error {
	return l.acceptObserved(ctx, metadata, result, nil, nil)
}

// errSourceChanged marks a healthy native observation that saw a save before
// the background watcher published it. Other not_ready errors (in particular
// stale external inputs) do not provide this evidence.
var errSourceChanged = errors.New("source changed during native call")

// savedMeanwhile reports whether an operation only failed because a file
// changed at that moment, so that a repetition can succeed.
func savedMeanwhile(err error) bool {
	return errors.Is(err, errSourceChanged) || errors.Is(err, safefs.ErrChanged)
}

type indexedRetry struct {
	policy    IndexedInputPolicy
	params    *mcp.CallToolParams
	exact     bool
	possible  bool
	changed   watch.Snapshot
	reconcile SnapshotReconcile
}

// acceptObserved attaches each result to its checkout and external observations.
// An incompatible or failed inventory cannot drive a rebuild.
func (l *Lease) acceptObserved(ctx context.Context, metadata Metadata, result any, retry *indexedRetry, joinCohort func(context.Context) error) error {
	m, e := l.manager, l.entry
	oversized, err := l.resultTooLarge(ctx, metadata, result)
	if err != nil {
		return err
	}
	if retry == nil && oversized {
		return requestError(ctx, metadata.Identity, contract.CodeResourceExhausted, nil)
	}
	m.mu.Lock()
	session, subscriptions := e.session, e.subscriptions
	before, options := e.inventory, e.watchOptions
	err = l.checkObservationLocked(ctx, session, metadata, retry)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	var snapshot watch.Snapshot
	var reconcile SnapshotReconcile
	current := false
	if retry != nil {
		var cohortErr error
		ready := func(ctx context.Context) error {
			if joinCohort != nil {
				cohortErr = joinCohort(ctx)
				if cohortErr != nil {
					return cohortErr
				}
			}
			m.mu.Lock()
			m.indexedProofAttempts++
			e.indexedProofs++
			m.mu.Unlock()
			return nil
		}
		snapshot, current, reconcile, err = observeIndexedInputs(ctx, e.indexedInventory, session, metadata.Revision, ready)
		if cohortErr != nil {
			return cohortErr
		}
	} else {
		snapshot, err = m.scan(ctx, e)
		if err == nil {
			current, err = snapshotCurrent(ctx, session)
		}
	}
	matches := snapshot.Revision == metadata.Revision
	if !matches && err == nil {
		exact := false
		if retry != nil {
			retry.exact = retry.policy != nil && retry.policy.NeedsExactInputs(retry.params)
			exact = retry.exact
		}
		if !exact && current && before.Revision == metadata.Revision {
			matches = sameInputs(ctx, &e.spec, session, subscriptions, options, before, snapshot)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if checkErr := l.checkObservationLocked(ctx, session, metadata, retry); checkErr != nil {
		return checkErr
	}
	if err != nil {
		m.freshnessFailures++
		e.fresh, e.state, e.failure = false, "degraded", err
		m.recordFailureLocked(e)
		return err
	}
	if err := l.checkSessionAliveLocked(ctx); err != nil {
		return err
	}
	if !matches || !current {
		m.freshnessFailures++
		e.fresh = false
		e.state = "degraded"
		code := contract.CodeNotReady
		var cause error
		switch {
		case !declarationsMatch(e, snapshot):
			code = contract.CodeStaleGeneration
		case retry != nil:
			retry.possible = true
			retry.changed = snapshot
			retry.reconcile = reconcile
		case !e.spec.Indexed && current && before.Revision == metadata.Revision &&
			configurationMatches(e.spec.ConfigurationFiles, before, snapshot):
			cause = errSourceChanged
		}
		return requestError(ctx, metadata.Identity, code, cause)
	}
	if oversized {
		return requestError(ctx, metadata.Identity, contract.CodeResourceExhausted, nil)
	}
	return nil
}

func (l *Lease) resultTooLarge(ctx context.Context, metadata Metadata, result any) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, requestError(ctx, metadata.Identity, contract.CodeCancelled, err)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return false, requestError(ctx, metadata.Identity, contract.CodeBackendFailure, err)
	}
	return len(data) > l.manager.options.MaxResultBytes, nil
}

// Unchanged search results need both observations before delivery. A checkout
// change may cancel an unfinished external observation only when the session
// can build privately and require a new complete proof before publication.
func observeIndexedInputs(ctx context.Context, checkout *watch.Observation[watch.Snapshot], session Session, expectedRevision string, ready func(context.Context) error) (watch.Snapshot, bool, SnapshotReconcile, error) {
	// Agent requests always verify their checkout. Dependency and SDK inputs are
	// pinned when the context is attached and are deliberately not polled on the
	// warm path. A changed build declaration makes declarationsMatch reject the
	// generation; the replacement context then resolves those external inputs.
	snapshot, err := checkout.ObserveAfter(ctx, ready)
	if err != nil {
		return snapshot, false, nil, err
	}
	if snapshot.Revision == expectedRevision {
		return snapshot, true, nil, nil
	}
	if direct, ok := session.(SnapshotSpeculativeReconciler); ok {
		return snapshot, true, direct.ReconcileSnapshotSpeculative, nil
	}
	return snapshot, true, nil, nil
}

func (l *Lease) checkObservationLocked(ctx context.Context, session Session, metadata Metadata, retry *indexedRetry) error {
	m, e := l.manager, l.entry
	if m.entries[e.spec.Key] != e || l.ctx.Err() != nil {
		return requestError(ctx, metadata.Identity, contract.CodeStaleGeneration, nil)
	}
	if ctx.Err() != nil {
		return requestError(ctx, metadata.Identity, contract.CodeCancelled, ctx.Err())
	}
	if e.identity != metadata.Identity || e.sequence != metadata.Sequence || session == nil || e.session == nil ||
		e.spec.Indexed && (!e.fresh || session.Identity() != metadata.Identity || e.session.Identity() != metadata.Identity) {
		if retry != nil {
			retry.possible = true
			return requestError(ctx, metadata.Identity, contract.CodeNotReady, nil)
		}
		return requestError(ctx, metadata.Identity, contract.CodeStaleGeneration, nil)
	}
	return nil
}

func (l *Lease) checkSessionAliveLocked(ctx context.Context) error {
	e := l.entry
	select {
	case <-e.session.Done():
		e.fresh = false
		e.state = "failed"
		e.failure = requestError(ctx, e.identity, contract.CodeBackendFailure, e.session.Err())
		l.manager.recordFailureLocked(e)
		return e.failure
	default:
	}
	return nil
}

func (l *Lease) InitializeResult(parent context.Context) (*mcp.InitializeResult, Metadata, error) {
	indexed := l.entry.spec.Indexed
	ctx, client, metadata, _, finish, err := l.begin(parent, 0, 0, indexed, false, "")
	if err != nil {
		return nil, Metadata{}, err
	}
	defer finish()
	result := client.InitializeResult()
	if indexed {
		// Indexed instructions describe protocol capabilities only. The bridge
		// sends their text without workspace metadata. Each tool call still
		// proves its published generation against the complete input scope.
		if err := l.acceptCapabilities(ctx, metadata, result); err != nil {
			return nil, metadata, err
		}
		metadata.Fresh = false // Capability text does not attest to current disk contents.
		return result, metadata, nil
	}
	if err := l.accept(ctx, metadata, result); err != nil {
		return nil, metadata, err
	}
	return result, metadata, nil
}

// acceptCapabilities checks a result that does not depend on the files of the
// checkout. So it does not look at them.
func (l *Lease) acceptCapabilities(ctx context.Context, metadata Metadata, result any) error {
	oversized, err := l.resultTooLarge(ctx, metadata, result)
	if err != nil {
		return err
	}
	if oversized {
		return requestError(ctx, metadata.Identity, contract.CodeResourceExhausted, nil)
	}
	m := l.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := l.checkObservationLocked(ctx, l.entry.session, metadata, nil); err != nil {
		return err
	}
	return l.checkSessionAliveLocked(ctx)
}

// Catalog returns the tools of the lease, which are the same until its end. If
// the context is ready, it does not look for changed files. Each call of a
// tool does.
func (l *Lease) Catalog(parent context.Context) ([]*mcp.Tool, Metadata, error) {
	ctx, client, metadata, _, finish, err := l.begin(parent, 0, 0, true, false, "")
	if err != nil {
		return nil, Metadata{}, err
	}
	defer finish()
	result, err := client.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		return nil, metadata, err
	}
	if err := l.acceptCapabilities(ctx, metadata, result); err != nil {
		return nil, metadata, err
	}
	metadata.Fresh = false
	return result.Tools, metadata, nil
}

func (l *Lease) ListTools(parent context.Context, params *mcp.ListToolsParams, minSequence uint64) (*mcp.ListToolsResult, Metadata, error) {
	data, err := json.Marshal(params)
	if err != nil {
		return nil, Metadata{}, err
	}
	ctx, client, metadata, _, finish, err := l.begin(parent, int64(len(data)), minSequence, false, false, "")
	if err != nil {
		return nil, Metadata{}, err
	}
	defer finish()
	result, err := client.ListTools(ctx, params)
	if checkErr := l.accept(ctx, metadata, result); checkErr != nil {
		return nil, metadata, checkErr
	}
	return result, metadata, err
}

func (l *Lease) CallTool(parent context.Context, params *mcp.CallToolParams, minSequence uint64) (*mcp.CallToolResult, Metadata, error) {
	if params == nil {
		return nil, Metadata{}, requestError(parent, contract.Identity{}, contract.CodeInvalidConfiguration, nil)
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, Metadata{}, err
	}
	e := l.entry
	if e.spec.Indexed {
		ctx, client, metadata, joinCohort, finish, err := l.begin(parent, int64(len(data)), minSequence, true, true, "")
		if err != nil {
			return nil, Metadata{}, err
		}
		defer finish()
		return l.callIndexed(ctx, client, metadata, params, joinCohort)
	}
	// All attempts pay admission, refresh and result validation from the
	// same request budget, even for a caller without its own deadline.
	parent, cancel := context.WithTimeout(parent, l.manager.options.RequestTimeout)
	defer cancel()
	size := int64(len(data))
	var retry *nativeRetry
	for attempt := 1; ; attempt++ {
		result, metadata, next, err := l.callNative(parent, params, minSequence, size, retry)
		if next == nil || parent.Err() != nil || attempt == maxNativeAttempts {
			return result, metadata, err
		}
		retry = next
	}
}

// maxNativeAttempts limits the repetitions of a read while other programs save
// Go files. A preview is only repeated once.
const maxNativeAttempts = 5

// An ordinary read can return a different answer on the new generation.
// A preview must also reproduce the exact proposal, including its inputs.
type nativeRetry struct {
	preview *savedPreview
}

func (l *Lease) callNative(parent context.Context, params *mcp.CallToolParams, minSequence uint64, bytes int64, retry *nativeRetry) (*mcp.CallToolResult, Metadata, *nativeRetry, error) {
	m, e := l.manager, l.entry
	ctx, client, metadata, _, finish, err := l.begin(parent, bytes, minSequence, false, false, "")
	if err != nil {
		var next *nativeRetry
		if effect, unknown := editguard.Classify(params.Name); unknown == nil && effect == editguard.ReadOnly && savedMeanwhile(err) {
			next = &nativeRetry{}
		}
		return nil, Metadata{}, next, err
	}
	defer finish()
	if e.spec.Indexed {
		return nil, metadata, nil, requestError(ctx, metadata.Identity, contract.CodeInvalidConfiguration, nil)
	}
	m.mu.Lock()
	policy := editguard.Policy{Identity: metadata.Identity, ProfileKey: e.spec.ProfileKey, OriginClient: l.clientID, DiskRevision: metadata.Revision, Root: e.spec.Root, ReadRoots: e.spec.ReadRoots, EditRoots: e.spec.EditRoots, ModuleRoots: e.spec.ModuleRoots, ExcludedRoots: e.spec.ExcludedRoots, Snapshot: e.inventory, MaxBytes: m.options.MaxResultBytes, MaxFiles: m.options.MaxFiles}
	m.mu.Unlock()
	arguments, err := editguard.PrepareArguments(policy, params.Name, params.Arguments)
	if err != nil {
		return nil, metadata, nil, err
	}
	if retry != nil && retry.preview != nil && !retry.preview.compatible(policy, arguments, e.spec.ConfigurationFiles) {
		return nil, metadata, nil, requestError(ctx, metadata.Identity, contract.CodeNotReady, nil)
	}
	prepared := *params
	prepared.Arguments = arguments
	result, err := client.CallTool(ctx, &prepared)
	if err == nil {
		proposal, checkErr := editguard.ValidateNative(ctx, policy, params.Name, result)
		if checkErr != nil {
			return nil, metadata, nil, checkErr
		}
		metadata.Proposal = proposal
	}
	if checkErr := l.accept(ctx, metadata, result); checkErr != nil {
		var next *nativeRetry
		if (retry == nil || retry.preview == nil) && err == nil && result != nil && !result.IsError {
			next = l.retryNative(params.Name, arguments, policy.Snapshot, metadata, result, checkErr)
		}
		metadata.Proposal = nil
		return nil, metadata, next, checkErr
	}
	if retry != nil && retry.preview != nil {
		if err != nil {
			return nil, metadata, nil, err
		}
		if !retry.preview.identical(metadata.Proposal, result) {
			metadata.Proposal = nil
			return nil, metadata, nil, requestError(ctx, metadata.Identity, contract.CodeNotReady, nil)
		}
	}
	return result, metadata, nil, err
}

func (l *Lease) retryNative(name string, arguments json.RawMessage, before watch.Snapshot, metadata Metadata, result *mcp.CallToolResult, failure error) *nativeRetry {
	effect, err := editguard.Classify(name)
	if err != nil {
		return nil
	}
	save := errors.Is(failure, errSourceChanged)
	if effect == editguard.ReadOnly && (savedMeanwhile(failure) || l.publishedSuccessor(metadata)) {
		return &nativeRetry{}
	}
	// A published successor alone does not establish that only source
	// changed. Require the rejecting observation itself for a preview.
	if save && effect == editguard.ProposalOnly {
		if preview := capturePreview(name, arguments, before, metadata.Proposal, result); preview != nil {
			return &nativeRetry{preview: preview}
		}
	}
	return nil
}

func (l *Lease) publishedSuccessor(previous Metadata) bool {
	m, e := l.manager, l.entry
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.entries[e.spec.Key] == e && !m.closed && e.ctx.Err() == nil && e.fresh &&
		e.identity != previous.Identity && e.sequence > previous.Sequence && e.session != nil && e.session.Identity() == e.identity
}

// CallSnapshotTool reads the explicitly named immutable indexed snapshot. It
// checks the live binding and response limits without observing source inputs.
func (l *Lease) CallSnapshotTool(parent context.Context, params *mcp.CallToolParams, minSequence uint64, snapshot string) (*mcp.CallToolResult, Metadata, error) {
	if params == nil || snapshot == "" {
		return nil, Metadata{}, requestError(parent, contract.Identity{}, contract.CodeInvalidConfiguration, nil)
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, Metadata{}, requestError(parent, contract.Identity{}, contract.CodeInvalidConfiguration, err)
	}
	ctx, client, metadata, _, finish, err := l.begin(parent, int64(len(data)), minSequence, true, false, snapshot)
	if err != nil {
		return nil, Metadata{}, err
	}
	defer finish()
	result, err := client.CallTool(ctx, params)
	if err != nil {
		return nil, metadata, err
	}
	if err := l.acceptReconciled(ctx, metadata, result); err != nil {
		return nil, metadata, err
	}
	metadata.Fresh = false
	return result, metadata, nil
}

func (l *Lease) callIndexed(ctx context.Context, client Client, metadata Metadata, params *mcp.CallToolParams, joinCohort func(context.Context) error) (*mcp.CallToolResult, Metadata, error) {
	// Index tools only read an immutable generation. Fence both successful and
	// failed lookups against disk before making the result visible to the peer.
	result, err := client.CallTool(ctx, params)
	retry := indexedRetry{params: params}
	if policy, ok := client.(IndexedInputPolicy); ok {
		retry.policy = policy
	}
	if checkErr := l.acceptObserved(ctx, metadata, result, &retry, joinCohort); checkErr != nil {
		if !retry.possible || ctx.Err() != nil {
			return nil, metadata, checkErr
		}
		// Reuse the rejecting inventory and compute the replay before the
		// successor's own filesystem proofs whenever this request rebuilds it.
		replay := indexedReplay{params: params}
		client, metadata, err = l.retryIndexed(ctx, metadata, retry, &replay)
		if err != nil {
			return nil, metadata, err
		}
		if replay.attempted {
			if err := l.acceptReconciled(ctx, metadata, replay.result); err != nil {
				return nil, metadata, err
			}
			return replay.result, metadata, replay.err
		}
		result, err = client.CallTool(ctx, params)
		if checkErr := l.acceptObserved(ctx, metadata, result, &indexedRetry{policy: retry.policy, params: params}, joinCohort); checkErr != nil {
			return nil, metadata, checkErr
		}
	}
	return result, metadata, err
}

type indexedReplay struct {
	params    *mcp.CallToolParams
	result    *mcp.CallToolResult
	err       error
	attempted bool
}

func (r *indexedReplay) inspect(ctx context.Context, lookup SnapshotLookup) {
	r.result, r.err = lookup(ctx, r.params)
	r.attempted = true
}

// The lookup preceded the successful reconciliation proofs. Only the result
// bound and the live binding need rechecking before the transport can pin it.
func (l *Lease) acceptReconciled(ctx context.Context, metadata Metadata, result *mcp.CallToolResult) error {
	oversized, err := l.resultTooLarge(ctx, metadata, result)
	if err != nil {
		return err
	}
	m, e := l.manager, l.entry
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := l.checkObservationLocked(ctx, e.session, metadata, nil); err != nil {
		return err
	}
	if err := l.checkSessionAliveLocked(ctx); err != nil {
		return err
	}
	if oversized {
		return requestError(ctx, metadata.Identity, contract.CodeResourceExhausted, nil)
	}
	return nil
}

func (l *Lease) retryIndexed(ctx context.Context, previous Metadata, rejected indexedRetry, replay *indexedReplay) (Client, Metadata, error) {
	m, e := l.manager, l.entry
	select {
	case e.op <- struct{}{}:
		defer m.releaseLane(e)
	case <-ctx.Done():
		return nil, previous, requestError(ctx, previous.Identity, contract.CodeCancelled, ctx.Err())
	}
	m.mu.Lock()
	retired := m.entries[e.spec.Key] != e || m.closed || e.ctx.Err() != nil || m.draining[e.spec.ShardKey]
	sameGeneration := e.identity == previous.Identity && e.sequence == previous.Sequence
	fresh := e.fresh
	m.mu.Unlock()
	if retired || ctx.Err() != nil {
		return nil, previous, requestError(ctx, previous.Identity, contract.CodeStaleGeneration, ctx.Err())
	}
	if rejected.changed.Revision != "" && sameGeneration {
		if err := m.refreshObserved(ctx, e, rejected.changed, rejected.reconcile, replay.inspect, rejected.exact); err != nil {
			if ctx.Err() == context.DeadlineExceeded {
				// The rejected inventory proved a saved change. Let maintenance
				// retry it when this request releases the lane.
				m.mu.Lock()
				e.hintPending = true
				m.mu.Unlock()
			}
			return nil, previous, err
		}
	} else if !fresh {
		if err := m.refresh(ctx, e); err != nil {
			return nil, previous, err
		}
	}
	metadata := l.Metadata()
	if replay.attempted {
		return nil, metadata, nil
	}
	client, err := l.native(ctx)
	return client, metadata, err
}

// Refresh establishes the latest stable observed disk inventory without
// invoking a native semantic tool. It can be used to obtain a minimum sequence.
func (l *Lease) Refresh(parent context.Context) (Metadata, error) {
	ctx, _, metadata, _, finish, err := l.begin(parent, 0, 0, false, false, "")
	if err != nil {
		return Metadata{}, err
	}
	defer finish()
	if err := l.accept(ctx, metadata, nil); err != nil {
		return metadata, err
	}
	return metadata, nil
}
