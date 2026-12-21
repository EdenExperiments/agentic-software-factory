package main

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewctl_ZeroDBAndForbiddenImports(t *testing.T) {
	t.Parallel()
	forbiddenPrefixes := []string{
		"database/sql",
		"github.com/jackc/pgx",
		"github.com/riverqueue/river",
		"github.com/EdenExperiments/agentic-software-factory/internal/durable",
		"github.com/EdenExperiments/agentic-software-factory/internal/factory",
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Clean(entry.Name()), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("ParseFile %s: %v", entry.Name(), err)
		}
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			for _, bad := range forbiddenPrefixes {
				if p == bad || strings.HasPrefix(p, bad+"/") {
					t.Errorf("%s imports forbidden package %q (stateless zero-DB rule)", entry.Name(), p)
				}
			}
		}
	}
}
