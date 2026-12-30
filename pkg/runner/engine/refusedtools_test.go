package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// What docker/mcp-gateway v0.44.3 writes for a server listing one good tool
// and four it cannot serve, the third with a line break in its schema's type.
const refusedToolsLog = `- Those servers are enabled: agentry-tools, mcp-npm-scope-server-x
- Listing MCP tools...
  > mcp-npm-scope-server-x: (5 tools)
  > Ignoring invalid tool "no_type" from mcp-npm-scope-server-x: MCP SDK setter rejected capability: AddTool "no_type": input schema must have type "object" (got <nil>)
  > Ignoring invalid tool "no_schema" from mcp-npm-scope-server-x: MCP SDK setter rejected capability: AddTool "no_schema": missing input schema
  > Ignoring invalid tool "broken" from mcp-npm-scope-server-x: MCP SDK setter rejected capability: AddTool "broken": input schema must have type "object" (got a
b  > x)
  > Ignoring invalid tool "bad out" from mcp-npm-scope-server-x: MCP SDK setter rejected capability: AddTool "bad out": output schema must have type "object" (got string)
> 1 tools listed in 2.5s
> Start streaming server on port 8811
`

// What v0.43.3 writes before it exits on the same server.
const refusedToolPanicLog = `  > mcp-npm-scope-server-x: (5 tools)
> 5 tools listed in 1.9s
panic: AddTool "no_type": input schema must have type "object" (got <nil>)

goroutine 1 [running]:
github.com/modelcontextprotocol/go-sdk/mcp.(*Server).AddTool(0xc00014e0e0, 0xc000442180, 0xc000117500)
`

// A tool the gateway cannot serve is left out: the run goes on without it,
// and both the person and the receipt are told which tool of which server.
func TestAToolTheGatewayCannotServeIsNamedAndTheRunGoesOn(t *testing.T) {
	p, f := serverFixture(t)
	happyFake(f)
	var stderr bytes.Buffer
	p.Stderr = &stderr
	f.LogsByName = map[string]string{"agentry-cafe0000-gateway": refusedToolsLog}
	env, err := Run(t.Context(), f, p)
	if err != nil || env.Status != "ok" {
		t.Fatalf("the run failed: %v", err)
	}
	line := env.CapabilitiesEnforced[refusedToolsKey]
	for _, want := range []string{
		"@scope/server-x", `"no_type" (its input schema does not have the type "object")`,
		`"no_schema" (it has no input schema)`, `"broken" (its input schema does not have the type "object")`,
		`"bad out" (its output schema does not have the type "object")`,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the receipt's line lacks %q: %q", want, line)
		}
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr lacks %q: %q", want, stderr.String())
		}
	}
	if strings.Contains(line, "\n") || strings.Contains(line, "> x") {
		t.Errorf("the line repeats what the server wrote for the type: %q", line)
	}

	// A gateway that served every tool adds no line.
	p2, f2 := serverFixture(t)
	happyFake(f2)
	f2.LogsByName = map[string]string{"agentry-cafe0000-gateway": "  > mcp-npm-scope-server-x: (5 tools)\n"}
	env, err = Run(t.Context(), f2, p2)
	if err != nil {
		t.Fatal(err)
	}
	if line, ok := env.CapabilitiesEnforced[refusedToolsKey]; ok {
		t.Errorf("a run with every tool served says %q", line)
	}
}

// Only the gateway's own line for the server counts: a server's output, which
// the gateway prefixes with its name, and another server's line do not.
func TestOnlyTheGatewaysOwnLineNamesARefusedTool(t *testing.T) {
	logs := `- mcp-npm-a:   > Ignoring invalid tool "said" from mcp-npm-a: MCP SDK setter rejected capability: AddTool "said": missing input schema
  > Ignoring invalid tool "other" from mcp-npm-ab: MCP SDK setter rejected capability: AddTool "other": missing input schema
  > Ignoring invalid tool "quote\"d" from mcp-npm-a: MCP SDK setter rejected capability: something new
  > Ignoring invalid prompt "p" from mcp-npm-a: MCP SDK setter rejected capability: x
  > Ignoring invalid tool unquoted from mcp-npm-a: x
`
	got := gatewayRefusedTools(logs, "mcp-npm-a")
	if len(got) != 1 || got[0].name != `quote"d` || got[0].why != "its definition is not a valid MCP tool" {
		t.Errorf("got %+v", got)
	}
}

