// docker-agent adapter tests: the compiled agent.yaml must carry the
// gateway as its ONLY toolset (no built-ins, ever), the token must ride as
// ${env.…} (never a value), and the event mapper must be tolerant of shapes
// it does not know.
package adapter

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry/pkg/manifest"
)

func testInput() Input {
	return Input{
		Instruction:  "Do the thing.\n",
		Summary:      "a test agent",
		Model:        policy.Default().Model,
		HarnessImage: policy.DefaultHarnessImage,
		GatewayURL:   spec.GatewayURL(),
	}
}

func TestDockerAgentCompile(t *testing.T) {
	ad, err := Get(DefaultName)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ad.Compile(testInput())
	if err != nil {
		t.Fatal(err)
	}
	y := string(res.Files["agent.yaml"])

	for _, want := range []string{
		"type: mcp",
		"url: http://gateway:8811/mcp",
		"transport_type: streamable",
		"Bearer ${env.MCP_GATEWAY_TOKEN}",
		"allow_private_ips: true",
		"version: \"" + HarnessConfigVersion + "\"", // schema of the pinned harness
		"safety: autonomous",                        // serve acp has no flag; the config carries the mode
		"Do the thing.",
	} {
		if !strings.Contains(y, want) {
			t.Errorf("agent.yaml missing %q:\n%s", want, y)
		}
	}
	// No built-in toolsets may sneak in: the gateway is the whole tool
	// surface.
	for _, banned := range []string{"type: shell", "type: filesystem", "type: fetch", "type: script"} {
		if strings.Contains(y, banned) {
			t.Errorf("agent.yaml enables a built-in toolset %q:\n%s", banned, y)
		}
	}

	agent := res.Agent
	if !agent.StdinTask {
		t.Error("task must arrive on stdin")
	}
	joined := strings.Join(agent.Argv, " ")
	if !strings.Contains(joined, "--exec") || !strings.Contains(joined, "--json") {
		t.Errorf("argv lacks --exec/--json: %v", agent.Argv)
	}
	var hasToken, hasKey, hasProxy bool
	for _, e := range agent.Env {
		switch {
		case e.Name == spec.GatewayTokenEnv && e.FromRunToken:
			hasToken = true
		case e.Name == "ANTHROPIC_API_KEY" && e.FromHostEnv == "ANTHROPIC_API_KEY":
			hasKey = true
		case e.Name == "HTTPS_PROXY" && e.Value == spec.ProxyURL():
			hasProxy = true
		}
	}
	if !hasToken || !hasKey || !hasProxy {
		t.Errorf("agent env incomplete (token=%v key=%v proxy=%v): %+v", hasToken, hasKey, hasProxy, agent.Env)
	}
	// The plan read-only and the run's conversation store, nothing else.
	want := []spec.Mount{{Source: spec.PHCfg + "/harness", Target: spec.PlanMount, ReadOnly: true}, {Source: spec.PHSession, Target: spec.SessionMount}}
	if !reflect.DeepEqual(agent.Mounts, want) {
		t.Errorf("agent must mount /plan read-only and its conversation store alone, got %+v", agent.Mounts)
	}
	if res.Resume == nil || res.Resume.SessionDB != spec.SessionMount+"/session.db" || res.Resume.StoreOwner != "docker-agent" {
		t.Errorf("resume = %+v", res.Resume)
	}
	if res.ResultKind != "text" {
		t.Errorf("result kind = %q, want text", res.ResultKind)
	}
}

func TestDockerAgentCompileWithSchema(t *testing.T) {
	ad, _ := Get(DefaultName)
	in := testInput()
	in.SchemaJSON = []byte(`{"type":"object"}`)
	res, err := ad.Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	if res.ResultKind != "json" {
		t.Errorf("result kind = %q, want json", res.ResultKind)
	}
	if !strings.Contains(string(res.Files["agent.yaml"]), `{"type":"object"}`) {
		t.Error("schema not embedded in instruction")
	}
}

