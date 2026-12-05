// Command method-reference-study measures exact indexed method-reference
// coverage and the incremental representation cost on a fixed public corpus.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/semanticindex"
)

type corpusSpec struct {
	Format    int               `json:"format"`
	Name      string            `json:"name"`
	Module    string            `json:"module"`
	GoVersion string            `json:"goVersion"`
	Sources   map[string]string `json:"sources"`
	Queries   []querySpec       `json:"queries"`
	Edit      editSpec          `json:"edit"`
}

type querySpec struct {
	Name, Category, File, Anchor, Token string
	Baseline, Candidate                 string
	ExpectedLocations                   int `json:"expectedLocations"`
	RefusalReason                       string
}

type editSpec struct {
	File, Old, New string
}

type queryOutcome struct {
	Name      string `json:"name"`
	Category  string `json:"category"`
	Outcome   string `json:"outcome"`
	Locations int    `json:"locations,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type coverageResult struct {
	Total, Complete, Refused int
	RefusalReasons           map[string]int `json:"refusalReasons"`
	Queries                  []queryOutcome `json:"queries"`
}

type latencyResult struct {
	Scope      string `json:"scope"`
	Iterations int    `json:"iterations"`
	Calls      int    `json:"calls"`
	P50Nanos   int64  `json:"p50Nanos"`
	P95Nanos   int64  `json:"p95Nanos"`
	TotalNanos int64  `json:"totalNanos"`
}

type result struct {
	Format      int    `json:"format"`
	Label       string `json:"label"`
	Revision    string `json:"revision"`
	Expectation string `json:"expectation"`
	Corpus      struct {
		Name, SHA256 string
		Queries      int
	} `json:"corpus"`
	Environment struct {
		GoVersion, GOOS, GOARCH string
		CPUs                    int
	} `json:"environment"`
	Attach struct {
		WallNanos int64              `json:"wallNanos"`
		Work      semanticindex.Work `json:"work"`
	} `json:"attach"`
	Coverage coverageResult `json:"coverage"`
	Artifact any            `json:"artifact"`
	Query    latencyResult  `json:"query"`
	Update   struct {
		WallNanos int64              `json:"wallNanos"`
		Work      semanticindex.Work `json:"work"`
		Coverage  coverageResult     `json:"coverage"`
	} `json:"update"`
}

func main() {
	var corpusPath, outputPath, goExecutable, label, revision, expectation string
	var iterations int
	flag.StringVar(&corpusPath, "corpus", "research/qualification/method-reference-corpus.json", "fixed corpus JSON")
	flag.StringVar(&outputPath, "output", "", "new output JSON path")
	flag.StringVar(&goExecutable, "go", "", "Go executable used by package discovery")
	flag.StringVar(&label, "label", "candidate", "measurement label")
	flag.StringVar(&revision, "revision", "", "measured Git revision")
	flag.StringVar(&expectation, "expect", "candidate", "expected corpus outcome: baseline, candidate, or observe")
	flag.IntVar(&iterations, "iterations", 2000, "warm lookup iterations")
	flag.Parse()
	if outputPath == "" || revision == "" || iterations <= 0 ||
		expectation != "baseline" && expectation != "candidate" && expectation != "observe" {
		fatalf("-output, -revision, positive -iterations, and -expect baseline|candidate|observe are required")
	}
	if goExecutable == "" {
		var err error
		goExecutable, err = exec.LookPath("go")
		if err != nil {
			fatalf("find Go: %v", err)
		}
	}
	raw, err := os.ReadFile(corpusPath) // #nosec G304 -- the caller explicitly selects the public corpus.
	if err != nil {
		fatalf("read corpus: %v", err)
	}
	var corpus corpusSpec
	if err := json.Unmarshal(raw, &corpus); err != nil {
		fatalf("decode corpus: %v", err)
	}
	if corpus.Format != 1 || corpus.Name == "" || len(corpus.Sources) == 0 || len(corpus.Queries) == 0 {
		fatalf("incomplete corpus")
	}
	root, err := os.MkdirTemp("", "goplsd-method-study-")
	if err != nil {
		fatalf("create fixture: %v", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(root); cleanupErr != nil {
			fatalf("remove fixture: %v", cleanupErr)
		}
	}()
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		fatalf("resolve fixture: %v", err)
	}
	writeFile(root, "go.mod", "module "+corpus.Module+"\n\ngo "+corpus.GoVersion+"\n")
	for name, source := range corpus.Sources {
		writeFile(root, name, source)
	}
	engine := semanticindex.New(semanticindex.Config{
		GoExecutable: goExecutable, BuildKey: "method-reference-study", Reuse: true, Layout: "postings",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
			"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off"),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	var measured result
	measured.Format, measured.Label, measured.Revision, measured.Expectation = 1, label, revision, expectation
	measured.Corpus.Name = corpus.Name
	digest := sha256.Sum256(raw)
	measured.Corpus.SHA256 = hex.EncodeToString(digest[:])
	measured.Corpus.Queries = len(corpus.Queries)
	measured.Environment.GoVersion, measured.Environment.GOOS, measured.Environment.GOARCH = runtime.Version(), runtime.GOOS, runtime.GOARCH
	measured.Environment.CPUs = runtime.NumCPU()

	started := time.Now()
	attached, err := engine.Attach(ctx, "method-study", root, nil)
	if err != nil {
		fatalf("attach: %v", err)
	}
	measured.Attach.WallNanos, measured.Attach.Work = time.Since(started).Nanoseconds(), attached.Work
	measured.Coverage = evaluate(ctx, engine, attached.Checkout, attached.Generation, corpus, expectation)
	measured.Artifact, err = engine.MeasureWire()
	if err != nil {
		fatalf("measure artifacts: %v", err)
	}
	measured.Query = measureQueries(ctx, engine, attached.Checkout, attached.Generation, corpus, iterations)

	editSource := corpus.Sources[corpus.Edit.File]
	if strings.Count(editSource, corpus.Edit.Old) != 1 {
		fatalf("edit anchor count is not one")
	}
	writeFile(root, corpus.Edit.File, strings.Replace(editSource, corpus.Edit.Old, corpus.Edit.New, 1))
	started = time.Now()
	updated, err := engine.Update(ctx, attached.Checkout, attached.Generation, nil)
	if err != nil {
		fatalf("update: %v", err)
	}
	measured.Update.WallNanos, measured.Update.Work = time.Since(started).Nanoseconds(), updated.Work
	corpus.Sources[corpus.Edit.File] = strings.Replace(editSource, corpus.Edit.Old, corpus.Edit.New, 1)
	measured.Update.Coverage = evaluate(ctx, engine, updated.Checkout, updated.Generation, corpus, expectation)

	file, err := os.OpenFile(outputPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- explicit owned output.
	if err != nil {
		fatalf("create output: %v", err)
	}
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := errors.Join(encoder.Encode(measured), file.Sync(), file.Close()); err != nil {
		fatalf("write output: %v", err)
	}
}

func evaluate(ctx context.Context, engine *semanticindex.Engine, checkout string, generation uint64, corpus corpusSpec, expectation string) coverageResult {
	result := coverageResult{Total: len(corpus.Queries), RefusalReasons: make(map[string]int)}
	for _, query := range corpus.Queries {
		offset := queryOffset(corpus, query)
		answer, err := engine.Lookup(ctx, semanticindex.Query{
			Checkout: checkout, Generation: generation, File: query.File, Offset: offset, IncludeDeclaration: true,
		}, true)
		outcome := queryOutcome{Name: query.Name, Category: query.Category}
		switch {
		case errors.Is(err, semanticindex.ErrUnsupported):
			outcome.Outcome, outcome.Reason = "refused", refusalReason(err)
			result.Refused++
			result.RefusalReasons[outcome.Reason]++
		case err != nil:
			fatalf("query %q: %v", query.Name, err)
		default:
			outcome.Outcome, outcome.Locations = "complete", len(answer.Locations)
			result.Complete++
		}
		if expectation != "observe" {
			want := query.Candidate
			if expectation == "baseline" {
				want = query.Baseline
			}
			if outcome.Outcome != want {
				fatalf("query %q outcome = %s, want %s", query.Name, outcome.Outcome, want)
			}
			if want == "complete" && outcome.Locations != query.ExpectedLocations {
				fatalf("query %q locations = %d, want %d", query.Name, outcome.Locations, query.ExpectedLocations)
			}
			if expectation == "candidate" && want == "refused" && !strings.Contains(outcome.Reason, query.RefusalReason) {
				fatalf("query %q refusal = %q, want %q", query.Name, outcome.Reason, query.RefusalReason)
			}
		}
		result.Queries = append(result.Queries, outcome)
	}
	return result
}

func measureQueries(ctx context.Context, engine *semanticindex.Engine, checkout string, generation uint64, corpus corpusSpec, iterations int) latencyResult {
	type preparedQuery struct {
		name, file string
		offset     int
		locations  int
	}
	var queries []preparedQuery
	for _, query := range corpus.Queries {
		if query.Baseline == "complete" {
			queries = append(queries, preparedQuery{
				name: query.Name, file: query.File, offset: queryOffset(corpus, query), locations: query.ExpectedLocations,
			})
		}
	}
	samples := make([]int64, 0, iterations*len(queries))
	startedAll := time.Now()
	for range iterations {
		for _, query := range queries {
			started := time.Now()
			answer, err := engine.Lookup(ctx, semanticindex.Query{
				Checkout: checkout, Generation: generation, File: query.file,
				Offset: query.offset, IncludeDeclaration: true,
			}, true)
			if err != nil || len(answer.Locations) != query.locations {
				fatalf("warm query %q: locations=%d err=%v", query.name, len(answer.Locations), err)
			}
			samples = append(samples, time.Since(started).Nanoseconds())
		}
	}
	total := time.Since(startedAll).Nanoseconds()
	slices.Sort(samples)
	return latencyResult{
		Scope: "queries complete on the baseline", Iterations: iterations, Calls: len(samples),
		P50Nanos: percentile(samples, 0.50), P95Nanos: percentile(samples, 0.95), TotalNanos: total,
	}
}

func queryOffset(corpus corpusSpec, query querySpec) int {
	source, ok := corpus.Sources[query.File]
	if !ok {
		fatalf("query %q source %q is absent", query.Name, query.File)
	}
	anchor, token := strings.Index(source, query.Anchor), strings.Index(query.Anchor, query.Token)
	if anchor < 0 || token < 0 {
		fatalf("query %q anchor or token is absent", query.Name)
	}
	return anchor + token
}

func refusalReason(err error) string {
	message := err.Error()
	if _, reason, ok := strings.Cut(message, "cannot prove "); ok {
		return reason
	}
	if _, reason, ok := strings.Cut(message, ": "); ok {
		return reason
	}
	return message
}

func percentile(samples []int64, fraction float64) int64 {
	if len(samples) == 0 {
		return 0
	}
	index := int(float64(len(samples)-1) * fraction)
	return samples[index]
}

func writeFile(root, name, data string) {
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		fatalf("create %s: %v", name, err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil { // #nosec G703 -- name comes from the fixed corpus.
		fatalf("write %s: %v", name, err)
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
