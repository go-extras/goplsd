package dashboard

import (
	"slices"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/supervisor"
)

const gapAfter = 15 * time.Second

func TestHistoryTurnsCountersIntoRates(t *testing.T) {
	c := qt.New(t)
	var h history
	h.add(view(c, fixture(start.Add(10*time.Second))), gapAfter)
	c.Assert(h.samples[0].Gap, qt.IsFalse)
	c.Assert(h.samples[0].DaemonCPU, qt.IsNil)
	s := fixture(start.Add(12 * time.Second))
	s.Processes.Daemon.CPUMillis = new(uint64(4000))
	s.Metrics.Requests.Count += 10
	s.Manager.Contexts[0].Requests += 10
	s.BackendProcesses = map[string]any{"engine": "embedded", "work": map[string]int64{"Loads": 3, "LoadedPackages": 70}}
	h.add(view(c, s), gapAfter)
	sample := h.samples[1]
	c.Assert(*sample.DaemonCPU, qt.Equals, 1.5)
	c.Assert(*sample.HelperCPU, qt.Equals, 0.0)
	c.Assert(sample.BackendCPU, qt.IsNil)
	c.Assert(sample.Requests, qt.Equals, 5.0)
	c.Assert(sample.Busy, qt.DeepEquals, []Busy{{ContextID: "c-main-1", ProjectID: "p-pay", Requests: 10}})
	c.Assert(eventKinds(&h), qt.DeepEquals, []string{eventLoad})
	c.Assert(h.events[0].Text, qt.Equals, "1 package load returned 30 packages.")
	c.Assert(h.events[0].After, qt.Equals, start.Add(10*time.Second))
	c.Assert(h.events[0].At, qt.Equals, start.Add(12*time.Second))
}

func TestHistoryReportsWhatChanged(t *testing.T) {
	c := qt.New(t)
	var h history
	at := start.Add(10 * time.Second)
	step := func(change func(*service.Status)) []string {
		at = at.Add(time.Second)
		s := fixture(at)
		change(&s)
		h.events = nil
		h.add(view(c, s), gapAfter)
		return eventKinds(&h)
	}
	c.Assert(step(func(*service.Status) {}), qt.DeepEquals, []string{})
	c.Assert(step(func(*service.Status) {}), qt.DeepEquals, []string{})
	c.Assert(step(func(s *service.Status) {
		s.Manager.Contexts[1].Clients, s.Manager.Contexts[1].ClientIDs = 2, []string{"bbbb2222", "cccc3333"}
	}), qt.DeepEquals, []string{eventAttach})
	c.Assert(step(func(*service.Status) {}), qt.DeepEquals, []string{eventDetach})
	c.Assert(step(func(s *service.Status) {
		s.Manager.Contexts[0].Identity.Generation = 2
	}), qt.DeepEquals, []string{eventRefresh})
	c.Assert(step(func(s *service.Status) {
		s.Manager.Contexts[0].Identity.Generation = 2
		s.Manager.Contexts[0].FailedAt = at
		s.Manager.Contexts[0].LastFailure = new(contract.NewError(contract.CodeWorkspaceLoadFailed, contract.Identity{}, nil).Data())
		s.Manager.Projects[0].FailedAt, s.Manager.Projects[0].LastFailure = at, s.Manager.Contexts[0].LastFailure
	}), qt.DeepEquals, []string{eventError})
	// Another worktree of the same project fails to open and gets no context.
	c.Assert(step(func(s *service.Status) {
		s.Manager.Projects[0].FailedAt = at
		s.Manager.Projects[0].LastFailure = new(contract.NewError(contract.CodeWorkspaceLoadFailed, contract.Identity{}, nil).Data())
	}), qt.DeepEquals, []string{eventError})
	c.Assert(h.events[0].Text, qt.Equals, "payments: Workspace loading failed.")
	c.Assert(step(func(s *service.Status) {
		s.Manager.Contexts = s.Manager.Contexts[1:]
		s.Manager.LastEviction = "idle_ttl"
	}), qt.DeepEquals, []string{eventEviction})
	c.Assert(h.events[0].Text, qt.Equals, "payments was released after it stayed idle.")
	c.Assert(h.events[0].ProjectID, qt.Equals, "p-pay")
	// A project without a context can still fail to open.
	c.Assert(step(func(s *service.Status) {
		s.Manager.Contexts = s.Manager.Contexts[1:]
		s.Manager.Projects[1].FailedAt = at
	}), qt.DeepEquals, []string{eventError})
	c.Assert(h.events[0].ProjectID, qt.Equals, "p-old")
}

