package manager

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/watch"
)

// Lease retains a keeper for one downstream client and owns a distinct native
// MCP connection. Release is idempotent and cancels only this client's work.
type Lease struct {
	manager     *Manager
	entry       *entry
	clientID    string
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
		e.lastUsed = m.now()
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
func (l *Lease) begin(parent context.Context, bytes int64, minSequence uint64, usePublished bool, snapshot string) (context.Context, Client, Metadata, func(), error) {
	m, e := l.manager, l.entry
	ctx, cancel := context.WithTimeout(parent, m.options.RequestTimeout)
	stop := context.AfterFunc(l.ctx, cancel)
	cleanup := func() { stop(); cancel() }
	permit, err := m.admitLane(ctx, l.clientID, bytes, e)
	if err != nil {
		cleanup()
		return nil, nil, Metadata{}, nil, err
	}
	m.mu.Lock()
	if m.entries[e.spec.Key] != e || m.closed || e.ctx.Err() != nil || m.draining[e.spec.ShardKey] {
		identity := e.identity
		m.mu.Unlock()
		permit.release()
		err := requestError(ctx, identity, contract.CodeStaleGeneration, nil)
		cleanup()
		return nil, nil, Metadata{}, nil, err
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
		return nil, nil, Metadata{}, nil, err
	}
	e.active++
	m.mu.Unlock()
	detached := false
	finish := func() {
		m.mu.Lock()
		e.active--
		e.lastUsed = m.now()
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
			return nil, nil, Metadata{}, nil, err
		}
	}
	metadata := l.Metadata()
	if metadata.Sequence < minSequence {
		err := requestError(ctx, metadata.Identity, contract.CodeNotReady, nil)
		finish()
		return nil, nil, Metadata{}, nil, err
	}
	client, err := l.native(ctx)
	if err != nil {
		finish()
		return nil, nil, Metadata{}, nil, err
	}
	if usePublished {
		// Add before releasing the lane. Retirement owns that lane before
		// joining readers and no new reader can start after removal.
		e.indexedReaders.Add(1)
		detached = true
		permit.leaveLane()
	}
	return ctx, client, metadata, finish, nil
}

func (m *Manager) refresh(ctx context.Context, e *entry) error {
	snapshot, err := m.scan(ctx, e)
	if err != nil {
		m.markDegraded(e, err)
		return err
	}
	return m.refreshObserved(ctx, e, snapshot, nil, nil)
}

