package harnesstest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
)

// definition is one tool as a request or a listing carries it.
type definition struct {
	Name, Description string
	Schema            string // the schema re-encoded, so two equal schemas read alike
}

// canonical re-encodes a JSON value with its object members in order.
func canonical(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sentTools reads the tools a request offers, in each API's own form.
func sentTools(t *testing.T, api string, body []byte) []definition {
	t.Helper()
	type fn struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"input_schema"`
		Parameters  json.RawMessage `json:"parameters"`
		JSONSchema  json.RawMessage `json:"parametersJsonSchema"`
		Function    *struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	var req struct {
		Tools []struct {
			fn
			FunctionDeclarations []fn `json:"functionDeclarations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	var out []definition
	for _, tl := range req.Tools {
		switch {
		case api == "gemini":
			for _, d := range tl.FunctionDeclarations {
				out = append(out, definition{d.Name, d.Description, canonical(t, d.JSONSchema)})
			}
		case tl.Function != nil:
			out = append(out, definition{tl.Function.Name, tl.Function.Description, canonical(t, tl.Function.Parameters)})
		case api == "anthropic":
			out = append(out, definition{tl.Name, tl.Description, canonical(t, tl.InputSchema)})
		default:
			out = append(out, definition{tl.Name, tl.Description, canonical(t, tl.Parameters)})
		}
	}
	return out
}

// On every API the harness offers the model exactly the tools the gateway
// lists: each one's name, description and input schema as the tools server
// wrote them, in the order of their names. The listing is the tools
// server's golden file of a run's definitions.
func TestTheToolsSentAreTheGatewaysList(t *testing.T) {
	for _, plan := range []string{"puretext", "fullcaps"} {
		listed, err := os.ReadFile(filepath.Join("..", "..", "runnerimage", "toolsrv", "testdata", "tool-definitions", plan+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var defs []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		}
		if err := json.Unmarshal(listed, &defs); err != nil {
			t.Fatal(err)
		}
		var want []definition
		for _, d := range defs {
			want = append(want, definition{d.Name, d.Description, canonical(t, d.InputSchema)})
		}
		sort.Slice(want, func(i, j int) bool { return want[i].Name < want[j].Name })
		for _, api := range wireAPIs {
			t.Run(plan+" on "+api.name, func(t *testing.T) {
				model := scriptedmodel.New(t, scriptedmodel.Text("Done."))
				g := newGateway(t)
				g.definitions = listed
				if code, _, stderr := run(t, model, g, runOpts{configEdit: api.on(model)}); code != harness.ExitAnswered {
					t.Fatalf("exit %d, stderr: %s", code, stderr)
				}
				got := sentTools(t, api.name, model.Requests()[0].Body)
				if len(got) != len(want) {
					t.Fatalf("%d tools sent, the gateway lists %d", len(got), len(want))
				}
				for i := range want {
					if got[i] != want[i] {
						t.Errorf("tool %d sent as\n%+v\nlisted as\n%+v", i, got[i], want[i])
					}
				}
			})
		}
	}
}
