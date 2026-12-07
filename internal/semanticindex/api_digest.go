package semanticindex

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"io"
	"math/big"
)

// writeAPI writes a canonical form of what an importer can observe of a
// checked package: its name, its exported objects, and every unexported type
// of the package that they reach, with all methods. Positions do not count.
//
// Export data cannot serve here. Its writer shares an unnamed type by the
// identity of its types.Type value, so two variables of type []int encode
// differently when their types come from two restored packages than when
// they come from one checked package. This form writes unnamed types in full
// and names a type of another package only by its path and name. Those
// packages' own changes reach the importers through the dependency keys in
// the importer key.
func writeAPI(out io.Writer, pkg *types.Package) error {
	w := apiWriter{
		pkg:     pkg,
		out:     bufio.NewWriter(out),
		written: make(map[*types.TypeName]bool),
		queued:  make(map[*types.TypeName]bool),
		inLocal: make(map[*types.TypeName]bool),
	}
	w.string(pkg.Name())
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		if token.IsExported(name) {
			w.object(scope.Lookup(name))
		}
	}
	for len(w.pending) != 0 {
		name := w.pending[0]
		w.pending = w.pending[1:]
		w.object(name)
	}
	if w.err != nil {
		return w.err
	}
	return w.out.Flush()
}

type apiWriter struct {
	pkg *types.Package
	out *bufio.Writer
	err error
	// written and queued hold the package's own types, declared once.
	written map[*types.TypeName]bool
	queued  map[*types.TypeName]bool
	pending []*types.TypeName
	// inLocal guards a type declared in a function body against its own
	// recursion; such a type is written in full where it is used.
	inLocal map[*types.TypeName]bool
	scratch [binary.MaxVarintLen64]byte
}

func (w *apiWriter) tag(b byte) {
	if w.err == nil {
		w.err = w.out.WriteByte(b)
	}
}

func (w *apiWriter) int(n int64) {
	if w.err == nil {
		_, w.err = w.out.Write(binary.AppendVarint(w.scratch[:0], n))
	}
}

func (w *apiWriter) bool(b bool) {
	if b {
		w.tag(1)
	} else {
		w.tag(0)
	}
}

func (w *apiWriter) string(s string) {
	w.int(int64(len(s)))
	if w.err == nil {
		_, w.err = w.out.WriteString(s)
	}
}

func (w *apiWriter) object(obj types.Object) {
	switch obj := obj.(type) {
	case *types.Const:
		w.tag('C')
		w.string(obj.Name())
		w.typ(obj.Type())
		w.constant(obj.Type(), obj.Val())
	case *types.Var:
		w.tag('V')
		w.string(obj.Name())
		w.typ(obj.Type())
	case *types.Func:
		w.tag('F')
		w.string(obj.Name())
		w.signature(obj.Signature())
	case *types.TypeName:
		if w.written[obj] {
			return
		}
		w.written[obj] = true
		w.declaration(obj)
	default:
		w.err = cmpErr(w.err, fmt.Errorf("unexpected package-level %T %s", obj, obj.Name()))
	}
}

func (w *apiWriter) declaration(obj *types.TypeName) {
	switch t := obj.Type().(type) {
	case *types.Alias:
		w.tag('A')
		w.string(obj.Name())
		w.typeParams(t.TypeParams())
		w.typ(t.Rhs())
	case *types.Named:
		if obj.IsAlias() {
			// An alias to a named type without materialized aliases.
			w.tag('a')
			w.string(obj.Name())
			w.typ(t)
			return
		}
		w.tag('T')
		w.string(obj.Name())
		w.typeParams(t.TypeParams())
		w.typ(t.Underlying())
		w.int(int64(t.NumMethods()))
		for method := range t.Methods() {
			w.string(method.Name())
			w.signature(method.Signature())
		}
	default:
		// An alias to an unnamed type without materialized aliases.
		w.tag('a')
		w.string(obj.Name())
		w.typ(t)
	}
}

func (w *apiWriter) signature(sig *types.Signature) {
	if recv := sig.Recv(); recv != nil {
		_, pointer := recv.Type().(*types.Pointer)
		w.bool(pointer)
		w.typeParams(sig.RecvTypeParams())
	}
	w.typeParams(sig.TypeParams())
	w.tuple(sig.Params())
	w.tuple(sig.Results())
	w.bool(sig.Variadic())
}

func (w *apiWriter) tuple(tuple *types.Tuple) {
	w.int(int64(tuple.Len()))
	for v := range tuple.Variables() {
		w.string(v.Name())
		w.typ(v.Type())
	}
}

func (w *apiWriter) typeParams(list *types.TypeParamList) {
	w.int(int64(list.Len()))
	for param := range list.TypeParams() {
		w.string(param.Obj().Name())
		w.typ(param.Constraint())
	}
}

func (w *apiWriter) typeArgs(list *types.TypeList) {
	w.int(int64(list.Len()))
	for arg := range list.Types() {
		w.typ(arg)
	}
}

