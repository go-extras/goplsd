package semanticindex

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/types"
	"maps"
	"slices"
	"sync"
)

// A build keys the packages of its graph and checks the ones that miss. The
// key of a package covers the importer keys of its imports, so a package
// waits for its imports, but packages that do not depend on each other are
// checked at the same time.
//
// One goroutine, the dispatcher, owns all state of the build that is not safe
// for concurrent use: the key builder with its input budget, the keys and
// bindings of the packages done so far, the batch with its packages and
// artifacts, and the pending dependencies. It keys a package once its
// imports are done, and takes a hit from memory, a handoff or the store
// itself. A miss becomes a job for one of a bounded number of workers. A
// worker reads, parses and checks the package of its job, asks the dispatcher
// for each import, and hands the checked package back. So one package serves
// every import of a path, and a package that several checks import is decoded
// or checked from source once; see packageBatch.load. The pending
// dependencies without a compiler export are still checked on the dispatcher,
// one at a time, when a check first imports one of them.
//
// The dispatcher also decodes all export data, one package at a time. While
// other checks run, it decodes the dependency closure of a package before the
// package; see packageBatch.prepareDecode. That is a known cost: 8 packages
// importing different standard library packages loaded 221 compiler exports
// (6.2 MB) at GOMAXPROCS 8, against 8 (1.1 MB) at 1.
//
// The dispatcher keys the local inputs of packages in the order of the graph,
// so the input budget fails at the same package as in a build that checks one
// package at a time. When several packages fail, the build reports the
// failure of the earliest package in that order. A pending dependency without
// a compiler export fails at its own position when its check from source
// fails, and a failed build first completes the pending dependencies before
// the failure, so the reported failure does not depend on the schedule. A
// failed load keeps the source of the package, so the next import of the same
// path fails the same way, whether an import or the decode of an importer
// tried it first. A pending dependency is the exception: its failure is
// reported at its own position, which precedes every importer.
type dispatcher struct {
	engine *Engine
	// ctx is the context of the build call that owns the dispatcher.
	ctx      context.Context
	builder  *keyBuilder
	batch    *packageBatch
	order    []packageInput
	handoffs []*snapshot
	pending  *pendingDependencies
	keys     map[string]string
	set      packageSet
	persist  bool
	cpu      cpuSlots
	hooks    *checkHooks

	positions map[string]int
	// imports holds the positions of the imports of each package, which
	// precede it, and importers the reverse.
	imports   [][]int
	importers [][]int
	// waiting counts the imports of each package that are not done.
	waiting []int
	// locals holds the versions from localVersion of positions below
	// prepared that are not keyed yet.
	locals   []packageVersion
	prepared int
	finished int
	// ready holds the positions whose imports are done, and queue the misses
	// waiting for a worker, each lowest first.
	ready   positionHeap
	queue   positionHeap
	queued  map[int]*checkJob
	checked map[int]*artifact
	failure *buildFailure

	jobs    chan *checkJob
	events  chan checkEvent
	workers sync.WaitGroup
	// inflight counts the jobs handed to workers whose result the
	// dispatcher has not received, and blocked those of them that wait for
	// an import it received.
	inflight int
	blocked  int
	// received holds the events the dispatcher took but has not handled.
	received []checkEvent
	// serving is the job whose import the dispatcher is loading.
	serving *checkJob
}

// checkHooks lets a test observe the checks of a build.
type checkHooks struct {
	// started runs on a worker that holds a CPU slot, before it checks the
	// package at path.
	started func(path string)
	// checked runs on the dispatcher with the result of each check of a worker.
	checked func(path string, pkg *types.Package, err error)
	// quiescing runs on the dispatcher when a decode of the export data of
	// path starts to wait for a running check to pause in an import.
	quiescing func(path string)
}

// buildFailure is the failure of the package at a position of the order.
type buildFailure struct {
	position int
	err      error
}

type checkJob struct {
	position int
	version  packageVersion
	// exportErr is the first failure to find a compiler export or to complete
	// a pending dependency while the dispatcher loaded an import of the job.
	// The checker reports an import failure as text, so the build returns
	// this failure instead, which keeps ErrInputsChanged and cancellation.
	exportErr error
}