func TestHistoryMarksGapsAndRestarts(t *testing.T) {
	c := qt.New(t)
	var h history
	h.add(view(c, fixture(start.Add(10*time.Second))), gapAfter)
	h.add(view(c, fixture(start.Add(40*time.Second))), gapAfter)
	c.Assert(h.samples[1].Gap, qt.IsTrue)
	c.Assert(h.samples[1].Reset, qt.IsFalse)

	h.disconnect(start.Add(41*time.Second), "The service stopped answering.")
	h.disconnect(start.Add(42*time.Second), "The service stopped answering.")
	c.Assert(eventKinds(&h), qt.DeepEquals, []string{eventDisconnect})
	h.add(view(c, fixture(start.Add(43*time.Second))), gapAfter)
	c.Assert(h.samples[2].Gap, qt.IsTrue)

	s := fixture(start.Add(44 * time.Second))
	s.StartedAt = start.Add(43 * time.Second)
	s.Metrics.Requests.Count = 1
	s.Manager.Contexts = nil
	h.add(view(c, s), gapAfter)
	c.Assert(h.samples[3].Reset, qt.IsTrue)
	c.Assert(h.samples[3].DaemonCPU, qt.IsNil)
	c.Assert(h.samples[3].Requests, qt.Equals, 0.0)
	// The old process took its contexts with it. They were not evicted.
	c.Assert(eventKinds(&h), qt.DeepEquals, []string{eventDisconnect, eventRestart})
}

func TestHistoryIsBounded(t *testing.T) {
	c := qt.New(t)
	var h history
	base := view(c, fixture(start))
	for i := range maxSamples + 50 {
		next := *base
		next.SampledAt = start.Add(time.Duration(i+1) * time.Second)
		next.Contexts = slices.Clone(base.Contexts)
		next.Contexts[0].Generation = uint64(i + 1)
		h.add(&next, gapAfter)
	}
	c.Assert(h.samples, qt.HasLen, maxSamples)
	c.Assert(h.events, qt.HasLen, maxEvents)
	c.Assert(h.samples[len(h.samples)-1].Seq, qt.Equals, h.seq)
}

// A checkout can be opened again while its earlier instance still closes.
func TestHistorySeparatesAClosingContextFromItsReplacement(t *testing.T) {
	c := qt.New(t)
	var h history
	first := fixture(start.Add(10 * time.Second))
	h.add(view(c, first), gapAfter)
	for i := range 2 {
		s := fixture(start.Add(time.Duration(11+i) * time.Second))
		closing, replacement := s.Manager.Contexts[0], s.Manager.Contexts[0]
		closing.State, closing.Clients, closing.ClientIDs = "closing", 0, nil
		replacement.Instance, replacement.CreatedAt = 3, start.Add(11*time.Second)
		s.Manager.Contexts = []manager.ContextStatus{closing, replacement, s.Manager.Contexts[1]}
		h.events = nil
		v := view(c, s)
		h.add(v, gapAfter)
		ids := map[string]string{}
		for _, entry := range v.Contexts {
			ids[entry.ID] = entry.CheckoutID
		}
		c.Assert(ids["c-main-1"], qt.Equals, "c-main")
		c.Assert(ids["c-main-3"], qt.Equals, "c-main")
		if i == 0 {
			c.Assert(eventKinds(&h), qt.Contains, eventOpen)
		} else {
			c.Assert(eventKinds(&h), qt.HasLen, 0)
		}
	}
}

func TestHistoryMeasuresEachBackendProcess(t *testing.T) {
	c := qt.New(t)
	var h history
	at := start.Add(10 * time.Second)
	step := func(cpu map[uint64]uint64) *float64 {
		at = at.Add(time.Second)
		s := fixture(at)
		for epoch, millis := range cpu {
			s.Processes.Backends = append(s.Processes.Backends, supervisor.BackendUsage{Epoch: epoch, CPUMillis: new(millis)})
		}
		h.add(view(c, s), gapAfter)
		return h.samples[len(h.samples)-1].BackendCPU
	}
	c.Assert(step(map[uint64]uint64{1: 1000, 2: 9000}), qt.IsNil)
	c.Assert(*step(map[uint64]uint64{1: 1500, 2: 9500}), qt.Equals, 1.0)
	// The time that the second one used before it ended is not known.
	c.Assert(step(map[uint64]uint64{1: 2500}), qt.IsNil)
	// A new one used all of its time since the previous sample.
	c.Assert(*step(map[uint64]uint64{1: 3500, 3: 500}), qt.Equals, 1.5)
	c.Assert(step(nil), qt.IsNil)
	c.Assert(step(nil), qt.IsNil)
}
