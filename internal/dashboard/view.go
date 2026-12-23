package dashboard

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/hostusage"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/service"
)

// Project states. A project that no client has opened is waiting, never ready.
const (
	stateWaiting     = "waiting"
	stateAnalyzing   = "analyzing"
	stateFresh       = "fresh"
	stateStale       = "stale"
	stateFailed      = "failed"
	stateClosing     = "closing"
	stateReleased    = "released"
	stateUnavailable = "unavailable"
)

const (
	modeEngine = "engine"
	modeIndex  = "index"
	modeEditor = "editor"

	roleDaemon  = "daemon"
	roleBackend = "backend"
	roleHelpers = "helpers"
)

// View is everything one page shows about a single observation. It carries
// names, generated IDs, states and numbers, and an absolute path only when
// the user asked for paths.
type View struct {
	SampledAt time.Time `json:"sampledAt"`
	StartedAt time.Time `json:"startedAt"`
	// Embedded reports that analysis runs in the daemon and not in backend
	// processes.
	Embedded bool      `json:"embedded"`
	Projects []Project `json:"projects"`
	// Truncated means that more projects are registered than one reply lists.
	Truncated bool             `json:"truncated,omitempty"`
	Contexts  []Context        `json:"contexts"`
	Clients   []Client         `json:"clients"`
	Processes []Process        `json:"processes"`
	GoHeap    uint64           `json:"goHeapLiveBytes"`
	System    hostusage.System `json:"system"`
	Budgets   []Budget         `json:"budgets"`
	Shared    *Shared          `json:"shared"`
	Latency   []Latency        `json:"latency"`
	Counters  Counters         `json:"counters"`
	Warnings  []Warning        `json:"warnings"`
}

type Project struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Root       string    `json:"root,omitempty"`
	State      string    `json:"state"`
	AnalyzedAt time.Time `json:"analyzedAt,omitzero"`
	FailedAt   time.Time `json:"failedAt,omitzero"`
	Failure    *Failure  `json:"failure,omitempty"`
}

type Failure struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Remediation string `json:"remediation"`
}

// Context is one analyzed checkout and profile, or one editor session, which
// has its own unsaved state.
type Context struct {
	// ID is new when a released checkout is opened again.
	ID string `json:"id"`
	// CheckoutID is the same for every analysis of one checkout and profile.
	CheckoutID string `json:"checkoutId"`
	ProjectID  string `json:"projectId"`
	Project    string `json:"project"`
	// Mode is modeEngine, modeIndex or modeEditor.
	Mode           string    `json:"mode"`
	Worktree       string    `json:"worktree"`
	Root           string    `json:"root,omitempty"`
	Branch         string    `json:"branch,omitempty"`
	Profile        string    `json:"profile"`
	State          string    `json:"state"`
	Phase          string    `json:"phase"`
	Generation     uint64    `json:"generation"`
	Clients        int       `json:"clients"`
	Active         int       `json:"active"`
	Requests       *uint64   `json:"requests"`
	CreatedAt      time.Time `json:"createdAt,omitzero"`
	AnalyzedAt     time.Time `json:"analyzedAt,omitzero"`
	FailedAt       time.Time `json:"failedAt,omitzero"`
	Failure        *Failure  `json:"failure,omitempty"`
	InventoryFiles *int      `json:"inventoryFiles"`
	InventoryBytes *int64    `json:"inventoryBytes"`
	// Registrations are the patterns the engine asked to watch, and Watches
	// the operating system watches behind them. Neither is an open file.
	Registrations *int `json:"registrations"`
	Watches       *int `json:"watches"`
}

type Client struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Name     string   `json:"name"`
	Contexts []string `json:"contexts"`
}

type Process struct {
	Role string `json:"role"`
	Name string `json:"name"`
	hostusage.Process
	OpenFilesLimit *uint64 `json:"openFilesLimit"`
	// Count is the number of processes summed in this row.
	Count int    `json:"count"`
	Note  string `json:"note,omitempty"`
	// epoch tells one backend process from the next.
	epoch uint64
}

// Budget is a limit together with what counts against it now.
type Budget struct {
	Name      string `json:"name"`
	Scope     string `json:"scope"`
	ContextID string `json:"contextId,omitempty"`
	Used      uint64 `json:"used"`
	Limit     uint64 `json:"limit"`
	Unit      string `json:"unit"`
}

