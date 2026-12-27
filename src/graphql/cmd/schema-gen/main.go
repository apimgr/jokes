package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/apimgr/jokes/src/common/apisnapshot"
)

func main() {
	check := flag.Bool("check", false, "compare a temporary generated candidate with the committed snapshot")
	source := flag.String("source", "schema.go", "code-first GraphQL schema source")
	snapshot := flag.String("snapshot", "schema.graphql", "committed generated GraphQL schema")
	output := flag.String("output", "schema.graphql", "generated GraphQL schema output path")
	flag.Parse()

	content, err := schemaSource(*source)
	if err != nil {
		fail("read code-first GraphQL schema", err)
	}
	if *check {
		tempRoot, err := apisnapshot.TempRoot()
		if err != nil {
			fail("resolve project temp root", err)
		}
		if err := apisnapshot.Compare(tempRoot, "apimgr", "jokes", *snapshot, "schema.graphql", content); err != nil {
			fail("check GraphQL snapshot", err)
		}
		return
	}
	if err := os.WriteFile(*output, content, 0o644); err != nil {
		fail("write generated GraphQL schema", err)
	}
}

func schemaSource(path string) ([]byte, error) {
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		return nil, err
	}
	for _, declaration := range file.Decls {
		group, ok := declaration.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}
		for _, rawSpec := range group.Specs {
			spec, ok := rawSpec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for index, name := range spec.Names {
				if name.Name != "Schema" || index >= len(spec.Values) {
					continue
				}
				literal, ok := spec.Values[index].(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					return nil, fmt.Errorf("schema must be a string literal")
				}
				value, err := strconv.Unquote(literal.Value)
				if err != nil {
					return nil, err
				}
				return []byte(strings.TrimSpace(value) + "\n"), nil
			}
		}
	}
	return nil, fmt.Errorf("code-first Schema constant not found in %q", filepath.Clean(path))
}

func fail(action string, err error) {
	fmt.Fprintf(os.Stderr, "%s: %v\n", action, err)
	os.Exit(1)
}
