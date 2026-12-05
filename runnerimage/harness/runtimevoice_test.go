package harness

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// The harness adds a message to the conversation in three places only: the
// person's prompt and the runner's last ask (prompt), what was sent while a
// turn was under way (steered), and its own messages (say), which carry the
// runtime's mark. A user entry written anywhere else fails here, so a new
// kind of message goes through say or is placed as the person's on purpose.
func TestEveryMessageTheHarnessAddsGoesThroughItsPlaces(t *testing.T) {
	places := map[string]int{"prompt": 0, "steered": 0, "say": 0}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !userEntry(lit) {
					return true
				}
				if _, ok := places[fn.Name.Name]; !ok {
					t.Errorf("%s: %s adds a user entry outside prompt, steered and say", fset.Position(lit.Pos()), fn.Name.Name)
					return true
				}
				places[fn.Name.Name]++
				return true
			})
		}
	}
	for place, n := range places {
		if n == 0 {
			t.Errorf("%s adds no user entry: the places have moved, and this test with them", place)
		}
	}
}

// userEntry reports whether lit is a convo.Entry of the user kind.
func userEntry(lit *ast.CompositeLit) bool {
	sel, ok := lit.Type.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Entry" {
		return false
	}
	for _, e := range lit.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Kind" {
			if v, ok := kv.Value.(*ast.SelectorExpr); ok && v.Sel.Name == "KindUser" {
				return true
			}
		}
	}
	return false
}

// say marks what it adds as the runtime's, and adds only the runtime's.
func TestSayMarksTheRuntimesMessages(t *testing.T) {
	dir := t.TempDir()
	h := New(proto.Config{Version: proto.Version, SessionDir: dir, Model: proto.Model{API: proto.APIChat, Name: "m"}}, nil, nil, &strings.Builder{})
	log, _, err := convo.Open(dir, "c")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	h.log = log
	if err := h.say(convo.NoteNudge, "look elsewhere."); err != nil {
		t.Fatal(err)
	}
	if err := h.say(convo.NoteCut, runtimeNote+"say less."); err != nil {
		t.Fatal(err)
	}
	if err := h.say(convo.NoteSteer, "the person's words"); err == nil {
		t.Error("say added the person's words as the runtime's")
	}
	if err := h.say("", "a prompt"); err == nil {
		t.Error("say added a prompt as the runtime's")
	}
	var got []string
	for _, e := range log.Entries() {
		if e.Kind == convo.KindUser {
			got = append(got, e.Note+": "+e.Text)
		}
	}
	want := []string{"nudge: " + runtimeNote + "look elsewhere.", "cut: " + runtimeNote + "say less."}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the entries:\n%s", strings.Join(got, "\n"))
	}
}
