package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry/pkg/manifest"

	"github.com/blaktron/agentry-cli/pkg/runner/browser"
	"github.com/blaktron/agentry-cli/pkg/runner/modelfacts"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/applink"
	"github.com/blaktron/agentry-cli/runnerimage/desktoplink"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
	"github.com/blaktron/agentry-cli/runnerimage/hostlink"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

func agentryHarnessInput() Input {
	return Input{
		Mode:         manifest.ModeAutonomous,
		Instruction:  "You are an agent.",
		Model:        policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-x", APIKeyEnv: "MY_ANTHROPIC_KEY", ContextWindow: 200000},
		HarnessImage: "agentry-runner:1.2.3",
		GatewayURL:   spec.GatewayURL(),
	}
}

func TestAgentryHarnessCompilesAConfigurationItsHarnessReads(t *testing.T) {
	r, err := (&agentryHarnessAdapter{}).Compile(agentryHarnessInput())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
	if err != nil {
		t.Fatalf("the harness would refuse what the adapter wrote: %v", err)
	}
	want := proto.Config{
		Version:    proto.Version,
		Model:      proto.Model{API: proto.APIAnthropic, Name: "claude-x", KeyEnv: "AGENTRY_MODEL_KEY", MaxOutputTokens: 32000, ContextWindow: 200000},
		System:     "You are an agent.",
		Gateway:    proto.Gateway{URL: spec.GatewayURL(), TokenEnv: spec.GatewayTokenEnv},
		SessionDir: spec.SessionMount,
		// The page a 200,000-token window is given: a fifth of it at four
		// bytes a token, in whole KiB.
		Results:          &proto.Results{MaxBytes: 156 << 10},
		Scrub:            &proto.Scrub{Unchanged: []string{"read_input", "search_inputs"}},
		Loop:             &proto.Loop{Repeats: 3, CycleRepeats: 3, MaxPeriod: 4, Window: 20, Stale: 12, EscalateAfter: 2, Summaries: 1},
		LengthRecoveries: 2,
		// Past the half hour the longest tool gives itself.
		CallTimeoutSeconds: 2100,
		ColdClear:          &proto.ColdClear{AfterSeconds: 300, KeepTurns: 2, KeepBrowser: 2, MinBytes: 4096},
		Compaction:         &proto.Compaction{Threshold: 0.8, Checkpoint: agentryHarnessCheckpointText, Notes: spec.ChecklistForHarness},
		// An overloaded server on a schedule of its own: up to eight
		// more attempts over two and a half to five and a quarter minutes.
		Retry: &proto.Retry{Attempts: 3, BaseSeconds: 2, MaxSeconds: 60, IdleSeconds: 300,
			Capacity: &proto.Schedule{Attempts: 8, BaseSeconds: 5, MaxSeconds: 60}},
		// The tools server's reads are sent together, eight at most.
		Calls: &proto.Calls{MaxInFlight: 8, Overlap: toolsrv.Overlapping(), Alone: runnersAlone(), Hinted: true},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("configuration %+v\nwant          %+v", cfg, want)
	}
	if len(r.Files) != 1 {
		t.Errorf("plan files: %d, want the configuration alone", len(r.Files))
	}

	a := r.Agent
	if a.Image != "agentry-runner:1.2.3" || a.User != "65534:65534" || !a.ReadOnlyRoot || !a.StdinTask {
		t.Errorf("agent container: %+v", a)
	}
	if got := strings.Join(a.Argv, " "); got != "harness run --config /plan/harness.json --conversation "+spec.PHConversation {
		t.Errorf("argv: %s", got)
	}
	var key spec.EnvVar
	for _, v := range a.Env {
		if v.Name == "AGENTRY_MODEL_KEY" {
			key = v
		}
	}
	if key.FromHostEnv != "MY_ANTHROPIC_KEY" || key.Value != "" || key.ExpectedKind == nil || key.ExpectedKind.Provider != policy.ProviderAnthropic {
		t.Errorf("the key's variable: %+v", key)
	}
	writable := 0
	for _, m := range a.Mounts {
		if !m.ReadOnly {
			writable++
			if m.Target != spec.SessionMount {
				t.Errorf("a writable mount at %s", m.Target)
			}
		}
	}
	if writable != 1 {
		t.Errorf("%d writable mounts, want the conversation's record alone", writable)
	}
	if r.Resume == nil || r.Resume.StoreOwner != a.User {
		t.Errorf("the record is not given to the user the harness runs as: %+v", r.Resume)
	}
	if r.Session != nil || r.ResultKind != "text" || r.Model != "anthropic/claude-x" {
		t.Errorf("result: session %v, kind %q, model %q", r.Session, r.ResultKind, r.Model)
	}
}

func TestAgentryHarnessTakesThePolicysOutputLimitAndASchema(t *testing.T) {
	in := agentryHarnessInput()
	in.Model.MaxOutputTokens = 4096
	in.Model.BaseURL = "https://gateway.example/anthropic/"
	in.SchemaJSON = []byte(`{"type":"object"}`)
	r, err := (&agentryHarnessAdapter{}).Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.MaxOutputTokens != 4096 || cfg.Model.BaseURL != "https://gateway.example/anthropic" {
		t.Errorf("model: %+v", cfg.Model)
	}
	if r.ResultKind != "json" || !strings.Contains(cfg.System, `{"type":"object"}`) {
		t.Errorf("a schema: kind %q, system %q", r.ResultKind, cfg.System)
	}
}

func TestAgentryHarnessRefusesWhatItCannotRun(t *testing.T) {
	cases := map[string]func(*Input){
		"a server of the person's own with no address": func(in *Input) { in.Model.Provider = "custom" },
		"the registry's models with no address":        func(in *Input) { in.Model.Provider = policy.ProviderAgentry },
		"a subscription token":                         func(in *Input) { in.Model.APIKeyKind = policy.KeyKindSubscription },
		"a provider it does not reach":                 func(in *Input) { in.Model.Provider = "amazon-bedrock" },
	}
	for name, edit := range cases {
		in := agentryHarnessInput()
		edit(&in)
		var refusal *Refusal
		if _, err := (&agentryHarnessAdapter{}).Compile(in); !errors.As(err, &refusal) {
			t.Errorf("%s: not refused: %v", name, err)
		}
	}
	in := agentryHarnessInput()
	in.Mode = "sideways"
	var refusal *Refusal
	if _, err := (&agentryHarnessAdapter{}).Compile(in); err == nil || errors.As(err, &refusal) {
		t.Errorf("an unknown mode: %v", err)
	}
}

