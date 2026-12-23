package dashboard

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestViewSeparatesRegisteredFromAnalyzedProjects(t *testing.T) {
	c := qt.New(t)
	v := view(c, fixture(start.Add(time.Minute)))
	states := map[string]string{}
	for _, p := range v.Projects {
		states[p.Name] = p.State
	}
	c.Assert(states, qt.DeepEquals, map[string]string{"payments": stateAnalyzing, "website": stateWaiting, "legacy": stateFailed})
	c.Assert(v.Contexts, qt.HasLen, 3)
	c.Assert(v.Contexts[0].Phase, qt.Equals, stateFresh)
	c.Assert(v.Contexts[0].Branch, qt.Equals, "main")

	// Clients in two worktrees are one client with two edges, and an editor
	// has its own session.
	kinds := map[string][]string{}
	for _, client := range v.Clients {
		kinds[client.Name] = client.Contexts
	}
	c.Assert(kinds["Agent aaaa"], qt.DeepEquals, []string{"c-main-1"})
	c.Assert(kinds["Agent bbbb"], qt.DeepEquals, []string{"c-main-1", "c-feature-2"})
	c.Assert(kinds["VS Code"], qt.HasLen, 1)

	s := fixture(start.Add(time.Minute))
	s.Manager.Contexts = nil
	s.Editors = nil
	s.Projects[1].Available = false
	v = view(c, s)
	c.Assert(v.Projects[0].State, qt.Equals, stateFailed)
	c.Assert(v.Projects[1].State, qt.Equals, stateReleased)
	c.Assert(v.Projects[2].State, qt.Equals, stateUnavailable)
}

func TestViewHidesPathsAndEditorHandles(t *testing.T) {
	c := qt.New(t)
	raw := encode(c, fixture(start.Add(time.Minute)))
	v, err := buildView(raw, false)
	c.Assert(err, qt.IsNil)
	data, err := json.Marshal(v)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Not(qt.Contains), "/private/home")
	c.Assert(string(data), qt.Not(qt.Contains), "secret-handle")
	v, err = buildView(raw, true)
	c.Assert(err, qt.IsNil)
	data, err = json.Marshal(v)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Contains, "/private/home/payments-2")
	c.Assert(string(data), qt.Not(qt.Contains), "secret-handle")
}

func TestViewCountsSharedWorkOnce(t *testing.T) {
	c := qt.New(t)
	v := view(c, fixture(start.Add(time.Minute)))
	c.Assert(v.Embedded, qt.IsTrue)
	c.Assert(v.Shared.LoadedPackages, qt.Equals, int64(40))
	c.Assert(v.Shared.Checks, qt.Equals, int64(12))
	c.Assert(v.Shared.Reused, qt.Equals, int64(9))
	var daemons int
	for _, p := range v.Processes {
		if p.Role == roleDaemon {
			daemons++
		}
	}
	c.Assert(daemons, qt.Equals, 1)

	s := fixture(start.Add(time.Minute))
	s.BackendProcesses = []map[string]any{{"pid": 12}}
	v = view(c, s)
	c.Assert(v.Embedded, qt.IsFalse)
	c.Assert(v.Shared, qt.IsNil)
}

func TestViewKeepsUnknownValuesUnknown(t *testing.T) {
	c := qt.New(t)
	s := fixture(start.Add(time.Minute))
	s.Processes = service.ProcessStatus{}
	s.System.OpenFiles = nil
	v := view(c, s)
	for _, p := range v.Processes {
		c.Assert(p.MemoryBytes, qt.IsNil)
		c.Assert(p.OpenFiles, qt.IsNil)
	}
	c.Assert(v.Processes[1].Note, qt.Contains, "does not report")
	for _, b := range v.Budgets {
		c.Assert(b.Scope, qt.Not(qt.Equals), "system")
	}
}

