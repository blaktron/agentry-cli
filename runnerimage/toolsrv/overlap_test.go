package toolsrv

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// declaredTools reads the server's tool names from its source: every constant
// named Tool... with a string value, so a tool added anywhere in the package
// is found.
func declaredTools(t *testing.T) map[string]string {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	names := map[string]string{}
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, id := range vs.Names {
					if !strings.HasPrefix(id.Name, "Tool") || i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					value, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					names[id.Name] = value
				}
			}
		}
	}
	return names
}

// Every tool either may overlap others or runs alone, so a new tool is
// classed where it is written.
func TestEveryToolIsClassedAsOverlappingOrAlone(t *testing.T) {
	names := declaredTools(t)
	if len(names) < len(overlapping)+len(alone) {
		t.Fatalf("read %d tool names from the source, fewer than are classed", len(names))
	}
	values := map[string]bool{}
	for constant, name := range names {
		values[name] = true
		switch {
		case overlapping[name] && alone[name]:
			t.Errorf("%s (%s) both overlaps and runs alone", constant, name)
		case !overlapping[name] && !alone[name]:
			t.Errorf("%s (%s) is not classed: add it to overlapping if it only reads, else to alone", constant, name)
		}
	}
	for _, list := range []map[string]bool{overlapping, alone} {
		for name := range list {
			if !values[name] {
				t.Errorf("%q is classed but is no tool of the server", name)
			}
		}
	}
}

func TestOverlappingIsSortedAndHoldsNoToolThatWrites(t *testing.T) {
	got := Overlapping()
	if !slices.IsSorted(got) || len(got) != len(overlapping) {
		t.Fatalf("Overlapping() = %v", got)
	}
	// Each of these writes a file, keeps state for its own call, or runs a
	// program.
	for _, name := range []string{ToolFSWrite, ToolScratchWrite, ToolRunCommand, ToolWriteReport, ToolChecklist, ToolFetch, ToolViewReference, ToolTakePicture, ToolExportPDF, ToolStopBackground} {
		if slices.Contains(got, name) {
			t.Errorf("%s may overlap", name)
		}
	}
}