// A gateway that stops on such a tool ends the run naming the server and the
// tool, not in an unnamed gateway failure.
func TestAGatewayThatStopsOnAToolNamesItAndItsServer(t *testing.T) {
	p, f := serverFixture(t)
	happyFake(f)
	f.Foreground["-probe"] = &dockerx.FakeForeground{ExitCode: 1}
	f.LogsByName = map[string]string{"agentry-cafe0000-gateway": refusedToolPanicLog}
	_, err := Run(t.Context(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitGateway {
		t.Fatalf("want exit %d, got %v", ExitGateway, err)
	}
	for _, want := range []string{"@scope/server-x", `"no_type"`, `does not have the type "object"`, "tool filter", "images.gateway"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "goroutine") {
		t.Errorf("the error carries the gateway's stack: %v", err)
	}
	if r := receipt.ReasonOf(err); r == nil || r.Code != receipt.ReasonMCPStartFailed || !slices.Equal(r.Names, []string{"npm:@scope/server-x"}) {
		t.Errorf("reason = %+v, want the server named", r)
	}
	if _, ran := f.FindRun("-agent"); ran {
		t.Error("the agent ran with no gateway")
	}
}

// With several servers the gateway's words do not say whose tool it was, so
// the servers are asked, a server whose filter leaves the tool out aside; when
// none of them says, every one that could have listed it is named.
func TestTheServerOfAToolTheGatewayStoppedOnIsFoundByItsListing(t *testing.T) {
	server := func(name string, tools ...string) spec.MCPServerSpec {
		return spec.MCPServerSpec{
			Name: "mcp-npm-" + name, Source: "npm", Package: name, Version: "1.0.0", Image: "node:test", StoreSubdir: "npm-" + name,
			Command: []string{"/opt/agentry-mcp/npm-" + name + "/bin"}, Tools: tools,
		}
	}
	// A server that lists a tool with no type in its input schema.
	listing := func(tool string) string {
		return `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"` + tool + `","inputSchema":{"properties":{}}}]}}` + "\n"
	}
	asked := []string{}
	fake := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
		"toollist": {Handler: func(_ context.Context, r dockerx.RunSpec, stdin io.Reader, stdout, _ io.Writer) (int, error) {
			asked = append(asked, r.Argv[0])
			tool := "fine"
			if strings.Contains(r.Argv[0], "npm-second") {
				tool = "no_type"
			}
			sc := bufio.NewScanner(stdin)
			for sc.Scan() {
				if strings.Contains(sc.Text(), `"tools/list"`) {
					_, _ = io.WriteString(stdout, listing(tool))
					return 0, nil
				}
			}
			return 1, nil
		}},
	}}
	p := filterParams(io.Discard, server("filtered", "fine"), server("first"), server("second"))
	rd := &runDirs{serversDir: "/store"}
	err := toolThatStoppedTheGateway(t.Context(), fake, p, rd, "r1", refusedToolPanicLog, listServerTools)
	if err == nil || !strings.HasPrefix(err.Error(), "declared MCP server second@1.0.0 lists a tool") {
		t.Errorf("got %v", err)
	}
	if len(asked) != 2 || slices.ContainsFunc(asked, func(a string) bool { return strings.Contains(a, "npm-filtered") }) {
		t.Errorf("asked %v", asked)
	}

	calls := 0
	err = toolThatStoppedTheGateway(t.Context(), fake, p, rd, "r1", refusedToolPanicLog, listerOf(nil, errors.New("exited"), &calls))
	if err == nil || !strings.HasPrefix(err.Error(), "one of the declared MCP servers first@1.0.0, second@1.0.0 lists a tool") {
		t.Errorf("got %v", err)
	}
	if r := receipt.ReasonOf(err); r == nil || !slices.Equal(r.Names, []string{"npm:first", "npm:second"}) {
		t.Errorf("reason = %+v", r)
	}

	// Any other end of the gateway is left to its own diagnostics.
	for _, logs := range []string{"", "panic: runtime error: index out of range\n", "- mcp-npm-first: panic: AddTool \"x\": missing input schema\n"} {
		if err := toolThatStoppedTheGateway(t.Context(), fake, p, rd, "r1", logs, listServerTools); err != nil {
			t.Errorf("%q: %v", logs, err)
		}
	}
}
