// Command worktreecache emits the path-independent lexical artifact used by
// the M3 cache experiment. It is outside the shipped command and release.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
)

const maxSource = 1 << 20

type symbol struct {
	Name   string `json:"name"`
	Offset int    `json:"offset"`
}

func extract(source []byte) ([]symbol, error) {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, "input.go", source, parser.SkipObjectResolution|parser.AllErrors)
	if err != nil {
		return nil, err
	}
	result := []symbol{}
	add := func(identifier *ast.Ident) {
		if identifier.IsExported() {
			result = append(result, symbol{Name: identifier.Name, Offset: files.Position(identifier.Pos()).Offset})
		}
	}
	for _, declaration := range file.Decls {
		switch node := declaration.(type) {
		case *ast.FuncDecl:
			if node.Recv == nil {
				add(node.Name)
			}
		case *ast.GenDecl:
			for _, spec := range node.Specs {
				switch typed := spec.(type) {
				case *ast.TypeSpec:
					add(typed.Name)
				case *ast.ValueSpec:
					for _, name := range typed.Names {
						add(name)
					}
				}
			}
		}
	}
	return result, nil
}

func run(input io.Reader, output io.Writer) error {
	data, err := io.ReadAll(io.LimitReader(input, maxSource+1))
	if err != nil {
		return err
	}
	if len(data) > maxSource {
		return fmt.Errorf("source exceeds %d bytes", maxSource)
	}
	symbols, err := extract(data)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(symbols)
}

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
