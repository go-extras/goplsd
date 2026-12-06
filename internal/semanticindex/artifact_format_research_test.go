//go:build goplsd_storage_research

package semanticindex

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"
)

// TestMeasureArtifactFormat times the artifact format over every artifact of
// one attached checkout, for the #122 restart budget. It is excluded from
// ordinary builds and writes a new JSON report.
func TestMeasureArtifactFormat(t *testing.T) {
	checkout := os.Getenv("GOPLSD_ARTIFACT_FORMAT_CHECKOUT")
	output := os.Getenv("GOPLSD_ARTIFACT_FORMAT_OUTPUT")
	if checkout == "" || output == "" {
		t.Skip("GOPLSD_ARTIFACT_FORMAT_CHECKOUT and GOPLSD_ARTIFACT_FORMAT_OUTPUT are not set")
	}
	goExe, err := exec.LookPath(cmp.Or(os.Getenv("GOPLSD_ARTIFACT_FORMAT_GO"), "go"))
	if err != nil {
		t.Fatal(err)
	}
	engine := New(Config{GoExecutable: goExe, BuildKey: "artifact-format", Environment: os.Environ(),
		Reuse: true, Layout: "postings"})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	if _, err := engine.Attach(ctx, "measured", checkout, nil); err != nil {
		t.Fatal(err)
	}
	engine.mu.RLock()
	artifacts := maps.Clone(engine.artifacts)
	engine.mu.RUnlock()
	keys := slices.Sorted(maps.Keys(artifacts))

	type round struct {
		EncodeMs, DecodeMs, DigestMs float64
		DecodeAllocBytes             uint64
		DecodedHeapBytes             int64
	}
	report := struct {
		Checkout                                 string
		GoVersion, GOOS, GOARCH                  string
		LogicalCPU                               int
		Artifacts, WithFacts, FromCompilerExport int
		PayloadBytes, ExportBytes, PostingBytes  int
		Rounds                                   []round
	}{Checkout: checkout, GoVersion: runtime.Version(), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		LogicalCPU: runtime.NumCPU(), Artifacts: len(keys)}

	payloads := make([][]byte, len(keys))
	for i, key := range keys {
		value := artifacts[key]
		if payloads[i], err = encodeArtifact(value); err != nil {
			t.Fatalf("encode %s: %v", key, err)
		}
		restored, err := decodeArtifact(payloads[i], key)
		if err != nil || !reflect.DeepEqual(restored, value) {
			t.Fatalf("artifact %s does not round-trip: %v", key, err)
		}
		report.PayloadBytes += len(payloads[i])
		report.ExportBytes += len(value.exports)
		if dense, ok := value.facts.(*denseFacts); ok {
			report.WithFacts++
			report.PostingBytes += len(dense.postings)
		}
		if value.compilerExport != "" {
			report.FromCompilerExport++
		}
	}

	ms := func(start time.Time) float64 { return float64(time.Since(start).Nanoseconds()) / 1e6 }
	for range 5 {
		var row round
		start := time.Now()
		for _, key := range keys {
			if _, err := encodeArtifact(artifacts[key]); err != nil {
				t.Fatal(err)
			}
		}
		row.EncodeMs = ms(start)
		sums := make([][sha256.Size]byte, len(payloads))
		start = time.Now()
		for i, payload := range payloads {
			sums[i] = sha256.Sum256(payload)
		}
		row.DigestMs = ms(start)
		runtime.KeepAlive(sums)

		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		decoded := make([]*artifact, len(keys))
		start = time.Now()
		for i, key := range keys {
			if decoded[i], err = decodeArtifact(payloads[i], key); err != nil {
				t.Fatal(err)
			}
		}
		row.DecodeMs = ms(start)
		runtime.ReadMemStats(&after)
		row.DecodeAllocBytes = after.TotalAlloc - before.TotalAlloc
		runtime.GC()
		runtime.ReadMemStats(&after)
		row.DecodedHeapBytes = int64(after.HeapAlloc) - int64(before.HeapAlloc) // #nosec G115 -- heap sizes fit int64.
		runtime.KeepAlive(decoded)
		report.Rounds = append(report.Rounds, row)
	}

	file, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 G703 -- the researcher selects a new owned output.
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
