package adapter

import (
	"strings"

	"github.com/blaktron/agentry-cli/pkg/runner/modelfacts"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

// Budget is the most one tool result may hold for a harness to pass it to
// the model whole: bytes and lines. The compiler stamps it into the tools
// spec, and the tools server pages every result within it.
type Budget struct {
	Bytes int64
	Lines int
}

// resultBudgets is each adapter's measured tool-result limit, less a margin
// for what the harness adds around the text (each was measured from the
// pinned release's own code). Only docker-agent counts lines; every adapter
// keeps its line limit, which costs the others nothing but a smaller page
// of very short lines. A harness bump re-measures its row, as it re-records
// its conformance.
var resultBudgets = map[string]Budget{
	// docker-agent's always-on limit_large_tool_results hook: an MCP result
	// over 50 KiB or 2,000 lines is replaced by its last 50 KiB. Measured
	// on 1.150.0, whose history bounding (bound_tool_messages.go) cuts at
	// the same 50 KiB; 1.159.0 keeps both limits.
	DefaultName: {Bytes: toolsrv.DefaultMaxResultBytes, Lines: toolsrv.DefaultMaxResultLines},
	// Claude Code 2.1.358 saves a tool result over 50,000 characters (UTF-16
	// code units, never more than its UTF-8 bytes) to a file the agent has no
	// tool to open, and gives the model the path; an input tool's resource
	// comes with a "[Resource from … at …]" prefix.
	ClaudeAdapterName:      claudeBudget,
	ClaudeImageAdapterName: claudeBudget,
	// Codex 0.162.0 holds an MCP result to its model's truncation policy,
	// cutting out the middle, and the model's entry is the adapter's own
	// catalog's (codexCatalog), which sets it: codexToolResultBytes, the
	// runner's choice (codex's own fallback is 10,000 bytes). An input
	// tool's resource is sent as its whole JSON, escaped, which can double
	// a page of short lines, so the budget is under half the limit.
	CodexAdapterName:      codexBudget,
	CodexImageAdapterName: codexBudget,
	// Copilot CLI 1.0.129 saves a tool result over 20,480 bytes to a file and
	// gives the model its first 500 characters.
	CopilotImageAdapterName: {Bytes: 19 << 10, Lines: toolsrv.DefaultMaxResultLines},
	// The runner's own harness passes a result on whole, so the page is
	// the runner's to choose: the default one.
	AgentryHarnessAdapterName: {Bytes: toolsrv.DefaultMaxResultBytes, Lines: toolsrv.DefaultMaxResultLines},
}

var (
	claudeBudget = Budget{Bytes: 46 << 10, Lines: toolsrv.DefaultMaxResultLines}
	codexBudget  = Budget{Bytes: 20 << 10, Lines: toolsrv.DefaultMaxResultLines}
)

// ResultBudget is the result budget of the adapter named name; an adapter
// with no measured row gets the tightest measured.
func ResultBudget(name string) Budget {
	if b, ok := resultBudgets[name]; ok {
		return b
	}
	return tightestBudget()
}

// tightestBudget is the smallest measured budget, for an adapter with no
// row of its own.
func tightestBudget() Budget {
	var t Budget
	for _, b := range resultBudgets {
		if t.Bytes == 0 || b.Bytes < t.Bytes {
			t = b
		}
	}
	return t
}

// The page a window holds. A fifth of the window lets a model with a large
// window read a large web page or source file in one result, and still
// leaves room in a smaller window for the conversation around a page.
const (
	// bytesPerToken is the estimate docker-agent's own caps count by.
	bytesPerToken = 4
	// windowShare is the share of the window one page may take: a fifth.
	windowShare = 5
	// minPageBytes is the smallest page: below it a file of short lines
	// takes more turns than the window it saves.
	minPageBytes = 16 << 10
	// unknownWindowPageBytes is the page on an endpoint of the person's
	// own whose window is not recorded, where nothing else bounds the
	// conversation: two thirds of docker-agent's page.
	unknownWindowPageBytes = 32 << 10
	// maxPageBytes is the largest page on any harness, whatever the
	// window: a fifth of a 10M-token window.
	maxPageBytes = 8 << 20
)

// pageCeilings is the largest page each adapter's harness can be set to
// pass whole, where that is below maxPageBytes. Claude Code takes a tool's
// own limit (the anthropic/maxResultSizeChars key of its _meta) up to
// 500,000 characters, never more, and counts in UTF-16 code units, never
// more than the UTF-8 bytes; the ceiling leaves room for the prefix it adds
// to an input tool's resource. The other adapters' harnesses take whatever
// limit the runner sets (ToolResultLimit, the codex catalog, Copilot's
// largeOutput), and the runner's own harness passes a result whole.
var pageCeilings = map[string]int64{
	ClaudeAdapterName:      ClaudePageCeiling,
	ClaudeImageAdapterName: ClaudePageCeiling,
}

// ClaudePageCeiling is the largest page under Claude Code: 480 KiB, under
// its 500,000-character clamp on a tool's own result limit.
const ClaudePageCeiling = 480 << 10

// pageCeiling is the largest page under the adapter named name running
// harnessImage. docker-agent passes a page past its own 50 KiB only in the
// default build, which reads the limit from its environment; another image
// (an earlier build, or the vendor's) cuts it, so its ceiling is the
// measured budget.
func pageCeiling(name, harnessImage string) int64 {
	if name == DefaultName && harnessImage != "" && harnessImage != policy.DefaultHarnessImage {
		return ResultBudget(name).Bytes
	}
	if c, ok := pageCeilings[name]; ok {
		return c
	}
	return maxPageBytes
}

// Window is the context window of model m in tokens, and where it was found:
// the policy's model.contextWindow, else, for a hosted model, the bundled
// models.dev catalogue (modelfacts). A server of the person's own is never
// looked up there, since its name says nothing of the window it runs; a
// model on a registry's endpoint is looked up by its OpenRouter name. Zero
// when neither knows it.
func Window(m policy.Model) (tokens int64, source string) {
	if m.ContextWindow > 0 {
		return m.ContextWindow, WindowFromPolicy
	}
	if m.OwnEndpoint() {
		return 0, ""
	}
	if f, ok := catalogueFacts(m); ok && f.ContextWindow > 0 {
		return f.ContextWindow, WindowFromCatalogue
	}
	return 0, ""
}

// Where a window came from (Window).
const (
	WindowFromPolicy    = "policy"
	WindowFromCatalogue = "catalogue"
)

// catalogueFacts is the catalogue's entry for a hosted model: under its own
// provider, and for the registry's endpoint, whose names are OpenRouter's,
// under OpenRouter's, then under the vendor the name begins with.
func catalogueFacts(m policy.Model) (modelfacts.Facts, bool) {
	if m.Provider != policy.ProviderAgentry {
		return modelfacts.Lookup(m.Provider, m.Name)
	}
	if f, ok := modelfacts.Lookup(policy.ProviderOpenRouter, m.Name); ok {
		return f, true
	}
	if vendor, name, ok := strings.Cut(strings.TrimPrefix(m.Name, "~"), "/"); ok {
		return modelfacts.Lookup(vendor, name)
	}
	return modelfacts.Facts{}, false
}

// PageBudget is the result budget of a run on model m under the adapter
// named name running harnessImage (empty for the adapter's default). Where
// the model's window is known (Window), the page is a fifth of it at four
// bytes a token, in whole KiB, never under minPageBytes and never over the
// harness's ceiling (pageCeiling); a page past the
// adapter's measured budget (ResultBudget) is one the adapter sets its
// harness's own limit to pass (ToolResultLimit), and its lines grow with its
// bytes. On an endpoint of the person's own with no window known, the page
// is the adapter's budget held to unknownWindowPageBytes; on a hosted model
// with none, the adapter's budget.
func PageBudget(name string, m policy.Model, harnessImage string) Budget {
	b := ResultBudget(name)
	window, _ := Window(m)
	switch {
	case window > 0:
		page := min(WindowPage(window), pageCeiling(name, harnessImage))
		if page > b.Bytes {
			b.Lines = max(b.Lines, int(page*int64(toolsrv.DefaultMaxResultLines)/toolsrv.DefaultMaxResultBytes))
		}
		b.Bytes = page
	case m.OwnEndpoint():
		b.Bytes = min(b.Bytes, unknownWindowPageBytes)
	}
	return b
}

// WindowPage is the page a window of the given tokens asks for: a fifth of
// it at four bytes a token, in whole KiB, never under minPageBytes. The
// harness's ceiling may hold the run's page below it (PageBudget).
func WindowPage(window int64) int64 {
	return max(window*bytesPerToken/windowShare&^1023, minPageBytes)
}

// Raised says whether page b is past the adapter's measured budget, so the
// run must set its harness's own result limit to pass it whole.
func Raised(name string, b Budget) bool {
	return b.Bytes > ResultBudget(name).Bytes
}

// ToolResultLimit is the harness limit a page needs: the page and the margin
// each measured budget keeps under its harness's limit (2 KiB and 100 lines,
// docker-agent's), so the notices the tools server ends a page with and
// what the harness adds around it still fit.
func ToolResultLimit(b Budget) Budget {
	return Budget{Bytes: b.Bytes + 2<<10, Lines: b.Lines + 100}
}
