// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license reproduced in THIRD_PARTY_NOTICES.md.

// Package methodfingerprint defines a function to [Encode] types as strings
// with the property that identical types have equal string encodings,
// in most cases. In the remaining cases (mostly involving generic
// types), the encodings can be parsed using [Parse] into [Tree] form
// and matched using [Matches].
package methodfingerprint

import (
	"fmt"
	"go/types"
	"strconv"
	"strings"
	"text/scanner"
)

// Encode returns an encoding of a [types.Type] such that, in
// most cases, Encode(x) == Encode(y) iff [types.Identical](x, y).
//
// For a minority of types, mostly involving type parameters, identity
// cannot be reduced to string comparison; these types are called
// "tricky", and are indicated by the boolean result.
//
// In general, computing identity correctly for tricky types requires
// the type checker. However, the fingerprint encoding can be parsed
// by [Parse] into a [Tree] form that permits simple matching sufficient
// to allow a type parameter to unify with any subtree; see [Matches].
//
// In the standard library, 99.8% of package-level types have a
// non-tricky method-set. The most common exceptions are due to type
// parameters.
//
// Encode is defined only for the signature types of functions
// and methods. It must not be called for "untyped" basic types, nor
// the type of a generic function.
func Encode(t types.Type) (_ string, tricky bool) { return fingerprint(t, nil) }

// EncodeWithQualifier is like [Encode], but qualifier returns the canonical
// package path used for named types, unexported fields, and unexported methods.
// It lets synthetic test variants share identities with their source package.
func EncodeWithQualifier(t types.Type, qualifier func(*types.Package) string) (_ string, tricky bool) {
	return fingerprint(t, qualifier)
}

// A Tree is a parsed form of a fingerprint for use with [Matches].
type Tree struct{ tree sexpr }

// String returns the tree in an unspecified human-readable form.
func (tree Tree) String() string {
	var out strings.Builder
	writeSexpr(&out, tree.tree)
	return out.String()
}

// Parse parses a fingerprint into tree form.
//
// The input must have been produced by [Encode] at the same source
// version; parsing is thus infallible.
func Parse(fp string) Tree {
	return Tree{parseFingerprint(fp)}
}

// Matches reports whether two fingerprint trees match, meaning that
// under some conditions (for example, particular instantiations of
// type parameters) the two types may be identical.
func Matches(x, y Tree) bool {
	var matcher Matcher
	return matcher.Match(x, y)
}

// A Matcher compares multiple pairs of method fingerprints while preserving
// type-parameter bindings between calls. Its zero value is ready for use.
// Reusing one matcher across a receiver's method set proves that every method
// is satisfied by the same receiver instantiation.
type Matcher struct {
	bindings map[typeVariable]scopedExpr
}

// Match reports whether x and y can describe identical types under the
// matcher's existing type-parameter bindings.
func (m *Matcher) Match(x, y Tree) bool {
	if m.bindings == nil {
		m.bindings = make(map[typeVariable]scopedExpr)
	}
	return m.unify(scopedExpr{side: leftFingerprint, value: x.tree},
		scopedExpr{side: rightFingerprint, value: y.tree})
}

// Fingerprint syntax
//
// The lexical syntax is essentially Lisp S-expressions:
//
//      expr = STRING | INTEGER | IDENT | '(' expr... ')'
//
// where the tokens are as defined by text/scanner.
//
// The grammar of expression forms is:
//
//      τ = IDENT                       -- named or basic type
//        | (qual STRING IDENT)         -- qualified named type
//        | (array INTEGER τ)
//        | (slice τ)
//        | (ptr τ)
//        | (chan IDENT τ)
//        | (func τ v? τ)               -- signature params, results, variadic?
//        | (map τ τ)
//        | (struct field*)
//        | (tuple τ*)
//        | (interface method*)         -- nonempty interface method set
//        | (typeparam INTEGER)
//        | (inst τ τ...)               -- instantiation of a named type
//
//  field = IDENT IDENT STRING τ        -- name, embedded?, tag, type
//  method = (method STRING τ)          -- package-qualified ID, signature