func TestAgentryHarnessReachesAServerOfThePersonsOwn(t *testing.T) {
	in := agentryHarnessInput()
	in.Model = policy.Model{Provider: "custom", Name: "Qwen3.6-35B-A3B", BaseURL: "http://agentry-host.internal:1234/v1/", APIKeyEnv: "LOCAL_KEY", ContextWindow: 65536}
	r, err := (&agentryHarnessAdapter{}).Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
	if err != nil {
		t.Fatalf("the harness would refuse what the adapter wrote: %v", err)
	}
	m := cfg.Model
	if m.API != proto.APIChat || m.BaseURL != "http://agentry-host.internal:1234/v1" || m.KeyEnv != "AGENTRY_MODEL_KEY" || m.ContextWindow != 65536 {
		t.Errorf("model: %+v", m)
	}
	// The family's profile, the one every container harness is given.
	sampling, opts := modelSettings(in.Model)
	if m.Sampling == nil || m.Sampling.Temperature == nil || *m.Sampling.Temperature != *sampling.Temperature || int64(m.MaxOutputTokens) != sampling.MaxTokens {
		t.Errorf("sampling %+v and limit %d, want the profile's %+v", m.Sampling, m.MaxOutputTokens, sampling)
	}
	if opts.ReplayReasoning != nil && m.ReplayReasoning != *opts.ReplayReasoning {
		t.Errorf("replayReasoning %v, want the profile's %v", m.ReplayReasoning, *opts.ReplayReasoning)
	}
	if opts.ExtraBody != nil && !strings.Contains(string(m.ExtraBody), "chat_template_kwargs") {
		t.Errorf("extra body %s, want the profile's template arguments", m.ExtraBody)
	}
	var key spec.EnvVar
	for _, v := range r.Agent.Env {
		if v.Name == "AGENTRY_MODEL_KEY" {
			key = v
		}
	}
	if key.FromHostEnv != "LOCAL_KEY" || key.ExpectedKind != nil {
		t.Errorf("the key's variable: %+v", key)
	}

	// The person's own keys win over the profile's.
	temp := 0.11
	in.Model.Sampling = &policy.Sampling{Temperature: &temp}
	in.Model.MaxOutputTokens = 1234
	r, _ = (&agentryHarnessAdapter{}).Compile(in)
	cfg, _ = proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
	if *cfg.Model.Sampling.Temperature != 0.11 || cfg.Model.MaxOutputTokens != 1234 {
		t.Errorf("the policy's own sampling and limit: %+v", cfg.Model)
	}
}

func TestAgentryHarnessRoutersAndCredits(t *testing.T) {
	for provider, want := range map[string]string{
		policy.ProviderOpenRouter:  "https://openrouter.ai/api/v1",
		policy.ProviderHuggingFace: "https://router.huggingface.co/v1",
		policy.ProviderPoe:         "https://api.poe.com/v1",
		policy.ProviderVultr:       "https://api.vultrinference.com/v1",
	} {
		in := agentryHarnessInput()
		in.Model = policy.Model{Provider: provider, Name: "some/model", APIKeyEnv: "ROUTER_KEY"}
		r, err := (&agentryHarnessAdapter{}).Compile(in)
		if err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
		if err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		if cfg.Model.API != proto.APIChat || cfg.Model.BaseURL != want || cfg.Model.Sampling != nil || cfg.Model.MaxOutputTokens != 0 || cfg.Model.CacheControl {
			t.Errorf("%s: %+v", provider, cfg.Model)
		}
		if r.Model != provider+"/some/model" {
			t.Errorf("%s: the receipt's model is %q", provider, r.Model)
		}
	}

	// The registry's own models: its address from the policy, the run's
	// credits session as the key, never a variable of the person's.
	in := agentryHarnessInput()
	in.Model = policy.Model{Provider: policy.ProviderAgentry, Name: "a-model", BaseURL: "https://registry.example/api/v1/x/inference/v1", APIKeyEnv: "IGNORED"}
	r, err := (&agentryHarnessAdapter{}).Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range r.Agent.Env {
		if v.FromHostEnv != "" || v.FromKeyring != "" {
			t.Errorf("a credit-paid run is given a variable of the person's: %+v", v)
		}
		if v.Name == "AGENTRY_MODEL_KEY" && !v.FromInference {
			t.Errorf("the key is not the run's credits session: %+v", v)
		}
	}
}

// A Claude model reached at OpenRouter's address is sent the cache markers
// OpenRouter passes through to Anthropic; any other model there, a Claude
// model behind another router or server, and OpenRouter named at another
// address are not.
func TestAgentryHarnessMarksForCachingOnlyAClaudeModelBehindOpenRouter(t *testing.T) {
	for _, tc := range []struct {
		model  policy.Model
		marked bool
	}{
		{policy.Model{Provider: policy.ProviderOpenRouter, Name: "anthropic/claude-sonnet-5.5"}, true},
		{policy.Model{Provider: policy.ProviderOpenRouter, Name: "~anthropic/claude-sonnet-latest"}, true},
		{policy.Model{Provider: policy.ProviderOpenRouter, Name: "anthropic/claude-sonnet-5.5", BaseURL: "https://openrouter.ai/api/v1/"}, true},
		{policy.Model{Provider: policy.ProviderOpenRouter, Name: "anthropic/claude-sonnet-5.5", BaseURL: "https://proxy.example/v1"}, false},
		{policy.Model{Provider: policy.ProviderOpenRouter, Name: "openai/gpt-6-sol"}, false},
		{policy.Model{Provider: policy.ProviderOpenRouter, Name: "google/anthropic/x"}, false},
		{policy.Model{Provider: policy.ProviderVultr, Name: "anthropic/claude-sonnet-5.5"}, false},
		{policy.Model{Provider: policy.ProviderHuggingFace, Name: "anthropic/claude-sonnet-5.5"}, false},
		{policy.Model{Provider: "custom", Name: "anthropic/claude-sonnet-5.5", BaseURL: "http://localhost:8080/v1"}, false},
		{policy.Model{Provider: "custom", Name: "anthropic/claude-sonnet-5.5", BaseURL: "https://openrouter.ai/api/v1"}, true},
		{policy.Model{Provider: "custom", Name: "qwen/qwen3.6-35b-a3b", BaseURL: "https://openrouter.ai/api/v1"}, false},
	} {
		in := agentryHarnessInput()
		tc.model.APIKeyEnv = "ROUTER_KEY"
		in.Model = tc.model
		r, err := (&agentryHarnessAdapter{}).Compile(in)
		if err != nil {
			t.Fatalf("%+v: %v", tc.model, err)
		}
		cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
		if err != nil {
			t.Fatalf("%+v: the harness would refuse what the adapter wrote: %v", tc.model, err)
		}
		if cfg.Model.CacheControl != tc.marked {
			t.Errorf("%+v: cacheControl %v", tc.model, cfg.Model.CacheControl)
		}
	}
}

func TestAgentryHarnessReachesOpenAIsOwnAPI(t *testing.T) {
	in := agentryHarnessInput()
	in.Model = policy.Model{Provider: policy.ProviderOpenAI, Name: "gpt-x", APIKeyEnv: "MY_OPENAI_KEY", MaxOutputTokens: 9000}
	r, err := (&agentryHarnessAdapter{}).Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
	if err != nil {
		t.Fatalf("the harness would refuse what the adapter wrote: %v", err)
	}
	if m := cfg.Model; m.API != proto.APIResponses || m.BaseURL != "" || m.KeyEnv != "AGENTRY_MODEL_KEY" || m.MaxOutputTokens != 9000 || m.Sampling != nil {
		t.Errorf("model: %+v", m)
	}
	found := false
	for _, v := range r.Agent.Env {
		if v.Name == "AGENTRY_MODEL_KEY" && v.FromHostEnv == "MY_OPENAI_KEY" {
			found = true
		}
	}
	if !found {
		t.Errorf("the key's variable: %+v", r.Agent.Env)
	}
}

