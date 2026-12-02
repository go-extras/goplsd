// Package main studies the scope of syntax-only reference proofs in selected Go files.
package main

import (
	"go/ast"
	"go/token"
	"slices"
	"strings"
)

// A group describes a single short-declared variable in a selected, well-typed
// file. Consumers must separately establish file selection and graph health.
type group struct {
	def  *ast.Ident
	uses []*ast.Ident
}

type binding struct {
	group
	start, end token.Pos
}

func expressionUse(parent ast.Node, id *ast.Ident) bool {
	switch n := parent.(type) {
	case *ast.AssignStmt:
		return n.Tok != token.DEFINE || slices.Contains(n.Rhs, ast.Expr(id))
	case *ast.SelectorExpr:
		return n.X == id
	case *ast.CallExpr, *ast.BinaryExpr, *ast.UnaryExpr, *ast.ReturnStmt,
		*ast.ParenExpr, *ast.IndexExpr, *ast.SliceExpr, *ast.IncDecStmt,
		*ast.StarExpr, *ast.SendStmt:
		return true
	case *ast.IfStmt:
		return n.Cond == id
	case *ast.KeyValueExpr:
		// In T{x: y}, x can denote a struct field or a lexical variable.
		return n.Value == id
	default:
		return false
	}
}

// Look only at names introduced directly by a short declaration in a block.
// Reject a name on any ambiguous occurrence, including shadowing, a second
// short assignment, labels, fields, and literal keys. Distinct functions may
// freely use the same name. The proof consumes no go/types information.
func groups(file *ast.File) []group {
	for _, comments := range file.Comments {
		for _, comment := range comments.List {
			if strings.HasPrefix(comment.Text, "//line ") || strings.HasPrefix(comment.Text, "/*line ") {
				return nil
			}
		}
	}
	var out []group
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		names := make(map[string]*binding)
		for n := range ast.Preorder(fn.Body) {
			block, ok := n.(*ast.BlockStmt)
			if !ok {
				continue
			}
			for _, stmt := range block.List {
				assign, ok := stmt.(*ast.AssignStmt)
				if !ok || assign.Tok != token.DEFINE {
					continue
				}
				for _, expr := range assign.Lhs {
					id, ok := expr.(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					if _, seen := names[id.Name]; seen {
						names[id.Name] = nil
					} else {
						names[id.Name] = &binding{group: group{def: id}, start: assign.End(), end: block.End()}
					}
				}
			}
		}
		if len(names) == 0 {
			continue
		}
		ast.PreorderStack(fn, nil, func(node ast.Node, stack []ast.Node) bool {
			id, ok := node.(*ast.Ident)
			if !ok {
				return true
			}
			b := names[id.Name]
			if b == nil || id == b.def {
				return true
			}
			if id.Pos() < b.start || id.Pos() >= b.end || !expressionUse(stack[len(stack)-1], id) {
				names[id.Name] = nil
				return true
			}
			b.uses = append(b.uses, id)
			return true
		})
		for _, b := range names {
			if b != nil {
				out = append(out, b.group)
			}
		}
	}
	return out
}