func fingerprint(t types.Type, qualifier func(*types.Package) string) (string, bool) {
	var buf strings.Builder
	tricky := false
	packagePath := func(pkg *types.Package) string {
		if pkg == nil {
			return ""
		}
		if qualifier != nil {
			if path := qualifier(pkg); path != "" {
				return path
			}
		}
		return pkg.Path()
	}
	objectID := func(pkg *types.Package, name string) string {
		if pkg == nil {
			return name
		}
		canonical := types.NewPackage(packagePath(pkg), pkg.Name())
		return types.Id(canonical, name)
	}
	var encodeType func(t types.Type)
	encodeType = func(t types.Type) {
		switch t := t.(type) {
		case *types.Alias:
			encodeType(types.Unalias(t))

		case *types.Named:
			targs := t.TypeArgs()
			if targs != nil {
				buf.WriteString("(inst ")
			}
			tname := t.Obj()
			switch {
			case tname.Pkg() != nil:
				fmt.Fprintf(&buf, "(qual %q %s)", packagePath(tname.Pkg()), tname.Name())
			case tname.Name() == "error" || tname.Name() == "comparable":
				buf.WriteString(tname.Name())
			default:
				panic(tname) // error and comparable are the only named types with no package
			}
			if targs != nil {
				for t0 := range targs.Types() {
					buf.WriteByte(' ')
					encodeType(t0)
				}
				buf.WriteString(")")
			}

		case *types.Array:
			fmt.Fprintf(&buf, "(array %d ", t.Len())
			encodeType(t.Elem())
			buf.WriteByte(')')

		case *types.Slice:
			buf.WriteString("(slice ")
			encodeType(t.Elem())
			buf.WriteByte(')')

		case *types.Pointer:
			buf.WriteString("(ptr ")
			encodeType(t.Elem())
			buf.WriteByte(')')

		case *types.Map:
			buf.WriteString("(map ")
			encodeType(t.Key())
			buf.WriteByte(' ')
			encodeType(t.Elem())
			buf.WriteByte(')')

		case *types.Chan:
			fmt.Fprintf(&buf, "(chan %d ", t.Dir())
			encodeType(t.Elem())
			buf.WriteByte(')')

		case *types.Tuple:
			buf.WriteString("(tuple")
			for v := range t.Variables() {
				buf.WriteByte(' ')
				encodeType(v.Type())
			}
			buf.WriteByte(')')

		case *types.Basic:
			// Print byte/uint8 as "byte" instead of calling
			// BasicType.String, which prints the two distinctly
			// (even though their Kinds are numerically equal).
			// Ditto for rune/int32.
			switch t.Kind() {
			case types.Byte:
				buf.WriteString("byte")
			case types.Rune:
				buf.WriteString("rune")
			case types.UnsafePointer:
				buf.WriteString(`(qual "unsafe" Pointer)`)
			default:
				if t.Info()&types.IsUntyped != 0 {
					panic("fingerprint of untyped type")
				}
				buf.WriteString(t.String())
			}

		case *types.Signature:
			buf.WriteString("(func ")
			encodeType(t.Params())
			if t.Variadic() {
				buf.WriteString(" v")
			}
			buf.WriteByte(' ')
			encodeType(t.Results())
			buf.WriteByte(')')

		case *types.Struct:
			// Non-empty unnamed struct types in method
			// signatures are vanishingly rare.
			buf.WriteString("(struct")
			for i := range t.NumFields() {
				f := t.Field(i)
				name := f.Name()
				if !f.Exported() {
					name = fmt.Sprintf("(qual %q %s)", packagePath(f.Pkg()), name)
				}

				// This isn't quite right for embedded type aliases.
				// (See types.TypeString(StructType) and #44410 for context.)
				// But this is vanishingly rare.
				fmt.Fprintf(&buf, " %s %t %q ", name, f.Embedded(), t.Tag(i))
				encodeType(f.Type())
			}
			buf.WriteByte(')')

		case *types.Interface:
			t.Complete()
			if t.NumMethods() == 0 {
				buf.WriteString("any") // common case
			} else {
				// Unlike the upstream gopls candidate fingerprint, the saved-file
				// index publishes final answers directly. Preserve the complete
				// method set so distinct structural signatures cannot collide.
				buf.WriteString("(interface")
				for method := range t.Methods() {
					fmt.Fprintf(&buf, " (method %q ", objectID(method.Pkg(), method.Name()))
					encodeType(method.Signature())
					buf.WriteByte(')')
				}
				buf.WriteByte(')')
			}

		case *types.TypeParam:
			// Matching of type parameters will require
			// parsing fingerprints and unification.
			tricky = true
			fmt.Fprintf(&buf, "(%s %d)", symTypeparam, t.Index())

		default: // incl. *types.Union
			panic(t)
		}
	}

	encodeType(t)

	return buf.String(), tricky
}

// sexpr defines the representation of a fingerprint tree.
type (
	sexpr  any // = string | int | symbol | *cons | nil
	symbol string
	cons   struct{ car, cdr sexpr }
)

// parseFingerprint returns the type encoded by fp in tree form.
//
// The input must have been produced by [fingerprint] at the same
// source version; parsing is thus infallible.
func parseFingerprint(fp string) sexpr {
	var scan scanner.Scanner
	scan.Error = func(scan *scanner.Scanner, msg string) { panic(msg) }
	scan.Init(strings.NewReader(fp))

	// next scans a token and updates tok.
	var tok rune
	next := func() { tok = scan.Scan() }

	next()

	// parse parses a fingerprint and returns its tree.
	var parse func() sexpr
	parse = func() sexpr {
		if tok == '(' {
			next()         // consume '('
			var head sexpr // empty list
			tailcdr := &head
			for tok != ')' {
				cell := &cons{car: parse()}
				*tailcdr = cell
				tailcdr = &cell.cdr
			}
			next() // consume ')'
			return head
		}

		s := scan.TokenText()
		switch tok {
		case scanner.Ident:
			next() // consume IDENT
			return symbol(s)

		case scanner.Int:
			next() // consume INT
			i, err := strconv.Atoi(s)
			if err != nil {
				panic(err)
			}
			return i

		case scanner.String:
			next() // consume STRING
			s, err := strconv.Unquote(s)
			if err != nil {
				panic(err)
			}
			return s

		default:
			panic(tok)
		}
	}

	return parse()
}