func TestLatencyBucketsHaveExactRanges(t *testing.T) {
	c := qt.New(t)
	v := view(c, fixture(start.Add(time.Minute)))
	buckets := v.Latency[0].Buckets
	c.Assert(buckets, qt.HasLen, 9)
	c.Assert(buckets[0], qt.DeepEquals, Bucket{Over: 0, UpTo: new(int64(1)), Count: 3})
	c.Assert(buckets[1], qt.DeepEquals, Bucket{Over: 1, UpTo: new(int64(5)), Count: 1})
	c.Assert(buckets[8], qt.DeepEquals, Bucket{Over: 60000, Count: 1})
}

func TestViewRefusesAnOlderService(t *testing.T) {
	c := qt.New(t)
	s := fixture(time.Time{})
	_, err := buildView(encode(c, s), false)
	c.Assert(err, qt.ErrorIs, errOldService)
}

func TestInventoryWarningNamesTheCheckoutAndTheFilter(t *testing.T) {
	c := qt.New(t)
	s := fixture(start.Add(time.Minute))
	c.Assert(warning(view(c, s), "inventory---max-files-c-main-1"), qt.IsNil)
	s.Manager.Contexts[0].InventoryFiles = 960
	w := warning(view(c, s), "inventory---max-files-c-main-1")
	c.Assert(w, qt.IsNotNil)
	c.Assert(w.Severity, qt.Equals, severityCritical)
	c.Assert(w.Title, qt.Equals, "payments is close to its inventory limit")
	c.Assert(w.Detail, qt.Contains, "960 files")
	c.Assert(w.Detail, qt.Contains, "1,000")
	c.Assert(w.Action, qt.Contains, "directoryFilters")
	c.Assert(w.Action, qt.Contains, "--max-files")
	c.Assert(w.ContextID, qt.Equals, "c-main-1")
}

func TestSystemFileWarningSeparatesOwnFilesFromOtherPrograms(t *testing.T) {
	c := qt.New(t)
	s := fixture(start.Add(time.Minute))
	s.System.OpenFiles, s.System.MaxFiles = new(uint64(9000)), new(uint64(10000))
	w := warning(view(c, s), "system-files")
	c.Assert(w, qt.IsNotNil)
	c.Assert(w.Severity, qt.Equals, severityWarning)
	c.Assert(w.Detail, qt.Contains, "goplsd and its helpers hold 40 of them (less than 1%)")
	c.Assert(w.Action, qt.Contains, "other programs")

	s.Processes.Daemon.OpenFiles = new(uint64(8000))
	s.Processes.Daemon.OpenFilesLimit = new(uint64(8192))
	v := view(c, s)
	c.Assert(warning(v, "system-files").Action, qt.Contains, "Close clients")
	w = warning(v, "daemon-files")
	c.Assert(w.Severity, qt.Equals, severityCritical)
	c.Assert(w.Detail, qt.Contains, "8,000 files open and may open 8,192")
}

func TestOneWarningCoversAllCheckoutsWithoutWatches(t *testing.T) {
	c := qt.New(t)
	s := fixture(start.Add(time.Minute))
	c.Assert(warning(view(c, s), "watches"), qt.IsNil)
	s.Manager.Contexts[0].FullScans = watch.FullScansNoFileEvents
	c.Assert(warning(view(c, s), "watches"), qt.IsNil)
	s.Manager.Contexts[0].FullScans = watch.FullScansWatchLimit
	s.Manager.Contexts[1].FullScans = watch.FullScansWatchLimit
	v := view(c, s)
	c.Assert(warning(v, "watches").Detail, qt.Contains, "without watches: 2.")
	c.Assert(warning(v, "watches").Action, qt.Contains, "fs.inotify.max_user_watches")
}

func TestUnavailableFolderIsAProblem(t *testing.T) {
	c := qt.New(t)
	s := fixture(start.Add(time.Minute))
	s.Projects[1].Available = false
	v := view(c, s)
	c.Assert(v.Projects[2].State, qt.Equals, stateUnavailable)
	w := warning(v, "unavailable-"+v.Projects[2].ID)
	c.Assert(w, qt.IsNotNil)
	c.Assert(w.ProjectID, qt.Equals, v.Projects[2].ID)
	c.Assert(w.Action, qt.Contains, "goplsd project remove")
}

