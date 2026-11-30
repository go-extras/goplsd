package semanticindex

import (
	"reflect"
	"slices"
	"testing"
)

func TestLayoutsPreserveCompleteFactSet(t *testing.T) {
	sameFile := Span{"p/alpha.go", 2, 5, 2, 10}
	later := Span{"p/alpha.go", 30, 3, 30, 8}
	otherFile := Span{"p/beta.go", 1, 2, 1, 7}
	base := &plainFacts{
		byFile: map[string][]occurrence{
			"p/alpha.go": {{symbol: "Alpha", start: 42, end: 47, supported: true}, {start: 67, end: 74}},
			"p/beta.go":  {{symbol: "Alpha", start: 24, end: 29, supported: true}},
		},
		defs: map[string]Span{"Alpha": sameFile},
		refs: map[string][]Span{"Alpha": {otherFile, later}},
	}
	for _, compressed := range []bool{false, true} {
		representation, err := pack(base, compressed)
		if err != nil {
			t.Fatal(err)
		}
		got, present := representation.definition("Alpha")
		if !present || got != sameFile {
			t.Fatalf("compressed=%t definition = %v, %t", compressed, got, present)
		}
		if got := representation.references("Alpha"); !slices.Equal(got, []Span{later, otherFile}) {
			t.Fatalf("compressed=%t references = %v", compressed, got)
		}
		for i := range 90 {
			want, wanted := base.lookup("p/alpha.go", i)
			got, found := representation.lookup("p/alpha.go", i)
			if !reflect.DeepEqual(got, want) || found != wanted {
				t.Fatalf("compressed=%t at byte %d: got %v %t; want %v %t", compressed, i, got, found, want, wanted)
			}
		}
	}
}

func TestLayoutRefusesOutOfRangeCoordinates(t *testing.T) {
	base := &plainFacts{
		byFile: map[string][]occurrence{"p/alpha.go": {{symbol: "Alpha", start: 2, end: 7, supported: true}}},
		defs:   map[string]Span{"Alpha": {File: "p/alpha.go", StartLine: -1}},
	}
	if _, err := pack(base, true); err == nil {
		t.Fatal("packed a negative coordinate")
	}
}
