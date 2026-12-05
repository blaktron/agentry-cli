package adapter

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
)

// TestEveryAdapterHasAMeasuredResultBudget: a registered adapter without a
// measured row would run under a guess; each row sits under its harness's
// measured limit.
func TestEveryAdapterHasAMeasuredResultBudget(t *testing.T) {
	limits := map[string]int64{
		DefaultName:            50 << 10,
		ClaudeAdapterName:      50000,
		ClaudeImageAdapterName: 50000,
		// Half the limit the adapter's own catalog sets (codexCatalog): a
		// resource is sent to the model as escaped JSON.
		CodexAdapterName:        codexToolResultBytes / 2,
		CodexImageAdapterName:   codexToolResultBytes / 2,
		CopilotImageAdapterName: 20480,
		// The runner's own harness has no limit of its own: its page is
		// held to the default harness's.
		AgentryHarnessAdapterName: 50 << 10,
	}
	for _, name := range Names() {
		b, ok := resultBudgets[name]
		if !ok {
			t.Errorf("adapter %s has no measured result budget", name)
			continue
		}
		limit, ok := limits[name]
		if !ok {
			t.Errorf("adapter %s: no measured limit recorded in this test", name)
			continue
		}
		if b.Bytes >= limit || b.Bytes < limit*80/100 || b.Lines <= 0 || b.Lines >= 2000 {
			t.Errorf("adapter %s: budget %+v against a measured limit of %d bytes and 2,000 lines", name, b, limit)
		}
	}
	tightest := Budget{}
	for _, b := range resultBudgets {
		if tightest.Bytes == 0 || b.Bytes < tightest.Bytes {
			tightest = b
		}
	}
	if got := ResultBudget("no-such-adapter"); got != tightest {
		t.Errorf("an unmeasured adapter gets %+v, not the tightest budget %+v", got, tightest)
	}
}