// checkEvent is an import request of a job, when reply is set, or its result.
type checkEvent struct {
	job   *checkJob
	path  string
	reply chan importReply

	checked checkedPackage
	stats   Work
	err     error
	// readErr marks a failure before the check, which the build reports as is.
	readErr bool
}

type importReply struct {
	pkg           *types.Package
	sourceExports bool
	err           error
}

// errCheckAbandoned refuses an import to a check whose result the build no
// longer needs.
var errCheckAbandoned = errors.New("check abandoned after an earlier failure")

func newDispatcher(ctx context.Context, e *Engine, order []packageInput, handoffs []*snapshot, builder *keyBuilder,
	batch *packageBatch, keys map[string]string, pending *pendingDependencies, cpu cpuSlots,
) *dispatcher {
	d := &dispatcher{engine: e, ctx: ctx, builder: builder, batch: batch, order: order, handoffs: handoffs,
		pending: pending, keys: keys, set: pending.set, persist: e.persister != nil && e.reuse,
		cpu: cpu, hooks: e.checkHooks, positions: make(map[string]int, len(order)),
		imports: make([][]int, len(order)), importers: make([][]int, len(order)), waiting: make([]int, len(order)),
		locals: make([]packageVersion, len(order)), queued: make(map[int]*checkJob), checked: make(map[int]*artifact),
		jobs: make(chan *checkJob), events: make(chan checkEvent)}
	for i, input := range order {
		d.positions[input.ImportPath] = i
	}
	for i, input := range order {
		seen := make(map[int]bool)
		add := func(path string) {
			// An import that is missing or does not precede the package
			// fails its key, as in the order of the graph.
			if j, ok := d.positions[path]; ok && j < i && !seen[j] {
				seen[j] = true
				d.imports[i] = append(d.imports[i], j)
				d.importers[j] = append(d.importers[j], i)
			}
		}
		for _, imported := range input.Imports {
			add(effectiveImport(input, imported))
		}
		for _, imported := range input.ImportMap {
			add(imported)
		}
		d.waiting[i] = len(d.imports[i])
	}
	return d
}

// run keys and checks every package of the order, and returns the artifacts
// it checked that a persister may save, in that order.
func (d *dispatcher) run() ([]*artifact, error) {
	for range d.cpu.workers() {
		// The copy shares its maps with the builder, as the copies of
		// parseAhead do: readSources reads only maps that the build no
		// longer changes.
		reader := *d.builder
		d.workers.Go(func() {
			for job := range d.jobs {
				d.check(job, reader)
			}
		})
	}
	err := d.loop()
	d.stop()
	if err != nil {
		return nil, err
	}
	if d.failure != nil {
		// A pending dependency before the failure may fail as well; see
		// dispatcher. A failed export list does not replace the failure: a
		// check that imported through the list already reported it.
		if err := d.pending.complete(d.ctx, d.failure.position); err != nil {
			d.notePending()
		}
		if err := d.ctx.Err(); err != nil {
			return nil, err
		}
		return nil, d.failure.err
	}
	if d.finished != len(d.order) {
		return nil, fmt.Errorf("checked %d of %d packages", d.finished, len(d.order))
	}
	var checked []*artifact
	for _, i := range slices.Sorted(maps.Keys(d.checked)) {
		checked = append(checked, d.checked[i])
	}
	return checked, nil
}

func (d *dispatcher) loop() error {
	for i, waiting := range d.waiting {
		if waiting == 0 {
			d.ready.push(i)
		}
	}
	for {
		if err := d.ctx.Err(); err != nil {
			return err
		}
		for len(d.received) > 0 {
			event := d.received[0]
			d.received = d.received[1:]
			if event.reply != nil {
				d.serve(event)
			} else {
				d.finishCheck(event)
			}
		}
		for len(d.ready) > 0 && d.ready[0] < d.limit() {
			d.key(d.ready.pop())
		}
		var jobs chan<- *checkJob
		var next *checkJob
		if len(d.queue) > 0 && d.queue[0] < d.limit() {
			jobs, next = d.jobs, d.queued[d.queue[0]]
		}
		if jobs == nil && d.inflight == 0 && len(d.received) == 0 {
			return nil
		}
		select {
		case jobs <- next:
			delete(d.queued, d.queue.pop())
			d.inflight++
		case event := <-d.events:
			d.receive(event)
		case <-d.ctx.Done():
		}
	}
}