// A tool call names its tool and id, and the response that answers it is
// its result: the result's output, failed when the tool said so.
func TestDockerAgentToolCallsAndResults(t *testing.T) {
	ad, _ := Get(DefaultName)
	call := ad.Events([]byte(`{"type":"tool_call","tool_call":{"id":"call_1","function":{"name":"fs_read","arguments":"{}"}}}`))
	if len(call) != 1 || call[0].Tool != "fs_read" || call[0].Text != "fs_read" || call[0].CallID != "call_1" {
		t.Errorf("call = %+v", call)
	}
	ok := ad.Events([]byte(`{"type":"tool_call_response","tool_call_id":"call_1","tool_definition":{"name":"fs_read"},"response":"the model's copy","result":{"output":"hello"}}`))
	if len(ok) != 1 || ok[0].Kind != EventToolResult || ok[0].Tool != "fs_read" || ok[0].CallID != "call_1" || ok[0].Failed || ok[0].Text != "hello" {
		t.Errorf("result = %+v", ok)
	}
	failed := ad.Events([]byte(`{"type":"tool_call_response","tool_call_id":"call_2","tool_definition":{"name":"fs_read"},"response":"no such file","result":{"output":"","isError":true}}`))
	if len(failed) != 1 || !failed[0].Failed || failed[0].Text != "no such file" {
		t.Errorf("failed result = %+v", failed)
	}
}