// TestTheCodexCatalogKeepsAWholePage: the catalog the codex adapters render
// sets the limit codex holds an MCP result to, and a page at the codex
// budget fits it even as a resource of short lines, which codex sends as
// escaped JSON and which doubles in it.
func TestTheCodexCatalogKeepsAWholePage(t *testing.T) {
	raw, err := codexCatalog("gpt-6.1-sol", 0, codexToolResultBytes)
	if err != nil {
		t.Fatal(err)
	}
	var cat struct {
		Models []struct {
			TruncationPolicy struct {
				Mode  string `json:"mode"`
				Limit int64  `json:"limit"`
			} `json:"truncation_policy"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &cat); err != nil || len(cat.Models) != 1 {
		t.Fatalf("catalog: %v %s", err, raw)
	}
	tp := cat.Models[0].TruncationPolicy
	if tp.Mode != "bytes" || tp.Limit != codexToolResultBytes {
		t.Fatalf("truncation_policy = %+v, want bytes %d", tp, codexToolResultBytes)
	}
	for _, b := range []Budget{ResultBudget(CodexAdapterName), ResultBudget(CodexImageAdapterName)} {
		if b.Bytes < 16<<10 {
			t.Errorf("codex budget %+v: a page this small starves a run reading a codebase", b)
		}
		page := strings.Repeat("\n", int(b.Bytes))[:b.Bytes]
		item, _ := json.Marshal(map[string]any{"type": "resource", "resource": map[string]any{"uri": "agentry://inputs", "mimeType": "text/plain", "text": page}})
		if int64(len(item)) > tp.Limit {
			t.Errorf("a %d-byte page of short lines is %d bytes as codex sends it, past the %d it keeps", b.Bytes, len(item), tp.Limit)
		}
	}
}

// TestTheWindowSizesThePage: a page is a fifth of a known window, at four
// bytes a token, in whole KiB, between 16 KiB and the harness's ceiling, its
// lines growing with its bytes past the adapter's budget; an endpoint of the
// person's own with no window gets 32 KiB, and a hosted model the catalogue
// does not know keeps the adapter's budget.
func TestTheWindowSizesThePage(t *testing.T) {
	own := func(window int64) policy.Model {
		return policy.Model{Provider: "custom", Name: "m", BaseURL: "http://127.0.0.1:1234/v1", ContextWindow: window}
	}
	da := ResultBudget(DefaultName)
	for _, c := range []struct {
		name    string
		adapter string
		model   policy.Model
		bytes   int64
		lines   int
	}{
		{"hosted, in the catalogue", DefaultName, policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-sonnet-5-5"}, 1_000_000 * 4 / 5 &^ 1023, 30914},
		{"hosted, not in the catalogue", DefaultName, policy.Model{Provider: policy.ProviderAnthropic, Name: "no-such-model"}, da.Bytes, da.Lines},
		{"hosted, a recorded window wins", DefaultName, policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-sonnet-5-5", ContextWindow: 65536}, 51 << 10, 2018},
		{"the registry's endpoint, by its OpenRouter name", DefaultName, policy.Model{Provider: policy.ProviderAgentry, Name: "anthropic/claude-sonnet-5-5", BaseURL: "https://registry.example" + policy.AgentryInferencePath}, 1_000_000 * 4 / 5 &^ 1023, 30914},
		{"own, a 1M window", DefaultName, own(1_000_000), 1_000_000 * 4 / 5 &^ 1023, 30914},
		{"own, 262k", DefaultName, own(262144), 204 << 10, 8075},
		{"own, 128k", DefaultName, own(131072), 102 << 10, 4037},
		{"own, 32k", DefaultName, own(32768), 25 << 10, da.Lines},
		{"own, the smallest window", DefaultName, own(policy.MinContextWindow), 16 << 10, da.Lines},
		{"own, no window", DefaultName, own(0), 32 << 10, da.Lines},
		{"openai at a base URL, no window", DefaultName, policy.Model{Provider: policy.ProviderOpenAI, Name: "m", BaseURL: "http://127.0.0.1:1234/v1"}, 32 << 10, da.Lines},
		{"own, a name the catalogue knows is not looked up", DefaultName, policy.Model{Provider: policy.ProviderOpenAI, Name: "gpt-5", BaseURL: "http://127.0.0.1:1234/v1"}, 32 << 10, da.Lines},
		{"no window, never above a tighter adapter's", CopilotImageAdapterName, own(0), ResultBudget(CopilotImageAdapterName).Bytes, da.Lines},
		{"Claude Code, held to its ceiling", ClaudeImageAdapterName, own(1_000_000), ClaudePageCeiling, int(int64(ClaudePageCeiling) * 1900 / (48 << 10))},
		{"Codex, a 1M window", CodexImageAdapterName, own(1_000_000), 1_000_000 * 4 / 5 &^ 1023, 30914},
		{"a window past the largest page", DefaultName, own(policy.MaxContextWindow), min(policy.MaxContextWindow*4/5&^1023, maxPageBytes), int(min(policy.MaxContextWindow*4/5&^1023, maxPageBytes) * 1900 / (48 << 10))},
	} {
		got := PageBudget(c.adapter, c.model, "")
		if got.Bytes != c.bytes || got.Lines != c.lines {
			t.Errorf("%s: page %+v, want %d bytes and %d lines", c.name, got, c.bytes, c.lines)
		}
	}
}

// TestTheWindowSaysWhereItCameFrom: the policy's window first, then the
// catalogue's for a hosted model, never the catalogue's for a server of the
// person's own.
func TestTheWindowSaysWhereItCameFrom(t *testing.T) {
	for _, c := range []struct {
		model  policy.Model
		tokens int64
		source string
	}{
		{policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-sonnet-5-5", ContextWindow: 200000}, 200000, WindowFromPolicy},
		{policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-sonnet-5-5"}, 1_000_000, WindowFromCatalogue},
		{policy.Model{Provider: policy.ProviderAnthropic, Name: "no-such-model"}, 0, ""},
		{policy.Model{Provider: "custom", Name: "claude-sonnet-5-5", BaseURL: "http://127.0.0.1:1234/v1"}, 0, ""},
	} {
		if tokens, source := Window(c.model); tokens != c.tokens || source != c.source {
			t.Errorf("%+v: window %d from %q, want %d from %q", c.model, tokens, source, c.tokens, c.source)
		}
	}
}

// TestARaisedPageRaisesItsHarnessLimit: only a page past the adapter's
// measured budget is raised, and the harness limit it needs keeps the
// measured margin.
func TestARaisedPageRaisesItsHarnessLimit(t *testing.T) {
	if Raised(DefaultName, ResultBudget(DefaultName)) || Raised(DefaultName, Budget{Bytes: 16 << 10, Lines: 1900}) {
		t.Error("a page within docker-agent's budget is raised")
	}
	if !Raised(DefaultName, Budget{Bytes: 49 << 10, Lines: 1900}) || !Raised(ClaudeAdapterName, Budget{Bytes: 47 << 10, Lines: 1900}) {
		t.Error("a page past the budget is not raised")
	}
	if got := ToolResultLimit(ResultBudget(DefaultName)); got.Bytes != 50<<10 || got.Lines != 2000 {
		t.Errorf("the limit of docker-agent's own budget is %+v, not its harness's 50 KiB and 2,000 lines", got)
	}
}

func TestAnotherDockerAgentBuildKeepsItsMeasuredPage(t *testing.T) {
	m := policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-x", ContextWindow: 1000000}
	measured := ResultBudget(DefaultName)
	for _, image := range []string{"docker/docker-agent:1.160.0", "agentry-docker-agent-src:older"} {
		if got := PageBudget(DefaultName, m, image); got != measured {
			t.Errorf("%s: page %+v, want the measured %+v: that build reads no raised limit", image, got, measured)
		}
		if env := toolResultLimitEnv(DefaultName, m, image); env != nil {
			t.Errorf("%s: env %v, want none", image, env)
		}
	}
	for _, image := range []string{"", policy.DefaultHarnessImage} {
		if got := PageBudget(DefaultName, m, image); got.Bytes <= measured.Bytes {
			t.Errorf("%q: page %+v, want past the measured one under the default build", image, got)
		}
	}
}
