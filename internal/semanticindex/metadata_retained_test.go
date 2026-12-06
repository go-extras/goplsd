package semanticindex

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestRetainedMetadataRoundTrip(t *testing.T) {
	input := []packageInput{{Name: "fixture", ImportPath: "example.test/fixture", Dir: "/fixture", GoFiles: []string{"fixture.go"}}}
	encoded, err := retainMetadata(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) == 0 {
		t.Fatal("package graph was not retained")
	}
	reader, err := gzip.NewReader(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodePackageOrder(reader)
	if closeErr := reader.Close(); err == nil {
		err = closeErr
	}
	if err != nil || len(decoded) != 1 || decoded[0].ImportPath != input[0].ImportPath {
		t.Fatalf("round trip = %+v, %v", decoded, err)
	}
}

func TestObservedSiblingReusesRebasedGraphWithoutGoList(t *testing.T) {
	left, engine := declarationTestIndex(t)
	engine.maxFiles, engine.maxBytes = 10_000, 32<<20
	right, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const declaration = "module example.test/sibling\n\ngo 1.26.11\n"
	const source = "package sibling\nfunc Lookup() int { return 1 }\nfunc Use() int { return Lookup() }\n"
	for _, root := range []string{left, right} {
		writeDeclarationFixture(t, root, "go.mod", declaration)
		writeDeclarationFixture(t, root, "sibling.go", source)
	}
	observe := func(root string) watch.Snapshot {
		t.Helper()
		inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 10_000, MaxBytes: 32 << 20, MaxRegistrations: 1})
		if err != nil {
			t.Fatal(err)
		}
		return inputs
	}
	first, err := engine.AttachObserved(t.Context(), "left", left, nil, observe(left), true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := engine.AttachObserved(t.Context(), "right", right, nil, observe(right), true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	if second.Work.MetadataJobs != 0 || second.Work.MetadataReuses != 1 || second.Work.TypeChecks != 0 || second.Work.Misses != 0 {
		t.Fatalf("identical sibling did not reuse the retained graph: first=%+v second=%+v", first.Work, second.Work)
	}
	query := Query{Checkout: second.Checkout, Generation: second.Generation, File: "sibling.go", Offset: strings.LastIndex(source, "Lookup")}
	result, err := engine.Lookup(t.Context(), query, false)
	if err != nil || len(result.Locations) != 1 || result.Locations[0].StartLine != 1 {
		t.Fatalf("rebased sibling lookup: result=%+v error=%v", result, err)
	}

	different, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, different, "go.mod", declaration)
	writeDeclarationFixture(t, different, "sibling.go", strings.Replace(source, "return 1", "return 2", 1))
	changed, err := engine.AttachObserved(t.Context(), "different", different, nil, observe(different), true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	if changed.Work.MetadataJobs == 0 || changed.Work.MetadataReuses != 0 {
		t.Fatalf("different sibling reused an unrelated graph: %+v", changed.Work)
	}
}

func TestCheckoutContentDigestRejectsInputsOutsideRoot(t *testing.T) {
	root := t.TempDir()
	externalRoot := t.TempDir()
	external := filepath.Join(externalRoot, "outside.go")
	if err := os.WriteFile(external, []byte("package outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root, externalRoot}, MaxFiles: 10, MaxBytes: 1 << 20, MaxRegistrations: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := checkoutContentDigest(root, inputs.Entries); ok {
		t.Fatal("checkout identity included an external source root")
	}
}

func TestCheckoutContentDigestIgnoresLinkedGitMarker(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	file := watch.Fingerprint{Digest: sha256.Sum256([]byte("source")), Size: 6, Mode: 0o600}
	leftGit := watch.Fingerprint{Digest: sha256.Sum256([]byte("gitdir: left")), Size: 12, Mode: 0o600}
	rightGit := watch.Fingerprint{Digest: sha256.Sum256([]byte("gitdir: right")), Size: 13, Mode: 0o600}
	leftKey, leftOK := checkoutContentDigest(left, map[string]watch.Fingerprint{
		filepath.Join(left, "source.go"): file,
		filepath.Join(left, ".git"):      leftGit,
	})
	rightKey, rightOK := checkoutContentDigest(right, map[string]watch.Fingerprint{
		filepath.Join(right, "source.go"): file,
		filepath.Join(right, ".git"):      rightGit,
	})
	if !leftOK || !rightOK || leftKey != rightKey {
		t.Fatalf("linked Git marker changed the source identity: left=%x right=%x", leftKey, rightKey)
	}
}
