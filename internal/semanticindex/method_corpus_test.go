package semanticindex

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type methodCorpus struct {
	Format    int                 `json:"format"`
	Name      string              `json:"name"`
	Module    string              `json:"module"`
	GoVersion string              `json:"goVersion"`
	Sources   map[string]string   `json:"sources"`
	Queries   []methodCorpusQuery `json:"queries"`
	Edit      struct {
		File string `json:"file"`
		Old  string `json:"old"`
		New  string `json:"new"`
	} `json:"edit"`
}

type methodCorpusQuery struct {
	Name, Category, File, Anchor, Token string
	Baseline, Candidate                 string
	ExpectedLocations                   int `json:"expectedLocations"`
	RefusalReason                       string
}

func loadMethodCorpus(t testing.TB) methodCorpus {
	t.Helper()
	_, current, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate method corpus test")
	}
	path := filepath.Join(filepath.Dir(current), "..", "..", "research", "qualification", "method-reference-corpus.json")
	raw, err := os.ReadFile(path) // #nosec G304 -- path is fixed relative to this test source.
	if err != nil {
		t.Fatal(err)
	}
	var corpus methodCorpus
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	if corpus.Format != 1 || corpus.Name == "" || corpus.Module == "" || corpus.GoVersion == "" ||
		len(corpus.Sources) == 0 || len(corpus.Queries) == 0 || corpus.Edit.File == "" {
		t.Fatal("incomplete method reference corpus")
	}
	return corpus
}

func TestMethodReferenceCorpus(t *testing.T) {
	corpus := loadMethodCorpus(t)
	root, engine := declarationTestIndex(t)
	writeDeclarationFixture(t, root, "go.mod", "module "+corpus.Module+"\n\ngo "+corpus.GoVersion+"\n")
	for name, source := range corpus.Sources {
		writeDeclarationFixture(t, root, name, source)
	}
	attached, err := engine.Attach(t.Context(), "method-corpus", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range corpus.Queries {
		t.Run(query.Name, func(t *testing.T) {
			if query.Baseline != "complete" && query.Baseline != "refused" {
				t.Fatalf("invalid baseline outcome %q", query.Baseline)
			}
			if query.Candidate != "complete" && query.Candidate != "refused" {
				t.Fatalf("invalid candidate outcome %q", query.Candidate)
			}
			source, ok := corpus.Sources[query.File]
			if !ok {
				t.Fatalf("source %q is not in the corpus", query.File)
			}
			anchor := strings.Index(source, query.Anchor)
			token := strings.Index(query.Anchor, query.Token)
			if anchor < 0 || token < 0 {
				t.Fatalf("cannot locate %q / %q", query.Anchor, query.Token)
			}
			result, err := engine.Lookup(t.Context(), Query{
				Checkout: attached.Checkout, Generation: attached.Generation,
				File: query.File, Offset: anchor + token, IncludeDeclaration: true,
			}, true)
			switch query.Candidate {
			case "complete":
				if err != nil {
					t.Fatal(err)
				}
				if len(result.Locations) != query.ExpectedLocations {
					t.Fatalf("locations = %+v, want %d", result.Locations, query.ExpectedLocations)
				}
			case "refused":
				if query.RefusalReason == "" || query.ExpectedLocations != 0 {
					t.Fatal("a refused query needs a refusal reason and no location count")
				}
				if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), query.RefusalReason) {
					t.Fatalf("refusal = %v, want reason %q", err, query.RefusalReason)
				}
			}
		})
	}
}
