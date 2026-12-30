package adapter

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
)

// largeWindow and smallWindow are models of the person's own whose window is
// recorded: a fifth of the first is far past every measured budget, of the
// second within all of them.
var (
	largeWindow = policy.Model{Provider: "custom", Name: "m", BaseURL: "http://127.0.0.1:1234/v1", ContextWindow: 1_000_000}
	smallWindow = policy.Model{Provider: "custom", Name: "m", BaseURL: "http://127.0.0.1:1234/v1", ContextWindow: policy.MinContextWindow}
)

// TestCodexKeepsAWholeRaisedPage: a page past the codex budget raises the
// catalog's truncation limit by the same multiple as the budget's, so the
// page still fits as escaped JSON; within the budget the limit is codex's
// usual one.
func TestCodexKeepsAWholeRaisedPage(t *testing.T) {
	if got := codexResultLimit(CodexImageAdapterName, smallWindow); got != codexToolResultBytes {
		t.Errorf("a small window's limit is %d, want %d", got, codexToolResultBytes)
	}
	limit := codexResultLimit(CodexImageAdapterName, largeWindow)
	page := PageBudget(CodexImageAdapterName, largeWindow, "")
	raw, err := codexCatalog("m", 1_000_000, limit)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"limit": `+strconv.FormatInt(limit, 10)) {
		t.Fatalf("the catalog does not carry the limit %d: %s", limit, raw)
	}
	body := strings.Repeat("\n", int(page.Bytes))
	item, _ := json.Marshal(map[string]any{"type": "resource", "resource": map[string]any{"uri": "agentry://inputs", "mimeType": "text/plain", "text": body}})
	if int64(len(item)) > limit {
		t.Errorf("a %d-byte page of short lines is %d bytes as codex sends it, past the %d it keeps", page.Bytes, len(item), limit)
	}
}

// TestClaudeCodePassesAWholeRaisedPage: a page past the claude budget sets
// MAX_MCP_OUTPUT_TOKENS so the page is under half of it, the share Claude
// Code passes uncounted; within the budget nothing is set.
func TestClaudeCodePassesAWholeRaisedPage(t *testing.T) {
	for _, name := range []string{ClaudeAdapterName, ClaudeImageAdapterName} {
		if env := claudeResultEnv(name, smallWindow); env != nil {
			t.Errorf("%s: a small window sets %v", name, env)
		}
		env := claudeResultEnv(name, largeWindow)
		if len(env) != 1 || env[0].Name != "MAX_MCP_OUTPUT_TOKENS" {
			t.Fatalf("%s: env %v", name, env)
		}
		tokens, _ := strconv.ParseInt(env[0].Value, 10, 64)
		page := PageBudget(name, largeWindow, "")
		if page.Bytes != ClaudePageCeiling || page.Bytes/4 >= tokens/2 {
			t.Errorf("%s: page %d bytes against MAX_MCP_OUTPUT_TOKENS %d", name, page.Bytes, tokens)
		}
	}
}

// TestCopilotSavesNoRaisedPageToAFile: a page past the copilot budget raises
// Copilot's large-output threshold past it; within the budget the session
// keeps Copilot's own.
func TestCopilotSavesNoRaisedPageToAFile(t *testing.T) {
	if lo := copilotLargeOutputFor(policy.Model{Provider: policy.ProviderCopilot, Name: "auto"}); lo != nil {
		t.Errorf("a model with no window sets %+v", lo)
	}
	lo := copilotLargeOutputFor(largeWindow)
	page := PageBudget(CopilotImageAdapterName, largeWindow, "")
	if lo == nil || !lo.Enabled || lo.MaxSizeBytes <= page.Bytes {
		t.Errorf("large output %+v for a page of %d bytes", lo, page.Bytes)
	}
	b, _ := json.Marshal(copilotSessionConfig{Tools: copilotTools{LargeOutput: lo}})
	if !strings.Contains(string(b), `"tools":{"availableTools":null,"search":{"enabled":false},"largeOutput":{"enabled":true,"maxSizeBytes":`) {
		t.Errorf("session.json carries %s", b)
	}
	if b, _ := json.Marshal(copilotSessionConfig{}); strings.Contains(string(b), "largeOutput") {
		t.Errorf("a session within the budget carries %s", b)
	}
}
