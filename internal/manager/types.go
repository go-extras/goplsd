// Package manager owns retained disk contexts, per-client MCP connections,
// request admission, freshness reconciliation, and generation changes.
package manager

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/hostusage"
	"github.com/go-extras/goplsd/internal/watch"
)

// Spec is reconstructible configuration, never a persisted native session.
// Key includes checkout incarnation, resolved workspace, profile and backend.
// Environment and Configuration are private and omitted from status payloads.
type Spec struct {
	Key                string         `json:"key"`
	ContextID          string         `json:"contextId"`
	ProjectID          string         `json:"projectId"`
	RepositoryID       string         `json:"repositoryId,omitempty"`
	GitDirectory       string         `json:"-"`
	Root               string         `json:"root"`
	CheckoutRoot       string         `json:"-"` // Selected checkout, which limits source links.
	ReadRoots          []string       `json:"readRoots"`
	ModuleRoots        []string       `json:"moduleRoots"`
	EditRoots          []string       `json:"editRoots"`
	ExcludedRoots      []string       `json:"excludedRoots"`
	ConfigurationFiles []string       `json:"configurationFiles"`
	DeclarationFiles   []string       `json:"declarationFiles"`
	Filters            []string       `json:"filters"`
	ProfileKey         string         `json:"profileKey"`
	WorkspaceDisabled  bool           `json:"-"`
	Indexed            bool           `json:"indexed,omitempty"`
	IndexGOOS          string         `json:"-"`
	IndexGOARCH        string         `json:"-"`
	IndexWorkspaceFile string         `json:"-"`
	IndexWorkspaceDecl string         `json:"-"`
	IndexModulePaths   []string       `json:"-"`
	IndexVendorRoot    string         `json:"-"`
	IndexTags          []string       `json:"-"`
	IndexTests         bool           `json:"-"`
	IndexGoHeaders     bool           `json:"-"`
	ShardKey           string         `json:"shardKey"`
	Environment        []string       `json:"-"`
	LaunchEnvironment  []string       `json:"-"`
	GoExecutable       string         `json:"-"`
	GoVersion          string         `json:"-"`
	Configuration      map[string]any `json:"-"`
}

// Factory owns supervised processes. Open must initialize a distinct keeper
// with the requested context/generation and return its actual backend epoch.
// It may use subscriptions for LSP watcher registration callbacks.
type Factory interface {
	Open(context.Context, Spec, uint64, *watch.Set) (Session, error)
}

// IndexedFactory can key package facts from the manager's immutable input
// observation. The manager still verifies the inputs after the build.
type IndexedFactory interface {
	OpenIndexed(context.Context, Spec, uint64, watch.Snapshot) (Session, error)
}

// ShardDrainer optionally releases process-global caches after the manager has
// drained every keeper in the shard. It must never signal an unowned process.
type ShardDrainer interface {
	DrainShard(context.Context, string) error
}

// IdleShardDrainer distinguishes automatic cache recycling from an explicit
// restart. Live editor sessions may veto recycling; false retains the consumed
// session budget so the manager refuses further allocation until safe drain.
type IdleShardDrainer interface {
	TryDrainIdleShard(context.Context, string) (bool, error)
}

// Session is a retained disk-only keeper, not an MCP client shared by agents.
// Barrier validates initial package loading on a newly reconstructed keeper;
// merely delivering notifications or ending progress is insufficient.
type Session interface {
	Identity() contract.Identity
	Connect(context.Context) (Client, error)
	NotifyChanges(context.Context, []watch.Event) error
	Barrier(context.Context) error
	Done() <-chan struct{}
	Err() error
	Close(context.Context) error
}

// SnapshotFreshness covers inputs outside the manager's checkout inventory.
// An implementation must validate the exact session generation.
// For indexed sessions, verification can overlap reads, publication, or close.
type SnapshotFreshness interface {
	SnapshotCurrent(context.Context) (bool, error)
}

// PartialSession is a session of a project in which some packages cannot be
// loaded completely. The result is nil for a complete project and must not be
// changed.
type PartialSession interface {
	Incomplete() *contract.Incomplete
}