func TestAgentryHarnessReachesGemini(t *testing.T) {
	in := agentryHarnessInput()
	in.Model = policy.Model{Provider: "google", Name: "gemini-x", APIKeyEnv: "GEMINI_API_KEY"}
	r, err := (&agentryHarnessAdapter{}).Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
	if err != nil {
		t.Fatalf("the harness would refuse what the adapter wrote: %v", err)
	}
	if m := cfg.Model; m.API != proto.APIGemini || m.BaseURL != "" || m.KeyEnv != "AGENTRY_MODEL_KEY" || m.Sampling != nil {
		t.Errorf("model: %+v", m)
	}
	if r.Model != "google/gemini-x" {
		t.Errorf("the receipt's model is %q", r.Model)
	}
}

func TestAgentryHarnessFillsWhatTheCatalogueKnows(t *testing.T) {
	const id = "claude-sonnet-5-5"
	facts, ok := modelfacts.Lookup(policy.ProviderAnthropic, id)
	if !ok || !facts.Priced || facts.ContextWindow <= 0 || facts.MaxOutput <= 0 {
		t.Fatalf("the catalogue no longer holds %s with a window, an output limit and prices: %+v", id, facts)
	}
	compile := func(m policy.Model) proto.Model {
		t.Helper()
		in := agentryHarnessInput()
		in.Model = m
		r, err := (&agentryHarnessAdapter{}).Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Model
	}

	m := compile(policy.Model{Provider: policy.ProviderAnthropic, Name: id, APIKeyEnv: "K"})
	if int64(m.ContextWindow) != facts.ContextWindow || int64(m.MaxOutputTokens) != facts.MaxOutput {
		t.Errorf("window %d and output limit %d, want the catalogue's %d and %d", m.ContextWindow, m.MaxOutputTokens, facts.ContextWindow, facts.MaxOutput)
	}
	if m.Prices == nil || *m.Prices != (proto.Prices{Input: facts.Input, CacheRead: facts.CacheRead, CacheWrite: facts.CacheWrite, Output: facts.Output}) {
		t.Errorf("prices %+v, want the catalogue's %+v", m.Prices, facts)
	}

	// What the policy says wins over the catalogue.
	m = compile(policy.Model{Provider: policy.ProviderAnthropic, Name: id, APIKeyEnv: "K", ContextWindow: 200000, MaxOutputTokens: 4096})
	if m.ContextWindow != 200000 || m.MaxOutputTokens != 4096 || m.Prices == nil {
		t.Errorf("the policy's own window and limit: %+v", m)
	}

	// A model the catalogue does not hold has no facts, and none are made
	// up; neither has a server of the person's own, whatever its model is
	// called, nor the registry's endpoint.
	for name, pm := range map[string]policy.Model{
		"unknown":        {Provider: policy.ProviderAnthropic, Name: "claude-not-yet", APIKeyEnv: "K"},
		"own server":     {Provider: "custom", Name: id, BaseURL: "http://agentry-host.internal:1234/v1", APIKeyEnv: "K"},
		"openai at base": {Provider: policy.ProviderOpenAI, Name: "gpt-4o-mini", BaseURL: "http://agentry-host.internal:1234/v1", APIKeyEnv: "K"},
		"registry":       {Provider: policy.ProviderAgentry, Name: id, BaseURL: "https://registry.example/api/v1/x/inference/v1"},
	} {
		if m := compile(pm); m.Prices != nil || m.ContextWindow != 0 {
			t.Errorf("%s: facts were filled in: %+v", name, m)
		}
	}
}

func TestAgentryHarnessSendsNoKeyToAServerThatTakesNone(t *testing.T) {
	in := agentryHarnessInput()
	in.Model = policy.Model{Provider: "custom", Name: "local", BaseURL: "http://agentry-host.internal:11434/v1"}
	if !policy.TakesNoKey(in.Harness, in.Model) {
		t.Skip("the policy treats this model as taking a key")
	}
	r, err := (&agentryHarnessAdapter{}).Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.KeyEnv != "" {
		t.Errorf("keyEnv %q, want none", cfg.Model.KeyEnv)
	}
	for _, v := range r.Agent.Env {
		if v.Name == "AGENTRY_MODEL_KEY" {
			t.Errorf("a key variable for a server that takes none: %+v", v)
		}
	}
}

