package service

import (
	"encoding/json"
	"runtime"
	"runtime/metrics"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestRuntimeStatusReadsEveryMetric(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	kinds := map[string]metrics.ValueKind{}
	for _, description := range metrics.All() {
		kinds[description.Name] = description.Kind
	}
	// A renamed metric would otherwise read as zero without notice.
	for _, sample := range runtimeSamples {
		c.Assert(kinds[sample.name], qt.Equals, metrics.KindUint64, qt.Commentf("%s", sample.name))
	}

	runtime.GC()
	status := readRuntimeStatus()
	c.Assert(status.Goroutines > 0, qt.IsTrue)
	c.Assert(status.GCCycles > 0, qt.IsTrue)
	c.Assert(status.HeapLiveBytes > 0, qt.IsTrue)
	c.Assert(status.MetadataBytes > 0, qt.IsTrue)
	classes := status.HeapObjectsBytes + status.HeapUnusedBytes + status.HeapFreeBytes + status.HeapReleasedBytes +
		status.HeapStacksBytes + status.OSStacksBytes + status.MetadataBytes + status.ProfilingBytes + status.OtherBytes
	// The reported classes partition the runtime's total.
	c.Assert(classes, qt.Equals, status.TotalBytes)

	data, err := json.Marshal(Status{Runtime: status})
	c.Assert(err, qt.IsNil)
	var decoded struct {
		Runtime map[string]uint64 `json:"runtime"`
	}
	c.Assert(json.Unmarshal(data, &decoded), qt.IsNil)
	c.Assert(decoded.Runtime["heapLiveBytes"], qt.Equals, status.HeapLiveBytes)
	c.Assert(decoded.Runtime["metadataBytes"], qt.Equals, status.MetadataBytes)
}
