package adapter

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

func TestEachHostedModelTakesTheEffortLevelsItsAPIDocuments(t *testing.T) {
	all, noX, toHigh, toX := []string{"low", "medium", "high", "xhigh", "max"}, []string{"low", "medium", "high", "max"},
		[]string{"low", "medium", "high"}, []string{"low", "medium", "high", "xhigh"}
	for _, tc := range []struct {
		api, name string
		levels    []string
		show      bool
	}{
		{proto.APIAnthropic, "claude-fable-5-2", all, true},
		{proto.APIAnthropic, "claude-mythos-5", all, true},
		{proto.APIAnthropic, "claude-opus-5-5", all, true},
		{proto.APIAnthropic, "claude-opus-4-7", all, true},
		{proto.APIAnthropic, "claude-sonnet-5-5", all, true},
		{proto.APIAnthropic, "claude-sonnet-5", all, true},
		{proto.APIAnthropic, "claude-haiku-5-5", all, true},
		{proto.APIAnthropic, "claude-opus-4-6", noX, false},
		{proto.APIAnthropic, "claude-sonnet-4-6", noX, false},
		{proto.APIAnthropic, "claude-haiku-4-5", nil, false},
		{proto.APIAnthropic, "claude-sonnet-4-5", nil, false},
		{proto.APIAnthropic, "claude-opus-4-5", nil, false},
		{proto.APIAnthropic, "claude-test", nil, false},
		{proto.APIAnthropic, "claude-mythos-preview", all, true},
		{proto.APIAnthropic, "claude-fable-latest", all, true},
		{proto.APIResponses, "gpt-6-sol", all, false},
		{proto.APIResponses, "gpt-5.6", all, false},
		{proto.APIResponses, "gpt-5.5", all, false},
		{proto.APIResponses, "gpt-5.4-mini", toHigh, false},
		{proto.APIResponses, "gpt-5", toHigh, false},
		{proto.APIResponses, "gpt-4.1", nil, false},
		{proto.APIResponses, "o3", toHigh, false},
		{proto.APIResponses, "o4-mini", toHigh, false},
		{proto.APIResponses, "o3x", nil, false},
		{proto.APIResponses, "o3-pro", nil, false},
		{proto.APIResponses, "o1", toHigh, false},
		{proto.APIResponses, "o1-mini", nil, false},
		{proto.APIResponses, "o1-preview", nil, false},
		{proto.APIResponses, "gpt-5-pro", nil, false},
		{proto.APIResponses, "gpt-5.5-pro", nil, false},
		{proto.APIResponses, "gpt-5-chat-latest", nil, false},
		{proto.APIResponses, "gpt-5.1-chat-latest", nil, false},
		{proto.APIResponses, "gpt-5.1-codex", toHigh, false},
		{proto.APIResponses, "gpt-6-prowler", all, false},
		{proto.APIResponses, "openai/gpt-6", nil, false},
		{proto.APIResponses, "omni-x", nil, false},
		{proto.APIGemini, "gemini-4-carbon", toHigh, true},
		{proto.APIGemini, "gemini-4-argon", toHigh, true},
		{proto.APIGemini, "gemini-4-neon", toX, true},
		{proto.APIGemini, "gemini-4.1-hydrogen-preview", toX, true},
		{proto.APIGemini, "gemini-3-pro-preview", []string{"low", "high"}, true},
		{proto.APIGemini, "gemini-3.1-pro-preview", toHigh, true},
		{proto.APIGemini, "gemini-3-flash", toHigh, true},
		{proto.APIGemini, "gemini-2.5-pro", nil, false},
		{proto.APIGemini, "gemini-3-pro-image-preview", nil, false},
		{proto.APIGemini, "gemini-3.1-flash-lite-image", nil, false},
		{proto.APIGemini, "gemini-4-carbon-tts", nil, false},
		{proto.APIGemini, "gemini-2.5-pro-preview", nil, false},
		{proto.APIGemini, "gemini-4", nil, false},
		{proto.APIGemini, "tuned-gemini-4-carbon", nil, false},
		{proto.APIGemini, "gemini-test", nil, false},
		{proto.APIChat, "anthropic/claude-sonnet-5.5", nil, false},
		{proto.APIChat, "gpt-6-sol", nil, false},
	} {
		levels, show := hostedEfforts(tc.api, tc.name)
		if !slices.Equal(levels, tc.levels) || show != tc.show {
			t.Errorf("%s %s: %v %v, want %v %v", tc.api, tc.name, levels, show, tc.levels, tc.show)
		}
		for _, l := range levels {
			if !slices.Contains(policy.Efforts, l) {
				t.Errorf("%s %s: %q is no level a policy can name", tc.api, tc.name, l)
			}
		}
		// The lowest level a policy can name always finds one to send.
		if len(levels) > 0 && levels[0] != policy.Efforts[0] {
			t.Errorf("%s %s: takes no %s", tc.api, tc.name, policy.Efforts[0])
		}
	}
}

func TestThePolicyAndTheHarnessNameTheSameLevels(t *testing.T) {
	if !slices.Equal(policy.Efforts, proto.Efforts) {
		t.Errorf("the policy's levels %v, the harness's %v", policy.Efforts, proto.Efforts)
	}
}

