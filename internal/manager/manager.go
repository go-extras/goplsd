package manager

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

type entry struct {
	startupCancel    context.CancelFunc
	startupWaiters   int
	startupAbandoned bool
	spare            bool // Only AcquireAhead has asked for it.
	removed          bool // explicitly closed, even if a replacement now owns the key
	hintsDone        chan struct{}
	hintQueued       bool
	hintPending      bool
	watchingCheckout bool
	checkoutWakeups  uint64
	observedUpdates  uint64
	spec             Spec
	ctx              context.Context
	cancel           context.CancelFunc
	ready            chan struct{}
	op               chan struct{}
	session          Session
	subscriptions    *watch.Set
	inventory        watch.Snapshot
	identity         contract.Identity
	snapshotToken    string
	sequence         uint64
	state            string
	watchOptions     watch.Options
	nativeInventory  *watch.Observation[watch.Snapshot]
	indexedInventory *watch.Observation[watch.Snapshot]
	indexedReaders   sync.WaitGroup
	indexedScans     uint64
	indexedProofs    uint64
	indexedLookups   int
	indexedWaits     uint64
	indexedJoins     uint64
	indexedTimeouts  uint64
	indexedChanged   chan struct{}
	declarations     map[string]declaration
	fresh            bool
	unsettled        bool // the session can hold later files than the inventory
	failure          error
	active           int
	leases           map[*Lease]struct{}
	lastUsed         time.Time // also by a load ahead, which keeps the entry
	asked            time.Time // last use by a client, or the last build
	observed         time.Time // last background observation
	instance         uint64
	recoveryAttempts int
	created          time.Time
	loading          time.Time // the begin of the last load
	analyzed         time.Time
	failed           time.Time
	lastFailure      *contract.Failure
	requests         uint64
	deliveries       map[*deliveryPin]struct{}
	deliveryChanged  chan struct{}
	retired          chan struct{}
	retireOnce       sync.Once
	retireErr        error
	cleanupFinished  bool
}

// use notes a use of the entry. A load ahead only keeps it. It requires m.mu.
func (e *entry) use(now time.Time, ahead bool) {
	e.lastUsed = now
	if !ahead {
		e.asked = now
	}
}

type equivalentCheckoutScanner func(context.Context, watch.Options, watch.Snapshot, string, string, string, string) (watch.Snapshot, bool, error)

type Manager struct {
	changedCheckouts      chan checkoutWake
	indexedPoll           *indexedPoll
	mu                    sync.Mutex
	factory               Factory
	options               Options
	ctx                   context.Context
	cancel                context.CancelFunc
	entries               map[string]*entry
	initializing          chan struct{}
	workers               sync.WaitGroup
	closed                bool
	closing               int
	nextGeneration        uint64
	nextInstance          uint64
	shardUses             map[string]int
	draining              map[string]bool
	retiring              map[*entry]struct{}
	lastEviction          string
	lastDrain             string
	pending               int
	active                int
	queuedBytes           int64
	clientPending         map[string]int
	queues                map[string][]*admission
	laneQueues            map[*entry][]*admission
	order                 []string
	restarts              uint64
	freshnessFailures     uint64
	watcherFailures       uint64
	indexedInventoryScans uint64
	indexedInventorySeeds uint64
	nativeInventorySeeds  uint64
	indexedProofAttempts  uint64
	indexedCohortWaits    uint64
	indexedCohortJoins    uint64
	indexedCohortTimeouts uint64
	joined                chan struct{}
	shutdownOnce          sync.Once
	now                   func() time.Time
	liveHeap              func() int64
	rootLook              *rootLook // that has no answer yet
	deliveries            int
	clientDeliveries      map[string]int
	scanEquivalent        equivalentCheckoutScanner
	projects              map[string]*ProjectActivity
}

