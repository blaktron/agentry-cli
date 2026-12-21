package compile

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry/pkg/manifest"
)

// The runner's own harness is the runner image, which is built on the
// machine: the receipt says so, and never calls it a tag that can move.
func TestTheRunnersOwnHarnessIsPinnedByItsSource(t *testing.T) {
	pin := imagePin(adapter.AgentryHarnessAdapterName, "agentry-runner:0.7.60", policy.HarnessImage{Ref: "agentry-runner:0.7.60"})
	if pin == nil || pin.By != policy.PinSource || pin.Value != "0.7.60" {
		t.Fatalf("pin: %+v", pin)
	}
	if got, want := pin.String(), "source 0.7.60 (built on this machine from the CLI's own source)"; got != want {
		t.Errorf("receipt line %q, want %q", got, want)
	}
	// Every other adapter's image is pinned as before.
	if pin := imagePin(adapter.DefaultName, "agentry-runner:0.7.60", policy.HarnessImage{}); pin.By != policy.PinTag {
		t.Errorf("another adapter's tag: %+v", pin)
	}
}

func TestTheRunnersOwnHarnessHasNoResultLimitToName(t *testing.T) {
	name := adapter.AgentryHarnessAdapterName
	line := toolResultsEnforcement(name, policy.Model{}, adapter.ResultBudget(name), spec.CapSummary{})
	if strings.Contains(line, "measured tool-result limit") || !strings.Contains(line, "the runner's own page") {
		t.Errorf("receipt line: %s", line)
	}
	small := adapter.PageBudget(name, policy.Model{ContextWindow: 32000}, "")
	line = toolResultsEnforcement(name, policy.Model{ContextWindow: 32000}, small, spec.CapSummary{})
	if strings.Contains(line, "measured tool-result limit") || !strings.Contains(line, "context window of 32000 tokens") {
		t.Errorf("receipt line on a small window: %s", line)
	}
	other := toolResultsEnforcement(adapter.DefaultName, policy.Model{}, adapter.ResultBudget(adapter.DefaultName), spec.CapSummary{})
	if !strings.Contains(other, "the docker-agent harness's measured tool-result limit less a margin") {
		t.Errorf("another adapter's line changed: %s", other)
	}
}

func TestCreditsCompileForTheHarnessesThatCanSpendThem(t *testing.T) {
	m := parseManifest(t, pureTextYAML)
	ws := workspaceFor(t, m, nil)
	compileOn := func(name string) (*spec.Plan, error) {
		pol := testPolicy()
		pol.Model = policy.Model{Provider: policy.ProviderAgentry, Name: "agentry", BaseURL: "https://registry.example" + policy.AgentryInferencePath}
		return Compile(Inputs{
			Manifest: m, Digest: "sha256:0123456789abcdef", Source: "local", WorkspaceDir: ws, AdapterName: name,
			Policy: pol, PolicySHA: "fixedpolicysha", RunnerImage: "agentry-runner:test",
		}, t.TempDir())
	}
	// Both container harnesses reach the registry's endpoint, each with the
	// run's credits session as its key and never a key of the person's.
	for _, name := range []string{adapter.DefaultName, adapter.AgentryHarnessAdapterName} {
		plan, err := compileOn(name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		session := 0
		for _, v := range plan.Harness.Agent.Env {
			if v.FromInference {
				session++
			}
			if v.FromHostEnv != "" && strings.Contains(v.FromHostEnv, "API_KEY") {
				t.Errorf("%s: the plan reads %s from the host", name, v.FromHostEnv)
			}
		}
		if session != 1 {
			t.Errorf("%s: %d variables carry the credits session, want 1: %+v", name, session, plan.Harness.Agent.Env)
		}
	}
	// A harness with no such client is refused by name, and told which can.
	_, err := compileOn(adapter.ClaudeAdapterName)
	var refusal *adapter.Refusal
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Reason, "runs on the docker-agent and agentry-harness harnesses only; claude cannot spend them") {
		t.Errorf("credits on a harness that cannot spend them: %v", err)
	}
}

