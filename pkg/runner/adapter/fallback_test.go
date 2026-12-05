package adapter

import (
	"bytes"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

func TestAnthropicsOwnFallbackIsAskedForTheModelsThatHaveOne(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider string
		api      string
		baseURL  string
		want     bool
	}{
		{"claude-fable-5-2", policy.ProviderAnthropic, proto.APIAnthropic, "", true},
		{"claude-fable-5", policy.ProviderAnthropic, proto.APIAnthropic, "", true},
		{"claude-mythos-5-1", policy.ProviderAnthropic, proto.APIAnthropic, "", true},
		{"claude-fable-preview", policy.ProviderAnthropic, proto.APIAnthropic, "", true},
		{"claude-opus-5-5", policy.ProviderAnthropic, proto.APIAnthropic, "", true},
		{"claude-opus-5", policy.ProviderAnthropic, proto.APIAnthropic, "", true},
		{"claude-sonnet-5-5", policy.ProviderAnthropic, proto.APIAnthropic, "", true},
		{"claude-sonnet-6", policy.ProviderAnthropic, proto.APIAnthropic, "", true},
		// Models with no fallback of their own, or that are its targets.
		{"claude-opus-4-8", policy.ProviderAnthropic, proto.APIAnthropic, "", false},
		{"claude-sonnet-5", policy.ProviderAnthropic, proto.APIAnthropic, "", false},
		{"claude-haiku-5-5", policy.ProviderAnthropic, proto.APIAnthropic, "", false},
		{"claude-sonnet-4-6", policy.ProviderAnthropic, proto.APIAnthropic, "", false},
		{"a-model-of-the-gateways", policy.ProviderAnthropic, proto.APIAnthropic, "", false},
		// A gateway at an address of the person's own, and other APIs.
		{"claude-opus-5-5", policy.ProviderAnthropic, proto.APIAnthropic, "https://gateway.example", false},
		{"claude-opus-5-5", "openrouter", proto.APIChat, "https://openrouter.ai/api/v1", false},
		{"claude-opus-5-5", "custom", proto.APIAnthropic, "", false},
	} {
		m := proto.Model{API: tc.api, Name: tc.name, BaseURL: tc.baseURL}
		hostedFallback(&m, tc.provider)
		if m.Fallback != tc.want || (tc.want != (len(m.OtherPrices) > 0)) {
			t.Errorf("%s on %s at %q: fallback %v with prices for %d models, want %v", tc.name, tc.provider, tc.baseURL, m.Fallback, len(m.OtherPrices), tc.want)
		}
	}
}

func TestAFallbackModelIsPricedAtItsOwnPrices(t *testing.T) {
	m := proto.Model{API: proto.APIAnthropic, Name: "claude-opus-5"}
	hostedFallback(&m, policy.ProviderAnthropic)
	if _, own := m.OtherPrices["claude-opus-5"]; own {
		t.Error("the model is priced as its own fallback")
	}
	if p, ok := m.OtherPrices["claude-opus-4-8"]; !ok || p.Input != 5 || p.Output != 25 || p.CacheRead != 0.5 || p.CacheWrite != 6.25 {
		t.Errorf("claude-opus-4-8: %+v, %v", p, ok)
	}
	m = proto.Model{API: proto.APIAnthropic, Name: "claude-sonnet-5-5"}
	hostedFallback(&m, policy.ProviderAnthropic)
	if p, ok := m.OtherPrices["claude-sonnet-5"]; !ok || p.Input != 2 || p.Output != 10 {
		t.Errorf("claude-sonnet-5: %+v, %v", p, ok)
	}
}

func TestAProvidersFallbackIsAnEventOfItsOwn(t *testing.T) {
	a := &agentryHarnessAdapter{}
	line := `{"v":2,"seq":4,"type":"warning","code":"fallback","from":"claude-fable-5-2","to":"claude-opus-4-8","category":"cyber","text":"The model claude-fable-5-2 declined the request (category \"cyber\"), and its provider sent it on to claude-opus-4-8."}`
	evs := a.Events([]byte(line))
	if len(evs) != 1 || evs[0].Kind != EventModelFallback || !strings.Contains(evs[0].Text, "claude-opus-4-8") || string(evs[0].Raw) != line {
		t.Errorf("%+v", evs)
	}
	// The declined attempt's count is a request's usage like any other.
	evs = a.Events([]byte(`{"v":2,"seq":5,"type":"usage","usage":{"input":500,"cacheRead":0,"cacheWrite":0,"output":0,"model":"claude-fable-5-2","request":"declined","contextTokens":500,"costUsd":0.005}}`))
	if len(evs) != 1 || evs[0].Kind != EventUsage || evs[0].InputTokens != 500 || evs[0].Model != "claude-fable-5-2" || evs[0].CostUSD != 0.005 {
		t.Errorf("%+v", evs)
	}
}

func TestTheFallbackIsInTheCompiledConfiguration(t *testing.T) {
	for name, want := range map[string]bool{"claude-opus-5-5": true, "claude-haiku-5-5": false} {
		in := agentryHarnessInput()
		in.Model.Name = name
		r, err := (&agentryHarnessAdapter{}).Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
		if err != nil {
			t.Fatalf("%s: the harness would refuse what the adapter wrote: %v", name, err)
		}
		if cfg.Model.Fallback != want || (len(cfg.Model.OtherPrices) > 0) != want {
			t.Errorf("%s: fallback %v, prices for %d models", name, cfg.Model.Fallback, len(cfg.Model.OtherPrices))
		}
	}
}