func New(factory Factory, options Options) (*Manager, error) {
	if factory == nil || options.MaxContexts < 1 || options.MaxInitializations < 1 || options.MaxInitializations > options.MaxContexts ||
		options.MaxPending < 1 || options.MaxPendingPerClient < 1 || options.MaxPendingPerClient > options.MaxPending ||
		options.MaxConcurrent < 1 || options.MaxConcurrent > options.MaxPending || options.MaxQueuedBytes < 1 || options.MaxResultBytes < 1 ||
		options.MaxFiles < 1 || options.MaxInventoryBytes < 1 || options.MaxRegistrations < 1 || options.MaxSessionsPerShard < 1 ||
		options.RecentContexts < 0 || options.RecentTTL < 0 || options.RecentHeapBytes < 0 ||
		options.IdleTTL <= 0 || options.RequestTimeout <= 0 || options.InitializationTimeout <= 0 || options.CloseTimeout <= 0 ||
		options.PollInterval <= 0 || options.MaxRecoveryAttempts < 1 || options.MaxRecoveryAttempts > 10 || options.RecoveryBackoff <= 0 {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{factory: factory, options: options, ctx: ctx, cancel: cancel, entries: make(map[string]*entry), initializing: make(chan struct{}, options.MaxInitializations), shardUses: make(map[string]int), draining: make(map[string]bool), retiring: make(map[*entry]struct{}), clientPending: make(map[string]int), clientDeliveries: make(map[string]int), queues: make(map[string][]*admission), laneQueues: make(map[*entry][]*admission), joined: make(chan struct{}), now: time.Now, liveHeap: liveHeap, scanEquivalent: watch.ScanGitEquivalentCheckout, projects: make(map[string]*ProjectActivity)}
	m.changedCheckouts = make(chan checkoutWake, min(32, options.MaxContexts))
	m.workers.Go(m.observeChanges)
	m.workers.Go(m.maintain)
	return m, nil
}

func copySpec(spec Spec) (Spec, error) {
	if spec.Key == "" || len(spec.Key) > 256 || spec.ContextID == "" || len(spec.ContextID) > 128 || strings.ContainsAny(spec.ContextID, "/\\\x00\n\r") || !filepath.IsAbs(spec.Root) || spec.ShardKey == "" {
		return Spec{}, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	spec.ReadRoots = slices.Clone(spec.ReadRoots)
	spec.ModuleRoots = slices.Clone(spec.ModuleRoots)
	if !slices.Contains(spec.ReadRoots, spec.Root) {
		spec.ReadRoots = append([]string{spec.Root}, spec.ReadRoots...)
	}
	spec.EditRoots = slices.Clone(spec.EditRoots)
	if len(spec.EditRoots) == 0 {
		spec.EditRoots = []string{spec.Root}
	}
	spec.ExcludedRoots = slices.Clone(spec.ExcludedRoots)
	spec.ConfigurationFiles = slices.Clone(spec.ConfigurationFiles)
	spec.DeclarationFiles = slices.Clone(spec.DeclarationFiles)
	spec.Filters = slices.Clone(spec.Filters)
	spec.IndexTags = slices.Clone(spec.IndexTags)
	spec.IndexModulePaths = slices.Clone(spec.IndexModulePaths)
	spec.Environment = slices.Clone(spec.Environment)
	spec.LaunchEnvironment = slices.Clone(spec.LaunchEnvironment)
	data, err := json.Marshal(spec.Configuration)
	if err != nil {
		return Spec{}, err
	}
	if len(data) > 1<<20 {
		return Spec{}, contract.NewError(contract.CodeResourceExhausted, contract.Identity{}, nil)
	}
	var configuration map[string]any
	if err := json.Unmarshal(data, &configuration); err != nil {
		return Spec{}, err
	}
	spec.Configuration = configuration
	return spec, nil
}

// Acquire lazily retains a keeper. Concurrent acquisitions deduplicate on the
// complete supplied key; registry discovery alone never calls this method.
func (m *Manager) Acquire(parent context.Context, spec Spec, clientID string, queuedBytes int64) (*Lease, error) {
	return m.acquire(parent, spec, clientID, queuedBytes, demand{timeout: m.options.RequestTimeout})
}

// AcquireInitialization gives a connection's initial attachment the same
// budget as the keeper build it is waiting for. Ordinary requests continue to
// use Acquire and the shorter request budget.
func (m *Manager) AcquireInitialization(parent context.Context, spec Spec, clientID string, queuedBytes int64) (*Lease, error) {
	return m.acquire(parent, spec, clientID, queuedBytes, demand{timeout: m.options.InitializationTimeout})
}

// AcquireForRequest shares keeper creation but cancels newly started work
// when all of its waiters leave. Ordinary initialize retains its independent
// budget so a first connection can retry without discarding useful work.
func (m *Manager) AcquireForRequest(parent context.Context, spec Spec, clientID string, queuedBytes int64) (*Lease, error) {
	return m.acquire(parent, spec, clientID, queuedBytes, demand{timeout: m.options.RequestTimeout, cancels: true})
}

// AcquireAhead loads a context before a client asks for it. It fails if that
// needs the place of another context, even of an idle one, or if the context
// has failed and still has clients. Like after
// AcquireInitialization, the build goes on without the caller, because a client
// can already wait for it. It also fails if limit builds go on for nobody else.
func (m *Manager) AcquireAhead(parent context.Context, spec Spec, clientID string, limit int) (*Lease, error) {
	return m.acquire(parent, spec, clientID, 0, demand{timeout: m.options.InitializationTimeout, spare: true, limit: limit})
}

// demand is what a caller of acquire may spend.
type demand struct {
	timeout time.Duration
	cancels bool // A build that this caller starts ends with its last waiter.
	spare   bool // No other context makes room.
	limit   int  // of the unfinished spare builds
}

func (m *Manager) acquire(parent context.Context, spec Spec, clientID string, queuedBytes int64, demand demand) (*Lease, error) {
	ctx, cancel := context.WithTimeout(parent, demand.timeout)
	defer cancel()
	permit, err := m.admit(ctx, clientID, queuedBytes)
	if err != nil {
		return nil, err
	}
	defer permit.release()
	spec, err = copySpec(spec)
	if err != nil {
		return nil, err
	}
	var previous *entry
	for {
		if err := ctx.Err(); err != nil {
			return nil, requestError(ctx, contract.Identity{}, contract.CodeCancelled, err)
		}
		m.mu.Lock()
		if m.closed || previous != nil && previous.removed {
			m.mu.Unlock()
			return nil, requestError(ctx, contract.Identity{}, contract.CodeStaleGeneration, nil)
		}
		if m.draining[spec.ShardKey] {
			m.mu.Unlock()
			return nil, requestError(ctx, contract.Identity{}, contract.CodeOverloaded, nil)
		}
		e := m.entries[spec.Key]
		abandoned := e != nil && e.startupAbandoned
		cachedFailure := e != nil && e.state == "failed"
		// A canceled request can leave a loaded context without a session. Its
		// failure says nothing about the next load.
		var canceled error
		if e != nil && !cachedFailure && e.session == nil && transientStartupFailure(e.failure) {
			canceled = e.failure
		}
		unloaded := canceled != nil
		retryStartup := abandoned || cachedFailure && transientStartupFailure(e.failure) || unloaded
		if e != nil && !reflect.DeepEqual(e.spec, spec) {
			m.mu.Unlock()
			return nil, requestError(ctx, contract.Identity{}, contract.CodeConflict, nil)
		}
		if e != nil && !demand.spare {
			e.spare = false // The build is for this client now.
		}
		if e == nil {
			if demand.spare && m.spareBuildsLocked() >= demand.limit {
				m.mu.Unlock()
				return nil, requestError(ctx, contract.Identity{}, contract.CodeOverloaded, nil)
			}
			if len(m.entries)+m.closing >= m.options.MaxContexts {
				var victim *entry
				if !demand.spare {
					victim = m.victimLocked()
				}
				if victim == nil {
					m.mu.Unlock()
					return nil, requestError(ctx, contract.Identity{}, contract.CodeOverloaded, nil)
				}
				m.removeLocked(victim, "capacity")
				m.mu.Unlock()
				if err := m.closeEntry(ctx, victim); err != nil {
					return nil, err
				}
				continue
			}
			lifetime, stop := context.WithCancel(m.ctx)
			m.nextInstance++
			e = &entry{spec: spec, ctx: lifetime, cancel: stop, ready: make(chan struct{}), op: make(chan struct{}, 1), retired: make(chan struct{}), deliveries: make(map[*deliveryPin]struct{}), deliveryChanged: make(chan struct{}), indexedChanged: make(chan struct{}), state: "creating", spare: demand.spare, leases: make(map[*Lease]struct{}), created: m.now(), loading: m.now(), lastUsed: m.now(), asked: m.now(), instance: m.nextInstance}
			m.entries[spec.Key] = e
			startup := lifetime
			if demand.cancels {
				startup, e.startupCancel = context.WithCancel(lifetime)
			}
			m.workers.Go(func() { m.initialize(startup, e) })
		}
		// Internal retirement can retry admission. Remember the entry across
		// those retries so an explicit close also wins during failed startup
		// cleanup. Only a later acquisition may open the context again.
		previous = e
		ready := e.ready
		tracked := e.startupCancel != nil && !abandoned
		if tracked {
			e.startupWaiters++
		}
		began, loads := e.loading, e.state == "creating" || e.state == "initializing" || e.state == "loading"
		m.mu.Unlock()
		if loads {
			contract.ReportLoad(ctx, began)
		}
		select {
		case <-ctx.Done():
			if tracked {
				m.finishStartupWait(e)
			}
			return nil, requestError(ctx, contract.Identity{}, contract.CodeCancelled, ctx.Err())
		case <-m.ctx.Done():
			if tracked {
				m.finishStartupWait(e)
			}
			return nil, requestError(ctx, contract.Identity{}, contract.CodeStaleGeneration, nil)
		case <-ready:
		}
		m.mu.Lock()
		if tracked {
			e.startupWaiters--
		}
		if m.entries[spec.Key] != e {
			m.mu.Unlock()
			continue
		}
		if ctx.Err() != nil || e.ctx.Err() != nil || m.draining[spec.ShardKey] {
			identity := e.identity
			m.mu.Unlock()
			return nil, requestError(ctx, identity, contract.CodeStaleGeneration, nil)
		}
		// The request of another client can already load the context again. The
		// new lease then waits for it.
		reloading := unloaded && e.active > 0
		if e.failure != nil && !reloading && (e.session == nil || e.state == "failed") {
			err, revision, retained := e.failure, e.inventory.Revision, e.session
			used := len(e.leases) != 0
			m.mu.Unlock()
			if demand.spare && used {
				return nil, err // Another try would end these leases.
			}
			if abandoned && retained != nil {
				// The canceled build may still own a keeper whose Close timed out.
				// A later caller joins its cleanup under its own request budget.
				select {
				case <-retained.Done():
				case <-ctx.Done():
					return nil, requestError(ctx, contract.Identity{}, contract.CodeCancelled, ctx.Err())
				case <-m.ctx.Done():
					return nil, requestError(ctx, contract.Identity{}, contract.CodeStaleGeneration, nil)
				}
			}
			if retained != nil {
				select {
				case <-retained.Done():
				default:
					// Failed startup owns this keeper only for cleanup. It cannot
					// become an acquired binding while the failed keeper remains live.
					return nil, err
				}
			}
			if failure, ok := errors.AsType[*contract.Error](err); ok && failure.Data().Code == contract.CodeStaleGeneration {
				return nil, err
			}
			// Probe only a previously failed startup, outside m.mu. A caller
			// that starts or joins a new build gets that build's failure.
			if retryStartup || cachedFailure && startupInputsChanged(err) {
				m.mu.Lock()
				if unloaded && (e.active > 0 || e.session != nil || e.failure != canceled) {
					m.mu.Unlock()
					continue // Another client has loaded it meanwhile, or tries to.
				}
				m.removeLocked(e, "startup_retry")
				m.mu.Unlock()
				if closeErr := m.closeEntry(ctx, e); closeErr != nil {
					return nil, closeErr
				}
				continue
			}
			// A repaired disk workspace may recover, but unchanged permanent
			// failures do not launch a new restart loop on every acquisition.
			if revision != "" {
				snapshot, scanErr := m.scan(ctx, e)
				if scanErr != nil {
					return nil, scanErr
				}
				if snapshot.Revision != revision {
					m.mu.Lock()
					m.removeLocked(e, "disk_repaired")
					m.mu.Unlock()
					if closeErr := m.closeEntry(ctx, e); closeErr != nil {
						return nil, closeErr
					}
					continue
				}
			}
			return nil, err
		}
		lifetime, stop := context.WithCancel(e.ctx)
		lease := &Lease{manager: m, entry: e, clientID: clientID, ahead: demand.spare, ctx: lifetime, cancel: stop}
		e.leases[lease] = struct{}{}
		e.use(m.now(), lease.ahead)
		if e.state == "idle" {
			e.state = "ready"
		}
		m.mu.Unlock()
		// Release this acquisition before asking background work to start.
		permit.release()
		m.mu.Lock()
		m.queueCheckoutHintLocked(e)
		m.mu.Unlock()
		return lease, nil
	}
}

// spareBuildsLocked counts the unfinished builds that no client has asked for.
// A removed one can still need time to end.
func (m *Manager) spareBuildsLocked() int {
	count := 0
	add := func(e *entry) {
		if !e.spare {
			return
		}
		select {
		case <-e.ready:
		default:
			count++
		}
	}
	for _, e := range m.entries {
		add(e)
	}
	for e := range m.retiring {
		add(e)
	}
	return count
}

func (m *Manager) finishStartupWait(e *entry) {
	m.mu.Lock()
	e.startupWaiters--
	if e.startupWaiters == 0 && e.startupCancel != nil {
		e.startupAbandoned = true
		e.startupCancel()
	}
	m.mu.Unlock()
}

func (m *Manager) watchOptions(spec Spec) watch.Options {
	return watch.Options{Roots: spec.ReadRoots, IdentityRoots: spec.EditRoots, Files: spec.ConfigurationFiles, IgnoreAncestorGoWork: spec.WorkspaceDisabled, ExcludedRoots: spec.ExcludedRoots, Filters: spec.Filters, FilterRoot: spec.Root, LinkRoot: spec.CheckoutRoot, MaxFiles: m.options.MaxFiles, MaxBytes: m.options.MaxInventoryBytes, MaxRegistrations: m.options.MaxRegistrations}
}

func (m *Manager) scan(ctx context.Context, e *entry) (watch.Snapshot, error) {
	m.mu.Lock()
	options, previous, indexed, nativeInventory := e.watchOptions, e.inventory, e.spec.Indexed, e.nativeInventory
	// The keeper has its own subscriptions and post-load fence. Only the
	// saved checkout observation can come from an indexed peer. Do not
	// hold a reference between calls or hold m.mu during filesystem I/O.
	peer := m.checkoutPeerLocked(e)
	m.mu.Unlock()
	if indexed {
		return watch.ScanIndexedCheckout(ctx, options, previous)
	}
	if peer != nil {
		// There is no indexed lookup cohort to wait for. Enroll a new
		// observer and signal readiness immediately. An observation already
		// underway cannot satisfy this call.
		snapshot, err := peer.ObserveAfter(ctx, func(context.Context) error { return nil })
		if !errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return snapshot, err
		}
		// The peer may have retired during enrollment. Recheck under the
		// keeper's own bindings before returning anything.
	}
	if nativeInventory != nil {
		return nativeInventory.Observe(ctx)
	}
	return watch.ScanReuse(ctx, options, previous)
}

// checkoutPeerLocked returns the observation of an indexed peer that verifies
// the checkout for a native entry, if there is one. It requires m.mu.
func (m *Manager) checkoutPeerLocked(e *entry) *watch.Observation[watch.Snapshot] {
	if runtime.GOOS != "linux" || e.spec.Indexed || e.nativeInventory == nil {
		return nil
	}
	return m.indexedPeerLocked(e.watchOptions)
}

// indexedPeerLocked requires m.mu. Closing ready publishes watchOptions
// and indexedInventory. An entry still loading cannot supply either.
func (m *Manager) indexedPeerLocked(options watch.Options) *watch.Observation[watch.Snapshot] {
	for _, peer := range m.entries {
		if !peer.spec.Indexed || m.draining[peer.spec.ShardKey] {
			continue
		}
		select {
		case <-peer.ready:
			if peer.indexedInventory != nil && options.SamePinnedScope(peer.watchOptions) {
				return peer.indexedInventory
			}
		default:
		}
	}
	return nil
}

// A load failure may depend on a file outside the workspace inventory.
// The component that checked the input owns the original lookup rules.
func startupInputsChanged(err error) bool {
	type inputFailure interface {
		error
		StartupInputsChanged() bool
	}
	failure, ok := errors.AsType[inputFailure](err)
	return ok && failure.StartupInputsChanged()
}

func transientStartupFailure(err error) bool {
	failure, ok := errors.AsType[*contract.Error](err)
	if !ok {
		return false
	}
	switch failure.Data().Code {
	case contract.CodeTimeout, contract.CodeCancelled, contract.CodeOverloaded, contract.CodeNotReady, contract.CodeUnavailableRoot:
		return true
	default:
		return false
	}
}

func (m *Manager) initialize(startup context.Context, e *entry) {
	e.op <- struct{}{}
	defer func() { m.releaseLane(e); close(e.ready) }()
	ctx, cancel := context.WithTimeout(startup, m.options.InitializationTimeout)
	defer cancel()
	options, err := watch.Pin(m.watchOptions(e.spec))
	if err == nil {
		e.watchOptions = options
		err = m.build(ctx, e)
		if err == nil && e.spec.Indexed {
			m.mu.Lock()
			inventory := e.inventory
			m.mu.Unlock()
			observation := watch.NewCheckoutSnapshotObservation(e.watchOptions, inventory, func(watch.Snapshot) {
				m.mu.Lock()
				m.indexedInventoryScans++
				e.indexedScans++
				m.mu.Unlock()
			})
			m.mu.Lock()
			e.indexedInventory = observation
			m.mu.Unlock()
		} else if err == nil {
			m.mu.Lock()
			e.nativeInventory = watch.NewNativeSnapshotObservation(e.watchOptions, e.inventory)
			m.mu.Unlock()
		}
		if _, ok := e.session.(SnapshotReconciler); err == nil && e.spec.Indexed && ok {
			m.startCheckoutHints(e, e.inventory)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.startupCancel != nil {
		e.startupCancel()
		e.startupCancel = nil
	}
	if err != nil {
		e.failure = err
		e.fresh = false
		e.state = "failed"
		m.recordFailureLocked(e)
	} else if len(e.leases) == 0 && e.fresh {
		e.state = "idle"
	}
	if m.entries[e.spec.Key] != e || m.closed {
		e.cancel()
	}
}

func (m *Manager) build(ctx context.Context, e *entry) error {
	select {
	case m.initializing <- struct{}{}:
		defer func() { <-m.initializing }()
	case <-ctx.Done():
		return requestError(ctx, e.identity, contract.CodeCancelled, ctx.Err())
	}
	m.mu.Lock()
	if e.state != "creating" {
		e.loading = m.now() // It was loaded before.
	}
	e.state = "initializing"
	e.fresh = false
	m.mu.Unlock()
	for attempt := 0; attempt < m.options.MaxRecoveryAttempts; attempt++ {
		if attempt > 0 {
			// Jitter avoids synchronized reconstruction storms across shards.
			base := m.options.RecoveryBackoff * time.Duration(1<<attempt)
			jitter, err := rand.Int(rand.Reader, big.NewInt(int64(base/2)+1))
			if err != nil {
				return requestError(ctx, e.identity, contract.CodeBackendFailure, err)
			}
			delay := base/2 + time.Duration(jitter.Int64())
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return requestError(ctx, e.identity, contract.CodeCancelled, ctx.Err())
			case <-timer.C:
			}
		}
		before, seeded, err := m.seedInventory(ctx, e)
		if err == nil && !seeded {
			before, err = m.scan(ctx, e)
		}
		if err != nil {
			return err
		}
		if e.declarations == nil {
			e.declarations = declarations(e.spec.DeclarationFiles, before)
		}
		if !declarationsMatch(e, before) {
			return requestError(ctx, e.identity, contract.CodeStaleGeneration, nil)
		}
		m.mu.Lock()
		e.inventory = before
		m.mu.Unlock()
		subscriptions, err := watch.New(e.watchOptions)
		if err != nil {
			return err
		}
		m.mu.Lock()
		if !e.spec.Indexed && m.shardUses[e.spec.ShardKey] >= m.options.MaxSessionsPerShard {
			m.mu.Unlock()
			subscriptions.Close()
			return requestError(ctx, e.identity, contract.CodeResourceExhausted, nil)
		}
		m.nextGeneration++
		generation := m.nextGeneration
		e.recoveryAttempts = attempt
		// Only attempted keeper opens can allocate process-wide caches. A scan
		// or watcher setup failure before this boundary consumes no session slot.
		if !e.spec.Indexed {
			m.shardUses[e.spec.ShardKey]++
		}
		if attempt > 0 {
			m.restarts++
		}
		m.mu.Unlock()
		session, err := m.openSession(ctx, e.spec, generation, subscriptions, before)
		if err == nil && session == nil {
			err = requestError(ctx, e.identity, contract.CodeBackendFailure, nil)
		}
		if err == nil {
			identity := session.Identity()
			if identity.ContextID != e.spec.ContextID || identity.Generation != generation || identity.BackendEpoch == 0 {
				err = requestError(ctx, identity, contract.CodeStaleGeneration, nil)
			} else {
				err = session.Barrier(ctx)
			}
			if _, _, degraded := subscriptions.Status(); err == nil && degraded {
				err = requestError(ctx, identity, contract.CodeResourceExhausted, nil)
			}
		}
		var after watch.Snapshot
		if err == nil {
			after, err = watch.ScanReuse(ctx, e.watchOptions, before)
			if err == nil && !declarationsMatch(e, after) {
				err = requestError(ctx, session.Identity(), contract.CodeStaleGeneration, nil)
			}
			if settler, ok := session.(LoadSettler); ok && err == nil {
				settler.SettleLoad(ctx, before, after)
			}
			if err == nil && before.Revision != after.Revision {
				err = passEditsOfLoad(ctx, e, session, subscriptions, before, after)
			}
		}
		if err == nil && ctx.Err() == nil {
			select {
			case <-session.Done():
				err = requestError(ctx, session.Identity(), contract.CodeBackendFailure, session.Err())
			default:
			}
		}
		if err == nil && ctx.Err() == nil {
			m.mu.Lock()
			e.session = session
			e.subscriptions = subscriptions
			e.identity = session.Identity()
			if e.spec.Indexed {
				e.snapshotToken = rand.Text()
			}
			if e.sequence == 0 {
				e.sequence = 1
			}
			e.failure = nil
			// After an edit, the next request reconciles the session, as after an
			// edit of a loaded project.
			e.unsettled = before.Revision != after.Revision
			e.fresh = !e.unsettled
			if e.unsettled {
				e.state = "degraded"
			} else {
				e.inventory = after
				e.state = "ready"
			}
			e.use(m.now(), false)
			m.recordAnalysisLocked(e)
			m.mu.Unlock()
			return nil
		}
		subscriptions.Close()
		if session != nil {
			closeCtx, stop := context.WithTimeout(context.Background(), m.options.CloseTimeout)
			closeErr := session.Close(closeCtx)
			stop()
			err = errors.Join(err, closeErr)
			select {
			case <-session.Done():
			default:
				// Keep ownership when failed startup cleanup outlives its caller.
				// Neither recovery nor shard rotation may open over this keeper.
				m.mu.Lock()
				e.session = session
				e.identity = session.Identity()
				m.mu.Unlock()
				if _, typed := errors.AsType[*contract.Error](err); typed && ctx.Err() == nil {
					return err
				}
				return requestError(ctx, e.identity, contract.CodeBackendFailure, err)
			}
		}
		if ctx.Err() != nil {
			return requestError(ctx, e.identity, contract.CodeCancelled, ctx.Err())
		}
		if !retryableBuild(err) || attempt+1 == m.options.MaxRecoveryAttempts {
			if _, typed := errors.AsType[*contract.Error](err); typed {
				return err
			}
			return requestError(ctx, e.identity, contract.CodeBackendFailure, err)
		}
	}
	return requestError(ctx, e.identity, contract.CodeBackendFailure, nil)
}

func (m *Manager) seedInventory(ctx context.Context, target *entry) (watch.Snapshot, bool, error) {
	if !target.spec.Indexed {
		// A hybrid client may already hold an indexed observation of this
		// checkout. Both paths use the same inventory scanner. Re-prove that
		// snapshot under the native context's pinned scope instead of starting
		// another full tree walk. Editors still get independent sessions and
		// their unsaved buffers are never part of this saved-file inventory.
		m.mu.Lock()
		var previous watch.Snapshot
		for _, candidate := range m.entries {
			if candidate != target && candidate.spec.Indexed && candidate.inventory.Revision != "" &&
				target.watchOptions.SamePinnedScope(candidate.watchOptions) {
				previous = candidate.inventory
				break
			}
		}
		m.mu.Unlock()
		if previous.Revision == "" {
			return watch.Snapshot{}, false, nil
		}
		snapshot, err := watch.ScanReuse(ctx, target.watchOptions, previous)
		if err == nil {
			m.mu.Lock()
			m.nativeInventorySeeds++
			m.mu.Unlock()
		}
		return snapshot, err == nil, err
	}
	if target.spec.RepositoryID == "" || target.spec.GitDirectory == "" {
		return watch.Snapshot{}, false, nil
	}
	m.mu.Lock()
	var candidates []*entry
	for _, candidate := range m.entries {
		if candidate != target && candidate.inventory.Revision != "" && equivalentInventoryShape(candidate.spec, target.spec) {
			candidates = append(candidates, candidate)
		}
	}
	slices.SortFunc(candidates, func(left, right *entry) int { return cmp.Compare(right.identity.Generation, left.identity.Generation) })
	type seed struct {
		spec      Spec
		inventory watch.Snapshot
	}
	seeds := make([]seed, len(candidates))
	for index, candidate := range candidates {
		seeds[index] = seed{spec: candidate.spec, inventory: candidate.inventory}
	}
	m.mu.Unlock()
	for _, candidate := range seeds {
		snapshot, eligible, err := m.scanEquivalent(ctx, target.watchOptions, candidate.inventory,
			candidate.spec.Root, target.spec.Root, filepath.Join(candidate.spec.GitDirectory, "index"), filepath.Join(target.spec.GitDirectory, "index"))
		if err != nil {
			if ctx.Err() != nil {
				return watch.Snapshot{}, false, ctx.Err()
			}
			continue
		}
		if eligible {
			m.mu.Lock()
			m.indexedInventorySeeds++
			m.mu.Unlock()
			return snapshot, true, nil
		}
	}
	return watch.Snapshot{}, false, nil
}

func equivalentInventoryShape(left, right Spec) bool {
	if left.RepositoryID != right.RepositoryID || left.ProfileKey != right.ProfileKey ||
		left.IndexGoHeaders != right.IndexGoHeaders || !slices.Equal(left.IndexTags, right.IndexTags) ||
		!slices.Equal(left.Filters, right.Filters) {
		return false
	}
	return sameRelativePaths(left.Root, right.Root, left.ReadRoots, right.ReadRoots) &&
		sameRelativePaths(left.Root, right.Root, left.ModuleRoots, right.ModuleRoots) &&
		sameRelativePaths(left.Root, right.Root, left.EditRoots, right.EditRoots) &&
		sameRelativePaths(left.Root, right.Root, left.ExcludedRoots, right.ExcludedRoots) &&
		sameRelativePaths(left.Root, right.Root, left.ConfigurationFiles, right.ConfigurationFiles) &&
		sameRelativePaths(left.Root, right.Root, left.DeclarationFiles, right.DeclarationFiles)
}

func sameRelativePaths(leftRoot, rightRoot string, left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		leftName, leftErr := filepath.Rel(leftRoot, left[index])
		rightName, rightErr := filepath.Rel(rightRoot, right[index])
		if leftErr != nil || rightErr != nil || !filepath.IsLocal(leftName) || !filepath.IsLocal(rightName) || leftName != rightName {
			return false
		}
	}
	return true
}

func (m *Manager) openSession(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set, before watch.Snapshot) (Session, error) {
	if factory, ok := m.factory.(IndexedFactory); spec.Indexed && ok {
		return factory.OpenIndexed(ctx, spec, generation, before)
	}
	release := subscriptions.SeedStartup(before)
	defer release()
	return m.factory.Open(ctx, spec, generation, subscriptions)
}

// passEditsOfLoad tells a session about the files that have changed since the
// scan before its load. The load can have read either version of them. A
// change that needs a new session fails.
func passEditsOfLoad(ctx context.Context, e *entry, session Session, subscriptions *watch.Set, before, after watch.Snapshot) error {
	if _, ok := session.(SnapshotReconciler); !ok || e.spec.Indexed ||
		!configurationMatches(e.spec.ConfigurationFiles, before, after) ||
		watch.EmbeddedInputChanged(ctx, e.watchOptions, before, after) {
		return requestError(ctx, session.Identity(), contract.CodeNotReady, nil)
	}
	// The next request compares its files with those from before the load. It
	// would miss a cgo input that has its old content back by then.
	if inputs, ok := session.(SnapshotInputEquivalence); ok && !inputs.SameSnapshotInputs(before, after) {
		return requestError(ctx, session.Identity(), contract.CodeNotReady, nil)
	}
	if err := session.NotifyChanges(ctx, watch.Diff(before, after)); err != nil {
		return err
	}
	// The session registers its watches during the load, so their baseline can
	// be older than after. Without this, nobody would tell the session about a
	// file that gets its old content back before the next request.
	return subscriptions.PollSnapshot(ctx, after, session.NotifyChanges)
}

func retryableBuild(err error) bool {
	if failure, ok := errors.AsType[*contract.Error](err); ok {
		return failure.Data().Code == contract.CodeBackendFailure
	}
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func (m *Manager) victimLocked() *entry {
	var victim *entry
	for _, e := range m.entries {
		if len(e.leases) != 0 || e.active != 0 || e.state == "creating" || e.state == "initializing" || e.state == "closing" {
			continue
		}
		if victim == nil || e.lastUsed.Before(victim.lastUsed) || (e.lastUsed.Equal(victim.lastUsed) && e.spec.Key < victim.spec.Key) {
			victim = e
		}
	}
	return victim
}

func (m *Manager) removeLocked(e *entry, reason string) {
	if m.entries[e.spec.Key] != e {
		return
	}
	delete(m.entries, e.spec.Key)
	e.state = "closing"
	e.fresh = false
	e.cancel()
	m.closing++
	m.retiring[e] = struct{}{}
	m.lastEviction = reason
}

func (m *Manager) closeEntry(parent context.Context, e *entry) error {
	m.startRetirement(e)
	select {
	case <-e.retired:
		if e.retireErr != nil {
			return e.retireErr
		}
		return m.rotateIdleShard(parent, e.spec.ShardKey)
	case <-parent.Done():
		m.mu.Lock()
		identity := e.identity
		m.mu.Unlock()
		return requestError(parent, identity, contract.CodeTimeout, parent.Err())
	}
}

func (m *Manager) startRetirement(e *entry) {
	e.retireOnce.Do(func() { m.workers.Go(func() { m.retire(e) }) })
}

// Retirement remains manager-owned after a caller times out. The context stays
// charged to the resident budget until its keeper and client resources close.
func (m *Manager) retire(e *entry) {
	m.mu.Lock()
	pins := make([]*deliveryPin, 0, len(e.deliveries))
	for pin := range e.deliveries {
		pins = append(pins, pin)
	}
	m.mu.Unlock()
	for _, pin := range pins {
		pin.cancel()
	}
	var failures []error
	timer := time.NewTimer(m.options.CloseTimeout)
	select {
	case e.op <- struct{}{}:
		timer.Stop()
	case <-timer.C:
		// Force the owned keeper closed to interrupt an unresponsive native call.
		m.mu.Lock()
		session := e.session
		m.mu.Unlock()
		forceCtx, stop := context.WithTimeout(context.Background(), m.options.CloseTimeout)
		if session != nil {
			// This is an interruption attempt, not completion evidence. The final
			// close below reports terminal errors after joining Session.Done.
			if err := session.Close(forceCtx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				failures = append(failures, err)
			}
		}
		stop()
		// A caller timeout never abandons the one charged retirement worker.
		// An operation that returns later must still release all owned resources.
		e.op <- struct{}{}
	}
	if e.hintsDone != nil {
		<-e.hintsDone
	}
	if e.nativeInventory != nil {
		e.nativeInventory.Close()
	}
	if e.indexedInventory != nil {
		e.indexedInventory.Close()
		e.indexedReaders.Wait()
	}
	m.mu.Lock()
	leases := make([]*Lease, 0, len(e.leases))
	for lease := range e.leases {
		leases = append(leases, lease)
	}
	session, subscriptions := e.session, e.subscriptions
	m.mu.Unlock()
	for _, lease := range leases {
		lease.cancel()
		if err := lease.closeClient(); err != nil {
			failures = append(failures, err)
		}
	}
	if subscriptions != nil {
		subscriptions.Close()
	}
	if session != nil {
		closeCtx, stop := context.WithTimeout(context.Background(), m.options.CloseTimeout)
		err := session.Close(closeCtx)
		stop()
		// Done is the supervisor's proof that keeper callbacks have joined.
		// A cached caller timeout is not a permanent cleanup failure once this
		// continuation observes actual completion.
		<-session.Done()
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			failures = append(failures, err)
		}
	}
	if err := m.waitDeliveries(context.Background(), e); err != nil {
		failures = append(failures, err)
	}
	m.releaseLane(e)
	m.mu.Lock()
	e.session = nil
	e.subscriptions = nil
	e.cleanupFinished = true
	e.retireErr = errors.Join(failures...)
	m.finishRetirementLocked(e)
	close(e.retired)
	m.mu.Unlock()
}

func (m *Manager) finishRetirementLocked(e *entry) {
	if _, retiring := m.retiring[e]; !retiring || !e.cleanupFinished || len(e.deliveries) != 0 {
		return
	}
	e.state = "closed"
	m.closing--
	delete(m.retiring, e)
}

func (m *Manager) maintain() {
	timer := time.NewTicker(m.options.PollInterval)
	defer timer.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-timer.C:
			m.sweep()
		}
	}
}