func TestAgentryHarnessEvents(t *testing.T) {
	a := &agentryHarnessAdapter{}
	one := func(line string) Event {
		t.Helper()
		evs := a.Events([]byte(line))
		if len(evs) != 1 {
			t.Fatalf("%s: %d events, want 1", line, len(evs))
		}
		if string(evs[0].Raw) != line {
			t.Errorf("the raw line was not kept: %s", evs[0].Raw)
		}
		return evs[0]
	}

	if ev := one(`{"v":1,"seq":2,"type":"text","text":"Hel"}`); ev.Kind != EventAssistantText || ev.Text != "Hel" || !ev.Delta {
		t.Errorf("text: %+v", ev)
	}
	// Reasoning is never the result, so the event carries none of it. What
	// the model reasoned stays in the raw line, which the run's event
	// receipt keeps masked, as the default harness's adapter does too.
	if ev := one(`{"v":1,"seq":3,"type":"reasoning","text":"private"}`); ev.Kind != EventReasoning || ev.Text != "" || !strings.Contains(string(ev.Raw), `"text":"private"`) {
		t.Errorf("reasoning: %+v", ev)
	}
	if ev := one(`{"v":1,"seq":4,"type":"tool_call","callId":"c1","tool":"fs_read","arguments":{"path":"a"}}`); ev.Kind != EventToolCall || ev.Tool != "fs_read" || ev.Text != "fs_read" || ev.CallID != "c1" {
		t.Errorf("tool call: %+v", ev)
	}
	if ev := one(`{"v":1,"seq":5,"type":"tool_result","callId":"c1","tool":"fs_read","text":"no such file","failed":true}`); ev.Kind != EventToolResult || !ev.Failed || ev.Text != "no such file" || ev.CallID != "c1" || ev.Redacted {
		t.Errorf("tool result: %+v", ev)
	}
	if ev := one(`{"v":1,"seq":6,"type":"tool_result","callId":"c2","tool":"read_input","unchanged":true}`); ev.Kind != EventToolResult || !ev.Redacted || ev.Text != "" {
		t.Errorf("a result passed on unchanged: %+v", ev)
	}
	ev := one(`{"v":1,"seq":7,"type":"usage","usage":{"input":10,"cacheRead":900,"cacheWrite":40,"output":30,"contextTokens":950,"contextLimit":200000,"costUsd":0.0123}}`)
	if ev.Kind != EventUsage || ev.InputTokens != 950 || ev.OutputTokens != 30 || ev.ContextTokens != 950 || ev.ContextLimit != 200000 || ev.CostUSD != 0.0123 {
		t.Errorf("usage: %+v", ev)
	}
	// A harness that says nothing of the cache, the model or the times
	// leaves each unreported, and a zero is not taken for a count.
	if ev.CacheReported || ev.CachedInputTokens != 0 || ev.CacheWriteInputTokens != 0 || ev.Model != "" || !ev.Started.IsZero() || !ev.FirstByte.IsZero() || !ev.Ended.IsZero() {
		t.Errorf("usage with nothing more reported: %+v", ev)
	}
	ev = one(`{"v":2,"seq":7,"type":"usage","usage":{"input":10,"cacheRead":900,"cacheWrite":40,"cacheReported":true,"output":30,"model":"claude-x-1","started":"2026-01-02T03:04:05.5Z","firstByte":"2026-01-02T03:04:07.75Z","ended":"2026-01-02T03:04:09Z","contextTokens":950}}`)
	if ev.InputTokens != 950 || !ev.CacheReported || ev.CachedInputTokens != 900 || ev.CacheWriteInputTokens != 40 || ev.Model != "claude-x-1" {
		t.Errorf("usage with its cache counts and model: %+v", ev)
	}
	if ev.FirstByte.Sub(ev.Started) != 2250*time.Millisecond || ev.Ended.Sub(ev.Started) != 3500*time.Millisecond || ev.Started.UTC().Hour() != 3 {
		t.Errorf("a request's times: %s, %s, %s", ev.Started, ev.FirstByte, ev.Ended)
	}
	if ev := one(`{"v":2,"seq":7,"type":"usage","usage":{"input":10,"cacheRead":0,"cacheWrite":0,"cacheReported":true,"output":30,"started":"yesterday","contextTokens":10}}`); !ev.CacheReported || ev.CachedInputTokens != 0 || !ev.Started.IsZero() {
		t.Errorf("a count of nothing read from the cache, and a time that cannot be read: %+v", ev)
	}
	if ev := one(`{"v":2,"seq":5,"type":"tool_result","callId":"c1","tool":"fs_read","text":"ok","durationMs":1250}`); !ev.Timed || ev.Duration != 1250*time.Millisecond {
		t.Errorf("a timed result: %+v", ev)
	}
	if ev := one(`{"v":2,"seq":5,"type":"tool_result","callId":"c1","tool":"fs_read","text":"ok","durationMs":0}`); !ev.Timed || ev.Duration != 0 {
		t.Errorf("a result timed at under a millisecond: %+v", ev)
	}
	if ev := one(`{"v":2,"seq":5,"type":"tool_result","callId":"c1","tool":"fs_read","text":"ok"}`); ev.Timed {
		t.Errorf("a result with no time: %+v", ev)
	}
	for _, ms := range []string{"-1", "9300000000000000", "2592000001"} {
		if ev := one(`{"v":2,"seq":5,"type":"tool_result","callId":"c1","tool":"fs_read","text":"ok","durationMs":` + ms + `}`); ev.Kind != EventToolResult || ev.Timed || ev.Duration != 0 {
			t.Errorf("a result said to have taken %s ms: %+v", ms, ev)
		}
	}
	if ev := one(`{"v":1,"seq":8,"type":"turn_end","reason":"answer_cut"}`); ev.Kind != EventAnswerCut {
		t.Errorf("a cut answer: %+v", ev)
	}
	if ev := one(`{"v":1,"seq":8,"type":"turn_end","reason":"max_steps"}`); ev.Kind != EventError {
		t.Errorf("the step limit: %+v", ev)
	}
	// A reply the server ended for a reason the harness does not know is
	// the run's failure, in the server's word.
	if ev := one(`{"v":2,"seq":8,"type":"turn_end","reason":"stop_reason","stopReason":"pause_turn","text":"Half"}`); ev.Kind != EventError || !strings.Contains(ev.Text, `"pause_turn"`) {
		t.Errorf("an ending the harness does not know: %+v", ev)
	}
	if ev := one(`{"v":2,"seq":8,"type":"turn_end","reason":"stop_reason"}`); ev.Kind != EventError || !strings.Contains(ev.Text, "gave no reason") {
		t.Errorf("an ending the server gave no reason for: %+v", ev)
	}
	// So is a turn in which the model's reply held nothing twice in a row.
	// It ends the run: nothing in its words is a failure to wait out.
	ev = one(`{"v":2,"seq":8,"type":"turn_end","reason":"empty"}`)
	if _, passing := TransientModelFailure(ev.Text); ev.Kind != EventError || !strings.Contains(ev.Text, "the model returned nothing") || passing || AtCapacity(ev.Text) {
		t.Errorf("a turn of empty replies: %+v", ev)
	}
	// A refused turn's failure is its error event, said once; its end
	// tells the engine why, in the closed list's word for the category.
	for line, want := range map[string]string{
		`{"v":2,"seq":9,"type":"turn_end","reason":"refused"}`:                                   "",
		`{"v":2,"seq":9,"type":"turn_end","reason":"refused","category":"reasoning_extraction"}`: "reasoning-extraction",
		`{"v":2,"seq":9,"type":"turn_end","reason":"refused","category":"weapons"}`:              "other",
	} {
		if ev := one(line); ev.Kind != EventModelRefused || ev.Text != want {
			t.Errorf("%s: %+v, want a refusal in %q", line, ev, want)
		}
	}
	for _, line := range []string{
		`{"v":1,"seq":1,"type":"ready","tools":["fs_read"]}`,
		`{"v":1,"seq":9,"type":"turn_end","reason":"answered","text":"Hello"}`,
		// A warning of a later version, which this adapter has no name for.
		`{"v":1,"seq":9,"type":"warning","code":"something"}`,
		`{"v":1,"seq":9,"type":"usage"}`,
		`{"v":2,"seq":9,"type":"a type of a later version"}`,
		`{"seq":9}`,
		`not json`,
	} {
		if ev := one(line); ev.Kind != EventOther {
			t.Errorf("%s: %+v, want other", line, ev)
		}
	}
	// The warning that comes before a turn the server ended, and an empty
	// reply the model was asked again after, are said and fail nothing:
	// the turn's end carries the failure, and an empty reply is no empty
	// answer of the run's.
	for _, line := range []string{
		`{"v":2,"seq":9,"type":"warning","code":"stop_reason","stopReason":"pause_turn","text":"The model's server ended a reply"}`,
		`{"v":2,"seq":9,"type":"warning","code":"empty_reply","count":1,"text":"A reply of the model held no text and no tool call"}`,
	} {
		if ev := one(line); ev.Kind == EventError || ev.Kind == EventEmptyAnswer || ev.Kind == EventOther || ev.Text == "" {
			t.Errorf("%s: %+v", line, ev)
		}
	}
	if evs := a.Events([]byte("  \n")); len(evs) != 0 {
		t.Errorf("a blank line: %+v", evs)
	}
}

