package policy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The container harness is docker-agent until the policy names the
// runner's own, and a name that is neither is refused with both named.
func TestTheContainerHarnessIsOneOfTwo(t *testing.T) {
	p := Default()
	if got := p.RunContainerHarness(); got != DockerAgentAdapter {
		t.Fatalf("a policy that never chose runs on %q", got)
	}
	var none *Policy
	if got := none.RunContainerHarness(); got != DockerAgentAdapter {
		t.Fatalf("no policy runs on %q", got)
	}
	for _, name := range ContainerHarnesses() {
		p.ContainerHarness = name
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := p.RunContainerHarness(); got != name {
			t.Errorf("containerHarness %s runs on %q", name, got)
		}
	}
	for _, name := range []string{"claude", "codex-image", "Agentry-Harness", "goose"} {
		p.ContainerHarness = name
		err := p.Validate()
		if err == nil || !strings.Contains(err.Error(), DockerAgentAdapter) || !strings.Contains(err.Error(), AgentryHarnessAdapter) || !strings.Contains(err.Error(), name) {
			t.Errorf("containerHarness %q: %v", name, err)
		}
	}
}

// The choice is kept by a save and a load, in a file with one model block
// and in one with saved models, and a file that names another harness does
// not load.
func TestTheContainerHarnessIsKeptInThePolicyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.yaml")
	p := Default()
	p.ContainerHarness = AgentryHarnessAdapter
	if err := Save(path, p); err != nil {
		t.Fatal(err)
	}
	got, _, err := Load(path)
	if err != nil || got.ContainerHarness != AgentryHarnessAdapter {
		t.Fatalf("one model block: %+v, %v", got, err)
	}
	if err := got.AddProvider("openai", Provider{APIKeyEnv: "OPENAI_API_KEY", ProxyAllow: []string{"api.openai.com:443"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := got.AddModel(SavedModel{Name: "Second", Provider: "openai", Model: "gpt-5.5"}); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, got); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `policyVersion: "2"`) || !strings.Contains(string(raw), "containerHarness: agentry-harness") {
		t.Fatalf("saved models:\n%s", raw)
	}
	got, _, err = Load(path)
	if err != nil || got.RunContainerHarness() != AgentryHarnessAdapter {
		t.Fatalf("saved models: %v", err)
	}
	// A run's view of the policy keeps the choice.
	view, err := got.ForRun(got.DefaultModel())
	if err != nil || view.RunContainerHarness() != AgentryHarnessAdapter {
		t.Fatalf("a run's view: %v", err)
	}

	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "containerHarness: agentry-harness", "containerHarness: claude", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(path); err == nil || !strings.Contains(err.Error(), "docker-agent or agentry-harness") {
		t.Fatalf("a file naming another harness loaded: %v", err)
	}
}

// The file a first run writes names the key, commented out, so the default
// stays the default.
func TestTheDefaultFileNamesTheContainerHarnessKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.yaml")
	p, _, err := EnsureDefault(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "# containerHarness: docker-agent") || p.ContainerHarness != "" {
		t.Fatalf("containerHarness %q in:\n%s", p.ContainerHarness, raw)
	}
}

// The overseer is a block of the policy file, written only while set, and a
// model that is not saved, or a negative interval, is refused.
func TestTheOverseerIsKeptInThePolicyFileOnlyWhileSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.yaml")
	p := Default()
	if err := p.AddProvider("openai", Provider{APIKeyEnv: "OPENAI_API_KEY", ProxyAllow: []string{"api.openai.com:443"}}); err != nil {
		t.Fatal(err)
	}
	saved, err := p.AddModel(SavedModel{Name: "Second", Provider: "openai", Model: "gpt-5.5"})
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(path, p); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); strings.Contains(string(raw), "\noverseer:") {
		t.Fatalf("a policy with none holds the key:\n%s", raw)
	}
	on, err := p.WithOverseer("second")
	if err != nil || on.OverseerBlock == nil || on.OverseerBlock.Model != saved.ID {
		t.Fatalf("with an overseer: %+v, %v", on.OverseerBlock, err)
	}
	if p.OverseerBlock != nil {
		t.Fatal("the view changed the policy it was made from")
	}
	if err := Save(path, on); err != nil {
		t.Fatal(err)
	}
	got, _, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	m, set, ok, err := got.Overseer()
	if err != nil || !ok || m.Name != "gpt-5.5" || !set.SummaryOn() || !set.RungsOn() || !set.EndingOn() || set.Every() != DefaultOverseerCheckEvery {
		t.Fatalf("the overseer read back: %+v %+v %v %v", m, set, ok, err)
	}
	if ref, none := compileFingerprint(got), compileFingerprint(p); ref == none {
		t.Error("settings and none have one fingerprint")
	}
	off, err := got.WithOverseer("OFF")
	if err != nil || off.OverseerBlock != nil {
		t.Fatalf("off: %+v, %v", off.OverseerBlock, err)
	}
	if _, err := p.WithOverseer("nope"); err == nil {
		t.Error("a model that is not saved was taken")
	}
	// Each occasion is switched off by its own key.
	no, every := false, 0
	got.OverseerBlock.Rungs, got.OverseerBlock.CheckEvery = &no, &every
	if got.OverseerBlock.RungsOn() || got.OverseerBlock.Every() != 0 || !strings.Contains(got.OverseerBlock.Occasions(), "summaries") || strings.Contains(got.OverseerBlock.Occasions(), "check every") {
		t.Errorf("occasions: %s", got.OverseerBlock.Occasions())
	}
	bad := -1
	got.OverseerBlock.CheckEvery = &bad
	if err := got.Validate(); err == nil || !strings.Contains(err.Error(), "overseer.checkEvery") {
		t.Errorf("a negative interval: %v", err)
	}
	got.OverseerBlock = &OverseerPolicy{Model: "missing"}
	if err := got.Validate(); err == nil || !strings.Contains(err.Error(), "not a saved model") {
		t.Errorf("a missing model: %v", err)
	}
}

func compileFingerprint(p *Policy) string {
	if p.OverseerBlock == nil {
		return ""
	}
	return p.OverseerBlock.Fingerprint()
}
