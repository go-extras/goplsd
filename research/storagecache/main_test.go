package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func testDataset(t *testing.T) (dataset, plan) {
	t.Helper()
	facts, err := json.Marshal(denseFacts{
		Files:         []string{"fixture.go"},
		Symbols:       []string{"", "fixture.Symbol"},
		ReferenceRows: [][2]uint32{{0, 0}, {0, 2}},
		References:    [][5]uint32{{0, 1, 2, 1, 8}, {0, 4, 2, 4, 8}},
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(corpusArtifact{Type: "artifact", Key: "artifact-a", Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	refs := []span{{0, 1, 2, 1, 8}, {0, 4, 2, 4, 8}}
	data := dataset{
		Corpus: "fixture", Revision: "revision", SHA256: "corpus-digest",
		Artifacts: []artifact{{Key: "artifact-a", Payload: record, Refs: map[string][]span{"fixture.Symbol": refs}}},
		Manifests: []manifest{
			{Name: "base", Keys: []string{"artifact-a"}},
			{Name: "body", Keys: []string{"artifact-a"}},
			{Name: "api", Keys: []string{"artifact-a"}},
		},
	}
	query := refPlan{Symbol: "fixture.Symbol", Count: len(refs), Digest: refsDigest(refs)}
	return data, plan{
		Format: "goplsd-storage-plan-v1", Corpus: data.Corpus, Revision: data.Revision,
		CorpusSHA256: data.SHA256, Artifacts: []string{"artifact-a"}, Ordinary: query, Large: query,
		Manifests: []manifestPlan{
			{Name: "base", Count: 1, Digest: manifestDigest([]string{"artifact-a"})},
			{Name: "body", Count: 1, Digest: manifestDigest([]string{"artifact-a"})},
			{Name: "api", Count: 1, Digest: manifestDigest([]string{"artifact-a"})},
		},
	}
}

func TestStoresPreserveCorpusContract(t *testing.T) {
	data, benchmarkPlan := testDataset(t)
	for _, engine := range engineNames {
		t.Run(engine, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "store")
			backend, err := openStore(engine, root, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := backend.PutCorpus(data); err != nil {
				backend.Close()
				t.Fatal(err)
			}
			if err := verify(backend, benchmarkPlan, true); err != nil {
				backend.Close()
				t.Fatal(err)
			}
			if err := backend.PutManifest("base", nil); err != nil {
				backend.Close()
				t.Fatal(err)
			}
			if err := verify(backend, benchmarkPlan, true); err == nil {
				backend.Close()
				t.Fatal("truncated manifest was accepted")
			}
			if err := backend.PutManifest("base", []string{"artifact-a"}); err != nil {
				backend.Close()
				t.Fatal(err)
			}
			if err := backend.Close(); err != nil {
				t.Fatal(err)
			}

			backend, err = openStore(engine, root, false)
			if err != nil {
				t.Fatal(err)
			}
			if err := verify(backend, benchmarkPlan, true); err != nil {
				backend.Close()
				t.Fatal(err)
			}
			if err := backend.PutManifest("replacement", []string{"artifact-a"}); err != nil {
				backend.Close()
				t.Fatal(err)
			}
			if keys, err := backend.Manifest("replacement"); err != nil || len(keys) != 1 {
				backend.Close()
				t.Fatalf("replacement manifest: keys=%v error=%v", keys, err)
			}
			if err := backend.CorruptArtifact("artifact-a"); err != nil {
				backend.Close()
				t.Fatal(err)
			}
			if _, err := backend.Artifact("artifact-a"); err == nil {
				backend.Close()
				t.Fatal("corrupt artifact was accepted")
			}
			if err := backend.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
