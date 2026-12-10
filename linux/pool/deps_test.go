package pool

import (
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

// The package must stay free of the daemon packages and of cgo (SHARED-MODE-PLAN.md §4): both
// surfaces import it, and its tests have to run without the storage core.
func TestPackageHasNoDaemonDependency(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), e.Name(), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		files++
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if path == "C" || path == "okdisk" || strings.HasPrefix(path, "okdisk/") {
				t.Errorf("%s imports %q", e.Name(), path)
			}
		}
	}
	if files == 0 {
		t.Fatal("no source files were checked")
	}
}