// stop refuses the imports of the jobs still running, waits for them, and
// ends the workers.
func (d *dispatcher) stop() {
	for d.inflight > 0 || len(d.received) > 0 {
		if len(d.received) == 0 {
			d.receive(<-d.events)
			continue
		}
		event := d.received[0]
		d.received = d.received[1:]
		if event.reply != nil {
			d.blocked--
			event.reply <- importReply{err: cmp.Or(d.ctx.Err(), errCheckAbandoned)}
		}
	}
	close(d.jobs)
	d.workers.Wait()
}

func (d *dispatcher) receive(event checkEvent) {
	if event.reply != nil {
		d.blocked++
	} else {
		d.inflight--
	}
	d.received = append(d.received, event)
}

// limit is the position of the earliest failure, past which no package is
// keyed or checked.
func (d *dispatcher) limit() int {
	if d.failure != nil {
		return d.failure.position
	}
	return len(d.order)
}

func (d *dispatcher) fail(position int, err error) {
	if d.failure == nil || position < d.failure.position {
		d.failure = &buildFailure{position: position, err: err}
	}
}

// notePending records the failure of a pending dependency.
func (d *dispatcher) notePending() {
	if failure := d.pending.failure; failure != nil {
		d.fail(failure.position, failure.err)
	}
}

// noteExportErr records an export failure for the job being served.
func (d *dispatcher) noteExportErr(err error) {
	if d.serving != nil && d.serving.exportErr == nil {
		d.serving.exportErr = err
	}
}

// exportErr returns the export failure recorded for the job being served.
// An import that succeeds after such a failure resets it with
// resetExportErr, so the failure is not reported for the job.
func (d *dispatcher) exportErr() error {
	if d == nil || d.serving == nil {
		return nil
	}
	return d.serving.exportErr
}

func (d *dispatcher) resetExportErr(err error) {
	if d != nil && d.serving != nil {
		d.serving.exportErr = err
	}
}

// alone reports whether no check runs but the one being served, if any.
func (d *dispatcher) alone() bool {
	others := d.inflight
	if d.serving != nil {
		others--
	}
	return others == 0
}

// quiesceFor waits, before a decode of the export data of path, until every
// running check waits for an import, which the dispatcher holds until it is
// done with the import it is loading. A canceled build decodes nothing more,
// even when no check runs.
func (d *dispatcher) quiesceFor(path string) error {
	if err := d.ctx.Err(); err != nil {
		return err
	}
	waiting := false
	for d.inflight > d.blocked {
		if !waiting && d.hooks != nil && d.hooks.quiescing != nil {
			d.hooks.quiescing(path)
		}
		waiting = true
		select {
		case event := <-d.events:
			d.receive(event)
		case <-d.ctx.Done():
			return d.ctx.Err()
		}
	}
	// The last worker event can win the select together with cancellation.
	// Recheck before granting the caller permission to decode.
	return d.ctx.Err()
}

// dependencies returns the import paths of the package at path in the order.
func (d *dispatcher) dependencies(path string) []string {
	i, ok := d.positions[path]
	if !ok {
		return nil
	}
	paths := make([]string, len(d.imports[i]))
	for k, j := range d.imports[i] {
		paths[k] = d.order[j].ImportPath
	}
	return paths
}

// prepare keys the local inputs of the positions up to i, in order, and
// reports whether i comes before every failure.
func (d *dispatcher) prepare(i int) bool {
	for ; d.prepared <= i; d.prepared++ {
		version, err := d.builder.localVersion(d.order[d.prepared])
		if err != nil {
			d.fail(d.prepared, err)
			return false
		}
		d.locals[d.prepared] = version
	}
	return i < d.limit()
}