func (m *Manager) refreshObserved(ctx context.Context, e *entry, snapshot watch.Snapshot, observed SnapshotReconcile, inspect func(context.Context, SnapshotLookup)) error {
	if !declarationsMatch(e, snapshot) {
		err := requestError(ctx, m.entryIdentity(e), contract.CodeStaleGeneration, nil)
		m.markDegraded(e, err)
		return err
	}
	m.mu.Lock()
	session, subscriptions := e.session, e.subscriptions
	healthy := session != nil && subscriptions != nil && session.Identity() == e.identity
	previousInventory := e.inventory
	previous := previousInventory.Revision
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
	if inspect == nil && healthy && snapshot.Revision == previous {
		current, err := snapshotCurrent(ctx, session)
		if err != nil {
			m.markDegraded(e, err)
			return err
		}
		if current {
			// A complete native observation of the same pinned scope proves
			// that matching subscriptions have no pending change to deliver.
			// The request still verifies disk again before accepting its result.
			if e.spec.Indexed || !subscriptions.MatchesObservedRevision(snapshot.Revision) {
				if err := subscriptions.Poll(ctx, session.NotifyChanges); err != nil {
					m.countWatchFailure()
					m.markDegraded(e, err)
					return err
				}
			}
			m.mu.Lock()
			if !e.spec.Indexed {
				// The semantic revision is unchanged. Keep the newly validated
				// file and directory identities for the next physical proof.
				e.inventory = snapshot
			}
			e.fresh = true
			e.failure = nil
			e.state = "ready"
			m.mu.Unlock()
			return nil
		}
	}
	m.mu.Lock()
	e.fresh = false
	e.state = "loading"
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
	if healthy && !e.spec.Indexed && observed == nil && inspect == nil && previous != snapshot.Revision {
		if acknowledger, supported := session.(nativeSourceAcknowledger); supported {
			if events := nativeSourceOnly(previousInventory, snapshot); len(events) != 0 {
				if m.acknowledgeNativeSourceChange(ctx, e, session, acknowledger, subscriptions, events, previousInventory, snapshot) {
					return nil
				}
				// The keeper may now own an unpublished disk snapshot. It
				// cannot handle another caller until ordinary reconstruction.
				healthy = false
			}
		}
	}
	if session != nil && subscriptions != nil {
		// Deliver negotiated watch events even though the conservative freshness
		// policy reconstructs the keeper rather than inventing a flush RPC.
		if err := subscriptions.Poll(ctx, session.NotifyChanges); err != nil {
			m.countWatchFailure()
			healthy = false
		}
	}
	var failures []error
	for _, lease := range leases {
		if err := lease.closeClient(); err != nil {
			failures = append(failures, err)
		}
	}
	if healthy && len(failures) == 0 {
		if observed != nil {
			return m.reconcileSnapshot(ctx, e, session, observed, snapshot, inspect)
		}
		if reconciler, ok := session.(SnapshotReconciler); ok {
			return m.reconcileSnapshot(ctx, e, session, reconciler.ReconcileSnapshot, snapshot, inspect)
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
	return nil
}

func (m *Manager) reconcileSnapshot(ctx context.Context, e *entry, session Session, reconcile SnapshotReconcile, before watch.Snapshot, inspect func(context.Context, SnapshotLookup)) error {
	select {
	case m.initializing <- struct{}{}:
		defer func() { <-m.initializing }()
	case <-ctx.Done():
		return requestError(ctx, m.entryIdentity(e), contract.CodeCancelled, ctx.Err())
	}
	m.mu.Lock()
	previous := e.identity
	previousInputs := e.inventory
	m.nextGeneration++
	generation := m.nextGeneration
	m.mu.Unlock()
	var after watch.Snapshot
	validate := func(ctx context.Context) error {
		var err error
		after, err = watch.ScanReuse(ctx, e.watchOptions, before)
		if err != nil {
			return err
		}
		if !declarationsMatch(e, after) {
			return requestError(ctx, previous, contract.CodeStaleGeneration, nil)
		}
		if before.Revision != after.Revision {
			return requestError(ctx, previous, contract.CodeNotReady, nil)
		}
		return nil
	}
	if err := reconcile(ctx, generation, previousInputs, before, inspect, validate); err != nil {
		m.markDegraded(e, err)
		return err
	}
	identity := session.Identity()
	if identity.ContextID != previous.ContextID || identity.Generation != generation || identity.BackendEpoch != previous.BackendEpoch {
		err := requestError(ctx, previous, contract.CodeStaleGeneration, nil)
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
	e.failure = nil
	e.state = "ready"
	e.lastUsed = m.now()
	return nil
}

func (m *Manager) markDegraded(e *entry, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.fresh = false
	e.state = "degraded"
	e.failure = err
	m.freshnessFailures++
}

func snapshotCurrent(ctx context.Context, session Session) (bool, error) {
	if verifier, ok := session.(SnapshotFreshness); ok {
		return verifier.SnapshotCurrent(ctx)
	}
	return true, nil
}

func (l *Lease) accept(ctx context.Context, metadata Metadata, result any) error {
	return l.acceptObserved(ctx, metadata, result, nil, time.Time{})
}

type indexedRetry struct {
	possible  bool
	changed   watch.Snapshot
	reconcile SnapshotReconcile
}

// acceptObserved attaches each result to its checkout and external observations.
// An incompatible or failed inventory cannot drive a rebuild.
func (l *Lease) acceptObserved(ctx context.Context, metadata Metadata, result any, retry *indexedRetry, registeredAt time.Time) error {
	m, e := l.manager, l.entry
	oversized, err := l.resultTooLarge(ctx, metadata, result)
	if err != nil {
		return err
	}
	if retry == nil && oversized {
		return requestError(ctx, metadata.Identity, contract.CodeResourceExhausted, nil)
	}
	m.mu.Lock()
	session := e.session
	err = l.checkObservationLocked(ctx, session, metadata, retry)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	var snapshot watch.Snapshot
	var reconcile SnapshotReconcile
	current := false
	if retry != nil {
		snapshot, current, reconcile, err = observeIndexedInputs(ctx, e.indexedInventory, session, metadata, registeredAt)
	} else {
		snapshot, err = m.scan(ctx, e)
		if err == nil {
			current, err = snapshotCurrent(ctx, session)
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
		return err
	}
	if err := l.checkSessionAliveLocked(ctx); err != nil {
		return err
	}
	if snapshot.Revision != metadata.Revision || !current {
		m.freshnessFailures++
		e.fresh = false
		e.state = "degraded"
		code := contract.CodeNotReady
		if !declarationsMatch(e, snapshot) {
			code = contract.CodeStaleGeneration
		} else if retry != nil {
			retry.possible = true
			retry.changed = snapshot
			retry.reconcile = reconcile
		}
		return requestError(ctx, metadata.Identity, code, nil)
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
func observeIndexedInputs(ctx context.Context, checkout *watch.Observation[watch.Snapshot], session Session, metadata Metadata, registeredAt time.Time) (watch.Snapshot, bool, SnapshotReconcile, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var current bool
	var reconcile SnapshotReconcile
	var externalErr error
	var external sync.WaitGroup
	external.Go(func() {
		if observer, ok := session.(SnapshotObserver); ok {
			current, reconcile, externalErr = observer.ObserveSnapshot(ctx, metadata.Identity, registeredAt)
		} else {
			current, externalErr = snapshotCurrent(ctx, session)
		}
		if externalErr != nil {
			cancel(externalErr)
		}
	})
	snapshot, err := checkout.Observe(ctx)
	if err != nil {
		cancel(err)
	}
	if err == nil && snapshot.Revision != metadata.Revision {
		if direct, ok := session.(SnapshotSpeculativeReconciler); ok {
			checkoutChanged := errors.New("checkout changed before external observation completed")
			cancel(checkoutChanged)
			external.Wait()
			if cause := context.Cause(ctx); cause != checkoutChanged {
				return snapshot, false, nil, cause
			}
			if externalErr == nil && current && reconcile != nil {
				return snapshot, true, reconcile, nil
			}
			if externalErr == nil {
				return snapshot, current, reconcile, nil
			}
			if !errors.Is(externalErr, context.Canceled) {
				return snapshot, false, nil, externalErr
			}
			return snapshot, false, direct.ReconcileSnapshotSpeculative, nil
		}
	}
	external.Wait()
	return snapshot, current, reconcile, context.Cause(ctx)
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
		return e.failure
	default:
	}
	return nil
}

func (l *Lease) InitializeResult(parent context.Context) (*mcp.InitializeResult, Metadata, error) {
	indexed := l.entry.spec.Indexed
	ctx, client, metadata, finish, err := l.begin(parent, 0, 0, indexed, "")
	if err != nil {
		return nil, Metadata{}, err
	}
	defer finish()
	result := client.InitializeResult()
	if indexed {
		// Indexed instructions describe protocol capabilities only. The bridge
		// sends their text without workspace metadata. Each tool call still
		// proves its published generation against the complete input scope.
		oversized, err := l.resultTooLarge(ctx, metadata, result)
		if err == nil && oversized {
			err = requestError(ctx, metadata.Identity, contract.CodeResourceExhausted, nil)
		}
		if err != nil {
			return nil, metadata, err
		}
		m := l.manager
		m.mu.Lock()
		err = l.checkObservationLocked(ctx, l.entry.session, metadata, nil)
		if err == nil {
			err = l.checkSessionAliveLocked(ctx)
		}
		m.mu.Unlock()
		if err != nil {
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

func (l *Lease) ListTools(parent context.Context, params *mcp.ListToolsParams, minSequence uint64) (*mcp.ListToolsResult, Metadata, error) {
	data, err := json.Marshal(params)
	if err != nil {
		return nil, Metadata{}, err
	}
	ctx, client, metadata, finish, err := l.begin(parent, int64(len(data)), minSequence, false, "")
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
	return l.CallRegisteredTool(parent, params, minSequence, IndexedReadRegistration{})
}

// CallRegisteredTool permits a live external scan that began after this
// request registered for the exact published indexed generation.
func (l *Lease) CallRegisteredTool(parent context.Context, params *mcp.CallToolParams, minSequence uint64, registration IndexedReadRegistration) (*mcp.CallToolResult, Metadata, error) {
	if params == nil {
		return nil, Metadata{}, requestError(parent, contract.Identity{}, contract.CodeInvalidConfiguration, nil)
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, Metadata{}, err
	}
	m, e := l.manager, l.entry
	ctx, client, metadata, finish, err := l.begin(parent, int64(len(data)), minSequence, e.spec.Indexed, "")
	if err != nil {
		return nil, Metadata{}, err
	}
	defer finish()
	if e.spec.Indexed {
		return l.callIndexed(ctx, client, metadata, params, registration.forRequest(l, metadata))
	}
	m.mu.Lock()
	policy := editguard.Policy{Identity: metadata.Identity, ProfileKey: e.spec.ProfileKey, OriginClient: l.clientID, DiskRevision: metadata.Revision, ReadRoots: e.spec.ReadRoots, EditRoots: e.spec.EditRoots, ExcludedRoots: e.spec.ExcludedRoots, Snapshot: e.inventory, MaxBytes: m.options.MaxResultBytes, MaxFiles: m.options.MaxFiles}
	m.mu.Unlock()
	arguments, err := editguard.PrepareArguments(policy, params.Name, params.Arguments)
	if err != nil {
		return nil, metadata, err
	}
	prepared := *params
	prepared.Arguments = arguments
	result, err := client.CallTool(ctx, &prepared)
	if err == nil {
		proposal, checkErr := editguard.ValidateNative(ctx, policy, params.Name, result)
		if checkErr != nil {
			return nil, metadata, checkErr
		}
		metadata.Proposal = proposal
	}
	if checkErr := l.accept(ctx, metadata, result); checkErr != nil {
		return nil, metadata, checkErr
	}
	return result, metadata, err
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
	ctx, client, metadata, finish, err := l.begin(parent, int64(len(data)), minSequence, true, snapshot)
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

func (l *Lease) callIndexed(ctx context.Context, client Client, metadata Metadata, params *mcp.CallToolParams, registeredAt time.Time) (*mcp.CallToolResult, Metadata, error) {
	// Index tools only read an immutable generation. Fence both successful and
	// failed lookups against disk before making the result visible to the peer.
	result, err := client.CallTool(ctx, params)
	var retry indexedRetry
	if checkErr := l.acceptObserved(ctx, metadata, result, &retry, registeredAt); checkErr != nil {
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
		if checkErr := l.acceptObserved(ctx, metadata, result, &indexedRetry{}, time.Time{}); checkErr != nil {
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
		if err := m.refreshObserved(ctx, e, rejected.changed, rejected.reconcile, replay.inspect); err != nil {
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
	ctx, _, metadata, finish, err := l.begin(parent, 0, 0, false, "")
	if err != nil {
		return Metadata{}, err
	}
	defer finish()
	if err := l.accept(ctx, metadata, nil); err != nil {
		return metadata, err
	}
	return metadata, nil
}

type nativeSourceAcknowledger interface {
	AcknowledgeSourceChanges(context.Context, []watch.Event, watch.Snapshot, watch.Snapshot) (bool, error)
}

// Native in-place updates start with same-path edits to ordinary Go source.
// The qualified backend checks the exact before and after source bytes.
// Metadata, test files, topology changes, and ambiguous edits use reconstruction.
func nativeSourceOnly(previous, next watch.Snapshot) []watch.Event {
	if len(previous.Entries) != len(next.Entries) {
		return nil
	}
	events := watch.Diff(previous, next)
	if len(events) == 0 || len(events) > 64 {
		return nil
	}
	for _, event := range events {
		path, err := watch.URIPath(event.URI)
		if err != nil || event.Type != watch.Changed || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		old, new := previous.Entries[path], next.Entries[path]
		if !old.Mode.IsRegular() || !new.Mode.IsRegular() || old.Mode != new.Mode || old.Digest == new.Digest {
			return nil
		}
	}
	return events
}

func (m *Manager) acknowledgeNativeSourceChange(ctx context.Context, e *entry, session Session, acknowledger nativeSourceAcknowledger,
	subscriptions *watch.Set, events []watch.Event, previous, snapshot watch.Snapshot,
) bool {
	if applied, err := acknowledger.AcknowledgeSourceChanges(ctx, events, previous, snapshot); err != nil || !applied {
		return false
	}
	after, err := watch.ScanReuse(ctx, e.watchOptions, snapshot)
	if err != nil || after.Revision != snapshot.Revision || !declarationsMatch(e, after) || ctx.Err() != nil {
		return false
	}
	select {
	case <-session.Done():
		return false
	default:
	}
	// The native receipt covered this exact transition. Preserve any
	// registration whose baseline still contains other undelivered changes.
	subscriptions.AdvanceAcknowledgedBaseline(previous, after)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries[e.spec.Key] != e || m.closed || e.ctx.Err() != nil || e.session != session || e.identity != session.Identity() {
		return false
	}
	e.inventory = after
	e.snapshotToken = rand.Text()
	e.fresh = true
	e.failure = nil
	e.state = "ready"
	e.lastUsed = m.now()
	return true
}
