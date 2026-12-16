package semanticindex

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestOutsideCheckoutKeepsSiblingAndReplacementRoots(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	replacement := filepath.Join(base, "repo-replacement")
	roots := []string{root, filepath.Join(root, "nested"), replacement}
	if got := outsideCheckout(root, roots); !slices.Equal(got, []string{replacement}) {
		t.Fatalf("outside roots = %v, want %s", got, replacement)
	}
}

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
	if _, ok := checkoutContentDigest(root, inputs); ok {
		t.Fatal("checkout identity included an external source root")
	}
}

func TestCheckoutContentDigestIgnoresLinkedGitMarker(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	file := watch.Fingerprint{Digest: sha256.Sum256([]byte("source")), Size: 6, Mode: 0o600}
	leftGit := watch.Fingerprint{Digest: sha256.Sum256([]byte("gitdir: left")), Size: 12, Mode: 0o600}
	rightGit := watch.Fingerprint{Digest: sha256.Sum256([]byte("gitdir: right")), Size: 13, Mode: 0o600}
	leftKey, leftOK := checkoutContentDigest(left, watch.Snapshot{Entries: map[string]watch.Fingerprint{
		filepath.Join(left, "source.go"): file,
		filepath.Join(left, ".git"):      leftGit,
	}})
	rightKey, rightOK := checkoutContentDigest(right, watch.Snapshot{Entries: map[string]watch.Fingerprint{
		filepath.Join(right, "source.go"): file,
		filepath.Join(right, ".git"):      rightGit,
	}})
	if !leftOK || !rightOK || leftKey != rightKey {
		t.Fatalf("linked Git marker changed the source identity: left=%x right=%x", leftKey, rightKey)
	}
}