// The engine reads an error's words to tell a server at capacity (wait and
// start again) and a passing failure (carry on from the record) from a
// failure that ends the run.
func TestAgentryHarnessErrorsSayWhatTheEngineActsOn(t *testing.T) {
	a := &agentryHarnessAdapter{}
	text := func(line string) (Event, string) {
		evs := a.Events([]byte(line))
		return evs[0], evs[0].Text
	}

	ev, s := text(`{"v":1,"seq":1,"type":"error","class":"capacity","status":529,"text":"Overloaded"}`)
	if ev.Kind != EventError || !AtCapacity(s) || !strings.Contains(s, "Overloaded") {
		t.Errorf("capacity: %+v", ev)
	}
	for _, line := range []string{
		`{"v":1,"seq":1,"type":"error","class":"rate_limit","status":429,"text":"slow down","retryAfterSeconds":20}`,
		`{"v":1,"seq":1,"type":"error","class":"server","status":500,"text":"Internal server error"}`,
		`{"v":1,"seq":1,"type":"error","class":"transport","text":"the reply's stream ended before the reply did"}`,
	} {
		ev, s := text(line)
		if _, ok := TransientModelFailure(s); ev.Kind != EventError || !ok {
			t.Errorf("%s\nis not read as a passing failure: %q", line, s)
		}
	}
	for _, line := range []string{
		`{"v":1,"seq":1,"type":"error","class":"auth","status":401,"text":"invalid x-api-key"}`,
		`{"v":1,"seq":1,"type":"error","class":"request","status":400,"text":"messages: field required"}`,
		// The harness has already tried a summary of the conversation, so
		// starting again on it would only be refused again.
		`{"v":1,"seq":1,"type":"error","class":"overflow","status":400,"text":"prompt is too long: 250001 tokens > 200000 maximum"}`,
		`{"v":1,"seq":1,"type":"error","class":"overflow","status":400,"text":"This model's maximum context length is 32768 tokens."}`,
		`{"v":1,"seq":1,"type":"error","class":"gateway","text":"tool gateway answered HTTP 401: no bearer"}`,
	} {
		ev, s := text(line)
		if _, ok := TransientModelFailure(s); ev.Kind != EventError || ok || AtCapacity(s) {
			t.Errorf("%s\nis read as a failure to wait out: %q", line, s)
		}
	}
	// A refusal ends the run whatever its words are: nothing in them is
	// read as a failure to wait out.
	for _, words := range []string{
		"the model's provider refused the reply (\"refusal\")",
		"the model's provider refused the reply: I can't help with a server that is overloaded or with HTTP 503 and rate limits.",
	} {
		line, _ := json.Marshal(proto.Event{V: 2, Seq: 1, Type: proto.TypeError, Class: proto.ClassRefusal, Text: words})
		ev, s := text(string(line))
		if _, ok := TransientModelFailure(s); ev.Kind != EventError || ok || AtCapacity(s) || !strings.Contains(s, "provider refused") {
			t.Errorf("a refusal that said %q is read as %q", words, s)
		}
	}
	// The category it named is said in the closed list's word, and only
	// that: a word outside the list is other.
	for category, want := range map[string]string{
		"":                              "the model's provider refused to answer;",
		"cyber":                         "the model's provider refused to answer (category cyber);",
		"frontier_llm":                  "the model's provider refused to answer (category frontier-llm);",
		"dangerous_content":             "the model's provider refused to answer (category dangerous-content);",
		"overloaded; try again in 60 s": "the model's provider refused to answer (category other);",
	} {
		line, _ := json.Marshal(proto.Event{V: 2, Seq: 1, Type: proto.TypeError, Class: proto.ClassRefusal, Category: category, Text: "the model's provider refused the reply"})
		ev, s := text(string(line))
		if _, ok := TransientModelFailure(s); ev.Kind != EventError || ok || AtCapacity(s) || !strings.HasPrefix(s, want) {
			t.Errorf("a refusal in category %q is read as %q", category, s)
		}
	}
	ev, s = text(`{"v":1,"seq":1,"type":"error","class":"credits","status":400,"text":"Your credit balance is too low to access the Anthropic API."}`)
	if ev.Kind != EventOutOfCredits || !strings.Contains(s, "credit balance is too low") {
		t.Errorf("no credits: %+v", ev)
	}
}

// What the harness does on a long run reaches the engine as the events it
// counts and acts on.
func TestAgentryHarnessLongRunEvents(t *testing.T) {
	a := &agentryHarnessAdapter{}
	one := func(line string) Event {
		t.Helper()
		evs := a.Events([]byte(line))
		if len(evs) != 1 || string(evs[0].Raw) != line {
			t.Fatalf("%s: %+v", line, evs)
		}
		return evs[0]
	}
	if ev := one(`{"v":2,"seq":5,"type":"warning","code":"loop_nudge","tool":"fs_read","count":5,"text":"5 identical rounds of calls (fs_read) in a row; the model was told to reach its goal another way."}`); ev.Kind != EventLoopNudge || !strings.Contains(ev.Text, "fs_read") {
		t.Errorf("a nudge: %+v", ev)
	}
	// What was cut is the word the receipt counts by.
	for reason, want := range map[string]string{"answer": "answer", "reasoning": "reasoning", "tool call": "tool call"} {
		if ev := one(`{"v":2,"seq":5,"type":"warning","code":"length_recovery","reason":"` + reason + `","count":1,"text":"A reply cut off…"}`); ev.Kind != EventLengthRecovery || ev.Text != want {
			t.Errorf("a recovery from a cut %s: %+v", reason, ev)
		}
	}
	if ev := one(`{"v":2,"seq":5,"type":"warning","code":"cold_clear","count":7,"reason":"cold cache","text":"7 old tool results…"}`); ev.Kind != EventResultsCleared || ev.Text != "cold cache" {
		t.Errorf("a clear: %+v", ev)
	}
	for _, reason := range []string{"threshold", "overflow", "loop"} {
		if ev := one(`{"v":2,"seq":5,"type":"warning","code":"compaction","reason":"` + reason + `","text":"The conversation was replaced…"}`); ev.Kind != EventCompaction || ev.Text != reason {
			t.Errorf("a compaction for %s: %+v", reason, ev)
		}
	}
	if ev := one(`{"v":2,"seq":5,"type":"warning","code":"retry","class":"capacity","status":529,"count":1,"text":"The model request failed…"}`); ev.Kind != EventModelRetry {
		t.Errorf("a retry: %+v", ev)
	}
	// A summary that could not be made is said with why one was wanted.
	for _, reason := range []string{"threshold", "overflow", "request", "loop"} {
		if ev := one(`{"v":2,"seq":5,"type":"warning","code":"compaction_failed","reason":"` + reason + `","text":"The conversation could not be summarised, so it was left as it was."}`); ev.Kind != EventCompactionFailed || ev.Text != reason {
			t.Errorf("a failed compaction for %s: %+v", reason, ev)
		}
	}
	if ev := one(`{"v":2,"seq":5,"type":"warning","code":"compaction_failed","text":"The conversation could not be summarised."}`); ev.Kind != EventCompactionFailed || ev.Text != "The conversation could not be summarised." {
		t.Errorf("a failed compaction with no reason: %+v", ev)
	}
	if ev := one(`{"v":2,"seq":5,"type":"warning","code":"command_refused","reason":"prompt","text":"The command \"prompt\" was not taken: a turn is under way."}`); ev.Kind != EventCommandRefused || ev.Text != `The command "prompt" was not taken: a turn is under way.` {
		t.Errorf("a refused command: %+v", ev)
	}
	// A reply with nothing in it is asked for again: no empty answer, which
	// would tell the engine the run's answer was empty.
	if ev := one(`{"v":2,"seq":5,"type":"warning","code":"empty_reply","count":1,"text":"The model's reply held no text and no call, so it was asked again."}`); ev.Kind != EventEmptyReply || !strings.Contains(ev.Text, "asked again") {
		t.Errorf("an empty reply: %+v", ev)
	}
	if ev := one(`{"v":2,"seq":5,"type":"warning","code":"stop_reason","stopReason":"pause_turn","text":"The model's server ended a reply for \"pause_turn\", so the reply was not taken for an answer and the turn ended there."}`); ev.Kind != EventStopReason || !strings.Contains(ev.Text, `"pause_turn"`) {
		t.Errorf("a reply ended for a reason the harness does not know: %+v", ev)
	}
	// The conversation's size after a summary, with no request's tokens.
	ev := one(`{"v":2,"seq":6,"type":"usage","usage":{"input":0,"cacheRead":0,"cacheWrite":0,"output":0,"contextTokens":812,"contextLimit":32768,"compacted":true,"costUsd":0.04}}`)
	if ev.Kind != EventUsage || !ev.ContextCompacted || ev.ContextTokens != 812 || ev.ContextLimit != 32768 || ev.InputTokens != 0 || ev.OutputTokens != 0 || ev.CostUSD != 0.04 {
		t.Errorf("usage after a compaction: %+v", ev)
	}
	if ev := one(`{"v":2,"seq":7,"type":"turn_ending"}`); ev.Kind != EventTurnEnding {
		t.Errorf("a turn about to end: %+v", ev)
	}
	// A turn ended for repeated calls is an error in words the engine
	// reads as a loop, so it starts the harness again with its message.
	if ev := one(`{"v":2,"seq":8,"type":"error","class":"loop","text":"loop detected: the model kept repeating calls (grep) that returned nothing new, after it was told and after the conversation was replaced by a summary"}`); ev.Kind != EventError || !strings.HasPrefix(ev.Text, "loop detected: ") {
		t.Errorf("a turn ended for repeated calls: %+v", ev)
	}
}