// SnapshotObserver may return a reconciler bound to the completed observation.
// It is usable only by the request that observed the same published generation.
type SnapshotObserver interface {
	ObserveSnapshot(context.Context) (bool, SnapshotReconcile, error)
}

type SnapshotReconcile func(context.Context, uint64, watch.Snapshot, watch.Snapshot, func(context.Context, SnapshotLookup), watch.SnapshotValidation) error

// LoadSettler is a session that can load what an earlier session has found for
// the same files. SettleLoad gets the inventories before and after the load.
// The session learns about the differences only afterward.
type LoadSettler interface {
	SettleLoad(ctx context.Context, before, after watch.Snapshot)
}

// SnapshotInputEquivalence proves that a complete observation preserves the
// inputs of a session even when unrelated files changed. An indexed session
// compares all of its inputs. For another session, the manager itself compares
// the Go files, the configuration and the files that go:embed selects.
type SnapshotInputEquivalence interface {
	SameSnapshotInputs(before, after watch.Snapshot) bool
}

// IndexedInputPolicy identifies requests that read inputs outside the Go graph.
type IndexedInputPolicy interface {
	NeedsExactInputs(*mcp.CallToolParams) bool
}

// ErrReplaceSession is returned by a reconciler whose session cannot absorb
// the change, for example because inputs outside its go command's view
// changed. The manager then closes the session and opens a new one within
// the same request instead of marking the context degraded.
var ErrReplaceSession = errors.New("the session must be replaced")

// SnapshotReconciler transitions a live session to a validated successor after
// the manager has fenced all deliveries. Failure leaves the predecessor as the
// only published identity; a backend that already consumed notifications must
// not serve another read until a later reconciliation or retirement succeeds.
type SnapshotReconciler interface {
	ReconcileSnapshot(context.Context, uint64, watch.Snapshot, watch.Snapshot, func(context.Context, SnapshotLookup), watch.SnapshotValidation) error
}

// SnapshotSpeculativeReconciler may build privately from retained predecessor
// inputs after a checkout change cancels an unfinished external observation.
// Its implementation must require a complete final external proof before
// publication.
type SnapshotSpeculativeReconciler interface {
	ReconcileSnapshotSpeculative(context.Context, uint64, watch.Snapshot, watch.Snapshot, func(context.Context, SnapshotLookup), watch.SnapshotValidation) error
}

// SnapshotLookup runs one tool against the candidate during reconciliation.
// The manager may deliver its result only after successful publication.
type SnapshotLookup func(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error)

// Client belongs to exactly one downstream lease. Native fields and errors are
// preserved; close must cancel and join the native connection within a bound.
// Indexed clients serve immutable queries that can overlap one another and Close.
type Client interface {
	InitializeResult() *mcp.InitializeResult
	ListTools(context.Context, *mcp.ListToolsParams) (*mcp.ListToolsResult, error)
	CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error)
	Close() error
}

type Options struct {
	MaxContexts         int           `json:"maxContexts"`
	MaxInitializations  int           `json:"maxInitializations"`
	MaxPending          int           `json:"maxPending"`
	MaxPendingPerClient int           `json:"maxPendingPerClient"`
	MaxConcurrent       int           `json:"maxConcurrent"`
	MaxQueuedBytes      int64         `json:"maxQueuedBytes"`
	MaxResultBytes      int           `json:"maxResultBytes"`
	MaxFiles            int           `json:"maxFiles"`
	MaxInventoryBytes   int64         `json:"maxInventoryBytes"`
	MaxRegistrations    int           `json:"maxRegistrations"`
	MaxSessionsPerShard int           `json:"maxSessionsPerShard"`
	IdleTTL             time.Duration `json:"idleTtl"`
	// The RecentContexts contexts that clients asked last, held ones included, stay
	// open for RecentTTL after the question instead of IdleTTL, while the live heap is not larger than RecentHeapBytes.
	// A heap limit of zero is none.
	RecentContexts        int           `json:"recentContexts"`
	RecentTTL             time.Duration `json:"recentTtl"`
	RecentHeapBytes       int64         `json:"recentHeapBytes"`
	RequestTimeout        time.Duration `json:"requestTimeout"`
	InitializationTimeout time.Duration `json:"initializationTimeout"`
	CloseTimeout          time.Duration `json:"closeTimeout"`
	PollInterval          time.Duration `json:"pollInterval"`
	MaxRecoveryAttempts   int           `json:"maxRecoveryAttempts"`
	RecoveryBackoff       time.Duration `json:"recoveryBackoff"`
}

