package dashboard

import (
	"fmt"
	"slices"
	"time"
)

const (
	maxSamples = 3600
	maxEvents  = 500
)

// Sample is one point on the time axis. Rates cover the time since the
// previous sample. A nil value was not available.
type Sample struct {
	Seq uint64    `json:"seq"`
	At  time.Time `json:"at"`
	// Gap means that nothing is known between the previous sample and this
	// one, and Reset that the service started again in between.
	Gap   bool `json:"gap,omitempty"`
	Reset bool `json:"reset,omitempty"`

	DaemonCPU  *float64 `json:"daemonCpu"`
	HelperCPU  *float64 `json:"helperCpu"`
	BackendCPU *float64 `json:"backendCpu,omitempty"`

	DaemonMemory  *uint64 `json:"daemonMemory"`
	HelperMemory  *uint64 `json:"helperMemory"`
	BackendMemory *uint64 `json:"backendMemory,omitempty"`

	DaemonFiles  *uint64 `json:"daemonFiles"`
	HelperFiles  *uint64 `json:"helperFiles"`
	BackendFiles *uint64 `json:"backendFiles,omitempty"`
	SystemFiles  *uint64 `json:"systemFiles"`

	Active   int     `json:"active"`
	Queued   int     `json:"queued"`
	Requests float64 `json:"requests"`
	Failures uint64  `json:"failures,omitempty"`
	Loads    int64   `json:"loads,omitempty"`
	Busy     []Busy  `json:"busy,omitempty"`
}

// Busy is a context that answered or was running requests in a sample. It
// shows overlap in time and does not say what the context cost.
type Busy struct {
	ContextID string `json:"contextId"`
	ProjectID string `json:"projectId"`
	Requests  uint64 `json:"requests"`
	Active    int    `json:"active"`
}

// Event is a change seen between two samples.
type Event struct {
	Seq       uint64    `json:"seq"`
	After     time.Time `json:"after,omitzero"`
	At        time.Time `json:"at"`
	Kind      string    `json:"kind"`
	Text      string    `json:"text"`
	ProjectID string    `json:"projectId,omitempty"`
	ContextID string    `json:"contextId,omitempty"`
}

// Event kinds.
const (
	eventAttach     = "attach"
	eventDetach     = "detach"
	eventOpen       = "open"
	eventLoad       = "load"
	eventRefresh    = "refresh"
	eventEviction   = "eviction"
	eventError      = "error"
	eventRestart    = "restart"
	eventDisconnect = "disconnect"
)

type history struct {
	seq     uint64
	samples []Sample
	events  []Event
	last    *View
	// broken means that the service could not be read since the last sample.
	broken bool
}

func (h *history) add(view *View, gapAfter time.Duration) {
	sample := Sample{At: view.SampledAt, Active: view.Counters.Active, Queued: view.Counters.Queued}
	if system := view.System.OpenFiles; system != nil {
		sample.SystemFiles = system
	}
	for _, p := range view.Processes {
		switch p.Role {
		case roleDaemon:
			sample.DaemonMemory, sample.DaemonFiles = p.MemoryBytes, p.OpenFiles
		case roleHelpers:
			sample.HelperMemory, sample.HelperFiles = p.MemoryBytes, p.OpenFiles
		case roleBackend:
			sample.BackendMemory = sum(sample.BackendMemory, p.MemoryBytes)
			sample.BackendFiles = sum(sample.BackendFiles, p.OpenFiles)
		}
	}
	before := h.last
	switch {
	case before == nil:
		sample.Gap = len(h.samples) > 0
	case !before.StartedAt.Equal(view.StartedAt):
		sample.Gap, sample.Reset = true, true
		h.event(Event{After: before.SampledAt, At: view.SampledAt, Kind: eventRestart, Text: "The service started again. Counters begin at zero."})
	default:
		sample.Gap = h.broken || view.SampledAt.Sub(before.SampledAt) > gapAfter
		h.compare(before, view, &sample)
	}
	h.broken = false
	h.last = view
	h.seq++
	sample.Seq = h.seq
	h.samples = append(h.samples, sample)
	if extra := len(h.samples) - maxSamples; extra > 0 {
		h.samples = slices.Delete(h.samples, 0, extra)
	}
}

func (h *history) disconnect(at time.Time, text string) {
	if h.broken || h.last == nil {
		return
	}
	h.broken = true
	h.event(Event{After: h.last.SampledAt, At: at, Kind: eventDisconnect, Text: text})
}

func (h *history) event(e Event) {
	h.seq++
	e.Seq = h.seq
	h.events = append(h.events, e)
	if extra := len(h.events) - maxEvents; extra > 0 {
		h.events = slices.Delete(h.events, 0, extra)
	}
}

