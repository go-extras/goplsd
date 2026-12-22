package dashboard

import (
	"encoding/json"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/hostusage"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/service"
)

var start = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

// fixture is a service with three projects: one analyzed in two worktrees,
// one that never was opened, and one that failed to open.
func fixture(at time.Time) service.Status {
	limits := manager.DefaultOptions()
	limits.MaxContexts, limits.MaxFiles, limits.MaxInventoryBytes = 24, 1000, 64<<20
	s := service.Status{SchemaVersion: service.ProtocolVersion, StartedAt: start, SampledAt: at,
		Projects: []service.ProjectStatus{
			{ID: "p-pay", Name: "payments", Root: "/private/home/payments", Available: true},
			{ID: "p-web", Name: "website", Root: "/private/home/website", Available: true},
			{ID: "p-old", Name: "legacy", Root: "/private/home/legacy", Available: true},
		},
		Manager: manager.Status{Limits: limits, Contexts: []manager.ContextStatus{
			{ContextID: "c-main", Instance: 1, ProjectID: "p-pay", State: "ready", Fresh: true, Identity: contract.Identity{ContextID: "c-main", BackendEpoch: 1, Generation: 1},
				Clients: 2, ClientIDs: []string{"aaaa1111", "bbbb2222"}, Requests: 4, CreatedAt: start, AnalyzedAt: start.Add(time.Second), InventoryFiles: 120, InventoryBytes: 4 << 20, Registrations: 6, PhysicalWatches: 2},
			{ContextID: "c-feature", Instance: 2, ProjectID: "p-pay", State: "initializing", Identity: contract.Identity{ContextID: "c-feature", BackendEpoch: 1, Generation: 2},
				Clients: 1, ClientIDs: []string{"bbbb2222"}, CreatedAt: start, InventoryFiles: 120, InventoryBytes: 4 << 20},
		}, Projects: []manager.ProjectActivity{
			{ProjectID: "p-pay", AnalyzedAt: start.Add(time.Second)},
			{ProjectID: "p-old", FailedAt: start.Add(2 * time.Second), LastFailure: new(contract.NewError(contract.CodeResourceExhausted, contract.Identity{}, nil).Data())},
		}},
		Worktrees: []service.WorktreeStatus{
			{ContextID: "c-main", ProjectID: "p-pay", Name: "payments", Root: "/private/home/payments", Branch: "refs/heads/main", Profile: "default"},
			{ContextID: "c-feature", ProjectID: "p-pay", Name: "payments-2", Root: "/private/home/payments-2", Branch: "feature", Profile: "default"},
		},
		Editors:          []editor.Info{{Handle: "editor-secret-handle", ContextID: "c-main", ProjectID: "p-pay", Root: "/private/home/payments", Client: "VS Code", State: "ready", Identity: contract.Identity{ContextID: "c-main", Generation: 1}}},
		BackendProcesses: map[string]any{"engine": "embedded", "epoch": 1, "work": map[string]int64{"Loads": 2, "LoadedPackages": 40, "SyntaxChecks": 12, "SharedBinds": 9}},
		Processes: service.ProcessStatus{
			Daemon:  hostusage.Current{Process: hostusage.Process{CPUMillis: new(uint64(1000)), MemoryKind: "footprint", MemoryBytes: new(uint64(90 << 20)), OpenFiles: new(uint64(40))}, OpenFilesLimit: new(uint64(4096)), FinishedChildrenCPUMillis: new(uint64(500))},
			Helpers: &hostusage.Children{},
		},
		System: hostusage.System{OS: "darwin", CPUs: 8, OpenFiles: new(uint64(9000)), MaxFiles: new(uint64(276480))},
	}
	s.Metrics.BucketUpperMillis = [8]int64{1, 5, 20, 100, 500, 2000, 10000, 60000}
	s.Metrics.Requests = service.Histogram{Count: 5, TotalMillis: 70, Buckets: [9]uint64{3, 1, 0, 0, 0, 0, 0, 0, 1}}
	return s
}

func encode(c *qt.C, s service.Status) json.RawMessage {
	c.Helper()
	data, err := json.Marshal(s)
	c.Assert(err, qt.IsNil)
	return data
}

func view(c *qt.C, s service.Status) *View {
	c.Helper()
	v, err := buildView(encode(c, s), false)
	c.Assert(err, qt.IsNil)
	return v
}

func warning(v *View, id string) *Warning {
	for i := range v.Warnings {
		if v.Warnings[i].ID == id {
			return &v.Warnings[i]
		}
	}
	return nil
}

func eventKinds(h *history) []string {
	kinds := []string{}
	for _, e := range h.events {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}
