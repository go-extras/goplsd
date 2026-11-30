package semanticindex

import (
	"bytes"
	"compress/gzip"
	"testing"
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
