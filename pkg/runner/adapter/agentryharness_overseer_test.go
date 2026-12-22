package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

func overseerInput() Input {
	in := agentryHarnessInput()
	in.Overseer = &policy.Model{Provider: "custom", Name: "Qwen4-35B", BaseURL: "http://gpu-box.lan:1234/v1/", APIKeyEnv: "OVERSEER_KEY", ContextWindow: 262144, CompactAt: 120000}
	return in
}

func TestTheOverseerIsConfiguredWithItsOwnModelAndKey(t *testing.T) {
	r, err := (&agentryHarnessAdapter{}).Compile(overseerInput())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
	if err != nil {
		t.Fatalf("the harness would refuse what the adapter wrote: %v", err)
	}
	o := cfg.Overseer
	if o == nil || o.Model.API != proto.APIChat || o.Model.Name != "Qwen4-35B" || o.Model.BaseURL != "http://gpu-box.lan:1234/v1" ||
		o.Model.KeyEnv != "AGENTRY_OVERSEER_KEY" || o.Model.ContextWindow != 262144 || o.CompactAt != 120000 {
		t.Fatalf("overseer: %+v", o)
	}
	if !r.Agent.Overseer {
		t.Error("the plan does not say the harness has an overseer")
	}
	// The run's own model is untouched, and so is its key.
	if cfg.Model.Name != "claude-x" || cfg.Model.KeyEnv != "AGENTRY_MODEL_KEY" {
		t.Errorf("model: %+v", cfg.Model)
	}
	keys := map[string]spec.EnvVar{}
	for _, v := range r.Agent.Env {
		keys[v.Name] = v
	}
	if keys["AGENTRY_OVERSEER_KEY"].FromHostEnv != "OVERSEER_KEY" || keys["AGENTRY_MODEL_KEY"].FromHostEnv != "MY_ANTHROPIC_KEY" {
		t.Errorf("keys: %+v", keys)
	}
}

func TestWithNoOverseerTheConfigurationNamesNone(t *testing.T) {
	r, err := (&agentryHarnessAdapter{}).Compile(agentryHarnessInput())
	if err != nil {
		t.Fatal(err)
	}
	if r.Agent.Overseer {
		t.Error("the plan says the harness has an overseer")
	}
	if strings.Contains(string(r.Files["harness.json"]), "overseer") {
		t.Errorf("the configuration names an overseer:\n%s", r.Files["harness.json"])
	}
	for _, v := range r.Agent.Env {
		if v.Name == "AGENTRY_OVERSEER_KEY" {
			t.Error("the container is given a key for an overseer that is not there")
		}
	}
}

func TestAnOverseerWithASmallerWindowOrAnUnreachableProviderIsRefused(t *testing.T) {
	in := overseerInput()
	in.Overseer.ContextWindow = 100000
	_, err := (&agentryHarnessAdapter{}).Compile(in)
	var ref *Refusal
	if !errors.As(err, &ref) || !strings.Contains(ref.Reason, "smaller than the run's model's") {
		t.Errorf("a smaller window: %v", err)
	}
	in = overseerInput()
	in.Overseer.Provider = "no-such-provider"
	_, err = (&agentryHarnessAdapter{}).Compile(in)
	if !errors.As(err, &ref) || !strings.HasPrefix(ref.Reason, "the overseer's model: ") {
		t.Errorf("an unreachable provider: %v", err)
	}
}

func TestAnOverseerRequestIsTheRunsAndItsShareIsAnEventOfItsOwn(t *testing.T) {
	line, _ := json.Marshal(proto.Event{V: proto.Version, Seq: 1, Type: proto.TypeUsage, Usage: &proto.Usage{
		Input: 300, CacheRead: 100, Output: 40, ContextTokens: 400, ContextLimit: 262144, CostUSD: 0.5,
		Role: proto.RoleOverseer, RoleCostUSD: 0.2, Request: proto.OccasionSummary,
	}})
	evs := (&agentryHarnessAdapter{}).Events(line)
	if len(evs) != 1 || evs[0].Kind != EventUsage || evs[0].Role != proto.RoleOverseer || evs[0].InputTokens != 400 || evs[0].OutputTokens != 40 ||
		evs[0].CostUSD != 0.5 || evs[0].RoleCostUSD != 0.2 || evs[0].Text != proto.OccasionSummary || evs[0].ContextTokens != 0 {
		t.Errorf("event: %+v", evs)
	}
}

func TestTheOverseersReadingAtATurnsEndIsAskedForAndHeard(t *testing.T) {
	a := &agentryHarnessAdapter{}
	var _ Reading = a
	if got := string(a.ReadingAnswer()); got != `{"type":"accept","reading":true}`+"\n" {
		t.Errorf("the answer: %q", got)
	}
	for _, reason := range []string{"met", "not_yet", "cannot_be_met"} {
		line := `{"type":"warning","code":"overseer","reason":"` + reason + `","text":"why"}`
		evs := a.Events([]byte(line))
		if len(evs) != 1 || evs[0].Kind != EventOverseerNote || evs[0].Verdict != reason || evs[0].Text != "why" {
			t.Errorf("%s: %+v", reason, evs)
		}
	}
	if evs := a.Events([]byte(`{"type":"warning","code":"overseer","reason":"guidance","text":"go"}`)); len(evs) != 1 || evs[0].Verdict != "" || !evs[0].Guided {
		t.Errorf("guidance: %+v", evs)
	}
}

// The cache reads and writes of an overseer's request are reported with its
// input, as a request of the run's own are, so a count of one is of the same
// requests as a count of the other.
func TestAnOverseerRequestReportsItsCacheWithItsInput(t *testing.T) {
	events := func(u proto.Usage) []Event {
		u.Role, u.Request = proto.RoleOverseer, proto.OccasionCheck
		line, _ := json.Marshal(proto.Event{V: proto.Version, Seq: 1, Type: proto.TypeUsage, Usage: &u})
		return (&agentryHarnessAdapter{}).Events(line)
	}
	evs := events(proto.Usage{Input: 300, CacheRead: 100, CacheWrite: 20, Output: 40, CacheReported: true})
	if len(evs) != 1 || evs[0].InputTokens != 420 || evs[0].CachedInputTokens != 100 || evs[0].CacheWriteInputTokens != 20 || !evs[0].CacheReported {
		t.Errorf("a server that reported its cache: %+v", evs)
	}
	// One that said nothing of it has no count made up for it.
	evs = events(proto.Usage{Input: 300, Output: 40})
	if len(evs) != 1 || evs[0].InputTokens != 300 || evs[0].CacheReported || evs[0].CachedInputTokens != 0 {
		t.Errorf("a server that did not: %+v", evs)
	}
}