func TestDockerAgentEvents(t *testing.T) {
	ad, _ := Get(DefaultName)
	tests := []struct {
		name string
		line string
		want []EventKind
	}{
		{"tool call", `{"type":"tool_call","tool":"fs_read"}`, []EventKind{EventToolCall}},
		{"tool use variant", `{"type":"tool_use_started"}`, []EventKind{EventToolCall}},
		// The 1.128.0 harness streams a call's arguments as
		// partial_tool_call chunks and answers it with tool_call_response;
		// neither is a turn (55 chunks of one write_report call would eat
		// the budget): the response is the call's result.
		{"partial chunk", `{"type":"partial_tool_call","tool_call":{"id":"call_1","function":{"name":"write_report","arguments":"| 101 |"}}}`, []EventKind{EventOther}},
		{"tool response", `{"type":"tool_call_response","tool_call_id":"call_1","response":"ok"}`, []EventKind{EventToolResult}},
		{"tool confirmation", `{"type":"tool_call_confirmation","tool_call":{"id":"call_1"}}`, []EventKind{EventOther}},
		{"complete call", `{"type":"tool_call","tool_call":{"id":"call_1","function":{"name":"list_inputs","arguments":"{}"}}}`, []EventKind{EventToolCall}},
		// The model's reasoning stream is not assistant output.
		{"reasoning", `{"type":"agent_choice_reasoning","content":"Let me"}`, []EventKind{EventReasoning}},
		{"choice text", `{"type":"agent_choice","message":{"content":"hello"}}`, []EventKind{EventAssistantText}},
		{"content parts", `{"type":"agent_choice","message":{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}}`, []EventKind{EventAssistantText}},
		{"top level text", `{"type":"delta","content":"chunk"}`, []EventKind{EventAssistantText}},
		{"usage nested", `{"type":"stream_stopped","usage":{"input_tokens":10,"output_tokens":5,"cost":0.01}}`, []EventKind{EventUsage}},
		{"error", `{"type":"error","message":{"content":"boom"}}`, []EventKind{EventError}},
		{"unknown", `{"type":"heartbeat"}`, []EventKind{EventOther}},
		// The harness's loop nudge is counted; any other warning is a
		// report, never the model's answer.
		{"reasoning-only warning", `{"type":"warning","message":"the model produced only reasoning and no reply","agent_name":"root"}`, []EventKind{EventEmptyAnswer}},
		{"no final reply warning", `{"type":"warning","message":"the model stopped without a final reply after using tools","agent_name":"root"}`, []EventKind{EventEmptyAnswer}},
		{"loop nudge", `{"type":"warning","message":"Loop nudge 1: 5 consecutive identical calls to read_file; the agent was told to reach its goal another way.","agent_name":"root"}`, []EventKind{EventLoopNudge}},
		{"length recovery", `{"type":"warning","message":"Length recovery 1: an answer cut off at the output limit (tool call) was taken out of the conversation and the agent was told why.","agent_name":"root"}`, []EventKind{EventLengthRecovery}},
		{"a run that ended on a cut answer", `{"type":"stream_stopped","finish_reason":"length","agent_name":"root"}`, []EventKind{EventAnswerCut}},
		{"a run that ended on its answer", `{"type":"stream_stopped","finish_reason":"stop","agent_name":"root"}`, []EventKind{EventOther}},
		{"other warning", `{"type":"warning","message":"This agent turn did not use the prompt cache.","agent_name":"root"}`, []EventKind{EventOther}},
		// A compaction counts once, when it completes having replaced the
		// conversation; its start and a skipped or failed one do not.
		{"compaction started", `{"type":"session_compaction","session_id":"s","status":"started","agent_name":"root"}`, []EventKind{EventOther}},
		{"compaction applied", `{"type":"session_compaction","session_id":"s","status":"completed","outcome":"applied","reason":"threshold","agent_name":"root"}`, []EventKind{EventCompaction}},
		{"compaction from an older build", `{"type":"session_compaction","session_id":"s","status":"completed","agent_name":"root"}`, []EventKind{EventCompaction}},
		{"compaction skipped", `{"type":"session_compaction","session_id":"s","status":"completed","outcome":"skipped","reason":"threshold","agent_name":"root"}`, []EventKind{EventOther}},
		{"compaction failed", `{"type":"session_compaction","session_id":"s","status":"completed","outcome":"failed","reason":"overflow","agent_name":"root"}`, []EventKind{EventOther}},
		// The default build's clear of old tool results after the prompt
		// cache expired.
		{"results cleared", `{"type":"results_cleared","session_id":"s","reason":"cold_cache","agent_name":"root"}`, []EventKind{EventResultsCleared}},
		{"not json", `plain text line`, []EventKind{EventAssistantText}},
		{"empty", ``, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			evs := ad.Events([]byte(tc.line))
			if len(evs) != len(tc.want) {
				t.Fatalf("got %d events, want %d: %+v", len(evs), len(tc.want), evs)
			}
			for i, want := range tc.want {
				if evs[i].Kind != want {
					t.Errorf("event %d kind = %s, want %s", i, evs[i].Kind, want)
				}
			}
		})
	}

	// Text extraction from parts joins in order.
	evs := ad.Events([]byte(`{"type":"agent_choice","message":{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}}`))
	if evs[0].Text != "ab" {
		t.Errorf("joined text = %q, want ab", evs[0].Text)
	}
	// The nudge keeps the harness's words.
	evs = ad.Events([]byte(`{"type":"warning","message":"Loop nudge 2: 5 consecutive identical calls to fetch; the agent was told to reach its goal another way."}`))
	if !strings.HasPrefix(evs[0].Text, "Loop nudge 2: ") {
		t.Errorf("nudge text = %q", evs[0].Text)
	}
	// A compaction says why it ran, in the receipt's words: the harness's
	// manual compaction can only have been asked for by whoever drives it,
	// and a build that gives no reason leaves it to the receipt's default.
	for reason, want := range map[string]string{"threshold": "threshold", "overflow": "overflow", "manual": "request", "": "", "later": ""} {
		line := `{"type":"session_compaction","status":"completed","outcome":"applied","reason":"` + reason + `"}`
		evs = ad.Events([]byte(line))
		if len(evs) != 1 || evs[0].Kind != EventCompaction || evs[0].Text != want {
			t.Errorf("reason %q: got %+v, want a compaction for %q", reason, evs, want)
		}
	}
	var c receipt.Compactions
	for _, line := range []string{
		`{"type":"session_compaction","status":"completed","outcome":"applied","reason":"threshold"}`,
		`{"type":"session_compaction","status":"completed","outcome":"applied","reason":"overflow"}`,
		`{"type":"session_compaction","status":"completed","outcome":"applied","reason":"threshold"}`,
	} {
		for _, ev := range ad.Events([]byte(line)) {
			if ev.Kind == EventCompaction {
				c.Add(ev.Text)
			}
		}
	}
	if c != (receipt.Compactions{Threshold: 2, Overflow: 1}) {
		t.Errorf("counted %+v, want two threshold compactions and one overflow", c)
	}
	// Usage numbers survive.
	evs = ad.Events([]byte(`{"type":"stream_stopped","usage":{"input_tokens":10,"output_tokens":5,"cost":0.01}}`))
	if evs[0].InputTokens != 10 || evs[0].OutputTokens != 5 || evs[0].CostUSD != 0.01 {
		t.Errorf("usage = %+v", evs[0])
	}
}