// Shared counts engine work since the service started. The whole process
// shares these counters, so they belong to no project.
type Shared struct {
	Loads          int64 `json:"loads"`
	LoadedPackages int64 `json:"loadedPackages"`
	Parses         int64 `json:"parses"`
	ParseHits      int64 `json:"parseHits"`
	Checks         int64 `json:"checks"`
	Reused         int64 `json:"reused"`
	AnalysisRuns   int64 `json:"analysisRuns"`
	AnalysisHits   int64 `json:"analysisHits"`
	Retained       int64 `json:"retained"`
	RetainedBytes  int64 `json:"retainedBytes"`
	IndexChecks    int64 `json:"indexChecks"`
	IndexReused    int64 `json:"indexReused"`
}

type Latency struct {
	Name        string   `json:"name"`
	Count       uint64   `json:"count"`
	Failures    uint64   `json:"failures"`
	TotalMillis uint64   `json:"totalMillis"`
	Buckets     []Bucket `json:"buckets"`
}

// Bucket covers durations above Over and up to UpTo milliseconds. A nil UpTo
// means that the bucket has no upper bound.
type Bucket struct {
	Over  int64  `json:"over"`
	UpTo  *int64 `json:"upTo"`
	Count uint64 `json:"count"`
}

type Counters struct {
	Active            int    `json:"active"`
	Queued            int    `json:"queued"`
	Requests          uint64 `json:"requests"`
	Failures          uint64 `json:"failures"`
	Restarts          uint64 `json:"restarts"`
	FreshnessFailures uint64 `json:"freshnessFailures"`
	WatcherFailures   uint64 `json:"watcherFailures"`
	lastEviction      string
}

// status decodes the backend section by hand, because its shape depends on
// the kind of backend.
type status struct {
	service.Status
	BackendProcesses json.RawMessage `json:"backendProcesses"`
}

type embeddedBackend struct {
	Engine string `json:"engine"`
	Work   struct {
		Loads, LoadedPackages, Parses, ParseHits, SyntaxChecks, ImportChecks int64
		SharedBinds, AnalysisRuns, AnalysisHits, Retained, RetainedBytes     int64
	} `json:"work"`
}

func buildView(raw json.RawMessage, includePaths bool) (*View, error) {
	var s status
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("decode service status: %w", err)
	}
	if s.SchemaVersion != service.ProtocolVersion || s.SampledAt.IsZero() {
		return nil, errOldService
	}
	if s.Access != nil && !includePaths {
		*s.Access = s.Access.WithoutPaths()
	}
	v := &View{SampledAt: s.SampledAt, StartedAt: s.StartedAt, GoHeap: s.Runtime.HeapLiveBytes, System: s.System,
		Projects: []Project{}, Contexts: []Context{}, Clients: []Client{}, Warnings: []Warning{}}
	names := make(map[string]string, len(s.Projects))
	for _, p := range s.Projects {
		names[p.ID] = cmp.Or(p.Name, "unnamed project")
	}
	v.Truncated = s.NextOffset > 0
	worktrees := make(map[string]service.WorktreeStatus, len(s.Worktrees))
	for _, w := range s.Worktrees {
		worktrees[w.ContextID] = w
	}
	clients := make(map[string]*Client)
	connect := func(contextID string, agents []string) {
		for _, id := range agents {
			client := clients[id]
			if client == nil {
				client = &Client{ID: id, Kind: "agent", Name: "Agent " + id[:min(4, len(id))]}
				clients[id] = client
			}
			if !slices.Contains(client.Contexts, contextID) {
				client.Contexts = append(client.Contexts, contextID)
			}
		}
	}
	for _, c := range s.Manager.Contexts {
		entry := managedContext(c)
		entry.describe(names, worktrees[c.ContextID], includePaths)
		v.Contexts = append(v.Contexts, entry)
		connect(entry.ID, c.ClientIDs)
	}
	for _, info := range s.Editors {
		entry := editorContext(info)
		entry.describe(names, worktrees[info.ContextID], includePaths)
		v.Contexts = append(v.Contexts, entry)
		clients[entry.ID] = &Client{ID: entry.ID + "-client", Kind: "editor", Name: cmp.Or(info.Client, "Editor"), Contexts: []string{entry.ID}}
		connect(entry.ID, info.ClientIDs)
	}
	for _, client := range clients {
		v.Clients = append(v.Clients, *client)
	}
	slices.SortFunc(v.Contexts, func(a, b Context) int {
		return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Worktree, b.Worktree), cmp.Compare(a.ID, b.ID))
	})
	slices.SortFunc(v.Clients, func(a, b Client) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	v.addProjects(&s, includePaths)
	v.addShared(&s)
	v.addProcesses(&s)
	v.Latency = []Latency{
		latency("Requests", s.Metrics.BucketUpperMillis[:], s.Metrics.Requests, s.Metrics.RequestFailures),
		latency("Workspace loads", s.Metrics.BucketUpperMillis[:], s.Metrics.Initializations, s.Metrics.InitializationFailures),
	}
	v.Counters = Counters{Active: s.Manager.Active, Queued: s.Manager.Queued, Requests: s.Metrics.Requests.Count,
		Failures: s.Metrics.RequestFailures, Restarts: s.Manager.Restarts, FreshnessFailures: s.Manager.FreshnessFailures,
		WatcherFailures: s.Manager.WatcherFailures, lastEviction: s.Manager.LastEviction}
	v.addBudgets(&s)
	v.addWarnings(&s)
	slices.SortStableFunc(v.Warnings, compareSeverity)
	return v, nil
}

