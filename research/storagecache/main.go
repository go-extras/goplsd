package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"
)

type observation struct {
	Format       string           `json:"format"`
	Command      string           `json:"command"`
	Engine       string           `json:"engine"`
	GOOS         string           `json:"goos"`
	GOARCH       string           `json:"goarch"`
	Corpus       string           `json:"corpus,omitempty"`
	Revision     string           `json:"revision,omitempty"`
	CorpusSHA256 string           `json:"corpusSHA256,omitempty"`
	Stages       map[string]int64 `json:"stageNanos"`
	Counters     map[string]int64 `json:"counters"`
	Memory       map[string]int64 `json:"memoryBytes,omitempty"`
	DiskBytes    int64            `json:"diskBytes,omitempty"`
	UserNanos    int64            `json:"userNanos"`
	SystemNanos  int64            `json:"systemNanos"`
	AllocBytes   uint64           `json:"allocBytes"`
	HeapBytes    uint64           `json:"heapBytes"`
	ColdEvicted  bool             `json:"coldCacheEvicted,omitempty"`
	Correct      bool             `json:"correct"`
}

func errorsJoin(values ...error) error { return errors.Join(values...) }

func captureStart() (time.Time, usage, runtime.MemStats) {
	value, _ := processUsage()
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	return time.Now(), value, memory
}

func finishObservation(result *observation, start time.Time, before usage, memoryBefore runtime.MemStats, root string) error {
	after, err := processUsage()
	if err != nil {
		return err
	}
	var memoryAfter runtime.MemStats
	runtime.ReadMemStats(&memoryAfter)
	result.Stages["total"] = time.Since(start).Nanoseconds()
	result.UserNanos = after.UserNanos - before.UserNanos
	result.SystemNanos = after.SystemNanos - before.SystemNanos
	result.AllocBytes = memoryAfter.TotalAlloc - memoryBefore.TotalAlloc
	result.HeapBytes = memoryAfter.HeapAlloc
	if result.Memory == nil {
		result.Memory, err = memorySample()
		if err != nil {
			return err
		}
	}
	if root != "" {
		result.DiskBytes, err = directoryBytes(root)
	}
	return err
}

func load(engine, root, corpusPath, planPath string) (observation, error) {
	result := observation{Format: "goplsd-storage-observation-v1", Command: "load", Engine: engine,
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Stages: make(map[string]int64), Counters: make(map[string]int64)}
	start, before, memoryBefore := captureStart()
	at := time.Now()
	data, err := readCorpus(corpusPath)
	if err != nil {
		return result, err
	}
	result.Stages["readCorpus"] = time.Since(at).Nanoseconds()
	result.Corpus, result.Revision, result.CorpusSHA256 = data.Corpus, data.Revision, data.SHA256
	result.Counters["artifacts"] = int64(len(data.Artifacts))
	result.Counters["manifests"] = int64(len(data.Manifests))
	benchmarkPlan, err := makePlan(data)
	if err != nil {
		return result, err
	}
	at = time.Now()
	backend, err := openStore(engine, root, true)
	if err != nil {
		return result, err
	}
	result.Stages["open"] = time.Since(at).Nanoseconds()
	at = time.Now()
	if err := backend.PutCorpus(data); err != nil {
		backend.Close()
		return result, err
	}
	result.Stages["durableWrite"] = time.Since(at).Nanoseconds()
	at = time.Now()
	if err := verify(backend, benchmarkPlan, true); err != nil {
		backend.Close()
		return result, err
	}
	result.Stages["verify"] = time.Since(at).Nanoseconds()
	at = time.Now()
	if err := backend.Close(); err != nil {
		return result, err
	}
	result.Stages["close"] = time.Since(at).Nanoseconds()
	if err := writeJSON(planPath, benchmarkPlan); err != nil {
		return result, err
	}
	result.Correct = true
	return result, finishObservation(&result, start, before, memoryBefore, root)
}

func verify(backend store, benchmarkPlan plan, includeAllManifests bool) error {
	for _, key := range benchmarkPlan.Artifacts {
		payload, err := backend.Artifact(key)
		if err != nil {
			return fmt.Errorf("artifact %s: %w", key, err)
		}
		var value corpusArtifact
		if err := json.Unmarshal(payload, &value); err != nil || value.Key != key {
			return errors.Join(err, errors.New("artifact identity mismatch"))
		}
	}
	for _, expected := range []refPlan{benchmarkPlan.Ordinary, benchmarkPlan.Large} {
		refs, err := backend.References(expected.Symbol)
		if err != nil {
			return fmt.Errorf("references %s: %w", expected.Symbol, err)
		}
		if len(refs) != expected.Count || refsDigest(refs) != expected.Digest {
			return fmt.Errorf("references mismatch for %s: got %d, want %d", expected.Symbol, len(refs), expected.Count)
		}
	}
	if includeAllManifests {
		expected := slices.Clone(benchmarkPlan.Manifests)
		var base manifestPlan
		for _, value := range benchmarkPlan.Manifests {
			if value.Name == "base" {
				base = value
				break
			}
		}
		if base.Name == "" {
			return errors.New("plan has no base manifest")
		}
		for _, name := range []string{"restore-00", "restore-09", "eleventh-identical"} {
			expected = append(expected, manifestPlan{Name: name, Count: base.Count, Digest: base.Digest})
		}
		for _, value := range expected {
			keys, err := backend.Manifest(value.Name)
			if err != nil || len(keys) != value.Count || manifestDigest(keys) != value.Digest {
				return errors.Join(err, fmt.Errorf("manifest %s content mismatch", value.Name))
			}
		}
	}
	return nil
}