func TestRegistry(t *testing.T) {
	if _, err := Get("docker-agent"); err != nil {
		t.Fatalf("default adapter missing: %v", err)
	}
	if _, err := Get("goose"); err == nil || !strings.Contains(err.Error(), "planned") {
		t.Errorf("planned adapter must say it is planned, got %v", err)
	}
	if _, err := Get("nope"); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("unknown adapter must say unknown, got %v", err)
	}
}

// TestDockerAgentCompileInteractive: the interactive plan differs from the
// autonomous one only in argv, stdin and the Session block.
func TestDockerAgentCompileInteractive(t *testing.T) {
	ad, _ := Get(DefaultName)
	auto, err := ad.Compile(testInput())
	if err != nil {
		t.Fatal(err)
	}
	in := testInput()
	in.Mode = manifest.ModeInteractive
	inter, err := ad.Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(inter.Files["agent.yaml"]) != string(auto.Files["agent.yaml"]) {
		t.Error("agent.yaml differs between modes")
	}
	if inter.Session == nil || inter.Session.Transport != "acp-stdio" || inter.Session.Safety != "autonomous" || inter.Session.SessionDB != spec.SessionMount+"/session.db" {
		t.Errorf("session = %+v", inter.Session)
	}
	if len(inter.Session.Mounts) != 1 || inter.Session.Mounts[0].Source != spec.PHSession || inter.Session.Mounts[0].Target != spec.SessionMount || inter.Session.Mounts[0].ReadOnly {
		t.Errorf("session mounts = %+v", inter.Session.Mounts)
	}
	if inter.Agent.StdinTask {
		t.Error("interactive plan must not read a task from stdin")
	}
	if got := strings.Join(inter.Agent.Argv, " "); got != "serve acp /plan/agent.yaml --session-db /session/session.db" {
		t.Errorf("argv = %q", got)
	}
	// Everything else identical but the autonomous plan's conversation
	// store, which the session mounts for itself.
	a, b := auto.Agent, inter.Agent
	a.Argv, b.Argv, a.StdinTask, b.StdinTask = nil, nil, false, false
	a.Mounts = a.Mounts[:1]
	if !reflect.DeepEqual(a, b) {
		t.Errorf("container specs differ beyond argv/stdin:\n%+v\n%+v", a, b)
	}
	if auto.Session != nil {
		t.Error("autonomous plan carries a Session block")
	}
	in.Mode = "daemon"
	if _, err := ad.Compile(in); err == nil {
		t.Error("unknown mode accepted")
	}
}

// Streamed assistant text is flagged as a delta so the engine concatenates
// it; a whole-message shape is not.
func TestDockerAgentTextDeltas(t *testing.T) {
	ad, _ := Get(DefaultName)
	if evs := ad.Events([]byte(`{"type":"agent_choice","content":"{"}`)); len(evs) != 1 || evs[0].Kind != EventAssistantText || !evs[0].Delta || evs[0].Text != "{" {
		t.Fatalf("agent_choice delta: %+v", evs)
	}
	if evs := ad.Events([]byte(`{"type":"assistant_message","message":{"content":"whole"}}`)); len(evs) != 1 || evs[0].Kind != EventAssistantText || evs[0].Delta {
		t.Fatalf("whole message: %+v", evs)
	}
}

// The policy's "custom" provider is an OpenAI-compatible endpoint of the
// operator's own; docker-agent has no provider of that name (1.128.0
// refuses `unknown provider type "custom"`) and reaches such an endpoint
// through its openai client with a base URL (measured on the pinned image).
func TestDockerAgentCompileMapsCustomToTheOpenAIClient(t *testing.T) {
	ad, err := Get(DefaultName)
	if err != nil {
		t.Fatal(err)
	}
	in := testInput()
	in.Model = policy.Model{
		Provider:   "custom",
		Name:       "qwen3.8-flash",
		APIKeyEnv:  "CUSTOM_API_KEY",
		BaseURL:    "https://llm.example.net/compatible-mode/v1",
		ProxyAllow: []string{"llm.example.net:443"},
	}
	res, err := ad.Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	y := string(res.Files["agent.yaml"])
	for _, want := range []string{"provider: openai", "model: qwen3.8-flash", "base_url: https://llm.example.net/compatible-mode/v1"} {
		if !strings.Contains(y, want) {
			t.Errorf("agent.yaml missing %q:\n%s", want, y)
		}
	}
	if strings.Contains(y, "provider: custom") {
		t.Errorf("the harness does not know a provider called custom:\n%s", y)
	}
	if res.Model != "custom/qwen3.8-flash" {
		t.Errorf("the receipt keeps the policy's name: %q", res.Model)
	}
}