// A plan compiled with no adapter named runs on the container harness the
// policy chooses, as a run, as a session and as a persistent agent's
// segment; a named adapter still wins.
func TestAPlanFollowsThePolicysContainerHarness(t *testing.T) {
	m := parseManifest(t, strings.Replace(pureTextYAML, "modes: [autonomous]", "modes: [autonomous, interactive, persistent]", 1))
	ws := workspaceFor(t, m, nil)
	compileOn := func(mode manifest.Mode, chosen, named string) *spec.Plan {
		t.Helper()
		pol := testPolicy()
		pol.ContainerHarness = chosen
		plan, err := Compile(Inputs{
			Manifest: m, Mode: mode, Digest: "sha256:0123456789abcdef", Source: "local", WorkspaceDir: ws, AdapterName: named,
			Policy: pol, PolicySHA: "fixedpolicysha", RunnerImage: "agentry-runner:test",
		}, t.TempDir())
		if err != nil {
			t.Fatalf("%s, containerHarness %q, adapter %q: %v", mode, chosen, named, err)
		}
		return plan
	}
	for _, mode := range []manifest.Mode{manifest.ModeAutonomous, manifest.ModeInteractive, manifest.ModePersistent} {
		if got := compileOn(mode, "", "").Harness.Adapter; got != adapter.DefaultName {
			t.Errorf("%s with no choice runs on %q", mode, got)
		}
		plan := compileOn(mode, adapter.AgentryHarnessAdapterName, "")
		if plan.Harness.Adapter != adapter.AgentryHarnessAdapterName || plan.Harness.Agent.Image != "agentry-runner:test" {
			t.Errorf("%s with the runner's own harness chosen runs on %q in %q", mode, plan.Harness.Adapter, plan.Harness.Agent.Image)
		}
		if got := compileOn(mode, adapter.AgentryHarnessAdapterName, adapter.DefaultName).Harness.Adapter; got != adapter.DefaultName {
			t.Errorf("%s with docker-agent named runs on %q", mode, got)
		}
	}
}