// rootInterval is the time between two looks at the directory of a context that
// has no client.
const rootInterval = 30 * time.Second

func (m *Manager) sweep() {
	m.mu.Lock()
	expired := m.expiredLocked()
	for _, e := range expired {
		m.removeLocked(e, "idle_ttl")
	}
	var unused []*entry
	entries := make([]*entry, 0, len(m.entries))
	for _, e := range m.entries {
		if e.hintPending && !e.hintQueued && m.indexedPoll == nil && m.canRefreshCheckoutLocked(e) {
			m.queueCheckoutHintLocked(e)
			if e.hintQueued {
				continue
			}
		}
		if m.unusedLocked(e) {
			// Nobody sees the result of an observation, and the next request
			// makes its own one. Only look whether the directory is still there.
			if now := m.now(); now.Sub(e.observed) >= rootInterval {
				e.observed = now
				unused = append(unused, e)
			}
			continue
		}
		if m.restingLocked(e) {
			continue
		}
		e.observed = m.now()
		entries = append(entries, e)
	}
	m.mu.Unlock()
	for _, e := range expired {
		// Retirement remains charged and manager-owned. Maintenance must keep
		// polling other contexts even when a keeper's cleanup is still blocked.
		m.startRetirement(e)
	}
	for _, e := range entries {
		if e.spec.Indexed {
			// Indexed requests already verify both checkout and external inputs
			// before delivery. A periodic checkout walk duplicates that proof and
			// can contend with the foreground observation that supersedes it.
			// Keep the last published readiness until demand performs the next
			// authoritative observation.
			continue
		}
		select {
		case e.op <- struct{}{}:
		default:
			continue
		}
		m.mu.Lock()
		session, subscriptions := e.session, e.subscriptions
		state := e.state
		m.mu.Unlock()
		if session != nil && subscriptions != nil && state != "closing" && state != "closed" {
			ctx, cancel := context.WithTimeout(e.ctx, m.options.RequestTimeout)
			snapshot, err := subscriptions.PollObserved(ctx, func(ctx context.Context) (watch.Snapshot, error) {
				return m.scan(ctx, e)
			}, session.NotifyChanges)
			if err != nil {
				m.countWatchFailure()
			}
			current := false
			if err == nil {
				current, err = snapshotCurrent(ctx, session)
			}
			select {
			case <-session.Done():
				err = requestError(ctx, e.identity, contract.CodeBackendFailure, session.Err())
			default:
			}
			cancel()
			m.mu.Lock()
			if err != nil {
				m.freshnessFailures++
				e.fresh = false
				e.state = "degraded"
				e.failure = err
				m.recordFailureLocked(e)
			} else if snapshot.Revision != e.inventory.Revision || !current {
				e.fresh = false
				e.state = "degraded"
			}
			m.mu.Unlock()
		}
		m.releaseLane(e)
	}
	m.closeRemoved(unused)
	m.drainIdleShards()
}

