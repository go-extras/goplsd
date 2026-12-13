package semanticindex

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"sync"
)

// The key of a package covers the API of its imports, so a build checks a
// package only after its imports. Packages that do not depend on each other
// are checked at the same time; see dispatcher. Two other parts of the work
// run beside the checks: reading and parsing the packages that follow, and
// indexing the facts of the packages already checked. All three share the
// CPU slots of the build.

const (
	// parseAheadAfter is the number of packages in a row that a build must
	// miss before it parses ahead. An edit misses a few packages among many
	// hits, and parsing their neighbors would be wasted.
	parseAheadAfter = 4
	// parseAheadBytes bounds the source bytes of packages that are parsed but
	// not yet checked. Their syntax trees take several times as much memory.
	parseAheadBytes = 2 << 20
)

// cpuSlots bounds the goroutines of a build that compute at once: checks,
// parses ahead, and fact jobs each hold a slot while they run, and give it
// back before they wait for anything. It is nil when the process has one CPU.
// A build then checks one package at a time, indexes its facts during the
// check, and parses nothing ahead.
type cpuSlots chan struct{}

func newCPUSlots() cpuSlots {
	cpus := runtime.GOMAXPROCS(0)
	if cpus < 2 {
		return nil
	}
	return make(cpuSlots, cpus)
}

func (c cpuSlots) acquire() {
	if c != nil {
		c <- struct{}{}
	}
}

func (c cpuSlots) release() {
	if c != nil {
		<-c
	}
}

// workers returns how many packages a build checks at once.
func (c cpuSlots) workers() int {
	return max(cap(c), 1)
}

// parseSource parses a file as every check of a package needs it.
func parseSource(fset *token.FileSet, src source) (*ast.File, error) {
	return parser.ParseFile(fset, src.name, src.data, parser.SkipObjectResolution|parser.ParseComments)
}

// parsedPackage holds the verified sources and syntax of a package. Its
// fields other than size are ready once done is closed.
type parsedPackage struct {
	done    chan struct{}
	size    int64
	sources []source
	files   []*ast.File
	err     error
	stats   Work
}

// parseAhead reads and parses the packages that a build is about to check.
// Only the dispatcher of the build calls its methods; a worker waits for a
// claimed package with parsedPackage.result.
type parseAhead struct {
	builder keyBuilder
	order   []packageInput
	fset    *token.FileSet
	cancel  context.CancelFunc
	jobs    sync.WaitGroup
	cpu     cpuSlots
	parsed  map[int]*parsedPackage
	next    int
	bytes   int64
	misses  int
}

// newParseAhead returns nil when nothing can run beside the checks, or when
// the build has no inventory that names and verifies the sources in advance.
func newParseAhead(builder *keyBuilder, order []packageInput, fset *token.FileSet, cpu cpuSlots) *parseAhead {
	if cpu == nil || builder.workspace == nil {
		return nil
	}
	a := &parseAhead{builder: *builder, order: order, fset: fset, cpu: cpu, parsed: make(map[int]*parsedPackage)}
	a.builder.ctx, a.cancel = context.WithCancel(builder.ctx)
	return a
}

// stop cancels the packages nobody took and waits for their jobs.
func (a *parseAhead) stop() {
	if a != nil {
		a.cancel()
		a.jobs.Wait()
	}
}

// hit records that the package at position i needs no check.
func (a *parseAhead) hit(i int) {
	if a == nil {
		return
	}
	a.misses = 0
	if pkg := a.parsed[i]; pkg != nil {
		delete(a.parsed, i)
		a.bytes -= pkg.size
	}
}

// miss records that the package at position i must be checked from source.
// Once enough packages in a row must, it starts parsing the ones after i that
// have no compiler export.
func (a *parseAhead) miss(i int) {
	if a == nil {
		return
	}
	a.misses++
	if a.misses < parseAheadAfter {
		return
	}
	for a.next = max(a.next, i+1); a.next < len(a.order) && a.bytes < parseAheadBytes; a.next++ {
		input := a.order[a.next]
		if input.Export != "" || input.ExportPending || len(input.GoFiles) == 0 {
			continue
		}
		pkg := &parsedPackage{done: make(chan struct{}), stats: Work{StageNanos: make(map[string]int64)}}
		for _, name := range input.GoFiles {
			path := filepath.Join(input.Dir, name)
			pkg.sources = append(pkg.sources, source{name: logical(a.builder.root, path), path: path})
			pkg.size += a.builder.inputScope(path)[path].Size
		}
		a.parsed[a.next] = pkg
		a.bytes += pkg.size
		a.jobs.Go(func() {
			defer close(pkg.done)
			a.cpu.acquire()
			defer a.cpu.release()
			builder := a.builder
			builder.stats = &pkg.stats
			if pkg.err = builder.readSources(pkg.sources); pkg.err != nil {
				return
			}
			pkg.files, pkg.err = parseSources(a.fset, pkg.sources, &pkg.stats)
		})
	}
}

