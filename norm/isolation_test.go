package norm_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestNormZeroExternalImports(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read norm dir: %v", err)
	}

	fset := token.NewFileSet()
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		filePath := filepath.Join(".", name)
		parsed, err := parser.ParseFile(fset, filePath, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", filePath, err)
		}
		for _, imp := range parsed.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, filePath, err)
			}
			if strings.Contains(importPath, ".") {
				t.Errorf("%s imports non-stdlib package %q", filePath, importPath)
			}
			if importPath == "database/sql" || strings.HasPrefix(importPath, "database/sql/") {
				t.Errorf("%s must not import %q", filePath, importPath)
			}
		}
	}

	if checked == 0 {
		t.Fatal("expected at least one non-test .go file in norm/")
	}
}