// expiredLocked returns the contexts that nobody uses and whose time is over.
func (m *Manager) expiredLocked() []*entry {
	recent := m.recentLocked()
	now := m.now()
	var expired []*entry
	for _, e := range m.entries {
		if m.idleLocked(e) && now.Sub(e.lastUsed) >= m.options.IdleTTL &&
			(!recent[e] || now.Sub(e.asked) >= m.options.RecentTTL) {
			expired = append(expired, e)
		}
	}
	return expired
}

// recentLocked returns the contexts that clients asked last. One that a client
// still holds counts, too, so that not more of them stay open together. A load
// ahead is only a guess and no question.
func (m *Manager) recentLocked() map[*entry]bool {
	if m.options.RecentContexts == 0 || m.options.RecentHeapBytes > 0 && m.liveHeap() > m.options.RecentHeapBytes {
		return nil
	}
	var asked []*entry
	for _, e := range m.entries {
		if !e.spare {
			asked = append(asked, e)
		}
	}
	slices.SortFunc(asked, func(a, b *entry) int {
		return cmp.Or(b.asked.Compare(a.asked), strings.Compare(a.spec.Key, b.spec.Key))
	})
	recent := make(map[*entry]bool)
	for _, e := range asked[:min(len(asked), m.options.RecentContexts)] {
		recent[e] = true
	}
	return recent
}

