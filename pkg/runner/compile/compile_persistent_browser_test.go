package compile

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/blaktron/agentry/pkg/manifest"

	"github.com/blaktron/agentry-cli/pkg/runner/browser"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// browsingYAML is the pure-text release as a persistent agent declaring
// the browser, with caps beside it in its capabilities block.
func browsingYAML(caps string) string {
	y := strings.Replace(pureTextYAML, "modes: [autonomous]", "modes: [persistent]", 1)
	return strings.Replace(y, "publish:", "capabilities:\n  persistent:\n    browser: true\n"+caps+"publish:", 1)
}

func browsingInputs(t *testing.T, b *spec.BrowserCap) Inputs {
	t.Helper()
	in := persistentInputs(t, &spec.AgentFiles{})
	in.Manifest = parseManifest(t, browsingYAML(""))
	in.Source = "registry"
	in.Browser = b
	return in
}

// TestAPersistentAgentsBrowserReachesTheGates: the person's browser, with
// no machine policy key, is in the catalogue, the plan and the receipt's
// line, in public scope or on the person's hosts, and a plan with no grant
// has none.
func TestAPersistentAgentsBrowserReachesTheGates(t *testing.T) {
	in := browsingInputs(t, &spec.BrowserCap{Public: true, Agreed: true, Persistent: true})
	if in.Policy.Browser.AllowPublicWeb {
		t.Fatal("the test policy allows what the grant must give on its own")
	}
	plan, _, reg := compiledCoder(t, in)
	if b := plan.Capabilities.Browser; b == nil || !b.Public || !b.Persistent || len(b.Secrets) != 0 || plan.Browser == nil || reg[browser.ServerName] == nil {
		t.Fatalf("browser cap %+v, spec %+v", plan.Capabilities.Browser, plan.Browser)
	}
	if line := plan.Enforcement["browser"]; !strings.Contains(line, "the persistent agent's browser") || strings.Contains(line, "allowPublicWeb") {
		t.Errorf("browser line: %q", line)
	}
	if !slices.Contains(browserTools(plan.Capabilities), "browser_navigate") || slices.Contains(browserTools(plan.Capabilities), "browser_file_upload") || !slices.Contains(browserTools(plan.Capabilities), "browser_evaluate") {
		t.Errorf("the plan's browser tools: %v", browserTools(plan.Capabilities))
	}
	// It holds none of the agent's folders: its one writable bind is its own
	// output folder, and its container carries no secrets file.
	if vols, _ := reg[browser.ServerName]["volumes"].([]any); slices.ContainsFunc(vols, func(v any) bool {
		s, _ := v.(string)
		return strings.Contains(s, "secrets") || strings.HasPrefix(s, "/") || strings.Contains(s, ":"+spec.AgentRoot)
	}) {
		t.Errorf("the browser's volumes: %v", vols)
	}

	hosts := browsingInputs(t, &spec.BrowserCap{Hosts: []string{"docs.example.com", "*.example.org"}, Agreed: true, Persistent: true})
	plan, _, _ = compiledCoder(t, hosts)
	if b := plan.Capabilities.Browser; b == nil || b.Public || !slices.Equal(b.Hosts, []string{"docs.example.com", "*.example.org"}) {
		t.Fatalf("a list: %+v", b)
	}
	if line := plan.Enforcement["browser"]; !strings.Contains(line, "docs.example.com, *.example.org") || !strings.Contains(line, "limited this agent's browser") {
		t.Errorf("browser line: %q", line)
	}

	plan, _, reg = compiledCoder(t, browsingInputs(t, nil))
	if plan.Capabilities.Browser != nil || plan.Browser != nil || reg[browser.ServerName] != nil {
		t.Errorf("a plan with no grant has a browser: %+v", plan.Capabilities.Browser)
	}
}

// TestAPersistentAgentsBrowserIsRefusedWhereItIsNotTheirs: an agent that
// does not declare it, a run that is not persistent, the coding toolchain,
// a secret, a site of a run and a scope that is both or neither are each
// refused.
func TestAPersistentAgentsBrowserIsRefusedWhereItIsNotTheirs(t *testing.T) {
	good := func() *spec.BrowserCap { return &spec.BrowserCap{Public: true, Agreed: true, Persistent: true} }
	refused := func(name string, in Inputs, want string) {
		t.Helper()
		_, err := Compile(in, t.TempDir())
		var pr *PolicyRefusal
		if !errors.As(err, &pr) || !strings.Contains(pr.Reason, want) {
			t.Errorf("%s: %v, want a refusal saying %q", name, err, want)
		}
	}
	in := browsingInputs(t, good())
	in.Manifest = parseManifest(t, strings.Replace(browsingYAML(""), "    browser: true\n", "    memory: true\n", 1))
	refused("an agent that declares no browser", in, "declares capabilities.persistent.browser")

	in = browsingInputs(t, good())
	in.Manifest = parseManifest(t, strings.Replace(browsingYAML(""), "modes: [persistent]", "modes: [autonomous, persistent]", 1))
	in.Mode, in.AgentFiles = manifest.ModeAutonomous, nil
	refused("a run that is not persistent", in, "declares capabilities.persistent.browser")

	in = browsingInputs(t, good())
	in.Coder = &spec.CoderGrant{Commands: true}
	refused("the coding toolchain", in, "beside the coding toolchain")

	for name, b := range map[string]*spec.BrowserCap{
		"a secret":         {Public: true, Agreed: true, Persistent: true, Secrets: []string{"TOKEN"}},
		"a site of a run":  {Public: true, Agreed: true, Persistent: true, Sites: []string{"the site"}},
		"no agreement":     {Public: true, Persistent: true},
		"both scopes":      {Public: true, Hosts: []string{"a.example.com"}, Agreed: true, Persistent: true},
		"neither scope":    {Agreed: true, Persistent: true},
		"not a persistent": {Public: true, Agreed: true},
	} {
		refused(name, browsingInputs(t, b), "persistent agent's browser")
	}
}