// The engine writes the harness's stdin through the adapter, and the harness
// reads what it wrote as the commands they are.
func TestAgentryHarnessFramesTheRunnersCommands(t *testing.T) {
	var a Adapter = &agentryHarnessAdapter{}
	g, ok := a.(Gated)
	if !ok {
		t.Fatal("the adapter's harness asks before a turn ends, and the adapter does not say so")
	}
	read := func(line []byte) proto.Command {
		t.Helper()
		if !bytes.HasSuffix(line, []byte("\n")) || bytes.Count(line, []byte("\n")) != 1 {
			t.Fatalf("not one line: %q", line)
		}
		var c proto.Command
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		return c
	}
	task := "Read <a.txt> & say\nwhat it holds.\u2028"
	if c := read(g.PromptCommand([]byte(task))); c.Type != proto.CmdPrompt || c.Text != task {
		t.Errorf("the prompt: %+v", c)
	}
	if c := read(g.EndingAnswer("Your checklist has open steps:\n- one (pending)")); c.Type != proto.CmdContinue || c.Text != "Your checklist has open steps:\n- one (pending)" {
		t.Errorf("an answer to go on: %+v", c)
	}
	if c := read(g.EndingAnswer("Go on.")); c.NoCalls {
		t.Errorf("an answer to go on forbids calls: %+v", c)
	}
	if c := read(g.WordsAnswer("Correct the output.")); c.Type != proto.CmdContinue || c.Text != "Correct the output." || !c.NoCalls {
		t.Errorf("an answer to go on in words only: %+v", c)
	}
	if c := read(g.EndingAnswer("")); c.Type != proto.CmdAccept || c.Text != "" {
		t.Errorf("an answer to end: %+v", c)
	}
	w, ok := a.(WindsDown)
	if !ok {
		t.Fatal("the adapter's harness takes a message mid-turn, and the adapter does not say so")
	}
	if c := read(w.SteerCommand("Time is short.")); c.Type != proto.CmdSteer || c.Text != "Time is short." || !c.Runtime {
		t.Errorf("the notice: %+v", c)
	}
	last := w.LastAskCommands("Answer now.")
	cut := bytes.IndexByte(last, '\n') + 1
	if c := read(last[:cut]); c.Type != proto.CmdInterrupt {
		t.Errorf("the stop before the last ask: %+v", c)
	}
	if c := read(last[cut:]); c != (proto.Command{Type: proto.CmdPrompt, Text: "Answer now.", NoCalls: true}) {
		t.Errorf("the last ask: %+v", c)
	}
	// The harness's word that the runner stopped its turn.
	if evs := a.Events([]byte(`{"type":"turn_end","reason":"interrupted","v":2,"seq":9}`)); len(evs) != 1 || evs[0].Kind != EventTurnStopped {
		t.Errorf("a stopped turn reads as %+v", evs)
	}
}