// compare turns two views of the same service into rates and events.
func (h *history) compare(before, view *View, sample *Sample) {
	elapsed := view.SampledAt.Sub(before.SampledAt)
	if elapsed <= 0 {
		return
	}
	sample.DaemonCPU = cpuRate(before, view, roleDaemon, elapsed)
	sample.HelperCPU = cpuRate(before, view, roleHelpers, elapsed)
	sample.BackendCPU = backendRate(before, view, elapsed)
	sample.Requests = float64(increase(before.Counters.Requests, view.Counters.Requests)) / elapsed.Seconds()
	sample.Failures = increase(before.Counters.Failures, view.Counters.Failures)
	note := func(kind, projectID, contextID, text string) {
		h.event(Event{After: before.SampledAt, At: view.SampledAt, Kind: kind, ProjectID: projectID, ContextID: contextID, Text: text})
	}
	if before.Shared != nil && view.Shared != nil {
		if sample.Loads = view.Shared.Loads - before.Shared.Loads; sample.Loads > 0 {
			note(eventLoad, "", "", fmt.Sprintf("%s returned %s.", plural(sample.Loads, "package load"), plural(view.Shared.LoadedPackages-before.Shared.LoadedPackages, "package")))
		}
	}
	if view.Counters.Restarts > before.Counters.Restarts {
		note(eventRestart, "", "", "An analysis backend started again.")
	}
	earlier := make(map[string]Context, len(before.Contexts))
	for _, c := range before.Contexts {
		earlier[c.ID] = c
	}
	for _, c := range view.Contexts {
		old, existed := earlier[c.ID]
		delete(earlier, c.ID)
		place := c.place()
		var requests uint64
		if c.Requests != nil {
			requests = *c.Requests
			if existed && old.Requests != nil && old.CreatedAt.Equal(c.CreatedAt) {
				requests = increase(*old.Requests, *c.Requests)
			}
		}
		if requests > 0 || c.Active > 0 {
			sample.Busy = append(sample.Busy, Busy{ContextID: c.ID, ProjectID: c.ProjectID, Requests: requests, Active: c.Active})
		}
		if !existed {
			note(eventOpen, c.ProjectID, c.ID, place+" was opened.")
		}
		switch added := c.Clients - old.Clients; {
		case added > 0:
			note(eventAttach, c.ProjectID, c.ID, fmt.Sprintf("%s connected to %s.", plural(int64(added), "client"), place))
		case added < 0:
			note(eventDetach, c.ProjectID, c.ID, fmt.Sprintf("%s left %s.", plural(int64(-added), "client"), place))
		}
		switch {
		case old.AnalyzedAt.IsZero() && !c.AnalyzedAt.IsZero():
			note(eventRefresh, c.ProjectID, c.ID, place+" was analyzed.")
		case existed && c.Generation > old.Generation && !old.AnalyzedAt.IsZero():
			note(eventRefresh, c.ProjectID, c.ID, place+" was analyzed again after a change.")
		}
		if c.FailedAt.After(old.FailedAt) && c.Failure != nil {
			note(eventError, c.ProjectID, c.ID, place+": "+sentence(c.Failure.Message))
		}
	}
	for _, c := range before.Contexts {
		if _, gone := earlier[c.ID]; gone {
			note(eventEviction, c.ProjectID, c.ID, c.place()+" was released"+releaseReason(view.Counters.lastEviction, c.Mode)+".")
		}
	}
	h.compareProjects(before, view, note)
}

// compareProjects reports failures that no listed context accounts for, such
// as a worktree that could not be opened while another one is in use.
func (h *history) compareProjects(before, view *View, note func(kind, projectID, contextID, text string)) {
	earlier := make(map[string]Project, len(before.Projects))
	for _, p := range before.Projects {
		earlier[p.ID] = p
	}
	for _, p := range view.Projects {
		old, existed := earlier[p.ID]
		reported := slices.ContainsFunc(view.Contexts, func(c Context) bool { return c.ProjectID == p.ID && c.FailedAt.Equal(p.FailedAt) })
		if existed && !reported && p.Failure != nil && p.FailedAt.After(old.FailedAt) {
			note(eventError, p.ID, "", p.Name+": "+sentence(p.Failure.Message))
		}
	}
}

// releaseReason explains the most recent release. The service keeps only one
// reason, so several contexts released between two samples share it.
func releaseReason(reason, mode string) string {
	if mode == modeEditor {
		return " when its editor closed"
	}
	switch reason {
	case "idle_ttl":
		return " after it stayed idle"
	case "root_removed":
		return " because its directory is gone"
	case "capacity":
		return " to make room for another worktree"
	case "removed":
		return " because it was closed or replaced"
	case "drain", "drain_deadline":
		return " for a restart of the backend"
	case "startup_retry", "disk_repaired":
		return " to load it again"
	default:
		return ""
	}
}

func cpuRate(before, view *View, role string, elapsed time.Duration) *float64 {
	total := func(v *View) *uint64 {
		for _, p := range v.Processes {
			if p.Role == role {
				return p.CPUMillis
			}
		}
		return nil
	}
	old, now := total(before), total(view)
	if old == nil || now == nil {
		return nil
	}
	return new(busyCores(increase(*old, *now), elapsed))
}

// backendRate adds up the backends that ran for the whole time or started in
// it. What a backend used before it ended is not known, so the sum is not
// known either.
func backendRate(before, view *View, elapsed time.Duration) *float64 {
	earlier := make(map[uint64]*uint64)
	for _, p := range before.Processes {
		if p.Role == roleBackend {
			earlier[p.epoch] = p.CPUMillis
		}
	}
	var spent uint64
	found := false
	for _, p := range view.Processes {
		if p.Role != roleBackend {
			continue
		}
		old, existed := earlier[p.epoch]
		delete(earlier, p.epoch)
		if p.CPUMillis == nil || existed && old == nil {
			return nil
		}
		if existed {
			spent += increase(*old, *p.CPUMillis)
		} else {
			spent += *p.CPUMillis
		}
		found = true
	}
	if !found || len(earlier) > 0 {
		return nil
	}
	return new(busyCores(spent, elapsed))
}

// busyCores is the number of processor cores kept busy.
func busyCores(millis uint64, elapsed time.Duration) float64 {
	return float64(millis) / (elapsed.Seconds() * 1000)
}

func increase(before, now uint64) uint64 {
	if now < before {
		return 0
	}
	return now - before
}

func sum(a, b *uint64) *uint64 {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	total := *a + *b
	return &total
}

func plural(count int64, noun string) string {
	if count == 1 {
		return "1 " + noun
	}
	// #nosec G115 -- callers pass increases, which are not negative.
	return number(uint64(max(count, 0))) + " " + noun + "s"
}
