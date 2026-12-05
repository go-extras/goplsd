// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license reproduced in THIRD_PARTY_NOTICES.md.

package methodfingerprint

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"
)

func TestParsePreservesCompleteFingerprint(t *testing.T) {
	const fingerprint = `(func (tuple int) (tuple (slice string)))`
	if got := Parse(fingerprint).String(); got != fingerprint {
		t.Fatalf("Parse(%q).String() = %q", fingerprint, got)
	}
}

func TestEncodeWithQualifierUsesCanonicalPackageIdentity(t *testing.T) {
	const source = `package fixture
type Local struct{}
type Contract interface{ Use(Local, interface{ hidden() }) }
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{}).Check("example.test/synthetic_test", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatal(err)
	}
	method := firstMethod(t, lookupType(t, pkg, "Contract"))
	got, tricky := EncodeWithQualifier(method.Signature(), func(*types.Package) string {
		return "example.test/canonical"
	})
	if tricky {
		t.Fatal("concrete signature reported as tricky")
	}
	if !strings.Contains(got, "example.test/canonical") || strings.Contains(got, "example.test/synthetic_test") {
		t.Fatalf("fingerprint did not use the canonical package path: %q", got)
	}
}

func TestGenericSignatureMatchesInstantiation(t *testing.T) {
	const source = `package fixture
type Box[T any] struct{}
func (Box[T]) Get() T { var zero T; return zero }
type IntGetter interface{ Get() int }
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Defs: make(map[*ast.Ident]types.Object)}
	pkg, err := (&types.Config{}).Check("example.test/fixture", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	box := lookupType(t, pkg, "Box")
	getter := lookupType(t, pkg, "IntGetter")
	boxMethod := firstMethod(t, types.NewPointer(box))
	getterMethod := firstMethod(t, getter)
	boxFingerprint, boxTricky := Encode(boxMethod.Signature())
	getterFingerprint, getterTricky := Encode(getterMethod.Signature())
	if !boxTricky || getterTricky {
		t.Fatalf("tricky flags: generic=%t concrete=%t", boxTricky, getterTricky)
	}
	if !Matches(Parse(boxFingerprint), Parse(getterFingerprint)) {
		t.Fatalf("generic %q did not match concrete %q", boxFingerprint, getterFingerprint)
	}
}

func TestStructuralInterfaceSignaturesRemainDistinct(t *testing.T) {
	const source = `package fixture
type Reader interface{ Read() int }
type Writer interface{ Write() int }
type ReaderApplier interface{ Apply(interface{ Read() int }) }
type WriterApplier interface{ Apply(interface{ Write() int }) }
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{}).Check("example.test/fixture", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatal(err)
	}
	method := func(name string) *types.Func {
		return firstMethod(t, lookupType(t, pkg, name))
	}
	reader, readerTricky := Encode(method("ReaderApplier").Signature())
	writer, writerTricky := Encode(method("WriterApplier").Signature())
	if readerTricky || writerTricky {
		t.Fatalf("concrete structural signatures are tricky: reader=%t writer=%t", readerTricky, writerTricky)
	}
	if reader == writer || Matches(Parse(reader), Parse(writer)) {
		t.Fatalf("distinct structural signatures collided: reader=%q writer=%q", reader, writer)
	}
}

func TestMatchesKeepsTypeParameterScopes(t *testing.T) {
	left := Parse(`(func (tuple (typeparam 0) (typeparam 0)) (tuple))`)
	right := Parse(`(func (tuple (slice (typeparam 1)) (slice int)) (tuple))`)
	if !Matches(left, right) || !Matches(right, left) {
		t.Fatal("valid cross-scope type parameter substitution did not match")
	}
}

func TestMatchesRejectsRecursiveBindings(t *testing.T) {
	generic := Parse(`(func (tuple (typeparam 0) (slice (typeparam 0))) (tuple))`)
	cyclic := Parse(`(func (tuple (slice (typeparam 0)) (typeparam 0)) (tuple))`)
	if Matches(generic, cyclic) || Matches(cyclic, generic) {
		t.Fatal("recursive type-parameter bindings matched")
	}
	finite := Parse(`(func (tuple int (slice int)) (tuple))`)
	if !Matches(generic, finite) || !Matches(finite, generic) {
		t.Fatal("finite type-parameter binding did not match")
	}
}

func TestMatcherPreservesBindingsAcrossMethodSet(t *testing.T) {
	generic := Parse(`(func (tuple (typeparam 0)) (tuple))`)
	integer := Parse(`(func (tuple int) (tuple))`)
	text := Parse(`(func (tuple string) (tuple))`)
	var matcher Matcher
	if !matcher.Match(generic, integer) {
		t.Fatal("initial receiver binding did not match")
	}
	if matcher.Match(generic, text) {
		t.Fatal("receiver type parameter was rebound for another method")
	}
}

func lookupType(t testing.TB, pkg *types.Package, name string) types.Type {
	t.Helper()
	object := pkg.Scope().Lookup(name)
	if object == nil {
		t.Fatalf("package %s has no object %q", pkg.Path(), name)
	}
	return object.Type()
}

func firstMethod(t testing.TB, receiver types.Type) *types.Func {
	t.Helper()
	set := types.NewMethodSet(receiver)
	if set.Len() == 0 {
		t.Fatalf("type %s has no methods", receiver)
	}
	method, ok := set.At(0).Obj().(*types.Func)
	if !ok {
		t.Fatalf("first method-set object for %s has type %T", receiver, set.At(0).Obj())
	}
	return method
}
