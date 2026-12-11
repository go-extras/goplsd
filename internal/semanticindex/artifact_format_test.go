package semanticindex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"go/token"
	"go/types"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

const goldenArtifactPath = "testdata/artifact-format-v6.hex"

// goldenArtifact uses every field of the format. Its payload is fixed by
// goldenArtifactPath.
func goldenArtifact(t *testing.T) *artifact {
	t.Helper()
	const (
		reader = "example.test/fixture\x00object\x00Reader"
		read   = "example.test/fixture\x00method\x00Reader.Read"
		item   = "example.test/fixture\x00method\x00Item.Read"
		local  = "example.test/fixture\x00local\x00a.go:5:20"
		use    = "example.test/fixture\x00object\x00Use"
	)
	span := func(file string, line, start, end int) Span {
		return Span{File: file, StartLine: line, StartColumn: start, EndLine: line, EndColumn: end}
	}
	shared := &methodDescriptor{id: "Read", fingerprint: "func() int"}
	tricky := &methodDescriptor{id: "Apply", fingerprint: "func(T)", tricky: true, refusal: methodGenericFunctionSignature}
	iface := &receiverMethodSet{methods: []*methodDescriptor{tricky, shared}, isInterface: true, searchCandidate: true}
	concrete := &receiverMethodSet{methods: []*methodDescriptor{shared}, refusal: methodLocalNamedType}
	anonymous := &receiverMethodSet{methods: []*methodDescriptor{tricky, shared}, isInterface: true}
	external := &receiverMethodSet{methods: []*methodDescriptor{shared}, isInterface: true, searchCandidate: true}
	buffer := &receiverMethodSet{methods: []*methodDescriptor{tricky, shared}, searchCandidate: true, refusal: methodConstraintInterface}
	typeParameter := &receiverMethodSet{methods: []*methodDescriptor{shared}, isInterface: true, searchCandidate: true, localOnly: true}
	plain := &plainFacts{
		byFile: map[string][]occurrence{
			"a.go": {
				{symbol: reader, start: 5, end: 11, supported: true},
				{symbol: "", start: 20, end: 24},
				{symbol: read, start: 30, end: 34, supported: true, instantiated: true},
			},
			"b.go": {{symbol: use, start: 1, end: 4, supported: true}},
		},
		defs: map[string]Span{reader: span("a.go", 1, 6, 12), use: span("b.go", 3, 1, 4)},
		refs: map[string][]Span{
			reader: {span("b.go", 9, 2, 8), span("a.go", 1, 6, 12), span("a.go", 4, 10, 16)},
			read:   {span("a.go", 2, 3, 7)},
		},
		definitionOverrides: map[string]map[int]string{"a.go": {30: item}},
		methods: methodIndex{
			facts: []methodFact{
				{symbol: item, descriptor: shared, receiver: concrete},
				{symbol: read, descriptor: shared, receiver: iface},
			},
			memberships: []methodFact{
				{symbol: local, descriptor: shared, receiver: typeParameter},
				{symbol: item, descriptor: shared, receiver: concrete},
			},
			anonymousUses: []methodFact{
				{symbol: "", descriptor: tricky, receiver: anonymous},
				{symbol: read, descriptor: shared, receiver: anonymous},
			},
			externalUses: []methodFact{
				{symbol: "", descriptor: tricky, receiver: iface},
				{symbol: "example.test/dependency\x00object\x00Reader.M0", descriptor: shared, receiver: external},
			},
			concreteUses: []methodFact{
				{symbol: "", descriptor: tricky, receiver: buffer},
				{symbol: "example.test/dependency\x00object\x00Buffer.M0", descriptor: shared, receiver: buffer},
			},
		},
	}
	dense, err := pack(plain, true)
	if err != nil {
		t.Fatal(err)
	}
	return &artifact{
		key: "key-1", local: "local-1", importerKey: "importer-1", sourceExports: true,
		compilerExport: "/cache/export-1", exports: []byte("export data"), facts: dense,
		headers: map[string]watch.GoHeader{
			"b.go": {Bytes: 40, Digest: sha256.Sum256([]byte("b"))},
			"a.go": {Bytes: 0},
		},
		dependency: &dependencySource{
			dir: "/mod/example.test/dependency@v1.0.0",
			module: &module{Path: "example.test/dependency", Version: "v1.0.0", GoVersion: "1.26",
				Replace: &module{Path: "example.test/replacement", Dir: "/replacement", Main: true}},
			importMap: map[string]string{"z": "example.test/z", "a": "example.test/a"},
			files:     []dependencyFile{{name: "dependency.go", digest: sha256.Sum256([]byte("d")), size: 1234}},
		},
	}
}