// A model the harness cannot size itself is sized by the policy: Docker
// Agent compacts at a share of the window it knows, and with none it cannot
// compact at all, so a long run on such a model fails once the endpoint
// refuses the conversation as too long.
func TestDockerAgentCompileTellsTheHarnessTheContextWindow(t *testing.T) {
	ad, err := Get(DefaultName)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		model policy.Model
		want  map[string]any
	}{
		{"custom", policy.Model{Provider: "custom", Name: "local-model", APIKeyEnv: "CUSTOM_API_KEY", BaseURL: "http://127.0.0.1:1234/v1", ContextWindow: 262144, ProxyAllow: []string{"127.0.0.1:1234"}},
			map[string]any{"stream_idle_timeout": "30m"}},
		{"named provider", policy.Model{Provider: "vultr", Name: "qwen3.8-flash-next", APIKeyEnv: "VULTR_API_KEY", ContextWindow: 131072, ProxyAllow: []string{"api.vultrinference.com:443"}},
			nil},
		{"beside the thinking binding", policy.Model{Provider: "anthropic", Name: "claude-sonnet-5-5", APIKeyEnv: "MODEL_KEY", ContextWindow: 200000, ProxyAllow: []string{"x:443"}},
			map[string]any{"thinking_prefix_mismatch": "drop_block", "thinking_display": "omitted"}},
		{"unset", policy.Model{Provider: "custom", Name: "m", APIKeyEnv: "CUSTOM_API_KEY", BaseURL: "http://127.0.0.1:1234/v1", ProxyAllow: []string{"127.0.0.1:1234"}},
			map[string]any{"stream_idle_timeout": "30m"}},
		{"openai at a base URL", policy.Model{Provider: "openai", Name: "m", APIKeyEnv: "OPENAI_API_KEY", BaseURL: "http://192.168.1.20:8000/v1", ProxyAllow: []string{"192.168.1.20:8000"}},
			map[string]any{"stream_idle_timeout": "30m"}},
		{"hosted, no window", policy.Model{Provider: "openai", Name: "gpt-5.5", APIKeyEnv: "OPENAI_API_KEY", ProxyAllow: []string{"api.openai.com:443"}},
			nil},
	}
	for _, c := range cases {
		in := testInput()
		in.Model = c.model
		res, err := ad.Compile(in)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var doc struct {
			Models map[string]map[string]any `yaml:"models"`
		}
		if err := yaml.Unmarshal(res.Files["agent.yaml"], &doc); err != nil {
			t.Fatal(err)
		}
		got, _ := doc.Models["main"]["provider_opts"].(map[string]any)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: provider_opts %v, want %v", c.name, got, c.want)
		}
		// The window is the model's own key: docker-agent refuses
		// provider_opts.context_size on any provider but its model runner.
		window, set := doc.Models["main"]["context_window"]
		if c.model.ContextWindow > 0 && window != int(c.model.ContextWindow) {
			t.Errorf("%s: context_window %v, want %d", c.name, window, c.model.ContextWindow)
		}
		if c.model.ContextWindow <= 0 && set {
			t.Errorf("%s: context_window %v rendered with no window in the policy", c.name, window)
		}
	}
}