func TestWarningsDescribeStalledWork(t *testing.T) {
	c := qt.New(t)
	s := fixture(start.Add(45 * time.Second))
	s.Manager.Active, s.Manager.Queued = s.Manager.Limits.MaxConcurrent, 3
	for i := len(s.Manager.Contexts); i < s.Manager.Limits.MaxContexts; i++ {
		s.Manager.Contexts = append(s.Manager.Contexts, manager.ContextStatus{ContextID: fmt.Sprintf("c-%d", i), State: "ready", Fresh: true})
	}
	v := view(c, s)
	c.Assert(warning(v, "queue").Detail, qt.Contains, "3 more are queued")
	c.Assert(warning(v, "contexts"), qt.IsNotNil)
	c.Assert(warning(v, "slow-c-feature-2").Detail, qt.Contains, "45 seconds")
	c.Assert(warning(v, "slow-c-main-1"), qt.IsNil)
	c.Assert(warning(v, "failed-p-old").Action, qt.Equals, contract.Remediation(contract.CodeResourceExhausted))
}

func TestViewConnectsAgentsToEditorSessions(t *testing.T) {
	c := qt.New(t)
	s := fixture(start.Add(time.Minute))
	s.Editors[0].Clients, s.Editors[0].ClientIDs = 2, []string{"aaaa1111", "dddd4444"}
	v := view(c, s)
	editorID := editorContext(s.Editors[0]).ID
	contexts := map[string][]string{}
	for _, client := range v.Clients {
		contexts[client.Name] = client.Contexts
	}
	c.Assert(contexts["Agent aaaa"], qt.DeepEquals, []string{"c-main-1", editorID})
	c.Assert(contexts["Agent dddd"], qt.DeepEquals, []string{editorID})
	c.Assert(contexts["VS Code"], qt.DeepEquals, []string{editorID})
}

func TestWarningNamesABlockedCache(t *testing.T) {
	c := qt.New(t)
	s := fixture(start)
	s.Access = new(contract.NewAccessError(contract.AccessWaiting, "/Volumes/a. b", true).Data())
	w := warning(view(c, s), "access")
	c.Assert(w.Detail, qt.Equals, "goplsd cannot read a directory that it needs until the user allows it in macOS.")
	v, err := buildView(encode(c, s), true)
	c.Assert(err, qt.IsNil)
	w = warning(v, "access")
	c.Assert(w.Severity, qt.Equals, severityCritical)
	c.Assert(w.Detail, qt.Equals, "goplsd cannot read /Volumes/a. b until the user allows it in macOS.")
	c.Assert(w.Action, qt.Equals, "Answer the macOS dialog about goplsd, or allow the access in System Settings > Privacy & Security > Files and Folders.")
}

func TestOversizedProjectWarningNamesTheLargestDirectories(t *testing.T) {
	c := qt.New(t)
	for _, test := range []struct {
		largest []string
		want    string
	}{
		{nil, ".*packages it depends on\\."},
		{[]string{"web/assets (90000 entries, 12 MiB)", "docs (8000 entries, 1 MiB)"},
			".*packages it depends on\\. The largest directories are web/assets \\(90000 entries, 12 MiB\\), docs \\(8000 entries, 1 MiB\\)\\."},
	} {
		v := &View{Projects: []Project{{ID: "p-large", Name: "large", State: stateFailed,
			Failure: describeFailure(new(contract.NewInventoryBudgetError(contract.Identity{}, test.largest, nil).Data()))}}}
		v.warnProjects(&status{})
		large := warning(v, "failed-p-large")
		c.Check(large.Title, qt.Equals, "large has too many files to analyze")
		c.Check(large.Detail, qt.Matches, test.want)
		c.Check(large.Action, qt.Contains, "directoryFilters")
	}
}