func DefaultOptions() Options {
	return Options{MaxContexts: 8, MaxInitializations: 2, MaxPending: 128,
		MaxPendingPerClient: 8, MaxConcurrent: 8, MaxQueuedBytes: 8 << 20,
		MaxResultBytes: 4 << 20, MaxFiles: 100000, MaxInventoryBytes: 512 << 20,
		MaxRegistrations: 128, MaxSessionsPerShard: 100, IdleTTL: 5 * time.Minute,
		RequestTimeout: 30 * time.Second, InitializationTimeout: 2 * time.Minute,
		CloseTimeout: 10 * time.Second, PollInterval: time.Second,
		MaxRecoveryAttempts: 3, RecoveryBackoff: 100 * time.Millisecond}
}

// SharedOptions reserves room for the editor and agent contexts of ten
// worktrees and the next worktree arriving while they are still active.
// Match the limits used by the shared analysis qualification workload.
func SharedOptions() Options {
	opt := DefaultOptions()
	opt.MaxContexts = 24
	opt.MaxInitializations = 6
	// An agent with goplsd query holds no lease between its questions. In real
	// sessions, this rule halved the loads, with no more contexts at once.
	opt.RecentContexts = 6
	opt.RecentTTL = 30 * time.Minute
	// The process takes about twice the live heap, so this is a quarter of the
	// memory.
	opt.RecentHeapBytes = 1 << 30
	if memory := hostusage.PhysicalMemory(); memory != 0 {
		opt.RecentHeapBytes = int64(min(memory, math.MaxInt64) / 8) // #nosec G115 -- limited to the range.
	}
	return opt
}

// Metadata describes the bound generation and its accepted disk observation.
// Fresh means the result was verified against disk. Snapshot reads can require
// a published version and report it without making a fresh disk observation.
type Metadata struct {
	Identity         contract.Identity   `json:"identity"`
	Sequence         uint64              `json:"sequence"`
	Revision         string              `json:"revision"`
	Fresh            bool                `json:"fresh"`
	Snapshot         string              `json:"snapshot,omitempty"`
	ProfileKey       string              `json:"profileKey"`
	OriginClient     string              `json:"originClient"`
	EditorSession    string              `json:"editorSession,omitempty"`
	NativeSession    string              `json:"nativeSession,omitempty"`
	DocumentSequence uint64              `json:"documentSequence,omitempty"`
	Documents        map[string]int32    `json:"documents,omitempty"`
	Proposal         *editguard.Proposal `json:"proposal,omitempty"`
}