func TestRetainedMetadataWithLongPackageComment(t *testing.T) {
	root, engine := declarationTestIndex(t)
	engine.maxFiles, engine.maxBytes = 10_000, 32<<20
	writeDeclarationFixture(t, root, "go.mod", "module example.test/manual\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, root, "support/item.go", "package support\n\nconst Value = 2\n")
	prefix := "//go:build !excluded\n\n" + strings.Repeat("// Command manual explains its options.\n", 150) + "package main\n\n"
	const body = "func main() { println(1) }\n"
	writeDeclarationFixture(t, root, "main.go", prefix+body)
	scan := func() watch.Snapshot {
		t.Helper()
		s, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := scan()
	pub, err := engine.AttachObserved(t.Context(), "root", root, nil, before, true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	save := func(text string) Work {
		t.Helper()
		current, external, err := engine.ObserveExternal(t.Context(), pub.Checkout, pub.Generation)
		if err != nil || !current {
			t.Fatalf("external observation: current=%t error=%v", current, err)
		}
		writeDeclarationFixture(t, root, "main.go", prefix+text)
		after := scan()
		pub, err = engine.Reconcile(t.Context(), pub.Checkout, pub.Generation, before, after, external, nil,
			func(ctx context.Context, _ watch.SnapshotInputProof) error { return ctx.Err() })
		if err != nil {
			t.Fatal(err)
		}
		before = after
		return pub.Work
	}
	if w := save(body + "func another() {}\n"); w.MetadataReuses != 1 || w.MetadataJobs != 0 || w.TypeChecks != 1 {
		t.Errorf("declaration edit: reuse=%d loads=%d checks=%d", w.MetadataReuses, w.MetadataJobs, w.TypeChecks)
	}
	if w := save("import \"example.test/manual/support\"\n\nfunc main() { println(support.Value) }\n"); w.MetadataReuses != 0 || w.MetadataJobs == 0 {
		t.Errorf("import edit: reuse=%d loads=%d", w.MetadataReuses, w.MetadataJobs)
	}
}

// A link to a file that go list never looks at must not cost the package
// graph. Go embeds a regular file but skips a link, so a link that becomes an
// equal file still needs a new listing.
func TestRetainedMetadataFollowsFileLinks(t *testing.T) {
	root, engine := declarationTestIndex(t)
	engine.maxFiles, engine.maxBytes = 10_000, 32<<20
	sibling, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const source = "package linked\n\nfunc Lookup() int { return 1 }\n"
	link := func(root string) string { return filepath.Join(root, "static", "link.txt") }
	for _, root := range []string{root, sibling} {
		writeDeclarationFixture(t, root, "go.mod", "module example.test/linked\n\ngo 1.26.11\n")
		writeDeclarationFixture(t, root, "files.go", "package linked\n\nimport \"embed\"\n\n//go:embed static\nvar Files embed.FS\n")
		writeDeclarationFixture(t, root, "linked.go", source)
		if err := os.Mkdir(filepath.Join(root, "static"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeDeclarationFixture(t, root, "static/page.txt", "page")
		if err := os.Symlink("page.txt", link(root)); err != nil {
			t.Skipf("symbolic links are unavailable: %v", err)
		}
	}
	observe := func(root string) watch.Snapshot {
		t.Helper()
		inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 10_000, MaxBytes: 32 << 20, MaxRegistrations: 1})
		if err != nil {
			t.Fatal(err)
		}
		if inputs.HasAliases != (inputs.FileLink(link(root)) != "") || inputs.GoAliases {
			t.Fatalf("inventory links: aliases=%t go=%t", inputs.HasAliases, inputs.GoAliases)
		}
		return inputs
	}
	previous := observe(root)
	published, err := engine.AttachObserved(t.Context(), "root", root, nil, previous, true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	edit := func(value string) Work {
		t.Helper()
		current, external, err := engine.ObserveExternal(t.Context(), published.Checkout, published.Generation)
		if err != nil || !current {
			t.Fatalf("external observation: current=%t error=%v", current, err)
		}
		writeDeclarationFixture(t, root, "linked.go", strings.Replace(source, "return 1", "return "+value, 1))
		edited := observe(root)
		published, err = engine.Reconcile(t.Context(), published.Checkout, published.Generation, previous, edited, external, nil,
			func(ctx context.Context, _ watch.SnapshotInputProof) error { return ctx.Err() })
		if err != nil {
			t.Fatal(err)
		}
		previous = edited
		return published.Work
	}
	if work := edit("2"); work.MetadataReuses != 1 || work.MetadataJobs != 0 {
		t.Fatalf("a body edit beside a link listed the packages again: %+v", work)
	}

	replaceLink := func(root string) {
		t.Helper()
		if err := os.Remove(link(root)); err != nil {
			t.Fatal(err)
		}
		// A hard link keeps the time and identity of the file as well.
		if err := os.Link(filepath.Join(root, "static", "page.txt"), link(root)); err != nil {
			t.Fatal(err)
		}
	}
	replaceLink(root)
	// Where a directory has no reuse identity, only the link itself differs.
	if previous.SameFileLinks(observe(root)) {
		t.Fatal("inventories with a link and with a file reported the same links")
	}
	if work := edit("3"); work.MetadataReuses != 0 || work.MetadataJobs == 0 {
		t.Fatalf("a link replaced by an equal file kept the old graph: %+v", work)
	}

	writeDeclarationFixture(t, sibling, "linked.go", strings.Replace(source, "return 1", "return 3", 1))
	linked, err := engine.AttachObserved(t.Context(), "sibling", sibling, nil, observe(sibling), true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	if linked.Work.MetadataReuses != 0 || linked.Work.MetadataJobs == 0 {
		t.Fatalf("a sibling with a link reused the graph of one with a file: %+v", linked.Work)
	}
}

func TestRetainedMetadataBesideDirectoryLinks(t *testing.T) {
	root, engine := declarationTestIndex(t)
	engine.maxFiles, engine.maxBytes = 10_000, 32<<20
	writeDeclarationFixture(t, root, "go.mod", "module example.test/links\n\ngo 1.26.11\n")
	// The main package brings in the runtime and gives this checkout an
	// external input witness even before the import edit.
	const body = "package main\n\nfunc main() {}\n"
	const helper = "package helper\n\nconst Value = 1\n"
	writeDeclarationFixture(t, root, "main.go", body)
	writeDeclarationFixture(t, root, "support/item.go", helper)
	writeDeclarationFixture(t, root, "other/item.go", helper)
	alias := filepath.Join(root, "alias")
	if err := os.Symlink("support", alias); err != nil {
		t.Skipf("symbolic links are unavailable: %v", err)
	}
	opt := watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1}
	inputs, err := watch.Scan(t.Context(), opt)
	if err != nil {
		t.Fatal(err)
	}
	if !inputs.GoAliases || !inputs.CanRetainGoMetadata() {
		t.Fatal("expected a local directory link with Go sources")
	}
	pub, err := engine.AttachObserved(t.Context(), "root", root, nil, inputs, true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	save := func(file, text string, reuse bool) {
		t.Helper()
		current, external, err := engine.ObserveExternal(t.Context(), pub.Checkout, pub.Generation)
		if err != nil || !current || external.witness == nil {
			t.Fatalf("external observation: current=%t error=%v", current, err)
		}
		writeDeclarationFixture(t, root, file, text)
		next, err := watch.ScanReuse(t.Context(), opt, inputs)
		if err != nil {
			t.Fatal(err)
		}
		pub, err = engine.Reconcile(t.Context(), pub.Checkout, pub.Generation, inputs, next, external, nil,
			func(ctx context.Context, _ watch.SnapshotInputProof) error { return ctx.Err() })
		if err != nil {
			t.Fatal(err)
		}
		if w := pub.Work; (w.MetadataJobs == 0) != reuse || (w.MetadataReuses == 1) != reuse {
			t.Fatalf("%s: want reuse=%t, got reuses=%d jobs=%d", file, reuse, w.MetadataReuses, w.MetadataJobs)
		}
		inputs = next
	}
	save("main.go", body+"// unrelated\n", true)
	save("main.go", body+"func Exported() {}\n", true)
	save("support/item.go", helper+"// linked\n", false)
	save("main.go", "package main\nimport _ \"example.test/links/support\"\nfunc main() {}\n", false)
	save("main.go", body, false)
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", alias); err != nil {
		t.Fatal(err)
	}
	save("main.go", body+"// retargeted\n", false)
	save("main.go", body+"// stable again\n", true)
}
