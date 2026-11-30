package semanticindex

import (
	"crypto/sha256"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestRetainedExternalInputsRoundTrip(t *testing.T) {
	inputs := watch.Snapshot{Revision: "revision", Bytes: 27, HashedBytes: 19, HasAliases: true,
		Entries: map[string]watch.Fingerprint{
			"/module/a.go": {Digest: sha256.Sum256([]byte("a")), Size: 11, Mode: 0o444},
			"/module/b.go": {Digest: sha256.Sum256([]byte("b")), Size: 16, Mode: 0o444, HeaderBytes: 7},
		}}
	data, err := retainExternalInputs(inputs)
	if err != nil || len(data) == 0 {
		t.Fatalf("retain: bytes=%d error=%v", len(data), err)
	}
	witness := &externalWitness{revision: inputs.Revision, inputBytes: inputs.Bytes,
		inputFiles: len(inputs.Entries), inputHashedBytes: inputs.HashedBytes,
		inputAliases: inputs.HasAliases, maxFiles: len(inputs.Entries)}
	restored, err := restoreExternalInputs(data, witness)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Revision != inputs.Revision || restored.Bytes != inputs.Bytes || restored.HashedBytes != inputs.HashedBytes ||
		restored.HasAliases != inputs.HasAliases || len(restored.Entries) != len(inputs.Entries) {
		t.Fatalf("restored metadata = %+v", restored)
	}
	for path, want := range inputs.Entries {
		got := restored.Entries[path]
		if got.Digest != want.Digest || got.Size != want.Size || got.Mode != want.Mode || got.HeaderBytes != want.HeaderBytes {
			t.Fatalf("restored %s = %+v, want %+v", path, got, want)
		}
	}

	data[len(data)/2] ^= 0xff
	if _, err := restoreExternalInputs(data, witness); err == nil {
		t.Fatal("corrupt retained inputs decoded successfully")
	}
}