func TestAHostedModelIsAskedForTheHighestLevelItTakesUpToThePolicys(t *testing.T) {
	for _, tc := range []struct {
		api, name, named string
		effort, asked    string
		show             bool
	}{
		// Nothing named: the default, high.
		{proto.APIAnthropic, "claude-sonnet-5-5", "", "high", "", true},
		{proto.APIResponses, "gpt-6-sol", "", "high", "", false},
		{proto.APIGemini, "gemini-3-pro-preview", "", "high", "", true},
		// The level named, where the model takes it.
		{proto.APIAnthropic, "claude-opus-5-5", "max", "max", "", true},
		{proto.APIAnthropic, "claude-opus-5-5", "low", "low", "", true},
		{proto.APIResponses, "gpt-6-sol", "xhigh", "xhigh", "", false},
		// The highest level below it, where the model does not.
		{proto.APIAnthropic, "claude-sonnet-4-6", "xhigh", "high", "xhigh", false},
		{proto.APIResponses, "gpt-5", "max", "high", "max", false},
		{proto.APIGemini, "gemini-4-neon", "max", "xhigh", "max", true},
		{proto.APIGemini, "gemini-3-pro-preview", "medium", "low", "medium", true},
		// A model that takes no effort is sent none; one named is reported.
		{proto.APIAnthropic, "claude-haiku-4-5", "", "", "", false},
		{proto.APIAnthropic, "claude-haiku-4-5", "low", "", "low", false},
		{proto.APIChat, "anthropic/claude-sonnet-5.5", "high", "", "high", false},
		{proto.APIChat, "local-test", "", "", "", false},
	} {
		m := proto.Model{API: tc.api, Name: tc.name}
		hostedEffort(&m, tc.named)
		if m.Effort != tc.effort || m.EffortAsked != tc.asked || m.ShowReasoning != tc.show {
			t.Errorf("%s %s, %q named: effort %q asked %q show %v; want %q %q %v",
				tc.api, tc.name, tc.named, m.Effort, m.EffortAsked, m.ShowReasoning, tc.effort, tc.asked, tc.show)
		}
	}
}

func TestAgentryHarnessSendsThePolicysEffortAndItsCacheLifetime(t *testing.T) {
	for _, tc := range []struct {
		model         policy.Model
		effort, asked string
		show          bool
		coldAfter     int
	}{
		{policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-sonnet-5-5", Effort: "xhigh"}, "xhigh", "", true, 300},
		{policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-sonnet-4-6", Effort: "xhigh"}, "high", "xhigh", false, 300},
		{policy.Model{Provider: policy.ProviderOpenAI, Name: "gpt-6-sol"}, "high", "", false, 1800},
		{policy.Model{Provider: policy.ProviderOpenAI, Name: "gpt-5.6-terra", Effort: "low"}, "low", "", false, 1800},
		{policy.Model{Provider: policy.ProviderOpenAI, Name: "gpt-5.5"}, "high", "", false, 3600},
		// A server of the person's own speaks Chat Completions, whatever the model.
		{policy.Model{Provider: policy.ProviderOpenAI, Name: "gpt-6-sol", BaseURL: "http://localhost:8080/v1"}, "", "", false, 3600},
		{policy.Model{Provider: "google", Name: "gemini-4-carbon", Effort: "max"}, "high", "max", true, 3600},
		{policy.Model{Provider: policy.ProviderOpenRouter, Name: "anthropic/claude-sonnet-5.5", Effort: "low"}, "", "low", false, 300},
		{policy.Model{Provider: policy.ProviderOpenRouter, Name: "openai/gpt-6-sol"}, "", "", false, 3600},
	} {
		in := agentryHarnessInput()
		tc.model.APIKeyEnv = "THE_KEY"
		in.Model = tc.model
		r, err := (&agentryHarnessAdapter{}).Compile(in)
		if err != nil {
			t.Fatalf("%+v: %v", tc.model, err)
		}
		cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
		if err != nil {
			t.Fatalf("%+v: the harness would refuse what the adapter wrote: %v", tc.model, err)
		}
		m := cfg.Model
		if m.Effort != tc.effort || m.EffortAsked != tc.asked || m.ShowReasoning != tc.show {
			t.Errorf("%s %s: effort %q asked %q show %v", tc.model.Provider, tc.model.Name, m.Effort, m.EffortAsked, m.ShowReasoning)
		}
		if cfg.ColdClear == nil || cfg.ColdClear.AfterSeconds != tc.coldAfter {
			t.Errorf("%s %s: cold clear %+v, want after %ds", tc.model.Provider, tc.model.Name, cfg.ColdClear, tc.coldAfter)
		}
	}
}

func TestAnEffortTheModelWasNotSentReachesTheEngineInTheHarnesssWords(t *testing.T) {
	const words = "The model takes no effort max, so it was asked for high."
	line, _ := json.Marshal(proto.Event{V: proto.Version, Seq: 2, Type: proto.TypeWarning, Code: proto.WarnEffort, Reason: "max", Text: words})
	evs := (&agentryHarnessAdapter{}).Events(line)
	if len(evs) != 1 || evs[0].Kind != EventEffortNotSent || evs[0].Text != words {
		t.Errorf("events: %+v", evs)
	}
}