// The long-run settings follow the model's server and the plan.
func TestAgentryHarnessLongRunSettings(t *testing.T) {
	config := func(in Input) proto.Config {
		t.Helper()
		r, err := (&agentryHarnessAdapter{}).Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	// A server of the person's own with a small window: a smaller page, an
	// earlier summary, a longer wait for a reply, and a cache taken to live
	// as long as any server's.
	own := agentryHarnessInput()
	own.Model = policy.Model{Provider: "custom", Name: "qwen3.6", BaseURL: "http://agentry-host.internal:1234/v1", ContextWindow: 32768}
	cfg := config(own)
	if cfg.Results.MaxBytes != int(PageBudget(AgentryHarnessAdapterName, own.Model, "").Bytes) || cfg.Results.MaxBytes >= 48<<10 {
		t.Errorf("the result limit: %d", cfg.Results.MaxBytes)
	}
	if cfg.Compaction.Threshold != 0.7 || cfg.Retry.IdleSeconds != 1800 || cfg.ColdClear.AfterSeconds != 3600 {
		t.Errorf("compaction %+v, retry %+v, clear %+v", cfg.Compaction, cfg.Retry, cfg.ColdClear)
	}
	// A server of the person's own with a window of a million tokens is
	// summarised at its share of the window, with no size of its own.
	large := agentryHarnessInput()
	large.Model = policy.Model{Provider: "custom", Name: "qwen4", BaseURL: "http://agentry-host.internal:1234/v1", ContextWindow: 1 << 20}
	if cfg := config(large); cfg.Compaction.Threshold != 0.7 || cfg.Compaction.MaxTokens != 0 {
		t.Errorf("a large window on a server of one's own: compaction %+v", cfg.Compaction)
	}
	// A hosted model with none is summarised at its share alone.
	hosted := agentryHarnessInput()
	hosted.Model = policy.Model{Provider: "anthropic", Name: "claude-sonnet-5-5"}
	if cfg := config(hosted); cfg.Compaction.Threshold != 0.8 || cfg.Compaction.MaxTokens != 0 {
		t.Errorf("a hosted model with no compactAt: compaction %+v", cfg.Compaction)
	}
	// The model's own compactAt is the size of its own, on any provider.
	for _, m := range []policy.Model{
		{Provider: "custom", Name: "qwen4", BaseURL: "http://agentry-host.internal:1234/v1", ContextWindow: 1 << 20, CompactAt: 300_000},
		{Provider: "anthropic", Name: "claude-sonnet-5-5", CompactAt: 300_000},
	} {
		in := agentryHarnessInput()
		in.Model = m
		if cfg := config(in); cfg.Compaction.MaxTokens != 300_000 {
			t.Errorf("%s with compactAt: compaction %+v", m.Provider, cfg.Compaction)
		}
	}
	// The plan's own tools: the ones whose results are the host's own
	// output, and the browser's.
	plan := agentryHarnessInput()
	plan.UnchangedTools = []string{"host_run"}
	plan.BrowserTools = []string{"browser_navigate", "browser_snapshot"}
	cfg = config(plan)
	if got := strings.Join(cfg.Scrub.Unchanged, ","); got != "read_input,search_inputs,host_run" {
		t.Errorf("tools passed on unchanged: %s", got)
	}
	if got := strings.Join(cfg.ColdClear.BrowserTools, ","); got != "browser_navigate,browser_snapshot" {
		t.Errorf("browser tools: %s", got)
	}
	if strings.Join(InputTools, ",") != "read_input,search_inputs" {
		t.Errorf("the shared list of input tools was changed: %v", InputTools)
	}
}

// TestAgentryHarnessProviderGoldens holds the configuration the adapter
// renders for each provider it reaches to a committed file, and each file
// to what the harness accepts. The models are ones the catalogue does not
// hold, so a refresh of the catalogue changes none of them.
func TestAgentryHarnessProviderGoldens(t *testing.T) {
	cases := map[string]policy.Model{
		"anthropic":   {Provider: policy.ProviderAnthropic, Name: "claude-sonnet-5-5", APIKeyEnv: "FIXTURE_API_KEY"},
		"openai":      {Provider: policy.ProviderOpenAI, Name: "gpt-6-sol", APIKeyEnv: "FIXTURE_API_KEY"},
		"google":      {Provider: "google", Name: "gemini-4-carbon", APIKeyEnv: "FIXTURE_API_KEY"},
		"custom":      {Provider: "custom", Name: "Qwen3.6-35B-A3B", BaseURL: "http://agentry-host.internal:1234/v1", APIKeyEnv: "FIXTURE_API_KEY", ContextWindow: 65536},
		"openrouter":  {Provider: policy.ProviderOpenRouter, Name: "fixture/model", APIKeyEnv: "OPENROUTER_API_KEY"},
		"huggingface": {Provider: policy.ProviderHuggingFace, Name: "fixture/model", APIKeyEnv: "HF_TOKEN"},
		"poe":         {Provider: policy.ProviderPoe, Name: "fixture-model", APIKeyEnv: "POE_API_KEY"},
		"vultr":       {Provider: policy.ProviderVultr, Name: "fixture-model", APIKeyEnv: "VULTR_INFERENCE_API_KEY"},
		"agentry":     {Provider: policy.ProviderAgentry, Name: "fixture-model", BaseURL: "https://registry.example/api/v1/x/inference/v1"},
		// A server of the person's own that the endpoint check found
		// reads reasoning back from another member, sends one call a
		// reply, and cuts an answer with no limit short.
		"custom-checked": {Provider: "custom", Name: "Kimi-K2.6", BaseURL: "http://agentry-host.internal:1234/v1", APIKeyEnv: "FIXTURE_API_KEY", ContextWindow: 65536},
	}
	found := map[string]*spec.EndpointSpec{
		"custom-checked": {ReplayField: "reasoning", OneCallAReply: true, DefaultOutputLimit: 512},
	}
	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			in := agentryHarnessInput()
			in.Model, in.Endpoint = m, found[name]
			r, err := (&agentryHarnessAdapter{}).Compile(in)
			if err != nil {
				t.Fatal(err)
			}
			got := r.Files["harness.json"]
			if _, err := proto.DecodeConfig(bytes.NewReader(got)); err != nil {
				t.Fatalf("the harness would refuse this configuration: %v", err)
			}
			path := filepath.Join("testdata", "agentry-harness", "providers", name+".json")
			if *update {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil { //nolint:gosec // a test fixture
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path) //nolint:gosec // testdata
			if err != nil {
				t.Fatalf("%v (run with -update to create it)", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s differs from what the adapter renders (run with -update and read the diff):\n%s", path, got)
			}
		})
	}
}

// TestAServersFindingsChangeOnlyWhatTheyName holds each finding of the
// endpoint check to the one setting it moves, and to none on a hosted model.
func TestAServersFindingsChangeOnlyWhatTheyName(t *testing.T) {
	own := policy.Model{Provider: "custom", Name: "Kimi-K2.6", BaseURL: "http://agentry-host.internal:1234/v1", APIKeyEnv: "FIXTURE_API_KEY", ContextWindow: 65536}
	compile := func(m policy.Model, found *spec.EndpointSpec) proto.Model {
		t.Helper()
		in := agentryHarnessInput()
		in.Model, in.Endpoint = m, found
		r, err := (&agentryHarnessAdapter{}).Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Model
	}
	bare := compile(own, nil)
	if bare.ReasoningField != "" || bare.MaxOutputTokens != 0 || len(bare.ExtraBody) != 0 || !bare.ReplayReasoning {
		t.Fatalf("with nothing found: %+v", bare)
	}
	if got := compile(own, &spec.EndpointSpec{ReplayField: "thinking"}); got.ReasoningField != "thinking" || got.MaxOutputTokens != 0 || len(got.ExtraBody) != 0 {
		t.Errorf("a member read back: %+v", got)
	}
	if got := compile(own, &spec.EndpointSpec{ReplayField: "reasoning_content"}); got.ReasoningField != "" {
		t.Errorf("the usual member is named: %+v", got)
	}
	noReplay := own
	noReplay.Name = "gpt-oss-120b"
	if got := compile(noReplay, &spec.EndpointSpec{ReplayField: "thinking"}); got.ReasoningField != "" {
		t.Errorf("a member named for a model whose reasoning is not sent back: %+v", got)
	}
	if got := compile(own, &spec.EndpointSpec{OneCallAReply: true}); !jsonEqual(got.ExtraBody, `{"parallel_tool_calls":false}`) {
		t.Errorf("one call a reply: %s", got.ExtraBody)
	}
	if got := compile(own, &spec.EndpointSpec{DefaultOutputLimit: 512}); got.MaxOutputTokens != 16384 {
		t.Errorf("a short default limit: %d", got.MaxOutputTokens)
	}
	if got := compile(own, &spec.EndpointSpec{DefaultOutputLimit: 20000}); got.MaxOutputTokens != 0 {
		t.Errorf("a default limit past the usual cap: %d", got.MaxOutputTokens)
	}
	set := own
	set.MaxOutputTokens = 2000
	if got := compile(set, &spec.EndpointSpec{DefaultOutputLimit: 512}); got.MaxOutputTokens != 2000 {
		t.Errorf("the person's own limit: %d", got.MaxOutputTokens)
	}
	hosted := policy.Model{Provider: policy.ProviderOpenRouter, Name: "fixture/model", APIKeyEnv: "OPENROUTER_API_KEY"}
	if got, want := compile(hosted, &spec.EndpointSpec{ReplayField: "thinking", OneCallAReply: true, DefaultOutputLimit: 512}), compile(hosted, nil); !reflect.DeepEqual(got, want) {
		t.Errorf("a hosted model follows findings: %+v", got)
	}
}

