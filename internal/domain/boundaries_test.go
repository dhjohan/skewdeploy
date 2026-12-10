package domain

import (
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

// allowedDomainImports is the closed allowlist of imports permitted in this
// package. Anything not listed here fails closed, which keeps the domain
// layer pure: no Git, Docker, database, CLI, filesystem, or network access.
var allowedDomainImports = map[string]bool{
	"cmp":           true,
	"errors":        true,
	"fmt":           true,
	"math":          true,
	"path":          true,
	"slices":        true,
	"strconv":       true,
	"strings":       true,
	"time":          true,
	"unicode":       true,
	"unicode/utf16": true,
	"unicode/utf8":  true,
}

func TestDomainImportsRemainPure(t *testing.T) {
	t.Parallel()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read domain directory: %v", err)
	}

	fset := token.NewFileSet()
	files := 0
	foundTime := false
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files++
		for _, imp := range file.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, name, err)
			}
			if !allowedDomainImports[importPath] {
				t.Fatalf("domain must not import %s in %s; allowlist it only with a written justification", importPath, name)
			}
			if importPath == "time" {
				foundTime = true
			}
		}
	}

	// Falsification cases: the boundary must observe real files and real
	// imports, otherwise it could pass by inspecting nothing.
	if files == 0 {
		t.Fatal("no domain source files were inspected")
	}
	if !foundTime {
		t.Fatal("expected the run contracts to import time; the boundary test is not observing imports")
	}
}