func readGoldenArtifact(t *testing.T) []byte {
	t.Helper()
	text, err := os.ReadFile(goldenArtifactPath)
	if err != nil {
		t.Fatal(err)
	}
	data, err := hex.DecodeString(strings.Join(strings.Fields(string(text)), ""))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func wrapHex(data []byte) string {
	text := hex.EncodeToString(data)
	var lines []string
	for len(text) > 64 {
		lines = append(lines, text[:64])
		text = text[64:]
	}
	return strings.Join(append(lines, text), "\n") + "\n"
}

func TestArtifactFormatGoldenVector(t *testing.T) {
	want := goldenArtifact(t)
	encoded, err := encodeArtifact(want)
	if err != nil {
		t.Fatal(err)
	}
	golden := readGoldenArtifact(t)
	if !bytes.Equal(encoded, golden) {
		// A different payload is a new format version. Keep version 1
		// readable or refused, and record the new vector in its own file.
		t.Fatalf("payload differs from %s; new payload:\n%s", goldenArtifactPath, wrapHex(encoded))
	}
	got, err := decodeArtifact(golden, want.key)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded golden artifact differs:\n got %#v\nwant %#v", got, want)
	}
	again, err := encodeArtifact(goldenArtifact(t))
	if err != nil || !bytes.Equal(again, golden) {
		t.Fatalf("a second encoding differs: %v", err)
	}
}

func resign(body []byte) []byte {
	sum := sha256.Sum256(body)
	return append(slices.Clone(body), sum[:]...)
}

func TestArtifactFormatRefusesDamagedPayloads(t *testing.T) {
	golden := readGoldenArtifact(t)
	const key = "key-1"
	refused := func(name string, data []byte, want error) {
		t.Helper()
		got, err := decodeArtifact(data, key)
		if got != nil || !errors.Is(err, want) {
			t.Fatalf("%s: decode = %v, %v; want %v", name, got != nil, err, want)
		}
	}
	versionAt := len(artifactMagic)
	for i := range golden {
		damaged := slices.Clone(golden)
		damaged[i] ^= 1 << (i % 8)
		want := errArtifactCorrupt
		if i == versionAt || i == versionAt+1 {
			want = errArtifactVersion
		}
		refused("flipped byte", damaged, want)
	}
	for length := range golden {
		refused("truncated payload", golden[:length], errArtifactCorrupt)
	}
	refused("appended byte", append(slices.Clone(golden), 0), errArtifactCorrupt)
	if got, err := decodeArtifact(golden, "key-2"); got != nil || !errors.Is(err, errArtifactCorrupt) {
		t.Fatalf("payload of another key = %v, %v", got != nil, err)
	}

	body := golden[:len(golden)-sha256.Size]
	for _, version := range []uint16{0, 1, 2, 3, 4, 5, 0xffff} {
		future := slices.Clone(body)
		binary.LittleEndian.PutUint16(future[versionAt:], version)
		refused("another version", resign(future), errArtifactVersion)
		// A version is refused before its length or checksum is read.
		refused("short payload of another version", future[:artifactHeaderSize], errArtifactVersion)
	}
	// A valid checksum does not make a malformed body acceptable.
	refused("trailing body byte", resign(append(slices.Clone(body), 0)), errArtifactCorrupt)
	refused("missing body byte", resign(body[:len(body)-1]), errArtifactCorrupt)
}

