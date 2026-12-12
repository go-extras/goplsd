package engine

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

// TestSharingLiveHeapReport measures the live heap of the process after each
// of several sessions on identical copies of a corpus. It is a measurement,
// not a gate, and runs only when GOPLSD_ENGINE_HEAP_WORKTREES names the
// copies, separated by the path list separator. GOPLSD_ENGINE_HEAP_SHARING
// selects the mode (1 or 0); run each mode in its own process. Optional
// GOPLSD_ENGINE_HEAP_OPEN lists files to open in each session, relative to
// the copy, separated by commas. See docs/shared-engine-architecture.md.
func TestSharingLiveHeapReport(t *testing.T) {
	list := os.Getenv("GOPLSD_ENGINE_HEAP_WORKTREES")
	if list == "" {
		t.Skip("set GOPLSD_ENGINE_HEAP_WORKTREES to identical copies of a corpus")
	}
	c := qt.New(t)
	sharing, err := strconv.ParseBool(os.Getenv("GOPLSD_ENGINE_HEAP_SHARING"))
	c.Assert(err, qt.IsNil, qt.Commentf("GOPLSD_ENGINE_HEAP_SHARING must be 1 or 0"))
	var open []string
	if names := os.Getenv("GOPLSD_ENGINE_HEAP_OPEN"); names != "" {
		open = strings.Split(names, ",")
	}
	var retention int64
	if value := os.Getenv("GOPLSD_ENGINE_HEAP_RETENTION_BYTES"); value != "" {
		retention, err = strconv.ParseInt(value, 10, 64)
		c.Assert(err, qt.IsNil, qt.Commentf("GOPLSD_ENGINE_HEAP_RETENTION_BYTES must be a byte count"))
	}
	e := prototypeEngineWith(t, Options{Sharing: sharing, RetentionBytes: retention})
	t.Logf("mode sharing=%t, baseline live heap %d MiB", sharing, liveHeapMiB())
	for i, root := range filepath.SplitList(list) {
		s := openSession(t, t.Context(), e, root)
		for _, name := range open {
			text, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))) // #nosec G304 G703 -- the measurement opens files of the corpus it was given.
			c.Assert(err, qt.IsNil)
			s.open(name, string(text))
			s.pullDiagnostics(name)
		}
		stats := settle(t)
		t.Logf("sessions=%d liveHeapMiB=%d loads=%d parses=%d syntaxChecks=%d sharedBinds=%d importChecks=%d exportHits=%d analysisRuns=%d analysisHits=%d retained=%d retainedBytes=%d",
			i+1, liveHeapMiB(), stats.Loads, stats.Parses, stats.SyntaxChecks, stats.SharedBinds, stats.ImportChecks, stats.ExportHits,
			stats.AnalysisRuns, stats.AnalysisHits, stats.Retained, stats.RetainedBytes)
	}
}

func liveHeapMiB() uint64 {
	var stats runtime.MemStats
	for range 3 {
		runtime.GC()
	}
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc >> 20
}