func (m *Manager) idleLocked(e *entry) bool {
	return len(e.leases) == 0 && e.active == 0 && e.state != "creating" && e.state != "initializing"
}

// unusedLocked reports whether a context has no client and had no question for
// some time. It is only kept for later ones.
func (m *Manager) unusedLocked(e *entry) bool {
	return m.idleLocked(e) && m.now().Sub(e.asked) >= m.options.IdleTTL
}

// rootWait bounds the look at a directory. A volume that does not answer must
// not stop the maintenance.
const rootWait = time.Second

// A rootLook finds out whether the directory of a context is gone.
type rootLook struct {
	entry *entry
	asked time.Time // the last question before the look
	gone  chan bool
}

// closeRemoved closes unused contexts whose directory is gone. Agents remove
// their worktrees when the work is done. There is never more than one look at a
// time. If it gets no answer in time, it goes on, and a later call takes the
// result.
func (m *Manager) closeRemoved(unused []*entry) {
	for _, e := range unused {
		m.mu.Lock()
		look := m.rootLook
		if look == nil {
			look = &rootLook{entry: e, asked: e.asked, gone: make(chan bool, 1)}
			m.rootLook = look
			// Nobody joins this goroutine. It holds nothing but the path.
			go func(root string) {
				_, err := os.Lstat(root)
				look.gone <- errors.Is(err, fs.ErrNotExist)
			}(e.spec.Root)
		}
		m.mu.Unlock()
		timer := time.NewTimer(rootWait)
		select {
		case gone := <-look.gone:
			timer.Stop()
			m.mu.Lock()
			m.rootLook = nil
			looked := look.entry
			// A client can have used it since, when the directory was there again.
			remove := gone && m.entries[looked.spec.Key] == looked && m.unusedLocked(looked) && looked.asked.Equal(look.asked)
			if remove {
				m.removeLocked(looked, "root_removed")
			}
			m.mu.Unlock()
			if remove {
				m.startRetirement(looked)
			}
		case <-timer.C:
			return
		case <-m.ctx.Done():
			timer.Stop()
			return
		}
	}
}

