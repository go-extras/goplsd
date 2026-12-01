package semanticindex

import "go/types"

// The deep export format in x/tools qualifies all explicit methods in an
// anonymous interface with one enclosing package. An inferred type can carry
// methods declared elsewhere. Keep that package's importer input source-based
// when encoding would change the owner. Named foreign declarations are
// handled at their own package's build step.
func needsSourceExports(pkg *types.Package) bool {
	if len(pkg.Imports()) == 0 {
		return false
	}
	type visit struct {
		typ   types.Type
		owner *types.Package
	}
	seen := make(map[visit]bool)
	var check func(types.Type, *types.Package) bool
	check = func(typ types.Type, owner *types.Package) bool {
		if owner == nil {
			owner = pkg
		}
		key := visit{typ, owner}
		if seen[key] {
			return false
		}
		seen[key] = true
		switch t := typ.(type) {
		case *types.Basic:
			return false
		case *types.Map:
			return check(t.Key(), owner) || check(t.Elem(), owner)
		case *types.Pointer:
			return check(t.Elem(), owner)
		case *types.Slice:
			return check(t.Elem(), owner)
		case *types.Array:
			return check(t.Elem(), owner)
		case *types.Chan:
			return check(t.Elem(), owner)
		case *types.Named:
			for arg := range t.TypeArgs().Types() {
				if check(arg, owner) {
					return true
				}
			}
			if t.Obj().Pkg() != pkg {
				return false
			}
			origin := t.Origin()
			if t != origin {
				return check(origin, pkg)
			}
			for param := range t.TypeParams().TypeParams() {
				if check(param, pkg) {
					return true
				}
			}
			for method := range t.Methods() {
				sig := method.Signature()
				// The deep writer encodes a named type's method receiver and
				// its type arguments in addition to the parameter/result list.
				if recv := sig.Recv(); recv != nil && check(recv.Type(), recv.Pkg()) {
					return true
				}
				for param := range sig.RecvTypeParams().TypeParams() {
					if check(param, pkg) {
						return true
					}
				}
				if check(sig, pkg) {
					return true
				}
			}
			return check(t.Underlying(), pkg)
		case *types.Alias:
			for arg := range t.TypeArgs().Types() {
				if check(arg, owner) {
					return true
				}
			}
			if t.Obj().Pkg() != pkg {
				return false
			}
			origin := t.Origin()
			if t != origin {
				return check(origin, pkg)
			}
			for param := range t.TypeParams().TypeParams() {
				if check(param, pkg) {
					return true
				}
			}
			return check(t.Rhs(), pkg)
		case *types.Signature:
			for param := range t.TypeParams().TypeParams() {
				if check(param, owner) {
					return true
				}
			}
			return check(t.Params(), owner) || check(t.Results(), owner)
		case *types.Tuple:
			for v := range t.Variables() {
				if check(v.Type(), v.Pkg()) {
					return true
				}
			}
		case *types.Struct:
			if t.NumFields() == 0 {
				return false
			}
			fieldOwner := t.Field(0).Pkg()
			if fieldOwner == nil {
				return true
			}
			for field := range t.Fields() {
				if field.Pkg() != fieldOwner || check(field.Type(), fieldOwner) {
					return true
				}
			}
		case *types.Interface:
			for method := range t.ExplicitMethods() {
				if method.Pkg() != owner || check(method.Type(), owner) {
					return true
				}
			}
			for embedded := range t.EmbeddedTypes() {
				if check(embedded, owner) {
					return true
				}
			}
		case *types.TypeParam:
			return check(t.Constraint(), t.Obj().Pkg())
		case *types.Union:
			for term := range t.Terms() {
				if check(term.Type(), owner) {
					return true
				}
			}
		default:
			return true
		}
		return false
	}
	for _, name := range pkg.Scope().Names() {
		obj := pkg.Scope().Lookup(name)
		if obj.Exported() && check(obj.Type(), pkg) {
			return true
		}
	}
	return false
}
