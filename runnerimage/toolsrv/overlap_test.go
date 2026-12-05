package toolsrv

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"sort"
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

// changesSomething names the tools that run alone because a call changes
// the run's files, its state or something outside it: each is listed
// without the read-only mark.
var changesSomething = map[string]bool{
	ToolFSWrite:        true,
	ToolScratchWrite:   true,
	ToolRunCommand:     true,
	ToolStopBackground: true,
	ToolChecklist:      true,
	ToolWriteReport:    true,
	ToolExportPDF:      true,
	ToolCropLogo:       true,
	ToolTakePicture:    true,
	ToolEndBlocked:     true,
	ToolFetch:          true,
}

// Every tool of the server carries the protocol's read-only mark, as true
// or false, and the mark agrees with the table that decides which calls
// may overlap: a tool that may overlap only reads, and a tool that runs
// alone is placed as one that only reads or one that changes something,
// so a new tool is placed where it is written.
func TestEveryToolCarriesItsReadOnlyMark(t *testing.T) {
	for name := range alone {
		if readsAlone[name] == changesSomething[name] {
			t.Errorf("%s runs alone: place it in readsAlone if it only reads, else in changesSomething", name)
		}
	}
	for name := range readsAlone {
		if !alone[name] {
			t.Errorf("%s is in readsAlone but does not run alone", name)
		}
	}
	all := everyTool(t)
	s := &server{serverState: &serverState{tools: all}, callState: &callState{}}
	for name := range all {
		s.order = append(s.order, name)
	}
	sort.Strings(s.order)
	listed, err := json.Marshal(s.toolsListResult())
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Tools []struct {
			Name        string `json:"name"`
			Annotations *struct {
				ReadOnlyHint *bool `json:"readOnlyHint"`
			} `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(listed, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != len(all) {
		t.Fatalf("%d tools listed of %d", len(res.Tools), len(all))
	}
	for _, tl := range res.Tools {
		switch {
		case tl.Annotations == nil || tl.Annotations.ReadOnlyHint == nil:
			t.Errorf("%s is listed without its read-only mark", tl.Name)
		case *tl.Annotations.ReadOnlyHint != (overlapping[tl.Name] || readsAlone[tl.Name]):
			t.Errorf("%s is listed read-only %v", tl.Name, *tl.Annotations.ReadOnlyHint)
		case *tl.Annotations.ReadOnlyHint && changesSomething[tl.Name]:
			t.Errorf("%s changes something and is listed read-only", tl.Name)
		}
	}
}