func managedContext(c manager.ContextStatus) Context {
	mode, id := modeEngine, fmt.Sprintf("%s-%d", c.ContextID, c.Instance)
	if c.Indexed {
		mode = modeIndex
	}
	return Context{ID: id, CheckoutID: c.ContextID, ProjectID: c.ProjectID, Mode: mode, State: c.State, Phase: phase(c.State, c.Fresh),
		Generation: c.Identity.Generation, Clients: c.Clients, Active: c.Active, Requests: &c.Requests,
		CreatedAt: c.CreatedAt, AnalyzedAt: c.AnalyzedAt, FailedAt: c.FailedAt, Failure: describeFailure(cmp.Or(c.Failure, c.LastFailure)),
		InventoryFiles: &c.InventoryFiles, InventoryBytes: &c.InventoryBytes, Registrations: &c.Registrations, Watches: &c.PhysicalWatches}
}

// editorContext leaves out counters that the service does not keep for
// editors. The handle grants access to the session, so only a digest of it
// identifies the editor here.
func editorContext(info editor.Info) Context {
	digest := sha256.Sum256([]byte(info.Handle))
	state := info.State
	return Context{ID: "e-" + hex.EncodeToString(digest[:8]), CheckoutID: info.ContextID, ProjectID: info.ProjectID, Mode: modeEditor, State: state,
		Phase: phase(state, state == "ready"), Generation: info.Identity.Generation, Clients: 1 + info.Clients}
}

func (c *Context) describe(names map[string]string, worktree service.WorktreeStatus, includePaths bool) {
	c.Project = cmp.Or(names[c.ProjectID], "removed project")
	c.Worktree = cmp.Or(worktree.Name, "worktree")
	c.Branch, c.Profile = strings.TrimPrefix(worktree.Branch, "refs/heads/"), worktree.Profile
	if includePaths {
		c.Root = worktree.Root
	}
}

// place names the checkout. The main one often has the project's own name.
func (c *Context) place() string {
	if c.Worktree == c.Project {
		return c.Project
	}
	return c.Project + " / " + c.Worktree
}

func phase(state string, fresh bool) string {
	switch state {
	case "creating", "initializing", "loading", "recovering":
		return stateAnalyzing
	case "failed":
		return stateFailed
	case "draining", "closing", "closed":
		return stateClosing
	default:
		if fresh {
			return stateFresh
		}
		return stateStale
	}
}

func describeFailure(failure *contract.Failure) *Failure {
	if failure == nil {
		return nil
	}
	return &Failure{Code: string(failure.Code), Message: failure.Message, Remediation: contract.Remediation(failure.Code)}
}