// writeSexpr formats an S-expression.
// It is provided for debugging.
func writeSexpr(out *strings.Builder, x sexpr) {
	switch x := x.(type) {
	case nil:
		out.WriteString("()")
	case string:
		fmt.Fprintf(out, "%q", x)
	case int:
		fmt.Fprintf(out, "%d", x)
	case symbol:
		out.WriteString(string(x))
	case *cons:
		out.WriteString("(")
		for {
			writeSexpr(out, x.car)
			if x.cdr == nil {
				break
			} else if cdr, ok := x.cdr.(*cons); ok {
				x = cdr
				out.WriteByte(' ')
			} else {
				// Dotted list: should never happen,
				// but support it for debugging.
				out.WriteString(" . ")
				print(x.cdr)
				break
			}
		}
		out.WriteString(")")
	default:
		panic(x)
	}
}

type fingerprintSide uint8

const (
	leftFingerprint fingerprintSide = iota
	rightFingerprint
)

type typeVariable struct {
	side  fingerprintSide
	index int
}

// scopedExpr keeps the fingerprint whose type-parameter numbering applies to
// value. Bindings may point across fingerprints, so the side must travel with
// every stored subtree.
type scopedExpr struct {
	side  fingerprintSide
	value sexpr
}

func (m *Matcher) variable(value scopedExpr) (typeVariable, bool) {
	index := typeParamIndex(value.value)
	return typeVariable{side: value.side, index: index}, index >= 0
}

func (m *Matcher) resolve(value scopedExpr) (scopedExpr, bool) {
	seen := make(map[typeVariable]struct{})
	for {
		variable, ok := m.variable(value)
		if !ok {
			return value, true
		}
		if _, duplicate := seen[variable]; duplicate {
			return scopedExpr{}, false
		}
		seen[variable] = struct{}{}
		binding, bound := m.bindings[variable]
		if !bound {
			return value, true
		}
		value = binding
	}
}

func (m *Matcher) occurs(variable typeVariable, value scopedExpr) bool {
	resolved, ok := m.resolve(value)
	if !ok {
		return true
	}
	if candidate, isVariable := m.variable(resolved); isVariable {
		return candidate == variable
	}
	cell, ok := resolved.value.(*cons)
	if !ok {
		return false
	}
	return m.occurs(variable, scopedExpr{side: resolved.side, value: cell.car}) ||
		m.occurs(variable, scopedExpr{side: resolved.side, value: cell.cdr})
}

func (m *Matcher) bind(variable typeVariable, value scopedExpr) bool {
	resolved, ok := m.resolve(value)
	if !ok {
		return false
	}
	if other, isVariable := m.variable(resolved); isVariable && other == variable {
		return true
	}
	if m.occurs(variable, resolved) {
		return false
	}
	m.bindings[variable] = resolved
	return true
}

func (m *Matcher) unify(left, right scopedExpr) bool {
	var ok bool
	left, ok = m.resolve(left)
	if !ok {
		return false
	}
	right, ok = m.resolve(right)
	if !ok {
		return false
	}
	leftVariable, leftIsVariable := m.variable(left)
	rightVariable, rightIsVariable := m.variable(right)
	if leftIsVariable {
		return m.bind(leftVariable, right)
	}
	if rightIsVariable {
		return m.bind(rightVariable, left)
	}

	switch leftValue := left.value.(type) {
	case nil:
		return right.value == nil
	case string:
		rightValue, sameType := right.value.(string)
		return sameType && leftValue == rightValue
	case int:
		rightValue, sameType := right.value.(int)
		return sameType && leftValue == rightValue
	case symbol:
		rightValue, sameType := right.value.(symbol)
		return sameType && leftValue == rightValue
	case *cons:
		rightValue, sameType := right.value.(*cons)
		if !sameType {
			return false
		}
		return m.unify(scopedExpr{side: left.side, value: leftValue.car},
			scopedExpr{side: right.side, value: rightValue.car}) &&
			m.unify(scopedExpr{side: left.side, value: leftValue.cdr},
				scopedExpr{side: right.side, value: rightValue.cdr})
	default:
		panic(fmt.Sprintf("unify %T %T", left.value, right.value))
	}
}

// typeParamIndex returns the index of the type parameter,
// if x has the form "(typeparam INTEGER)", otherwise -1.
func typeParamIndex(x sexpr) int {
	list, ok := x.(*cons)
	if !ok {
		return -1
	}
	sym, ok := list.car.(symbol)
	if !ok || sym != symTypeparam {
		return -1
	}
	tail, ok := list.cdr.(*cons)
	if !ok || tail.cdr != nil {
		return -1
	}
	index, ok := tail.car.(int)
	if !ok {
		return -1
	}
	return index
}

const symTypeparam = "typeparam"