// key keys the package at position i, whose imports are done, and either
// finishes it or queues its check.
func (d *dispatcher) key(i int) {
	if !d.prepare(i) {
		return
	}
	input := d.order[i]
	dependencies := make(map[string]string, len(d.imports[i]))
	for _, j := range d.imports[i] {
		path := d.order[j].ImportPath
		dependencies[path] = d.keys[path]
	}
	version, err := d.builder.keyVersion(d.locals[i], dependencies)
	d.locals[i] = packageVersion{}
	if err != nil {
		d.fail(i, err)
		return
	}
	e, stats := d.engine, d.builder.stats
	payload := e.artifacts[version.key]
	if payload == nil {
		payload = handoffArtifact(d.handoffs, input.ImportPath, version.key)
	}
	if payload == nil {
		if payload = e.recent.byKey[version.key]; payload != nil {
			stats.RecentHits++
		}
	}
	if payload == nil {
		if data, found := d.builder.retry[version.key]; found {
			if decoded, decodeErr := decodeArtifact(data, version.key); decodeErr == nil {
				if err := pinRestored(d.builder, decoded, version); err != nil {
					d.fail(i, err)
					return
				}
				payload = decoded
				if d.persist {
					d.checked[i] = payload
				}
			}
		}
	}
	// A dependency outside the checkout is loaded from its compiler
	// export, which the store never holds, so looking it up could only miss.
	compilerExport := input.DepOnly && (input.Export != "" || input.ExportPending) && !d.builder.observes(input.Dir)
	if payload == nil && d.persist && !compilerExport {
		payload = e.persister.restore(d.ctx, version.key, stats)
		if err := pinRestored(d.builder, payload, version); err != nil {
			d.fail(i, err)
			return
		}
	}
	if payload != nil {
		stats.Hits++
		if payload.sourceExports || payload.compilerExport != "" || payload.exportPending {
			// Facts still match. Only a checker importing this package needs its source.
			d.batch.sourceImports[input.ImportPath] = version
		}
		d.finish(i, payload)
		return
	}
	stats.Misses++
	reason := "new-package"
	if !e.reuse {
		reason = "isolated-package"
	} else if old := e.base[input.ImportPath].artifact; old != nil {
		reason = "dependency"
		if old.local != version.local {
			reason = "local-input"
		}
	}
	stats.MissReasons[reason]++
	if !compilerExport {
		d.queued[i] = &checkJob{position: i, version: version}
		d.queue.push(i)
		return
	}
	payload = &artifact{key: version.key, local: version.local, compilerExport: input.Export, exportPending: input.ExportPending}
	d.batch.sourceImports[input.ImportPath] = version
	if err := d.finishMiss(i, version, payload); err != nil {
		d.fail(i, err)
		return
	}
	d.finish(i, payload)
}

// finishMiss gives a missed package its importer key.
func (d *dispatcher) finishMiss(i int, version packageVersion, payload *artifact) error {
	input := d.order[i]
	payload.dependency = d.builder.dependencySource(input)
	api, known := d.batch.apiDigests[input.ImportPath]
	var err error
	payload.importerKey, err = version.importerKey(api, known, d.builder.stats)
	return err
}

// finish binds the package at position i to payload and readies its
// importers.
func (d *dispatcher) finish(i int, payload *artifact) {
	input := d.order[i]
	d.keys[input.ImportPath] = payload.importerKey
	d.batch.artifacts[input.ImportPath] = payload
	d.set[input.ImportPath] = binding{artifact: payload, workspace: !input.DepOnly, packagePath: d.batch.packagePaths[input.ImportPath]}
	d.finished++
	for _, importer := range d.importers[i] {
		if d.waiting[importer]--; d.waiting[importer] == 0 {
			d.ready.push(importer)
		}
	}
}

// finishCheck takes the result of a job.
func (d *dispatcher) finishCheck(event checkEvent) {
	stats := d.builder.stats
	stats.addJob(event.stats)
	job := event.job
	input := d.order[job.position]
	if d.hooks != nil && d.hooks.checked != nil {
		d.hooks.checked(input.ImportPath, event.checked.pkg, event.err)
	}
	if event.err != nil {
		err := event.err
		switch {
		case event.readErr:
		case job.exportErr != nil:
			err = job.exportErr
		default:
			err = fmt.Errorf("check %s: %w", input.ImportPath, err)
		}
		d.fail(job.position, err)
		return
	}
	if job.position >= d.limit() {
		return
	}
	d.batch.record(input.ImportPath, event.checked)
	payload := event.checked.artifact
	if err := d.finishMiss(job.position, job.version, payload); err != nil {
		d.fail(job.position, err)
		return
	}
	// A compiler export names a build cache file that may be trimmed
	// before the next daemon starts, so only checked facts persist.
	if d.persist {
		d.checked[job.position] = payload
	}
	d.finish(job.position, payload)
}