type ContextStatus struct {
	WatchingCheckout      bool   `json:"watchingCheckout,omitempty"`
	CheckoutWakeups       uint64 `json:"checkoutWakeups,omitempty"`
	ObservedUpdates       uint64 `json:"observedUpdates,omitempty"`
	Indexed               bool   `json:"indexed,omitempty"`
	IndexedInventoryScans uint64 `json:"indexedInventoryScans,omitempty"`
	IndexedProofAttempts  uint64 `json:"indexedProofAttempts,omitempty"`
	IndexedCohortWaits    uint64 `json:"indexedCohortWaits,omitempty"`
	IndexedCohortJoins    uint64 `json:"indexedCohortJoins,omitempty"`
	IndexedCohortTimeouts uint64 `json:"indexedCohortTimeouts,omitempty"`
	ContextID             string `json:"contextId"`
	// Instance tells a context from the closing one that it replaced. It
	// stays the same while the context reloads.
	Instance        uint64            `json:"instance"`
	ProjectID       string            `json:"projectId"`
	ShardKey        string            `json:"shardKey"`
	Identity        contract.Identity `json:"identity"`
	State           string            `json:"state"`
	Sequence        uint64            `json:"sequence"`
	Fresh           bool              `json:"fresh"`
	Clients         int               `json:"clients"`
	Active          int               `json:"active"`
	Registrations   int               `json:"registrations"`
	PhysicalWatches int               `json:"physicalWatches"`
	// FullScans says why requests on Linux read the whole checkout to prove it
	// current: "watch-limit", "no-file-events" or
	// "unsupported-filesystem".
	FullScans        string            `json:"fullScans,omitempty"`
	InventoryFiles   int               `json:"inventoryFiles"`
	InventoryBytes   int64             `json:"inventoryBytes"`
	RecoveryAttempts int               `json:"recoveryAttempts"`
	Failure          *contract.Failure `json:"failure,omitempty"`
	// Incomplete is set if some packages of the project did not load.
	Incomplete *contract.Incomplete `json:"incomplete,omitempty"`
	// Requests counts calls admitted to this context since CreatedAt.
	Requests uint64 `json:"requests"`
	// ClientIDs lists the generated ID of each attached client, once per
	// lease. The IDs match the service log and carry no client input.
	ClientIDs []string  `json:"clientIds,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
	// AnalyzedAt is when the context last published an analysis or recovered
	// from a failure, and FailedAt when an attempt last failed. LastFailure outlives a
	// recovery, unlike Failure.
	AnalyzedAt  time.Time         `json:"analyzedAt,omitzero"`
	FailedAt    time.Time         `json:"failedAt,omitzero"`
	LastFailure *contract.Failure `json:"lastFailure,omitempty"`
}

// ProjectActivity remembers the last outcomes of a project's contexts after
// those contexts are gone. It says nothing about the current state.
type ProjectActivity struct {
	ProjectID   string            `json:"projectId"`
	AnalyzedAt  time.Time         `json:"analyzedAt,omitzero"`
	FailedAt    time.Time         `json:"failedAt,omitzero"`
	LastFailure *contract.Failure `json:"lastFailure,omitempty"`
}

type Status struct {
	Limits   Options         `json:"limits"`
	Contexts []ContextStatus `json:"contexts"`
	// Projects covers projects analyzed since the service started.
	Projects              []ProjectActivity `json:"projects,omitempty"`
	Pending               int               `json:"pending"`
	Active                int               `json:"active"`
	Queued                int               `json:"queued"`
	Closing               int               `json:"closing"`
	Deliveries            int               `json:"deliveries"`
	QueuedBytes           int64             `json:"queuedBytes"`
	Initializations       int               `json:"initializations"`
	LastEviction          string            `json:"lastEviction,omitempty"`
	LastDrain             string            `json:"lastDrain,omitempty"`
	Restarts              uint64            `json:"restarts"`
	FreshnessFailures     uint64            `json:"freshnessFailures"`
	WatcherFailures       uint64            `json:"watcherFailures"`
	IndexedInventoryScans uint64            `json:"indexedInventoryScans"`
	IndexedInventorySeeds uint64            `json:"indexedInventorySeeds"`
	NativeInventorySeeds  uint64            `json:"nativeInventorySeeds"`
	IndexedProofAttempts  uint64            `json:"indexedProofAttempts"`
	IndexedCohortWaits    uint64            `json:"indexedCohortWaits"`
	IndexedCohortJoins    uint64            `json:"indexedCohortJoins"`
	IndexedCohortTimeouts uint64            `json:"indexedCohortTimeouts"`
}

// WithoutPaths returns the status for a report that must not contain names
// from a checkout.
func (s Status) WithoutPaths() Status {
	clean := func(failure *contract.Failure) *contract.Failure {
		if failure == nil {
			return nil
		}
		without := failure.WithoutPaths()
		return &without
	}
	s.Contexts, s.Projects = slices.Clone(s.Contexts), slices.Clone(s.Projects)
	for i := range s.Contexts {
		s.Contexts[i].Failure, s.Contexts[i].LastFailure = clean(s.Contexts[i].Failure), clean(s.Contexts[i].LastFailure)
	}
	for i := range s.Projects {
		s.Projects[i].LastFailure = clean(s.Projects[i].LastFailure)
	}
	return s
}