func liveHeap() int64 {
	sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return int64(min(sample[0].Value.Uint64(), math.MaxInt64)) // #nosec G115 -- limited to the range.
}

// restingLocked tells whether the next background observation of an entry can
// wait. The observation only finds out that the entry has changed, and the next
// request looks at the files itself. So one change is enough, and the pause grows
// while no client asks. It requires m.mu.
func (m *Manager) restingLocked(e *entry) bool {
	if e.active > 0 {
		return false
	}
	if e.state == "degraded" {
		return true
	}
	now := m.now()
	pause := watch.IdlePause(now.Sub(e.asked), m.options.PollInterval)
	return pause > m.options.PollInterval && now.Sub(e.observed) < pause
}

func (m *Manager) drainIdleShards() {
	if _, ok := m.factory.(ShardDrainer); !ok {
		return
	}
	m.mu.Lock()
	var shards []string
	for shard, uses := range m.shardUses {
		busy, resident := false, false
		for _, e := range m.entries {
			if e.spec.ShardKey != shard {
				continue
			}
			resident = true
			if e.active > 0 || e.state == "creating" || e.state == "initializing" {
				busy = true
				break
			}
		}
		if !busy && (!resident || uses >= m.options.MaxSessionsPerShard) {
			shards = append(shards, shard)
		}
	}
	m.mu.Unlock()
	for _, shard := range shards {
		ctx, cancel := context.WithTimeout(m.ctx, m.options.CloseTimeout)
		if err := m.rotateIdleShard(ctx, shard); err != nil {
			m.mu.Lock()
			m.lastDrain = "failed"
			m.mu.Unlock()
		}
		cancel()
	}
}