func (w *apiWriter) typ(t types.Type) {
	switch t := t.(type) {
	case nil:
		w.tag('n')
	case *types.Basic:
		w.tag('b')
		w.int(int64(t.Kind()))
	case *types.Pointer:
		w.tag('*')
		w.typ(t.Elem())
	case *types.Slice:
		w.tag('[')
		w.typ(t.Elem())
	case *types.Array:
		w.tag('a')
		w.int(t.Len())
		w.typ(t.Elem())
	case *types.Map:
		w.tag('m')
		w.typ(t.Key())
		w.typ(t.Elem())
	case *types.Chan:
		w.tag('c')
		w.int(int64(t.Dir()))
		w.typ(t.Elem())
	case *types.Struct:
		w.tag('s')
		w.int(int64(t.NumFields()))
		for i := range t.NumFields() {
			field := t.Field(i)
			w.member(field)
			w.bool(field.Embedded())
			w.string(t.Tag(i))
			w.typ(field.Type())
		}
	case *types.Signature:
		w.tag('f')
		w.signature(t)
	case *types.Interface:
		w.tag('i')
		w.bool(t.IsImplicit())
		w.int(int64(t.NumExplicitMethods()))
		for method := range t.ExplicitMethods() {
			w.member(method)
			w.signature(method.Signature())
		}
		w.int(int64(t.NumEmbeddeds()))
		for embedded := range t.EmbeddedTypes() {
			w.typ(embedded)
		}
	case *types.Union:
		w.tag('u')
		w.int(int64(t.Len()))
		for term := range t.Terms() {
			w.bool(term.Tilde())
			w.typ(term.Type())
		}
	case *types.Tuple:
		w.tag('t')
		w.tuple(t)
	case *types.TypeParam:
		w.tag('p')
		w.int(int64(t.Index()))
		w.string(t.Obj().Name())
	case *types.Named:
		w.tag('N')
		w.typeName(t.Obj(), t)
		w.typeArgs(t.TypeArgs())
	case *types.Alias:
		w.tag('L')
		w.typeName(t.Obj(), t)
		w.typeArgs(t.TypeArgs())
	default:
		w.err = cmpErr(w.err, fmt.Errorf("unexpected type %T", t))
	}
}

// member writes a field or method name. An unexported name is distinct in
// each package, so its package path is part of its identity.
func (w *apiWriter) member(obj types.Object) {
	w.string(obj.Name())
	if !obj.Exported() && obj.Pkg() != nil {
		w.string(obj.Pkg().Path())
	}
}

func (w *apiWriter) typeName(obj *types.TypeName, t types.Type) {
	switch {
	case obj.Pkg() == nil:
		// error, comparable, and any.
		w.tag('u')
		w.string(obj.Name())
	case obj.Pkg() != w.pkg:
		w.tag('x')
		w.string(obj.Pkg().Path())
		w.string(obj.Name())
	case obj.Parent() == w.pkg.Scope():
		w.tag('o')
		w.string(obj.Name())
		origin := obj
		if named, ok := t.(*types.Named); ok {
			origin = named.Origin().Obj()
		}
		if !w.written[origin] && !w.queued[origin] {
			w.queued[origin] = true
			w.pending = append(w.pending, origin)
		}
	default:
		// A type declared in a function body, reachable through an inferred type.
		w.tag('l')
		w.string(obj.Name())
		if w.inLocal[obj] {
			w.tag('r')
			return
		}
		w.inLocal[obj] = true
		w.typ(t.Underlying())
		delete(w.inLocal, obj)
	}
}

// constant writes a constant's exact value. An untyped float keeps its
// representation: arithmetic on a fraction is exact and on a binary float it
// rounds, so importers can compute different results from the same value.
// A float constant computed from a restored import starts from the binary
// value in export data rather than the fraction its source gives, so its
// importers miss the store. A typed float is rounded to its type after every
// operation, so only its value counts.
func (w *apiWriter) constant(typ types.Type, value constant.Value) {
	w.int(int64(value.Kind()))
	basic, isBasic := typ.Underlying().(*types.Basic)
	typed := !isBasic || basic.Info()&types.IsUntyped == 0
	switch {
	case typed && value.Kind() == constant.Float:
		w.string(exactFloat(value))
	case typed && value.Kind() == constant.Complex:
		w.string(exactFloat(constant.Real(value)))
		w.string(exactFloat(constant.Imag(value)))
	default:
		w.string(value.ExactString())
	}
}

// exactFloat spells an exact float value one way whatever its
// representation. Checked from source, 0.1 converted to float64 is a
// fraction; read back from export data, the same value is a binary float,
// and ExactString spells the two differently.
func exactFloat(value constant.Value) string {
	switch x := constant.Val(value).(type) {
	case *big.Float:
		return dyadic(x)
	case *big.Rat:
		denominator := x.Denom()
		if denominator.BitLen()-1 == int(denominator.TrailingZeroBits()) {
			// A power of two: the numerator's bits hold the value exactly.
			return dyadic(new(big.Float).SetPrec(uint(max(x.Num().BitLen(), 1))).SetRat(x))
		}
		return x.RatString()
	default:
		return value.ExactString()
	}
}

// dyadic spells a binary float with its shortest exact mantissa.
func dyadic(x *big.Float) string {
	return new(big.Float).SetPrec(max(x.MinPrec(), 1)).Set(x).Text('p', 0)
}

func cmpErr(current, next error) error {
	if current != nil {
		return current
	}
	return next
}