func TestArtifactFormatRefusesInvalidReceiverMethodOrder(t *testing.T) {
	for _, name := range []string{"unsorted", "duplicate"} {
		t.Run(name, func(t *testing.T) {
			value := goldenArtifact(t)
			methods := denseOf(t, value).methods.facts[1].receiver.methods
			if name == "unsorted" {
				slices.Reverse(methods)
			} else {
				methods[1] = methods[0]
			}
			data, err := encodeArtifact(value)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := decodeArtifact(data, value.key); got != nil || !errors.Is(err, errArtifactCorrupt) {
				t.Fatalf("decode with %s method IDs = %v, %v; want corrupt artifact", name, got != nil, err)
			}
		})
	}
}

// A query finds uses by binary search on the method ID.
func TestArtifactFormatRefusesUnsortedUses(t *testing.T) {
	for name, uses := range map[string]func(*methodIndex) []methodFact{
		"anonymous": func(methods *methodIndex) []methodFact { return methods.anonymousUses },
		"external":  func(methods *methodIndex) []methodFact { return methods.externalUses },
		"concrete":  func(methods *methodIndex) []methodFact { return methods.concreteUses },
	} {
		t.Run(name, func(t *testing.T) {
			value := goldenArtifact(t)
			slices.Reverse(uses(&denseOf(t, value).methods))
			data, err := encodeArtifact(value)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := decodeArtifact(data, value.key); got != nil || !errors.Is(err, errArtifactCorrupt) {
				t.Fatalf("decode with unsorted %s uses = %v, %v; want corrupt artifact", name, got != nil, err)
			}
		})
	}
}

func denseOf(t *testing.T, value *artifact) *denseFacts {
	t.Helper()
	dense, ok := value.facts.(*denseFacts)
	if !ok {
		t.Fatalf("facts are %T", value.facts)
	}
	return dense
}

func TestArtifactFormatRefusesUnrepresentableArtifacts(t *testing.T) {
	plain := goldenArtifact(t)
	plain.facts = &plainFacts{}
	unencoded := goldenArtifact(t)
	denseOf(t, unencoded).encoded = false
	nested := goldenArtifact(t)
	nested.dependency.module.Replace.Replace = &module{Path: "example.test/nested"}
	negative := goldenArtifact(t)
	negative.dependency.files[0].size = -1
	incomplete := goldenArtifact(t)
	denseOf(t, incomplete).methods.facts[0].receiver = nil
	for name, value := range map[string]*artifact{
		"plain facts": plain, "unencoded postings": unencoded, "nested replacement": nested,
		"negative size": negative, "incomplete method fact": incomplete,
	} {
		if data, err := encodeArtifact(value); data != nil || !errors.Is(err, errArtifactLayout) {
			t.Errorf("%s: encode = %d bytes, %v", name, len(data), err)
		}
	}
}

func roundTripArtifact(t *testing.T, name string, value *artifact) {
	t.Helper()
	data, err := encodeArtifact(value)
	if err != nil {
		t.Fatalf("%s: encode: %v", name, err)
	}
	got, err := decodeArtifact(data, value.key)
	if err != nil {
		t.Fatalf("%s: decode: %v", name, err)
	}
	if !reflect.DeepEqual(got, value) {
		t.Fatalf("%s: restored artifact differs:\n got %#v\nwant %#v", name, got, value)
	}
}

const artifactFormatFixture = `package fixture

type Reader interface{ Read() int }

type Item struct{ Value int }

func (item Item) Read() int { return item.Value }

func ReadGeneric[T Reader](value T) int { return value.Read() }

type Alias = Item

type Box[T any] struct{ Value T }

func (box Box[T]) Get() T { return box.Value }

type Getter[T any] interface{ Get() T }

type Wrapper struct {
	Item
	Reader
}

func Use(reader Reader, box Box[int], alias Alias) int {
	var getter Getter[int] = box
	switch value := reader.(type) {
	case Item:
		return value.Read() + getter.Get() + alias.Value
	}
	return Wrapper{}.Item.Read()
}

func ReadAnonymous(direct interface{ Read() int }) int { return direct.Read() }

func Message(err error) string { return err.Error() }
`