// docker-agent's own limits that need no window: every result is cut, middle
// out, past twice the page (so only a result the tools server did not page
// is ever cut), and on an endpoint of the person's own the older results
// give way past half the window (64k tokens with none) and the conversation
// is compacted at 70% of it. A hosted model keeps every older result and
// is compacted at 80%, short of the harness's own 90%.
func TestDockerAgentCompileCapsToolResultsBesideTheWindow(t *testing.T) {
	ad, err := Get(DefaultName)
	if err != nil {
		t.Fatal(err)
	}
	own := policy.Model{Provider: "custom", Name: "qwen3.8-flash", APIKeyEnv: "CUSTOM_API_KEY", BaseURL: "http://127.0.0.1:1234/v1", ProxyAllow: []string{"127.0.0.1:1234"}}
	ownWindow := own
	ownWindow.ContextWindow = 32768
	cases := []struct {
		name  string
		model policy.Model
		want  map[string]any
		// env is the harness's own result limits, where the page is past
		// its 50 KiB and 2,000 lines.
		env map[string]string
	}{
		// The catalogue's 1M-token window: a 781 KiB page.
		{"hosted", policy.Model{Provider: "anthropic", Name: "claude-sonnet-5-5", APIKeyEnv: "MODEL_KEY", ProxyAllow: []string{"x:443"}},
			map[string]any{"max_tool_result_tokens": 399872, "compaction_threshold": 0.8},
			map[string]string{ToolResultMaxBytesEnv: "801792", ToolResultMaxLinesEnv: "31014"}},
		{"hosted, not in the catalogue", policy.Model{Provider: "anthropic", Name: "claude-next", APIKeyEnv: "MODEL_KEY", ProxyAllow: []string{"x:443"}},
			map[string]any{"max_tool_result_tokens": 24576, "compaction_threshold": 0.8}, nil},
		{"own, with a window", ownWindow,
			map[string]any{"max_tool_result_tokens": 12800, "max_old_tool_call_tokens": 16384, "compaction_threshold": 0.7}, nil},
		{"own, no window", own,
			map[string]any{"max_tool_result_tokens": 16384, "max_old_tool_call_tokens": 65536, "compaction_threshold": 0.7}, nil},
	}
	for _, c := range cases {
		in := testInput()
		in.Model = c.model
		res, err := ad.Compile(in)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var doc struct {
			Agents map[string]map[string]any `yaml:"agents"`
		}
		if err := yaml.Unmarshal(res.Files["agent.yaml"], &doc); err != nil {
			t.Fatal(err)
		}
		got := map[string]any{}
		for _, k := range []string{"max_tool_result_tokens", "max_old_tool_call_tokens", "compaction_threshold"} {
			if v, ok := doc.Agents["root"][k]; ok {
				got[k] = v
			}
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: root agent's limits %v, want %v", c.name, got, c.want)
		}
		if limit, _ := got["max_tool_result_tokens"].(int); int64(limit)*bytesPerToken < 2*PageBudget(DefaultName, c.model, "").Bytes {
			t.Errorf("%s: max_tool_result_tokens %d could cut one of the tools server's pages", c.name, limit)
		}
		env := map[string]string{}
		for _, e := range res.Agent.Env {
			if e.Name == ToolResultMaxBytesEnv || e.Name == ToolResultMaxLinesEnv {
				env[e.Name] = e.Value
			}
		}
		if len(env) == 0 {
			env = nil
		}
		if !reflect.DeepEqual(env, c.env) {
			t.Errorf("%s: the harness's result limits %v, want %v", c.name, env, c.env)
		}
		again, err := ad.Compile(in)
		if err != nil || !bytes.Equal(again.Files["agent.yaml"], res.Files["agent.yaml"]) {
			t.Errorf("%s: a second compile renders other bytes (%v)", c.name, err)
		}
	}
}

func TestDockerAgentCompileRefusesCustomWithoutABaseURL(t *testing.T) {
	ad, err := Get(DefaultName)
	if err != nil {
		t.Fatal(err)
	}
	in := testInput()
	in.Model = policy.Model{Provider: "custom", Name: "m", APIKeyEnv: "CUSTOM_API_KEY"}
	if _, err := ad.Compile(in); err == nil || !strings.Contains(err.Error(), "model.baseUrl") {
		t.Fatalf("custom without a base URL must refuse naming the field: %v", err)
	}
}