func bench(engine, root, planPath string, cold bool) (observation, error) {
	result := observation{Format: "goplsd-storage-observation-v1", Command: "bench", Engine: engine,
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Stages: make(map[string]int64), Counters: make(map[string]int64)}
	benchmarkPlan, err := readPlan(planPath)
	if err != nil {
		return result, err
	}
	result.Corpus, result.Revision, result.CorpusSHA256 = benchmarkPlan.Corpus, benchmarkPlan.Revision, benchmarkPlan.CorpusSHA256
	if cold {
		result.ColdEvicted, err = evictStoreCache(root)
		if err != nil {
			return result, err
		}
	}
	start, before, memoryBefore := captureStart()
	at := time.Now()
	backend, err := openStore(engine, root, false)
	if err != nil {
		return result, err
	}
	result.Stages["open"] = time.Since(at).Nanoseconds()
	defer func() {
		if backend != nil {
			_ = backend.Close()
		}
	}()

	at = time.Now()
	if err := verify(backend, benchmarkPlan, false); err != nil {
		return result, err
	}
	result.Stages["firstVerifiedAnswers"] = time.Since(at).Nanoseconds()

	at = time.Now()
	var restored [][]string
	for i := 0; i < 10; i++ {
		keys, err := backend.Manifest(fmt.Sprintf("restore-%02d", i))
		if err != nil {
			return result, err
		}
		restored = append(restored, keys)
	}
	result.Stages["restoreTenManifests"] = time.Since(at).Nanoseconds()
	result.Counters["restoredPackages"] = int64(len(restored[0]) * len(restored))

	at = time.Now()
	for range restored {
		for _, key := range benchmarkPlan.Artifacts {
			payload, err := backend.Artifact(key)
			if err != nil {
				return result, err
			}
			result.Counters["lazyBytes"] += int64(len(payload))
		}
	}
	result.Stages["lazyHydrateTen"] = time.Since(at).Nanoseconds()

	at = time.Now()
	for _, name := range []string{"eleventh-identical", "body", "api"} {
		keys, err := backend.Manifest(name)
		if err != nil || len(keys) == 0 {
			return result, errors.Join(err, fmt.Errorf("missing %s manifest", name))
		}
	}
	result.Stages["attachEleventhVariants"] = time.Since(at).Nanoseconds()

	at = time.Now()
	for i := 0; i < 20; i++ {
		for _, key := range benchmarkPlan.Artifacts {
			payload, err := backend.Artifact(key)
			if err != nil {
				return result, err
			}
			result.Counters["artifactReadBytes"] += int64(len(payload))
		}
	}
	result.Stages["artifactPointReads"] = time.Since(at).Nanoseconds()

	at = time.Now()
	for i := 0; i < 100; i++ {
		refs, err := backend.References(benchmarkPlan.Ordinary.Symbol)
		if err != nil || len(refs) != benchmarkPlan.Ordinary.Count {
			return result, errors.Join(err, errors.New("ordinary reference lookup mismatch"))
		}
		result.Counters["ordinaryReferenceRows"] += int64(len(refs))
	}
	result.Stages["ordinaryReferences"] = time.Since(at).Nanoseconds()

	at = time.Now()
	for i := 0; i < 20; i++ {
		refs, err := backend.References(benchmarkPlan.Large.Symbol)
		if err != nil || len(refs) != benchmarkPlan.Large.Count {
			return result, errors.Join(err, errors.New("large reference lookup mismatch"))
		}
		result.Counters["largeReferenceRows"] += int64(len(refs))
	}
	result.Stages["largeReferences"] = time.Since(at).Nanoseconds()

	baseKeys, err := backend.Manifest("base")
	if err != nil {
		return result, err
	}
	at = time.Now()
	concurrentErrors := make(chan error, 5)
	var group sync.WaitGroup
	for range 4 {
		group.Add(1)
		go func() {
			defer group.Done()
			for range 50 {
				refs, err := backend.References(benchmarkPlan.Ordinary.Symbol)
				if err != nil || len(refs) != benchmarkPlan.Ordinary.Count {
					concurrentErrors <- errors.Join(err, errors.New("concurrent reference mismatch"))
					return
				}
			}
		}()
	}
	group.Add(1)
	go func() {
		defer group.Done()
		for i := 0; i < 50; i++ {
			if err := backend.PutManifest("concurrent-root", baseKeys); err != nil {
				concurrentErrors <- err
				return
			}
		}
	}()
	group.Wait()
	close(concurrentErrors)
	for err := range concurrentErrors {
		if err != nil {
			return result, err
		}
	}
	result.Stages["concurrentReadersWriter"] = time.Since(at).Nanoseconds()

	at = time.Now()
	for i := 0; i < 100; i++ {
		name := fmt.Sprintf("churn-%03d", i)
		if err := backend.PutManifest(name, baseKeys); err != nil {
			return result, err
		}
		if i > 0 {
			if err := backend.DeleteManifest(fmt.Sprintf("churn-%03d", i-1)); err != nil {
				return result, err
			}
		}
	}
	result.Stages["generationChurn"] = time.Since(at).Nanoseconds()

	if err := verify(backend, benchmarkPlan, true); err != nil {
		return result, err
	}
	result.Correct = true
	result.Memory, err = memorySample()
	if err != nil {
		return result, err
	}
	if err := backend.Close(); err != nil {
		return result, err
	}
	backend = nil
	return result, finishObservation(&result, start, before, memoryBefore, root)
}