// take returns the package at position i if it was parsed ahead. A failure is
// not reported: the caller then reads and parses the package itself and gets
// the same failure in the order of the build.
func (a *parseAhead) take(i int, stats *Work) *parsedPackage {
	return a.claim(i).result(stats)
}

// claim hands the package at position i, which may still be parsing, to the
// check that needs it, or returns nil if it was not parsed ahead.
func (a *parseAhead) claim(i int) *parsedPackage {
	if a == nil || a.parsed[i] == nil {
		return nil
	}
	pkg := a.parsed[i]
	delete(a.parsed, i)
	a.bytes -= pkg.size
	return pkg
}

// result waits for a claimed package and adds its counters to stats. It
// returns nil when the package was not parsed ahead or did not parse.
func (pkg *parsedPackage) result(stats *Work) *parsedPackage {
	if pkg == nil {
		return nil
	}
	<-pkg.done
	if pkg.err != nil {
		return nil
	}
	stats.addJob(pkg.stats)
	return pkg
}

// addJob adds the counters of work that ran beside a build. Stage times are
// sums over the jobs, so they can exceed the elapsed time.
func (m *Work) addJob(job Work) {
	m.LogicalBytesRead += job.LogicalBytesRead
	m.BytesHashed += job.BytesHashed
	m.Parses += job.Parses
	m.TypeChecks += job.TypeChecks
	m.SerialBytes += job.SerialBytes
	m.FactBytes += job.FactBytes
	for stage, elapsed := range job.StageNanos {
		m.StageNanos[stage] += elapsed
	}
}

// factJobs indexes the facts of checked packages beside the checks that
// follow. No later check reads them.
type factJobs struct {
	// slots bounds the jobs, and so the syntax and types they hold. A job
	// also needs a CPU slot to run.
	slots chan struct{}
	cpu   cpuSlots
	jobs  sync.WaitGroup
	mu    sync.Mutex
	stats Work
	err   error
	// loading excludes the jobs while the build decodes export data that can
	// add declarations to a package a job is reading; see packageBatch.load.
	loading sync.RWMutex
}

// newFactJobs returns nil when nothing can run beside the checks.
func newFactJobs(cpu cpuSlots) *factJobs {
	if cpu == nil {
		return nil
	}
	return &factJobs{slots: make(chan struct{}, cap(cpu)), cpu: cpu, stats: Work{StageNanos: make(map[string]int64)}}
}

// run calls index, at once when f is nil and otherwise in a job of its own.
// It waits for a free slot, so the syntax and types that jobs hold stay
// bounded.
func (f *factJobs) run(stats *Work, index func(*Work) error) error {
	if f == nil {
		return index(stats)
	}
	f.submit(index)
	return nil
}

// submit starts index as a job; wait reports its failure.
func (f *factJobs) submit(index func(*Work) error) {
	f.slots <- struct{}{}
	f.jobs.Go(func() {
		defer func() { <-f.slots }()
		f.cpu.acquire()
		defer f.cpu.release()
		job := Work{StageNanos: make(map[string]int64)}
		f.loading.RLock()
		err := index(&job)
		f.loading.RUnlock()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.stats.addJob(job)
		f.err = errors.Join(f.err, err)
	})
}

// decode calls load while no job reads a package.
func (f *factJobs) decode(load func()) {
	if f != nil {
		f.loading.Lock()
		defer f.loading.Unlock()
	}
	load()
}

// wait returns once every fact is indexed, and adds the work to stats.
func (f *factJobs) wait(stats *Work) error {
	if f == nil {
		return nil
	}
	f.jobs.Wait()
	stats.addJob(f.stats)
	f.stats = Work{StageNanos: make(map[string]int64)}
	return f.err
}
