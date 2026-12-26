package hostusage_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/hostusage"
)

// TestMain doubles as the child process that the tests observe.
func TestMain(m *testing.M) {
	if os.Getenv("GOPLSD_HOSTUSAGE_CHILD") != "" {
		if _, err := os.Stdin.Read(make([]byte, 1)); err != nil {
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func requireCounters(c *qt.C) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		c.Skip("this platform reports no counters")
	}
}

func TestSelfCountsOpenFiles(t *testing.T) {
	c := qt.New(t)
	requireCounters(c)
	before := hostusage.Self()
	c.Assert(before.OpenFiles, qt.IsNotNil)
	const added = 40
	path := filepath.Join(c.TempDir(), "file")
	c.Assert(os.WriteFile(path, nil, 0o600), qt.IsNil)
	for range added {
		// #nosec G304 -- the test created this file.
		file, err := os.Open(path)
		c.Assert(err, qt.IsNil)
		t.Cleanup(func() { c.Check(file.Close(), qt.IsNil) })
	}
	after := hostusage.Self()
	c.Assert(after.OpenFiles, qt.IsNotNil)
	// The runtime can open a few descriptors or handles of its own.
	first, last := *before.OpenFiles, *after.OpenFiles
	c.Assert(last+2 >= first+added && last < first+added+30, qt.IsTrue, qt.Commentf("%d descriptors before opening %d files and %d after", first, added, last))
	if runtime.GOOS == "windows" {
		c.Assert(after.OpenFilesLimit, qt.IsNil)
		return
	}
	c.Assert(*after.OpenFilesLimit >= *after.OpenFiles, qt.IsTrue)
}

func TestSelfMeasuresMemoryAndCPU(t *testing.T) {
	c := qt.New(t)
	requireCounters(c)
	before := hostusage.Self()
	c.Assert(before.MemoryBytes, qt.IsNotNil)
	c.Assert(before.CPUMillis, qt.IsNotNil)
	const size = 64 << 20
	block := make([]byte, size)
	started := time.Now()
	for time.Since(started) < 150*time.Millisecond {
		for i := 0; i < len(block); i += 1024 {
			block[i]++
		}
	}
	after := hostusage.Self()
	runtime.KeepAlive(block)
	c.Assert(*after.MemoryBytes >= *before.MemoryBytes+size*3/4, qt.IsTrue,
		qt.Commentf("%d bytes before, %d after touching %d", *before.MemoryBytes, *after.MemoryBytes, size))
	c.Assert(*after.PeakMemoryBytes >= *after.MemoryBytes-1<<20, qt.IsTrue)
	spent := *after.CPUMillis - *before.CPUMillis
	// A loaded host can leave this loop little CPU, but never more than
	// every core for the whole interval.
	limit := (time.Since(started).Seconds() + .1) * 1000 * float64(runtime.NumCPU())
	c.Assert(spent > 0 && float64(spent) <= limit, qt.IsTrue, qt.Commentf("%d ms of CPU time", spent))
}

func TestRunningChildren(t *testing.T) {
	c := qt.New(t)
	executable, err := os.Executable()
	c.Assert(err, qt.IsNil)
	// #nosec G204 -- the test starts its own binary again.
	child := exec.Command(executable)
	child.Env = append(os.Environ(), "GOPLSD_HOSTUSAGE_CHILD=1")
	stdin, err := child.StdinPipe()
	c.Assert(err, qt.IsNil)
	c.Assert(child.Start(), qt.IsNil)
	defer func() {
		c.Check(stdin.Close(), qt.IsNil)
		c.Check(child.Wait(), qt.IsNil)
		c.Check(hostusage.Of(child.Process.Pid).MemoryBytes, qt.IsNil)
	}()

	requireCounters(c)
	c.Assert(hostusage.Of(child.Process.Pid).MemoryBytes, qt.IsNotNil)
	total, ok := hostusage.RunningChildren(nil)
	if runtime.GOOS == "windows" {
		c.Assert(ok, qt.IsFalse)
		return
	}
	c.Assert(ok, qt.IsTrue)
	c.Assert(total.Running, qt.Equals, 1)
	c.Assert(total.MemoryBytes > 0 && total.OpenFiles > 0, qt.IsTrue)
	total, ok = hostusage.RunningChildren(map[int]bool{child.Process.Pid: true})
	c.Assert(ok, qt.IsTrue)
	c.Assert(total, qt.Equals, hostusage.Children{})
}

func TestHost(t *testing.T) {
	c := qt.New(t)
	host := hostusage.Host()
	c.Assert(host.OS, qt.Equals, runtime.GOOS)
	c.Assert(host.CPUs, qt.Equals, runtime.NumCPU())
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		c.Assert(host.OpenFiles, qt.IsNil)
		return
	}
	c.Assert(host.OpenFiles, qt.IsNotNil)
	c.Assert(*host.OpenFiles > 0, qt.IsTrue)
	if host.MaxFiles != nil {
		c.Assert(*host.MaxFiles >= *host.OpenFiles, qt.IsTrue)
	}
}

func TestPhysicalMemory(t *testing.T) {
	c := qt.New(t)
	size := hostusage.PhysicalMemory()
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
		used := hostusage.Self().MemoryBytes
		c.Assert(used, qt.IsNotNil)
		c.Assert(size > *used, qt.IsTrue, qt.Commentf("%d bytes, this process has %d", size, *used))
	default:
		c.Assert(size, qt.Equals, uint64(0))
	}
}