// A run with an overseer reaches two model endpoints, both through the
// proxy and no others: the proxy's allowlist is the model's and the
// overseer's, and a plain-http overseer endpoint on it is forwarded to.
func TestAnOverseersEndpointPassesTheProxyAsTheModelsDoes(t *testing.T) {
	m := parseManifest(t, pureTextYAML)
	ws := workspaceFor(t, m, nil)
	pol := testPolicy()
	pol.Model = policy.Model{Provider: "custom", Name: "Qwen4-35B", BaseURL: "https://llm.internal:8443/v1", APIKeyEnv: "RUN_KEY", ContextWindow: 100000, ProxyAllow: []string{"llm.internal:8443"}}
	overseer := &policy.Model{Provider: "custom", Name: "Qwen4-122B", BaseURL: "http://localhost:1234/v1", APIKeyEnv: "OVERSEER_KEY", ContextWindow: 262144,
		ProxyAllow: []string{"localhost:1234", "llm.internal:8443"}}
	dir := t.TempDir()
	plan, err := Compile(Inputs{
		Manifest: m, Digest: "sha256:0123456789abcdef", Source: "local", WorkspaceDir: ws, AdapterName: adapter.AgentryHarnessAdapterName,
		Policy: pol, PolicySHA: "fixedpolicysha", RunnerImage: "agentry-runner:test", Overseer: overseer,
	}, dir)
	if err != nil {
		t.Fatal(err)
	}
	// The loopback endpoint is named by the alias a container reaches the
	// host by, and a host both models use is listed once.
	want := []string{"llm.internal:8443", LoopbackAlias + ":1234"}
	if got := plan.Proxy.Allow; !reflect.DeepEqual(got, want) {
		t.Errorf("proxy allow %v, want %v", got, want)
	}
	if got := plan.Proxy.PlainHTTP; !reflect.DeepEqual(got, []string{LoopbackAlias + ":1234"}) {
		t.Errorf("plain http %v", got)
	}
	if line := plan.Enforcement["agentContainer"]; !strings.Contains(line, LoopbackAlias+":1234") {
		t.Errorf("the receipt's account of the proxy leaves the overseer out: %s", line)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "harness", "harness.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := string(raw)
	if !strings.Contains(cfg, `"overseer"`) || !strings.Contains(cfg, LoopbackAlias+":1234") {
		t.Errorf("the harness configuration:\n%s", cfg)
	}
	// Nothing else is admitted: with no overseer the allowlist is the model's.
	plain, err := Compile(Inputs{
		Manifest: m, Digest: "sha256:0123456789abcdef", Source: "local", WorkspaceDir: ws, AdapterName: adapter.AgentryHarnessAdapterName,
		Policy: pol, PolicySHA: "fixedpolicysha", RunnerImage: "agentry-runner:test",
	}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plain.Proxy.Allow, []string{"llm.internal:8443"}) || len(plain.Proxy.PlainHTTP) != 0 {
		t.Errorf("without an overseer: allow %v, plain %v", plain.Proxy.Allow, plain.Proxy.PlainHTTP)
	}
}

// A plan records the overseer the policy names and the occasions it is on
// for, so a plan made for other settings is made again, and the harness is
// told it has one.
func TestAPlanRecordsTheOverseerThePolicyNames(t *testing.T) {
	m := parseManifest(t, pureTextYAML)
	ws := workspaceFor(t, m, nil)
	pol := policy.Default()
	pol.Model = policy.Model{Provider: "custom", Name: "Qwen4-35B", BaseURL: "https://llm.internal:8443/v1", APIKeyEnv: "RUN_KEY", ContextWindow: 100000, ProxyAllow: []string{"llm.internal:8443"}}
	pol.ContainerHarness = policy.AgentryHarnessAdapter
	if err := pol.AddProvider("openai", policy.Provider{APIKeyEnv: "OPENAI_API_KEY", ProxyAllow: []string{"api.openai.com:443"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := pol.AddModel(policy.SavedModel{Name: "Reader", Provider: "openai", Model: "gpt-5.5", ContextWindow: 400000}); err != nil {
		t.Fatal(err)
	}
	with, err := pol.WithOverseer("Reader")
	if err != nil {
		t.Fatal(err)
	}
	if got := OverseerOf(pol); got != nil {
		t.Errorf("a policy with none: %+v", got)
	}
	ref := OverseerOf(with)
	if ref == nil || ref.Name != "Reader" || ref.Settings != "summary=true,rungs=true,ending=true,every=8" {
		t.Fatalf("the reference: %+v", ref)
	}
	over, _, ok, err := with.Overseer()
	if err != nil || !ok {
		t.Fatalf("overseer: %v %v", ok, err)
	}
	plan, err := Compile(Inputs{
		Manifest: m, Digest: "sha256:0123456789abcdef", Source: "local", WorkspaceDir: ws, AdapterName: adapter.AgentryHarnessAdapterName,
		Policy: with, PolicySHA: "fixedpolicysha", RunnerImage: "agentry-runner:test", Overseer: &over,
	}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if plan.Harness.Overseer == nil || *plan.Harness.Overseer != *ref || !plan.Harness.Agent.Overseer {
		t.Errorf("the plan: %+v, agent %v", plan.Harness.Overseer, plan.Harness.Agent.Overseer)
	}
	// An occasion turned off is another setting, and so another plan.
	no := false
	with.OverseerBlock.Ending = &no
	if other := OverseerOf(with); other.Settings == ref.Settings {
		t.Errorf("one plan for two settings: %s", other.Settings)
	}
}
