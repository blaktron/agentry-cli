package toolsrv

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

var updateDefinitions = flag.Bool("update", false, "rewrite the tool definitions' golden files")

// definitionPlans are the golden plans whose tool specs the compiler's
// golden files hold: each is a set of grants a run is compiled with.
var definitionPlans = []string{"puretext", "fullcaps", "fullcaps-interactive", "fullcaps-runsc"}

// toolDefinitionCeilings is the most bytes the tool definitions may take in
// each golden plan's tools/list answer, as a harness sends them to the
// model: names, descriptions and input schemas. They go
// with every request of every run, beside the System Prompt, so a
// description or a parameter added is paid for by tightening another: raise
// a ceiling only with that trade made in the same change. "every-tool" is
// each tool the server has, once.
var toolDefinitionCeilings = map[string]int{
	"puretext":             14177,
	"fullcaps":             18619,
	"fullcaps-interactive": 18619,
	"fullcaps-runsc":       18619,
	"every-tool":           38070,
}

// planDefinitions is the tools/list answer of a server under the tool spec
// a golden plan compiles to.
func planDefinitions(t *testing.T, plan string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "pkg", "runner", "compile", "testdata", "golden", plan+".gateway-toolspec.json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec Spec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		t.Fatalf("%s: %v", plan, err)
	}
	if err := validateSpec(&spec); err != nil {
		t.Fatalf("%s: %v", plan, err)
	}
	s := &server{serverState: &serverState{spec: &spec, tools: map[string]toolDef{}}, callState: &callState{}}
	s.buildTools()
	var out []map[string]any
	for _, d := range s.toolsListResult()["tools"].([]map[string]any) {
		out = append(out, modelFacing(d))
	}
	return out
}

// modelFacing is what of a tool's listing a harness sends the model: its
// name, description and input schema. The listing's annotations are the
// client's.
func modelFacing(d map[string]any) map[string]any {
	return map[string]any{"name": d["name"], "description": d["description"], "inputSchema": d["inputSchema"]}
}

// everyDefinition is each tool the server has, once, by name.
func everyDefinition(t *testing.T) []map[string]any {
	t.Helper()
	all := everyTool(t)
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		d := all[name]
		out = append(out, map[string]any{"name": d.name, "description": d.description, "inputSchema": d.schema})
	}
	return out
}

// The tool definitions a model is sent, the names, descriptions and input
// schemas of the tools/list answer, are held by a golden file for each set
// of grants the golden plans compile to, and for every tool the server has:
// a description cannot change unseen. Run with -update to rewrite them.
func TestTheToolDefinitionsMatchTheirGoldenFiles(t *testing.T) {
	sets := map[string][]map[string]any{"every-tool": everyDefinition(t)}
	for _, plan := range definitionPlans {
		sets[plan] = planDefinitions(t, plan)
	}
	for name, defs := range sets {
		t.Run(name, func(t *testing.T) {
			got, err := json.MarshalIndent(defs, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			path := filepath.Join("testdata", "tool-definitions", name+".json")
			if *updateDefinitions {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update to write it)", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("the tool definitions differ from %s; review the change and run with -update:\n%s", path, got)
			}
		})
	}
}

// The tool definitions stay within their ceilings, counted as the tools
// server writes them: compact JSON, the tools/list answer's tools.
func TestEachSetOfToolDefinitionsStaysUnderItsCeiling(t *testing.T) {
	sets := map[string][]map[string]any{"every-tool": everyDefinition(t)}
	for _, plan := range definitionPlans {
		sets[plan] = planDefinitions(t, plan)
	}
	if len(sets) != len(toolDefinitionCeilings) {
		t.Fatalf("%d sets measured, %d ceilings", len(sets), len(toolDefinitionCeilings))
	}
	for name, defs := range sets {
		t.Run(name, func(t *testing.T) {
			ceiling, ok := toolDefinitionCeilings[name]
			if !ok {
				t.Fatalf("no ceiling for %s", name)
			}
			b, err := json.Marshal(defs)
			if err != nil {
				t.Fatal(err)
			}
			if n := len(b); n > ceiling {
				t.Fatalf("the tool definitions are %d bytes, over their ceiling of %d by %d", n, ceiling, n-ceiling)
			}
			t.Logf("%d tools, %d of %d bytes", len(defs), len(b), ceiling)
		})
	}
}