// rotateIdleShard reclaims process-global caches without revoking idle client
// leases. Dispatch resumes on a new epoch only after all old keepers have closed.
func (m *Manager) rotateIdleShard(ctx context.Context, shard string) error {
	m.mu.Lock()
	if m.draining[shard] || m.closed {
		m.mu.Unlock()
		return nil
	}
	uses, known := m.shardUses[shard]
	if !known {
		m.mu.Unlock()
		return nil
	}
	var entries []*entry
	for _, e := range m.entries {
		if e.spec.ShardKey != shard {
			continue
		}
		if e.active > 0 || e.state == "creating" || e.state == "initializing" {
			m.mu.Unlock()
			return nil
		}
		entries = append(entries, e)
	}
	for e := range m.retiring {
		if e.spec.ShardKey == shard {
			m.mu.Unlock()
			return nil
		}
	}
	if len(entries) > 0 && uses < m.options.MaxSessionsPerShard {
		m.mu.Unlock()
		return nil
	}
	m.draining[shard] = true
	m.lastDrain = "idle_or_session_budget"
	for _, e := range entries {
		e.state = "draining"
		e.fresh = false
	}
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.draining, shard); m.mu.Unlock() }()
	var failures []error
	for _, e := range entries {
		select {
		case e.op <- struct{}{}:
		case <-ctx.Done():
			return requestError(ctx, contract.Identity{}, contract.CodeTimeout, ctx.Err())
		}
		m.mu.Lock()
		leases := make([]*Lease, 0, len(e.leases))
		for lease := range e.leases {
			leases = append(leases, lease)
		}
		session, subscriptions := e.session, e.subscriptions
		m.mu.Unlock()
		for _, lease := range leases {
			if err := lease.closeClient(); err != nil {
				failures = append(failures, err)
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
		if !closed {
			failures = append(failures, requestError(ctx, e.identity, contract.CodeNotReady, nil))
		}
		m.mu.Lock()
		e.subscriptions = nil
		if closed {
			e.session = nil
		}
		e.state = "recovering"
		m.mu.Unlock()
		m.releaseLane(e)
	}
	if len(failures) == 0 {
		if drainer, ok := m.factory.(IdleShardDrainer); ok {
			drained, err := drainer.TryDrainIdleShard(ctx, shard)
			if err != nil {
				failures = append(failures, err)
			} else if !drained {
				m.mu.Lock()
				m.lastDrain = "editor_pinned"
				m.mu.Unlock()
				return nil
			}
		} else if drainer, ok := m.factory.(ShardDrainer); ok {
			if err := drainer.DrainShard(ctx, shard); err != nil {
				failures = append(failures, err)
			}
		}
	}
	if len(failures) != 0 {
		err := requestError(ctx, contract.Identity{}, contract.CodeBackendFailure, errors.Join(failures...))
		for _, e := range entries {
			m.markDegraded(e, err)
		}
		return err
	}
	m.mu.Lock()
	delete(m.shardUses, shard)
	if len(entries) > 0 {
		m.restarts++
	}
	m.mu.Unlock()
	return nil
}

// Remove invalidates existing leases after registry removal or path reuse.
func (m *Manager) Remove(ctx context.Context, key string) error {
	m.mu.Lock()
	if e := m.entries[key]; e != nil {
		m.removeLocked(e, "removed")
	}
	var entries []*entry
	for e := range m.retiring {
		if e.spec.Key == key {
			e.removed = true
			entries = append(entries, e)
		}
	}
	m.mu.Unlock()
	var failures []error
	for _, e := range entries {
		if err := m.closeEntry(ctx, e); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Drain stops admission, lets dispatched operations finish until the deadline,
// then retires all keepers and the owned shard. Operations are never replayed.
func (m *Manager) Drain(ctx context.Context, shard, reason string) error {
	return m.drain(ctx, shard, reason, false)
}

func (m *Manager) drain(ctx context.Context, shard, reason string, idleOnly bool) error {
	m.mu.Lock()
	if m.draining[shard] {
		m.mu.Unlock()
		return requestError(ctx, contract.Identity{}, contract.CodeOverloaded, nil)
	}
	var entries, retiring []*entry
	for _, e := range m.entries {
		if e.spec.ShardKey == shard {
			if idleOnly && (len(e.leases) > 0 || e.active > 0 || e.state == "creating" || e.state == "initializing") {
				m.mu.Unlock()
				return nil
			}
			entries = append(entries, e)
		}
	}
	for e := range m.retiring {
		if e.spec.ShardKey == shard {
			retiring = append(retiring, e)
		}
	}
	m.draining[shard] = true
	for _, e := range entries {
		e.state = "draining"
	}
	m.lastDrain = reason
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.draining, shard); m.mu.Unlock() }()
	var failures []error
	for _, e := range entries {
		select {
		case e.op <- struct{}{}:
			if err := m.waitDeliveries(ctx, e); err != nil {
				failures = append(failures, err)
			}
			m.mu.Lock()
			m.removeLocked(e, "drain")
			m.mu.Unlock()
			m.releaseLane(e)
		case <-ctx.Done():
			m.mu.Lock()
			m.removeLocked(e, "drain_deadline")
			m.mu.Unlock()
		}
		if err := m.closeEntry(ctx, e); err != nil {
			failures = append(failures, err)
		}
	}
	// A previous removal may have timed out while its transport still owned a
	// delivery pin. Those contexts remain charged and must join this drain too.
	for _, e := range retiring {
		if err := m.closeEntry(ctx, e); err != nil {
			failures = append(failures, err)
		}
		if err := m.waitDeliveries(ctx, e); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) == 0 {
		if drainer, ok := m.factory.(ShardDrainer); ok {
			if err := drainer.DrainShard(ctx, shard); err != nil {
				failures = append(failures, err)
			}
		}
	}
	if len(failures) == 0 {
		m.mu.Lock()
		delete(m.shardUses, shard)
		m.mu.Unlock()
	}
	return errors.Join(failures...)
}

func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		select {
		case <-m.joined:
			return nil
		case <-ctx.Done():
			return requestError(ctx, contract.Identity{}, contract.CodeTimeout, ctx.Err())
		}
	}
	m.closed = true
	m.cancel()
	var entries []*entry
	for _, e := range m.entries {
		m.removeLocked(e, "shutdown")
	}
	for e := range m.retiring {
		entries = append(entries, e)
	}
	m.mu.Unlock()
	var failures []error
	for _, e := range entries {
		if err := m.closeEntry(ctx, e); err != nil {
			failures = append(failures, err)
		}
	}
	m.shutdownOnce.Do(func() { go func() { m.workers.Wait(); close(m.joined) }() })
	select {
	case <-m.joined:
	case <-ctx.Done():
		failures = append(failures, requestError(ctx, contract.Identity{}, contract.CodeTimeout, ctx.Err()))
	}
	return errors.Join(failures...)
}

