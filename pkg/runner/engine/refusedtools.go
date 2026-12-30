// A declared server can list a tool whose definition the gateway cannot
// serve: MCP asks every tool for an input schema of type "object", and some
// servers list one with no type, or no schema at all. The gateway leaves such
// a tool out and says so only in its log, so the runner reads that line and
// tells the person and the receipt which tool of which server the agent runs
// without. A gateway a policy pins at a release before v0.44.1 stops on the
// tool instead, and takes the run's other servers and tools with it: the run
// then ends naming the server and the tool.
package engine

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// refusedTool is one tool the gateway did not serve, and why.
type refusedTool struct{ name, why string }

// refusedToolsKey is the receipt's line for them, in capabilities_enforced.
const refusedToolsKey = "mcpServers.toolsNotServed"

// maxRefusedTools bounds the tools named for one server.
const maxRefusedTools = 32

// The gateway's line for each tool it left out (docker/mcp-gateway v0.44.3,
// pkg/gateway/capability_validation.go), and the last words of one that
// stopped on the tool (v0.43.3). A gateway bump re-checks them.
const (
	refusedToolPrefix = "> Ignoring invalid tool "
	refusedToolSetter = "MCP SDK setter rejected capability: "
)

var gatewayToolPanicRE = regexp.MustCompile(`(?m)^panic: (AddTool "(?:[^"\\]|\\.)*": .*)$`)

// gatewayRefusedTools are the tools the gateway's startup log says it left
// out of what it serves for the server called name, each once.
func gatewayRefusedTools(logs, name string) []refusedTool {
	var out []refusedTool
	for _, line := range strings.Split(logs, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), refusedToolPrefix)
		if !ok {
			continue
		}
		tool, rest, ok := cutQuoted(rest)
		if !ok {
			continue
		}
		why, ok := strings.CutPrefix(rest, " from "+name+": ")
		if !ok || slices.ContainsFunc(out, func(t refusedTool) bool { return t.name == tool }) {
			continue
		}
		if len(out) == maxRefusedTools {
			break
		}
		_, why, _ = cutAddTool(strings.TrimPrefix(why, refusedToolSetter))
		out = append(out, refusedTool{tool, toolRefusal(why)})
	}
	return out
}

// cutQuoted splits s after the Go-quoted string it starts with.
func cutQuoted(s string) (value, rest string, ok bool) {
	q, err := strconv.QuotedPrefix(s)
	if err != nil {
		return "", s, false
	}
	value, err = strconv.Unquote(q)
	return value, s[len(q):], err == nil
}

// cutAddTool splits the MCP library's `AddTool "<tool>": <why>`.
func cutAddTool(s string) (tool, why string, ok bool) {
	rest, ok := strings.CutPrefix(s, "AddTool ")
	if !ok {
		return "", s, false
	}
	tool, rest, ok = cutQuoted(rest)
	return tool, strings.TrimPrefix(rest, ": "), ok
}

// toolRefusal words why the MCP library refused a tool. Its own text ends in
// whatever the server wrote for the type, so none of it is repeated.
func toolRefusal(why string) string {
	switch {
	case strings.HasPrefix(why, "missing input schema"):
		return "it has no input schema"
	case strings.HasPrefix(why, "input schema must have type"):
		return `its input schema does not have the type "object"`
	case strings.HasPrefix(why, "output schema must have type"):
		return `its output schema does not have the type "object"`
	}
	return "its definition is not a valid MCP tool"
}

// noteRefusedTools tells the person which tools of the plan's declared
// servers the gateway left out, and returns the receipt's line for them: ""
// when it left none out.
func noteRefusedTools(stderr io.Writer, logs string, servers []spec.MCPServerSpec) string {
	var parts []string
	for _, srv := range servers {
		refused := gatewayRefusedTools(logs, srv.Name)
		if len(refused) == 0 {
			continue
		}
		named := make([]string, len(refused))
		for i, t := range refused {
			named[i] = quoteNames([]string{t.name}) + " (" + t.why + ")"
		}
		list := strings.Join(named, ", ")
		parts = append(parts, srv.Ref()+": "+list)
		if stderr != nil {
			_, _ = fmt.Fprintf(stderr, "warning: declared MCP server %s: the tool gateway cannot serve %s, so the agent runs without %s\n",
				srv.Ref(), list, pluralTool(len(refused)))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "tools a declared server lists that the gateway could not serve, which the agent ran without: " + strings.Join(parts, "; ")
}

// toolThatStoppedTheGateway is the error for a gateway that exited on a tool
// it could not serve, naming the tool and the declared server that lists it,
// or nil when its log does not end that way. The gateway's words name the tool
// alone, so with more than one server that could have listed it, each package
// server is asked for its tools (listServerTools).
func toolThatStoppedTheGateway(ctx context.Context, d dockerx.Client, p Params, rd *runDirs, runID, logs string, list toolLister) error {
	m := gatewayToolPanicRE.FindStringSubmatch(logs)
	if m == nil {
		return nil
	}
	tool, why, ok := cutAddTool(m[1])
	if !ok {
		return nil
	}
	var from []spec.MCPServerSpec
	for _, srv := range p.Plan.MCPServers {
		if len(srv.Tools) == 0 || slices.Contains(srv.Tools, tool) {
			from = append(from, srv)
		}
	}
	if len(from) == 0 {
		return nil
	}
	if len(from) > 1 {
		for _, srv := range from {
			if srv.FromImage() || srv.Remote() {
				continue
			}
			if listed, err := list(ctx, d, p, rd, runID, srv); err == nil && slices.Contains(listed, tool) {
				from = []spec.MCPServerSpec{srv}
				break
			}
		}
	}
	refs := make([]string, len(from))
	ids := make([]string, len(from))
	for i, srv := range from {
		refs[i], ids[i] = srv.Ref(), srv.SourceID()
	}
	who := "declared MCP server " + refs[0] + " lists"
	if len(refs) > 1 {
		who = "one of the declared MCP servers " + strings.Join(refs, ", ") + " lists"
	}
	return receipt.WithReason(fmt.Errorf("%s a tool this policy's tool gateway cannot serve and stops on, %s: %s. Leave the tool out with the server's tool filter (capabilities.mcpServers, tools), or remove images.gateway from the runner policy to use the default gateway, which leaves such a tool out",
		who, quoteNames([]string{tool}), toolRefusal(why)), receipt.ReasonMCPStartFailed, "", ids...)
}