// serve loads an import for a job.
func (d *dispatcher) serve(event checkEvent) {
	var answer importReply
	switch {
	case d.ctx.Err() != nil:
		answer.err = d.ctx.Err()
	case event.job.position >= d.limit():
		answer.err = errCheckAbandoned
	default:
		d.serving = event.job
		answer.pkg, answer.err = d.batch.load(event.path)
		d.serving = nil
		answer.sourceExports = d.batch.importsSourceExports(event.path)
		d.notePending()
	}
	d.blocked--
	event.reply <- answer
}

// check runs a job on a worker. It holds a CPU slot only while it computes.
func (d *dispatcher) check(job *checkJob, reader keyBuilder) {
	stats := Work{StageNanos: make(map[string]int64)}
	event := checkEvent{job: job, readErr: true}
	version := job.version
	if err := d.ctx.Err(); err != nil {
		event.err = err
		d.events <- event
		return
	}
	reader.stats = &stats
	if err := reader.readSources(version.sources); err != nil {
		event.stats, event.err = stats, err
		d.events <- event
		return
	}
	imports := &checkImporter{dispatcher: d, job: job, aliases: version.input.ImportMap, sourceExports: make(map[string]bool)}
	d.cpu.acquire()
	// The wait for a slot may outlast the build.
	if err := d.ctx.Err(); err != nil {
		d.cpu.release()
		event.stats, event.err = stats, err
		d.events <- event
		return
	}
	if d.hooks != nil && d.hooks.started != nil {
		d.hooks.started(version.input.ImportPath)
	}
	checked, err := d.batch.checkPackage(version, imports, imports.importsSourceExports, &stats)
	if err == nil && checked.index != nil && d.batch.facts == nil {
		err, checked.index = checked.index(&stats), nil
	}
	d.cpu.release()
	index := checked.index
	event.checked, event.stats, event.err, event.readErr = checked, stats, err, false
	d.events <- event
	if index != nil {
		// facts.wait reports a failure of the job.
		d.batch.facts.submit(index)
	}
}

// checkImporter imports the packages of a check on a worker from the
// dispatcher, which alone changes the packages of the batch.
type checkImporter struct {
	dispatcher    *dispatcher
	job           *checkJob
	aliases       map[string]string
	sourceExports map[string]bool
}

func (i *checkImporter) Import(path string) (*types.Package, error) {
	if mapped, ok := i.aliases[path]; ok {
		path = mapped
	}
	d := i.dispatcher
	reply := make(chan importReply, 1)
	d.cpu.release()
	d.events <- checkEvent{job: i.job, path: path, reply: reply}
	answer := <-reply
	d.cpu.acquire()
	i.sourceExports[path] = answer.sourceExports
	return answer.pkg, answer.err
}

func (i *checkImporter) importsSourceExports(path string) bool {
	return i.sourceExports[path]
}

// positionHeap is a min-heap of positions in the order of a build.
type positionHeap []int

func (h *positionHeap) push(position int) {
	s := append(*h, position)
	for k := len(s) - 1; k > 0; {
		parent := (k - 1) / 2
		if s[parent] <= s[k] {
			break
		}
		s[parent], s[k] = s[k], s[parent]
		k = parent
	}
	*h = s
}

func (h *positionHeap) pop() int {
	s := *h
	top, last := s[0], len(s)-1
	s[0] = s[last]
	s = s[:last]
	for k := 0; ; {
		least := k
		if left := 2*k + 1; left < len(s) && s[left] < s[least] {
			least = left
		}
		if right := 2*k + 2; right < len(s) && s[right] < s[least] {
			least = right
		}
		if least == k {
			break
		}
		s[k], s[least] = s[least], s[k]
		k = least
	}
	*h = s
	return top
}