// IdleGeneration reports the last session generation and whether all work,
// including pending delivery and shard retirement, has left the manager.
// It is a scheduling hint. It does not prevent new admissions.
func (m *Manager) IdleGeneration() (uint64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nextGeneration, !m.closed && len(m.entries) == 0 && len(m.retiring) == 0 &&
		m.pending == 0 && m.deliveries == 0 && len(m.draining) == 0 && len(m.shardUses) == 0
}

// LastUse returns when a request last used a context. It reports false while
// a request, a load or a retirement runs, and without contexts.
func (m *Manager) LastUse() (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var last time.Time
	for _, e := range m.entries {
		if e.active > 0 || e.state == "creating" || e.state == "initializing" {
			return time.Time{}, false
		}
		if e.asked.After(last) {
			last = e.asked
		}
	}
	quiet := !m.closed && len(m.retiring) == 0 && m.pending == 0 && m.deliveries == 0 && len(m.draining) == 0
	return last, quiet && len(m.entries) != 0
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	status := Status{Limits: m.options, Pending: m.pending, Active: m.active, Queued: m.pending - m.active, Closing: m.closing, Deliveries: m.deliveries, QueuedBytes: m.queuedBytes, Initializations: len(m.initializing), LastEviction: m.lastEviction, LastDrain: m.lastDrain, Restarts: m.restarts, FreshnessFailures: m.freshnessFailures, WatcherFailures: m.watcherFailures, IndexedInventoryScans: m.indexedInventoryScans, IndexedInventorySeeds: m.indexedInventorySeeds, NativeInventorySeeds: m.nativeInventorySeeds, IndexedProofAttempts: m.indexedProofAttempts, IndexedCohortWaits: m.indexedCohortWaits, IndexedCohortJoins: m.indexedCohortJoins, IndexedCohortTimeouts: m.indexedCohortTimeouts}
	entries := make([]*entry, 0, len(m.entries)+len(m.retiring))
	for _, e := range m.entries {
		entries = append(entries, e)
	}
	for e := range m.retiring {
		entries = append(entries, e)
	}
	for _, e := range entries {
		s := ContextStatus{WatchingCheckout: e.watchingCheckout, ObservedUpdates: e.observedUpdates, Indexed: e.spec.Indexed, IndexedInventoryScans: e.indexedScans, IndexedProofAttempts: e.indexedProofs, IndexedCohortWaits: e.indexedWaits, IndexedCohortJoins: e.indexedJoins, IndexedCohortTimeouts: e.indexedTimeouts, ContextID: e.spec.ContextID, Instance: e.instance, ProjectID: e.spec.ProjectID, ShardKey: e.spec.ShardKey, Identity: e.identity, State: e.state, Sequence: e.sequence, Fresh: e.fresh, Clients: len(e.leases), Active: e.active, InventoryFiles: len(e.inventory.Entries), InventoryBytes: e.inventory.Bytes, RecoveryAttempts: e.recoveryAttempts}
		s.CheckoutWakeups = e.checkoutWakeups
		s.FullScans = cmp.Or(m.checkoutPeerLocked(e), e.indexedInventory, e.nativeInventory).FullScans()
		s.Requests = e.requests
		s.CreatedAt, s.AnalyzedAt, s.FailedAt = e.created, e.analyzed, e.failed
		s.LastFailure = e.lastFailure
		for lease := range e.leases {
			s.ClientIDs = append(s.ClientIDs, lease.clientID)
		}
		slices.Sort(s.ClientIDs)
		if _, retiring := m.retiring[e]; retiring {
			s.State = "closing"
		}
		if e.subscriptions != nil {
			s.Registrations, s.PhysicalWatches, _ = e.subscriptions.Status()
		}
		if failure, ok := errors.AsType[*contract.Error](e.failure); ok {
			data := failure.Data()
			s.Failure = &data
		}
		s.Incomplete = e.incompleteLocked()
		status.Contexts = append(status.Contexts, s)
	}
	slices.SortFunc(status.Contexts, func(a, b ContextStatus) int {
		if byID := strings.Compare(a.ContextID, b.ContextID); byID != 0 {
			return byID
		}
		return cmp.Compare(a.Identity.Generation, b.Identity.Generation)
	})
	for _, activity := range m.projects {
		status.Projects = append(status.Projects, *activity)
	}
	slices.SortFunc(status.Projects, func(a, b ProjectActivity) int { return strings.Compare(a.ProjectID, b.ProjectID) })
	return status
}

func (m *Manager) countWatchFailure() { m.mu.Lock(); m.watcherFailures++; m.mu.Unlock() }

func requestError(ctx context.Context, identity contract.Identity, code contract.Code, cause error) error {
	if err := ctx.Err(); err != nil {
		cause = err
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		code = contract.CodeTimeout
	} else if errors.Is(cause, context.Canceled) {
		code = contract.CodeCancelled
	}
	return contract.NewError(code, identity, cause)
}
