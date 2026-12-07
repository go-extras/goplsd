package semanticindex

import (
	"bytes"
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"math/big"
	"strings"

	"golang.org/x/tools/go/gcexportdata"
)

// gcexportdata's indexed writer represents floats as binary numbers. As a
// result, even an exact dyadic rational becomes a different representation
// after decoding. Operations on a binary float round where the same
// operations on a rational can stay exact. Preserve the representation of
// exported untyped numeric constants next to the standard export.
const exactExportPrefix = 'r'

const (
	exactInteger = iota + 1
	exactFraction
	exactBinaryFloat
)

// The current Go toolchain uses 512-bit floats and keeps rationals whose
// components fit under 4096 bits. Bound individual numeric decoder inputs
// before parsing. The artifact budget separately bounds the whole export.
const (
	maxExactNumberText = 4096
	maxExactFloatPrec  = 4096
)

func writeLocalExport(out *bytes.Buffer, fset *token.FileSet, pkg *types.Package) error {
	var bindings artifactWriter
	var count int
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		obj, ok := scope.Lookup(name).(*types.Const)
		if !ok || !obj.Exported() || obj.Type() != types.Typ[types.UntypedFloat] && obj.Type() != types.Typ[types.UntypedComplex] {
			continue
		}
		pos := fset.PositionFor(obj.Pos(), false)
		bindings.putString(name)
		bindings.putString(pos.Filename)
		bindings.putInt(int64(pos.Line))
		bindings.putInt(int64(pos.Column))
		isComplex := obj.Type() == types.Typ[types.UntypedComplex]
		bindings.putBool(isComplex)
		bindings.putExactScalar(constant.Real(obj.Val()))
		if isComplex {
			bindings.putExactScalar(constant.Imag(obj.Val()))
		}
		count++
	}
	if bindings.err != nil {
		return bindings.err
	}
	if count != 0 {
		header := artifactWriter{buf: []byte{exactExportPrefix}}
		header.putString(pkg.Name())
		header.putLength(count)
		out.Write(header.buf)
		out.Write(bindings.buf)
	}
	return gcexportdata.Write(out, fset, pkg)
}

func (w *artifactWriter) putExactScalar(value constant.Value) {
	var text string
	switch n := constant.Val(value).(type) {
	case int64, *big.Int:
		w.putUint(exactInteger)
		text = value.ExactString()
	case *big.Rat:
		w.putUint(exactFraction)
		text = n.RatString()
	case *big.Float:
		if n.Prec() > maxExactFloatPrec {
			w.err = fmt.Errorf("%w: untyped float precision %d", errArtifactLayout, n.Prec())
			return
		}
		w.putUint(exactBinaryFloat)
		w.putUint(uint64(n.Prec()))
		text = n.Text('p', 0)
	default:
		w.err = fmt.Errorf("%w: unexpected untyped constant kind %v", errArtifactLayout, value.Kind())
		return
	}
	if len(text) > maxExactNumberText {
		w.err = fmt.Errorf("%w: untyped constant exceeds %d bytes", errArtifactLayout, maxExactNumberText)
		return
	}
	w.putString(text)
}

func readLocalExport(data []byte, fset *token.FileSet, imports map[string]*types.Package, path string) (*types.Package, error) {
	if len(data) != 0 && data[0] == exactExportPrefix {
		r := artifactReader{data: data[1:]}
		if err := r.seedExactConstants(fset, imports, path); err != nil {
			return nil, fmt.Errorf("restore exact constants for %s: %w", path, err)
		}
		if len(r.data) == 0 || r.data[0] != 'i' {
			return nil, fmt.Errorf("restore local export for %s: %w", path, errArtifactCorrupt)
		}
		data = r.data
	}
	return gcexportdata.Read(bytes.NewReader(data), fset, imports, path)
}

func (r *artifactReader) seedExactConstants(fset *token.FileSet, imports map[string]*types.Package, path string) error {
	name := r.readString()
	count := r.readCount(7)
	pkg := imports[path]
	if r.err != nil || !token.IsIdentifier(name) || count == 0 || pkg != nil && (pkg.Name() != name || pkg.Complete()) {
		return errArtifactCorrupt
	}
	if pkg == nil {
		pkg = types.NewPackage(path, name)
		imports[path] = pkg
	}
	// The indexed reader keeps declarations already present in an incomplete
	// package. Use that same package even if a different deep export has
	// already inserted named types into its scope.
	// These positions carry the original coordinates for subsequent
	// export and diagnostics. Navigation spans come from indexed facts.
	positions := fset.AddFile(path, -1, count)
	var previous string
	for i := range count {
		symbol, file := r.readString(), r.readString()
		line, column := r.readInt(), r.readInt()
		isComplex := r.readBool()
		typ := types.Typ[types.UntypedFloat]
		// An untyped float such as real(1i) can have an integer value.
		// readExactScalar validates and preserves the numeric representation.
		value := r.readExactScalar()
		if isComplex {
			typ = types.Typ[types.UntypedComplex]
			value = constant.BinaryOp(value, token.ADD, constant.MakeImag(r.readExactScalar()))
		}
		if r.err != nil || !token.IsIdentifier(symbol) || !token.IsExported(symbol) || symbol <= previous ||
			file == "" || line == 0 || column == 0 {
			return errArtifactCorrupt
		}
		previous = symbol
		positions.AddLineColumnInfo(i, file, line, column)
		obj := types.NewConst(positions.Pos(i), pkg, symbol, typ, value)
		if pkg.Scope().Insert(obj) != nil {
			return errArtifactCorrupt
		}
	}
	return nil
}

func (r *artifactReader) readExactScalar() constant.Value {
	kind := r.readUint()
	var prec int
	if kind == exactBinaryFloat {
		prec = r.readIndex(maxExactFloatPrec + 1)
	}
	length := r.readCount(1)
	if length > maxExactNumberText {
		r.fail()
		return constant.MakeUnknown()
	}
	text := string(r.take(length))
	switch kind {
	case exactInteger:
		if n, ok := new(big.Int).SetString(text, 10); ok {
			return constant.Make(n)
		}
	case exactFraction:
		numerator, denominator, hasDenominator := strings.Cut(text, "/")
		if !hasDenominator {
			denominator = "1"
		}
		n, numOK := new(big.Int).SetString(numerator, 10)
		d, denOK := new(big.Int).SetString(denominator, 10)
		if numOK && denOK && d.Sign() > 0 {
			value := constant.Make(new(big.Rat).SetFrac(n, d))
			if _, isFraction := constant.Val(value).(*big.Rat); isFraction {
				return value
			}
		}
	case exactBinaryFloat:
		if prec != 0 && (text == "0" || strings.HasPrefix(text, "0x.") || strings.HasPrefix(text, "-0x.")) {
			if n, _, err := big.ParseFloat(text, 0, uint(prec), big.ToNearestEven); err == nil && n.Acc() == big.Exact && !n.IsInf() {
				return constant.Make(n)
			}
		}
	}
	r.fail()
	return constant.MakeUnknown()
}
