package service

import "runtime/metrics"

// RuntimeStatus reports the broker process's own Go runtime state. The
// memory classes partition what the runtime has mapped, so a reader can
// tell live objects from memory the runtime keeps for its own use. Values
// come from runtime/metrics, which does not stop the world.
type RuntimeStatus struct {
	Goroutines uint64 `json:"goroutines"`
	GCCycles   uint64 `json:"gcCycles"`
	// HeapLiveBytes is the heap the last completed collection marked live.
	HeapLiveBytes uint64 `json:"heapLiveBytes"`
	// The remaining fields are runtime/metrics memory classes.
	HeapObjectsBytes  uint64 `json:"heapObjectsBytes"`
	HeapUnusedBytes   uint64 `json:"heapUnusedBytes"`
	HeapFreeBytes     uint64 `json:"heapFreeBytes"`
	HeapReleasedBytes uint64 `json:"heapReleasedBytes"`
	HeapStacksBytes   uint64 `json:"heapStacksBytes"`
	OSStacksBytes     uint64 `json:"osStacksBytes"`
	MetadataBytes     uint64 `json:"metadataBytes"`
	ProfilingBytes    uint64 `json:"profilingBytes"`
	OtherBytes        uint64 `json:"otherBytes"`
	TotalBytes        uint64 `json:"totalBytes"`
}

var runtimeSamples = []struct {
	name  string
	field func(*RuntimeStatus) *uint64
}{
	{"/sched/goroutines:goroutines", func(s *RuntimeStatus) *uint64 { return &s.Goroutines }},
	{"/gc/cycles/total:gc-cycles", func(s *RuntimeStatus) *uint64 { return &s.GCCycles }},
	{"/gc/heap/live:bytes", func(s *RuntimeStatus) *uint64 { return &s.HeapLiveBytes }},
	{"/memory/classes/heap/objects:bytes", func(s *RuntimeStatus) *uint64 { return &s.HeapObjectsBytes }},
	{"/memory/classes/heap/unused:bytes", func(s *RuntimeStatus) *uint64 { return &s.HeapUnusedBytes }},
	{"/memory/classes/heap/free:bytes", func(s *RuntimeStatus) *uint64 { return &s.HeapFreeBytes }},
	{"/memory/classes/heap/released:bytes", func(s *RuntimeStatus) *uint64 { return &s.HeapReleasedBytes }},
	{"/memory/classes/heap/stacks:bytes", func(s *RuntimeStatus) *uint64 { return &s.HeapStacksBytes }},
	{"/memory/classes/os-stacks:bytes", func(s *RuntimeStatus) *uint64 { return &s.OSStacksBytes }},
	{"/memory/classes/metadata/mcache/free:bytes", func(s *RuntimeStatus) *uint64 { return &s.MetadataBytes }},
	{"/memory/classes/metadata/mcache/inuse:bytes", func(s *RuntimeStatus) *uint64 { return &s.MetadataBytes }},
	{"/memory/classes/metadata/mspan/free:bytes", func(s *RuntimeStatus) *uint64 { return &s.MetadataBytes }},
	{"/memory/classes/metadata/mspan/inuse:bytes", func(s *RuntimeStatus) *uint64 { return &s.MetadataBytes }},
	{"/memory/classes/metadata/other:bytes", func(s *RuntimeStatus) *uint64 { return &s.MetadataBytes }},
	{"/memory/classes/profiling/buckets:bytes", func(s *RuntimeStatus) *uint64 { return &s.ProfilingBytes }},
	{"/memory/classes/other:bytes", func(s *RuntimeStatus) *uint64 { return &s.OtherBytes }},
	{"/memory/classes/total:bytes", func(s *RuntimeStatus) *uint64 { return &s.TotalBytes }},
}

func readRuntimeStatus() RuntimeStatus {
	samples := make([]metrics.Sample, len(runtimeSamples))
	for i, sample := range runtimeSamples {
		samples[i].Name = sample.name
	}
	metrics.Read(samples)
	var status RuntimeStatus
	for i, sample := range samples {
		// A metric this toolchain does not define reads as KindBad and adds nothing.
		if sample.Value.Kind() == metrics.KindUint64 {
			*runtimeSamples[i].field(&status) += sample.Value.Uint64()
		}
	}
	return status
}