// docker-agent's clients read the credential from their own variable
// (ANTHROPIC_API_KEY, GEMINI_API_KEY, OPENAI_API_KEY — measured on
// 1.128.0, which refuses to start the anthropic and google clients
// without theirs and ignores a config-level token_key for them), so the
// container carries the key under that name whatever the policy calls
// the host variable it comes from; the harness block's apiKeyEnv
// override counts, as it does for the receipt (policy.KeyEnv).
func TestDockerAgentCompileNamesTheKeyForTheHarnessClient(t *testing.T) {
	ad, err := Get(DefaultName)
	if err != nil {
		t.Fatal(err)
	}
	keyVar := func(res Result) (name, from string) {
		for _, e := range res.Agent.Env {
			if e.FromHostEnv != "" {
				return e.Name, e.FromHostEnv
			}
		}
		return "", ""
	}
	cases := []struct {
		provider, policyVar, baseURL, wantName string
	}{
		{"anthropic", "MY_ANTHROPIC_KEY", "", "ANTHROPIC_API_KEY"},
		{"google", "GOOGLE_API_KEY", "", "GEMINI_API_KEY"},
		{"openai", "OPENAI_API_KEY", "", "OPENAI_API_KEY"},
		{"custom", "CUSTOM_API_KEY", "https://llm.example.net/v1", "OPENAI_API_KEY"},
		{"mistral", "MISTRAL_API_KEY", "", "MISTRAL_API_KEY"}, // a provider the harness knows and this table does not
	}
	for _, c := range cases {
		in := testInput()
		in.Model = policy.Model{Provider: c.provider, Name: "m", APIKeyEnv: c.policyVar, BaseURL: c.baseURL, ProxyAllow: []string{"x:443"}}
		res, err := ad.Compile(in)
		if err != nil {
			t.Fatalf("%s: %v", c.provider, err)
		}
		if name, from := keyVar(res); name != c.wantName || from != c.policyVar {
			t.Errorf("%s: key travels as %s from $%s; want %s from $%s", c.provider, name, from, c.wantName, c.policyVar)
		}
		if strings.Contains(string(res.Files["agent.yaml"]), "token_key") {
			t.Errorf("%s: token_key is not a mechanism every client has:\n%s", c.provider, res.Files["agent.yaml"])
		}
	}
	// The harness block's override names the host variable, as the
	// receipt's model.apiKey line does.
	in := testInput()
	in.Harness = policy.HarnessPolicy{APIKeyEnv: "TEAM_ANTHROPIC_KEY"}
	res, err := ad.Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	if name, from := keyVar(res); name != "ANTHROPIC_API_KEY" || from != "TEAM_ANTHROPIC_KEY" {
		t.Errorf("harness override: key travels as %s from $%s", name, from)
	}
}

// An Anthropic subscription token is admitted from Claude Code alone — by
// Anthropic's terms and by the API — so the container harness refuses it at
// compile time, naming the harness that can use it and the key this one
// needs. The refusal is a plan-time fact, so `agentry run --plan` shows it
// before any container starts.
func TestDockerAgentCompileRefusesASubscriptionToken(t *testing.T) {
	ad, err := Get(DefaultName)
	if err != nil {
		t.Fatal(err)
	}
	in := testInput()
	in.Model.APIKeyKind = policy.KeyKindSubscription
	_, err = ad.Compile(in)
	if err == nil {
		t.Fatal("a subscription token must be refused by the container harness")
	}
	if got, want := err.Error(), "apiKeyKind subscription: "+policy.SubscriptionTokenSentence; !strings.Contains(got, want) || strings.Contains(got, "key is an Anthropic") {
		t.Errorf("refusal %q, want it to carry %q", got, want)
	}
	for _, want := range []string{"subscription token", "Claude Code", "--adapter claude", "API key"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q lacks %q", err, want)
		}
	}
	// An API key's plan holds the value to that kind at run time.
	res, err := ad.Compile(testInput())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Agent.Env {
		if e.FromHostEnv != "" && (e.ExpectedKind == nil || e.ExpectedKind.Kind != "api" || e.ExpectedKind.Provider != "anthropic") {
			t.Errorf("the key's env does not record the api kind: %+v", e)
		}
	}
	// Other providers have one kind of key: nothing to expect.
	in = testInput()
	in.Model = policy.Model{Provider: "openai", Name: "m", APIKeyEnv: "OPENAI_API_KEY", ProxyAllow: []string{"x:443"}}
	res, err = ad.Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Agent.Env {
		if e.FromHostEnv != "" && e.ExpectedKind != nil {
			t.Errorf("openai's key carries an expectation: %+v", e)
		}
	}
}