func corrupt(engine, root, planPath string) (observation, error) {
	result := observation{Format: "goplsd-storage-observation-v1", Command: "corrupt", Engine: engine,
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Stages: make(map[string]int64), Counters: make(map[string]int64)}
	benchmarkPlan, err := readPlan(planPath)
	if err != nil {
		return result, err
	}
	start, before, memoryBefore := captureStart()
	backend, err := openStore(engine, root, false)
	if err != nil {
		return result, err
	}
	if err := backend.CorruptArtifact(benchmarkPlan.Artifacts[0]); err != nil {
		backend.Close()
		return result, err
	}
	_, readErr := backend.Artifact(benchmarkPlan.Artifacts[0])
	if readErr == nil {
		backend.Close()
		return result, errors.New("corrupt artifact was accepted")
	}
	result.Counters["detectedCorruptArtifacts"] = 1
	result.Correct = true
	if err := backend.Close(); err != nil {
		return result, err
	}
	return result, finishObservation(&result, start, before, memoryBefore, root)
}

func recoverCrash(engine, root, planPath string) (observation, error) {
	result := observation{Format: "goplsd-storage-observation-v1", Command: "recover", Engine: engine,
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Stages: make(map[string]int64), Counters: make(map[string]int64)}
	benchmarkPlan, err := readPlan(planPath)
	if err != nil {
		return result, err
	}
	start, before, memoryBefore := captureStart()
	backend, err := openStore(engine, root, false)
	if err != nil {
		return result, err
	}
	if _, err := backend.Manifest("crash-root"); !errors.Is(err, errNotFound) {
		backend.Close()
		return result, errors.New("uncommitted crash root became visible")
	}
	if err := verify(backend, benchmarkPlan, true); err != nil {
		backend.Close()
		return result, err
	}
	result.Counters["rejectedUncommittedRoots"] = 1
	result.Correct = true
	if err := backend.Close(); err != nil {
		return result, err
	}
	return result, finishObservation(&result, start, before, memoryBefore, root)
}

func run() error {
	command := flag.String("command", "", "load, bench, crash, recover, or corrupt")
	engine := flag.String("engine", "", "storage engine")
	root := flag.String("store", "", "absolute owned store path")
	corpusPath := flag.String("corpus", "", "absolute corpus path for load")
	planPath := flag.String("plan", "", "absolute benchmark plan path")
	cold := flag.Bool("cold", false, "request scoped Linux page-cache eviction before bench")
	flag.Parse()
	if !slices.Contains(engineNames, *engine) || !filepath.IsAbs(*root) || !filepath.IsAbs(*planPath) {
		return errors.New("invalid benchmark options")
	}
	var result observation
	var err error
	switch *command {
	case "load":
		if !filepath.IsAbs(*corpusPath) {
			return errors.New("load requires an absolute corpus path")
		}
		result, err = load(*engine, *root, *corpusPath, *planPath)
	case "bench":
		result, err = bench(*engine, *root, *planPath, *cold)
	case "corrupt":
		result, err = corrupt(*engine, *root, *planPath)
	case "recover":
		result, err = recoverCrash(*engine, *root, *planPath)
	case "crash":
		benchmarkPlan, readErr := readPlan(*planPath)
		if readErr != nil {
			return readErr
		}
		backend, openErr := openStore(*engine, *root, false)
		if openErr != nil {
			return openErr
		}
		backend.CrashUncommitted("crash-root", benchmarkPlan.Artifacts)
		return errors.New("crash injection returned")
	default:
		return errors.New("unknown command")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
