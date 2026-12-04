//go:build goplsd_storage_research

package semanticindex

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"testing"
	"time"
)

type storageCorpusSpec struct {
	Output   string                 `json:"output"`
	Go       string                 `json:"go"`
	BuildKey string                 `json:"buildKey"`
	Corpus   string                 `json:"corpus"`
	Revision string                 `json:"revision"`
	Variants []storageCorpusVariant `json:"variants"`
	MaxBytes int64                  `json:"maxBytes"`
	MaxFiles int                    `json:"maxFiles"`
	ExtraEnv []string               `json:"extraEnv"`
}

type storageCorpusVariant struct {
	Name     string   `json:"name"`
	Checkout string   `json:"checkout"`
	Root     string   `json:"root"`
	Tags     []string `json:"tags,omitempty"`
}

type storageCorpusPackage struct {
	ImportPath string `json:"importPath"`
	Key        string `json:"key"`
	Workspace  bool   `json:"workspace"`
}

// TestExportStorageResearchCorpus is intentionally excluded from ordinary
// builds. It serializes the live optimized artifacts used by the storage
// study without adding a persistence API or dependency to the product.
func TestExportStorageResearchCorpus(t *testing.T) {
	specPath := os.Getenv("GOPLSD_STORAGE_CORPUS_SPEC")
	if specPath == "" {
		t.Skip("GOPLSD_STORAGE_CORPUS_SPEC is not set")
	}
	raw, err := os.ReadFile(specPath) // #nosec G304 -- the researcher explicitly selects the owned spec.
	if err != nil {
		t.Fatal(err)
	}
	var spec storageCorpusSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Output == "" || spec.Go == "" || spec.BuildKey == "" || spec.Corpus == "" ||
		spec.Revision == "" || len(spec.Variants) == 0 {
		t.Fatal("incomplete storage corpus specification")
	}

	environment := append(os.Environ(), spec.ExtraEnv...)
	engine := New(Config{
		GoExecutable: spec.Go, BuildKey: spec.BuildKey, Environment: environment,
		MaxInputBytes: spec.MaxBytes, MaxInputFiles: spec.MaxFiles,
		Reuse: true, Layout: "postings",
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	for _, variant := range spec.Variants {
		if variant.Name == "" || variant.Checkout == "" || variant.Root == "" {
			t.Fatal("incomplete storage corpus variant")
		}
		if _, err := engine.Attach(ctx, variant.Checkout, variant.Root, variant.Tags); err != nil {
			t.Fatalf("attach %s: %v", variant.Name, err)
		}
	}

	file, err := os.OpenFile(spec.Output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- explicit owned output.
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(file)
	write := func(value any) {
		t.Helper()
		if err := encoder.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	write(struct {
		Type      string `json:"type"`
		Format    string `json:"format"`
		Corpus    string `json:"corpus"`
		Revision  string `json:"revision"`
		Layout    string `json:"layout"`
		Variants  int    `json:"variants"`
		Artifacts int    `json:"artifacts"`
	}{"header", "goplsd-semantic-artifacts-v1", spec.Corpus, spec.Revision, "postings", len(spec.Variants), len(engine.artifacts)})
	for _, key := range slices.Sorted(maps.Keys(engine.artifacts)) {
		artifact := engine.artifacts[key]
		write(struct {
			Type    string `json:"type"`
			Key     string `json:"key"`
			Exports []byte `json:"exports"`
			Facts   any    `json:"facts"`
		}{"artifact", key, artifact.exports, wireFacts(artifact.facts)})
	}
	for _, variant := range spec.Variants {
		live := engine.checkouts[variant.Checkout]
		if live == nil || live.current == 0 {
			t.Fatalf("variant %s has no live snapshot", variant.Name)
		}
		packages := live.versions[live.current].materialize()
		rows := make([]storageCorpusPackage, 0, len(packages))
		for _, importPath := range slices.Sorted(maps.Keys(packages)) {
			binding := packages[importPath]
			rows = append(rows, storageCorpusPackage{importPath, binding.artifact.key, binding.workspace})
		}
		write(struct {
			Type     string                 `json:"type"`
			Name     string                 `json:"name"`
			Packages []storageCorpusPackage `json:"packages"`
		}{"manifest", variant.Name, rows})
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		t.Fatal(err)
	}
}