// A Claude model that binds its thinking blocks to the conversation is
// configured to have the API drop a block whose system prompt or tools have
// changed since it was made, which a conversation continued into a new
// segment meets, with its thinking display left at its default; no thinking
// budget is written, so the model's own effort holds. Every other model's
// block is left as the harness's default, and both modes compile the same
// model block.
func TestDockerAgentCompileDropsThinkingBoundToAnEarlierPrompt(t *testing.T) {
	ad, err := Get(DefaultName)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		provider, model string
		binds           bool
	}{
		{"anthropic", "claude-sonnet-5-5", true},
		{"anthropic", "claude-opus-5-5", true},
		{"anthropic", "claude-haiku-5-5", true},
		{"anthropic", "claude-sonnet-5.6", true},
		{"anthropic", "claude-opus-6", true},
		{"anthropic", "anthropic.claude-sonnet-5-5@v1", true},
		{"anthropic", "claude-sonnet-5", false},
		{"anthropic", "claude-opus-5", false},
		{"anthropic", "claude-sonnet-4-5", false},
		{"anthropic", "claude-haiku-4-5", false},
		{"anthropic", "claude-sonnet-4-20250514", false},
		{"anthropic", "claude-3-7-sonnet-latest", false},
		{"anthropic", "claude-fable-5-1", false},
		{"openrouter", "anthropic/claude-sonnet-5-5", false},
	}
	for _, c := range cases {
		for _, mode := range []manifest.Mode{manifest.ModeAutonomous, manifest.ModeInteractive} {
			in := testInput()
			in.Mode = mode
			in.Model = policy.Model{Provider: c.provider, Name: c.model, APIKeyEnv: "MODEL_KEY", ProxyAllow: []string{"x:443"}}
			res, err := ad.Compile(in)
			if err != nil {
				t.Fatalf("%s %s: %v", c.model, mode, err)
			}
			var doc struct {
				Models map[string]map[string]any `yaml:"models"`
			}
			if err := yaml.Unmarshal(res.Files["agent.yaml"], &doc); err != nil {
				t.Fatal(err)
			}
			main := doc.Models["main"]
			var want map[string]any
			if c.binds {
				want = map[string]any{"thinking_prefix_mismatch": "drop_block", "thinking_display": "omitted"}
			}
			got, _ := main["provider_opts"].(map[string]any)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s: provider_opts %v, want %v", c.model, mode, got, want)
			}
			if b, ok := main["thinking_budget"]; ok {
				t.Errorf("%s %s: thinking_budget %v written; the model's own effort is to hold", c.model, mode, b)
			}
		}
	}
}

// An endpoint of the person's own that takes no key is given none to
// resolve: docker-agent's client gets a stand-in it needs to start, and
// codex a provider with no env_key. An endpoint with a key variable still
// resolves its key from it.
func TestAnEndpointThatTakesNoKeyIsGivenNoneToResolve(t *testing.T) {
	keyless := policy.Model{Provider: "custom", Name: "qwen3", BaseURL: "http://192.0.2.10:8080/v1", ProxyAllow: []string{"192.0.2.10:8080"}}
	da, err := Get(DefaultName)
	if err != nil {
		t.Fatal(err)
	}
	in := testInput()
	in.Model = keyless
	res, err := da.Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	given := false
	for _, e := range res.Agent.Env {
		if e.FromHostEnv != "" || e.FromKeyring != "" {
			t.Errorf("docker-agent on an endpoint that takes no key resolves %+v", e)
		}
		if e.Name == "OPENAI_API_KEY" && e.Value == NoKeyStandIn {
			given = true
		}
	}
	if !given {
		t.Errorf("docker-agent's openai client is given no stand-in key: %+v", res.Agent.Env)
	}

	for _, name := range []string{CodexAdapterName, CodexImageAdapterName} {
		ad, err := Get(name)
		if err != nil {
			t.Fatal(err)
		}
		in := codexInput()
		in.Model = keyless
		res, err := ad.Compile(in)
		if err != nil {
			t.Fatalf("%s on an endpoint that takes no key: %v", name, err)
		}
		vars := slices.Clone(res.Agent.Env)
		if res.Host != nil {
			vars = append(vars, res.Host.Env...)
		}
		for _, e := range vars {
			if e.FromHostEnv != "" || e.FromKeyring != "" {
				t.Errorf("%s on an endpoint that takes no key resolves %+v", name, e)
			}
		}
		if cfg := string(res.Files[codexConfigFile]); strings.Contains(cfg, "env_key") {
			t.Errorf("%s names an env_key for an endpoint that takes no key:\n%s", name, cfg)
		}
	}

	in = testInput()
	in.Model = keyless
	in.Model.APIKeyEnv = "LAB_API_KEY"
	res, err = da.Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Agent.Env {
		if e.Name == "OPENAI_API_KEY" && (e.FromHostEnv != "LAB_API_KEY" || e.Value != "") {
			t.Errorf("an endpoint with a key variable: %+v", e)
		}
	}
}