func jsonEqual(got json.RawMessage, want string) bool {
	var a, b any
	return json.Unmarshal(got, &a) == nil && json.Unmarshal([]byte(want), &b) == nil && reflect.DeepEqual(a, b)
}

// The harness's limit for one tool call is past the longest limit a tool of
// the runner's own sets for itself, with room to spare, so no such tool is
// cut short by it.
func TestTheHarnesssCallLimitIsPastEveryToolsOwn(t *testing.T) {
	limit := agentryHarnessCallTimeout * time.Second
	for name, own := range map[string]time.Duration{
		"a call the application answers": applink.CallTimeout,
		"a call the desktop answers":     desktoplink.CallTimeout,
		"a command on a target host":     hostlink.MaxRunTimeout * time.Second,
	} {
		if limit < own+time.Minute {
			t.Errorf("%s may take %s, and the harness waits %s for a call", name, own, limit)
		}
	}
}

// Every warning the harness's protocol names reaches the engine as an event
// of its own kind, with words: a code added to the protocol and not to the
// adapter fails here, instead of passing unread as an event of no kind.
func TestEveryWarningOfTheHarnessIsAnEventOfItsOwn(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "..", "..", "runnerimage", "harness", "proto", "proto.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	codes := map[string]string{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Warn") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Errorf("proto.%s is not a string written out, so this test cannot read it", name.Name)
					continue
				}
				codes[name.Name], _ = strconv.Unquote(lit.Value)
			}
		}
	}
	if len(codes) < 9 {
		t.Fatalf("the protocol's warning codes were not found: %v", codes)
	}
	a := &agentryHarnessAdapter{}
	kinds := map[EventKind]string{}
	for name, code := range codes {
		line, _ := json.Marshal(proto.Event{V: proto.Version, Seq: 1, Type: proto.TypeWarning, Code: code, Reason: "threshold", Text: "What the harness says of it."})
		evs := a.Events(line)
		if len(evs) != 1 || evs[0].Kind == EventOther || evs[0].Text == "" {
			t.Errorf("proto.%s (%q) reaches the engine as %+v", name, code, evs)
			continue
		}
		if other, seen := kinds[evs[0].Kind]; seen {
			t.Errorf("proto.%s and proto.%s are both %s", name, other, evs[0].Kind)
		}
		kinds[evs[0].Kind] = name
	}
}

// The runner's own tools that run alone stay alone whatever the gateway's
// list marks them: every tools server tool not classed to overlap, and
// every tool of the browser, the host link, the app link and the desktop
// computer. A declared server's
// marked tools may overlap.
func TestTheRunnersOwnToolsKeepTheirClassWhateverTheyAreMarked(t *testing.T) {
	r, err := (&agentryHarnessAdapter{}).Compile(agentryHarnessInput())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Calls == nil || !cfg.Calls.Hinted {
		t.Fatalf("the calls block does not read the gateway's marks: %+v", cfg.Calls)
	}
	alone := map[string]bool{}
	for _, name := range cfg.Calls.Alone {
		alone[name] = true
	}
	for _, name := range slices.Concat(toolsrv.Alone(), browser.Tools(false), hostlink.Tools,
		applink.Tools(applink.Compose(applink.Parts()...)), desktoplink.ComputerToolNames()) {
		if !alone[name] && !slices.Contains(cfg.Calls.Overlap, name) {
			t.Errorf("%s is not kept alone", name)
		}
	}
	for _, name := range cfg.Calls.Overlap {
		if alone[name] {
			t.Errorf("%s is both overlapping and alone", name)
		}
	}
}

// Replies that stop carrying reasoning are a streak only for a model on a
// server of the person's own whose family reasons.
func TestOnlyAModelThatReasonsIsWatchedForReasoningThatStops(t *testing.T) {
	unreasoned := func(m policy.Model) int {
		t.Helper()
		in := agentryHarnessInput()
		in.Model = m
		r, err := (&agentryHarnessAdapter{}).Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Loop.Unreasoned
	}
	own := func(name string) policy.Model {
		return policy.Model{Provider: "custom", Name: name, BaseURL: "http://agentry-host.internal:1234/v1", ContextWindow: 65536}
	}
	for _, name := range []string{"Qwen3.6-35B-A3B", "Qwen3.5-27B", "NVIDIA-Nemotron-3-Nano-30B-A3B", "Kimi-K2.6", "deepseek-v4.1"} {
		if got := unreasoned(own(name)); got != agentryHarnessOwnUnreasoned {
			t.Errorf("%s, which reasons: %d", name, got)
		}
	}
	for _, m := range []policy.Model{
		own("gemma-4-31b-it"), own("Qwen3-Coder-Next"), own("llama-4-scout"),
		{Provider: policy.ProviderAnthropic, Name: "claude-sonnet-5-5", APIKeyEnv: "K"},
		{Provider: policy.ProviderOpenRouter, Name: "qwen/qwen3.6-35b-a3b", APIKeyEnv: "K"},
	} {
		if got := unreasoned(m); got != 0 {
			t.Errorf("%s on %s, which does not reason or is hosted: %d", m.Name, m.Provider, got)
		}
	}
}

// The Agentry harness puts the task and the checklist back after a summary
// from its own record, so its summary asks only for the rest, in fewer words
// than Docker Agent's.
func TestTheAgentryHarnessesCheckpointAsksForLessThanDockerAgents(t *testing.T) {
	if len(agentryHarnessCheckpointText) > len(checkpointText) {
		t.Errorf("the checkpoint takes %d bytes, more than Docker Agent's %d", len(agentryHarnessCheckpointText), len(checkpointText))
	}
	for _, kept := range []string{"the task", "checklist"} {
		if strings.Contains(agentryHarnessCheckpointText, kept) {
			t.Errorf("the checkpoint asks for %s, which the harness puts back itself", kept)
		}
	}
}