func (v *View) addProjects(s *status, includePaths bool) {
	activity := make(map[string]manager.ProjectActivity, len(s.Manager.Projects))
	for _, a := range s.Manager.Projects {
		activity[a.ProjectID] = a
	}
	for _, p := range s.Projects {
		last := activity[p.ID]
		entry := Project{ID: p.ID, Name: cmp.Or(p.Name, "unnamed project"), AnalyzedAt: last.AnalyzedAt, FailedAt: last.FailedAt, Failure: describeFailure(last.LastFailure)}
		if includePaths {
			entry.Root = p.Root
		}
		entry.State = v.projectState(p, last)
		v.Projects = append(v.Projects, entry)
	}
	slices.SortFunc(v.Projects, func(a, b Project) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
}

// projectState reports the state that most needs attention among the live
// contexts, and otherwise what happened last.
func (v *View) projectState(p service.ProjectStatus, last manager.ProjectActivity) string {
	if !p.Available {
		return stateUnavailable
	}
	phases := make(map[string]bool)
	for _, c := range v.Contexts {
		if c.ProjectID == p.ID {
			phases[c.Phase] = true
		}
	}
	for _, state := range []string{stateFailed, stateAnalyzing, stateStale, stateFresh, stateClosing} {
		if phases[state] {
			return state
		}
	}
	switch {
	case last.FailedAt.After(last.AnalyzedAt):
		return stateFailed
	case !last.AnalyzedAt.IsZero():
		return stateReleased
	default:
		return stateWaiting
	}
}

func (v *View) addShared(s *status) {
	var backend embeddedBackend
	// A private backend reports a list of processes here, without counters.
	if json.Unmarshal(s.BackendProcesses, &backend) != nil || backend.Engine != "embedded" {
		return
	}
	v.Embedded = true
	w := backend.Work
	v.Shared = &Shared{Loads: w.Loads, LoadedPackages: w.LoadedPackages, Parses: w.Parses, ParseHits: w.ParseHits,
		Checks: w.SyntaxChecks + w.ImportChecks, Reused: w.SharedBinds, AnalysisRuns: w.AnalysisRuns, AnalysisHits: w.AnalysisHits,
		Retained: w.Retained, RetainedBytes: w.RetainedBytes,
		// #nosec G115 -- these counters start at zero with the service.
		IndexChecks: int64(s.Index.TypeChecks), IndexReused: int64(s.Index.ArtifactHits)}
}

func (v *View) addProcesses(s *status) {
	daemon := s.Processes.Daemon
	v.Processes = []Process{{Role: roleDaemon, Name: "goplsd service", Process: daemon.Process, OpenFilesLimit: daemon.OpenFilesLimit, Count: 1}}
	for i, backend := range s.Processes.Backends {
		v.Processes = append(v.Processes, Process{Role: roleBackend, Name: fmt.Sprintf("gopls backend %d", i+1), Process: backend.Process, Count: 1, epoch: backend.Epoch})
	}
	helpers := Process{Role: roleHelpers, Name: "Go and Git commands", Note: "CPU time counts commands that have finished.",
		CPUMillis: daemon.FinishedChildrenCPUMillis}
	if running := s.Processes.Helpers; running != nil {
		helpers.Count = running.Running
		helpers.MemoryKind = daemon.MemoryKind
		if running.Unread == 0 {
			helpers.MemoryBytes, helpers.OpenFiles = &running.MemoryBytes, &running.OpenFiles
		}
	} else {
		helpers.Note = "This platform does not report the commands that are running."
	}
	v.Processes = append(v.Processes, helpers)
}

func (v *View) addBudgets(s *status) {
	limits := s.Manager.Limits
	add := func(name, scope string, used, limit uint64, unit string) {
		v.Budgets = append(v.Budgets, Budget{Name: name, Scope: scope, Used: used, Limit: limit, Unit: unit})
	}
	count := func(n int) uint64 { return uint64(max(n, 0)) }
	add("Open checkouts", "service", count(len(s.Manager.Contexts)), count(limits.MaxContexts), "count")
	add("Editor sessions", "service", count(len(s.Editors)), count(limits.MaxContexts), "count")
	add("Requests running", "service", count(s.Manager.Active), count(limits.MaxConcurrent), "count")
	add("Requests admitted", "service", count(s.Manager.Pending), count(limits.MaxPending), "count")
	add("Queued request bytes", "service", uint64(max(s.Manager.QueuedBytes, 0)), uint64(max(limits.MaxQueuedBytes, 0)), "bytes")
	if daemon := s.Processes.Daemon; daemon.OpenFiles != nil && daemon.OpenFilesLimit != nil {
		add("Open files in the service", "process", *daemon.OpenFiles, *daemon.OpenFilesLimit, "count")
	}
	if s.System.OpenFiles != nil && s.System.MaxFiles != nil {
		add("Open files on this computer", "system", *s.System.OpenFiles, *s.System.MaxFiles, "count")
	}
	for _, c := range v.Contexts {
		if c.InventoryFiles == nil {
			continue
		}
		scope := c.place()
		v.Budgets = append(v.Budgets,
			Budget{Name: "Files scanned", Scope: scope, ContextID: c.ID, Used: count(*c.InventoryFiles), Limit: count(limits.MaxFiles), Unit: "count"},
			Budget{Name: "Bytes scanned", Scope: scope, ContextID: c.ID, Used: uint64(max(*c.InventoryBytes, 0)), Limit: uint64(max(limits.MaxInventoryBytes, 0)), Unit: "bytes"})
	}
}

func latency(name string, bounds []int64, histogram service.Histogram, failures uint64) Latency {
	result := Latency{Name: name, Count: histogram.Count, Failures: failures, TotalMillis: histogram.TotalMillis}
	var over int64
	for i, count := range histogram.Buckets {
		bucket := Bucket{Over: over, Count: count}
		if i < len(bounds) {
			bucket.UpTo = &bounds[i]
			over = bounds[i]
		}
		result.Buckets = append(result.Buckets, bucket)
	}
	return result
}