func TestArtifactFormatRoundTripsCheckedPackages(t *testing.T) {
	batch := &packageBatch{
		fset: token.NewFileSet(), packages: make(map[string]*types.Package),
		artifacts: make(map[string]*artifact), stats: &Work{StageNanos: make(map[string]int64)},
		layout: "postings",
	}
	payload, err := batch.check(packageVersion{
		key:     "fixture-key",
		input:   packageInput{Name: "fixture", ImportPath: "fixture"},
		sources: []source{{name: "fixture.go", data: []byte(artifactFormatFixture)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dense, ok := payload.facts.(*denseFacts)
	if !ok || len(dense.methods.facts) == 0 || len(dense.methods.memberships) == 0 ||
		len(dense.methods.anonymousUses) == 0 || len(dense.methods.externalUses) == 0 || len(dense.postings) == 0 {
		t.Fatalf("fixture does not exercise methods and references: %#v", payload.facts)
	}
	if !slices.ContainsFunc(dense.methods.memberships, func(fact methodFact) bool { return fact.receiver.localOnly }) {
		t.Fatal("fixture does not exercise a type parameter receiver")
	}
	roundTripArtifact(t, "checked package", payload)
}

// An attached module yields the artifacts the product stores: workspace
// packages with facts, and dependencies read from compiler export data.
func TestArtifactFormatRoundTripsAttachedModule(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	index := New(Config{
		GoExecutable: goExe, BuildKey: "fixture",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GO111MODULE=on", "GOWORK=off",
			"GOFLAGS=-mod=readonly", "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off"),
		Reuse: true, Layout: "postings",
	})
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod": "module example.test/fixture\n\ngo 1.26.11\n",
		"fixture.go": strings.Replace(artifactFormatFixture, "package fixture\n", "package fixture\n\nimport \"strings\"\n\nvar _ = strings.ToUpper\n\n"+
			"type Measured interface{ Len() int }\n\n"+
			"func Lengths(m Measured, b *strings.Builder) int { return m.Len() + b.Len() }\n", 1),
		"inner/inner.go": "package inner\n\nimport \"example.test/fixture\"\n\n" +
			"func Use(item fixture.Item) int { return fixture.Use(item, fixture.Box[int]{}, item) }\n",
	}
	for name, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	buildDependencies(t, index.environment, dir)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if _, err := index.Attach(ctx, "fixture", dir, nil); err != nil {
		t.Fatal(err)
	}
	index.mu.RLock()
	artifacts := maps.Clone(index.artifacts)
	index.mu.RUnlock()
	var facts, compiled, imported, concrete int
	for _, key := range slices.Sorted(maps.Keys(artifacts)) {
		value := artifacts[key]
		if value.facts != nil {
			facts++
			concrete += len(denseOf(t, value).methods.concreteUses)
		}
		if value.compilerExport != "" {
			compiled++
		}
		if value.importerKey != value.key {
			imported++
		}
		roundTripArtifact(t, key, value)
	}
	// Dependency sources need an observed external inventory; the golden
	// vector covers them.
	if facts < 2 || compiled == 0 || imported == 0 || concrete != 1 {
		t.Fatalf("attached module produced %d artifacts: %d with facts, %d from compiler export, %d with importer keys, %d concrete uses",
			len(artifacts), facts, compiled, imported, concrete)
	}
}

func FuzzParseArtifact(f *testing.F) {
	golden, err := os.ReadFile(goldenArtifactPath)
	if err != nil {
		f.Fatal(err)
	}
	data, err := hex.DecodeString(strings.Join(strings.Fields(string(golden)), ""))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(data[:len(data)-sha256.Size])
	f.Add([]byte(artifactMagic + "\x01\x00"))
	f.Fuzz(func(t *testing.T, body []byte) {
		// Sign the input so the fuzzer reaches the structural checks.
		got, err := parseArtifact(resign(body))
		if err != nil {
			if !errors.Is(err, errArtifactCorrupt) && !errors.Is(err, errArtifactVersion) {
				t.Fatalf("unclassified error: %v", err)
			}
			return
		}
		encoded, err := encodeArtifact(got)
		if err != nil {
			t.Fatalf("accepted payload cannot be encoded: %v", err)
		}
		again, err := parseArtifact(encoded)
		if err != nil || !reflect.DeepEqual(again, got) {
			t.Fatalf("accepted payload does not round-trip: %v", err)
		}
	})
}
