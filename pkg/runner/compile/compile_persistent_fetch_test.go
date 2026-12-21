package compile

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/blaktron/agentry/pkg/manifest"

	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

func fetchingYAML() string {
	y := strings.Replace(pureTextYAML, "modes: [autonomous]", "modes: [persistent]", 1)
	return strings.Replace(y, "publish:", "capabilities:\n  persistent:\n    fetch: true\npublish:", 1)
}

func fetchingInputs(t *testing.T, f *spec.PublicFetch) Inputs {
	t.Helper()
	in := persistentInputs(t, &spec.AgentFiles{})
	in.Manifest = parseManifest(t, fetchingYAML())
	in.Source = "registry"
	in.Fetch = f
	return in
}

// TestAPersistentAgentsFetchReachesTheToolsSpec: the person's fetch is in
// the plan and the tools spec as a public fetch, reviewed or not, with the
// person's hosts, and the tools container reaches past the host for it.
func TestAPersistentAgentsFetchReachesTheToolsSpec(t *testing.T) {
	plan, ts, _ := compiledCoder(t, fetchingInputs(t, &spec.PublicFetch{Hosts: []string{"api.example.com", "*.example.org"}}))
	f := plan.Capabilities.PublicFetch
	if f == nil || f.Unreviewed || !slices.Equal(f.Hosts, []string{"api.example.com", "*.example.org"}) || !plan.Capabilities.ToolsReachPastHost() {
		t.Fatalf("the plan's fetch %+v", f)
	}
	if !ts.Fetch.Enabled || !ts.Fetch.Public || !ts.Fetch.Review || ts.Fetch.AllowAll || len(ts.Fetch.SecretEnv) != 0 || !slices.Equal(ts.Fetch.Hosts, f.Hosts) {
		t.Fatalf("the tools spec's fetch %+v", ts.Fetch)
	}
	if plan.Capabilities.EgressMode != "none" || len(plan.Capabilities.EgressHosts) != 0 {
		t.Fatalf("the manifest's egress %q %v", plan.Capabilities.EgressMode, plan.Capabilities.EgressHosts)
	}
	if line := plan.Enforcement["fetch"]; !strings.Contains(line, "api.example.com") || !strings.Contains(line, "public addresses only") || !strings.Contains(line, "read by AI Review") {
		t.Errorf("the fetch line: %q", line)
	}
	if !strings.Contains(plan.Enforcement["network"], "fetch") {
		t.Errorf("the network line: %q", plan.Enforcement["network"])
	}

	_, ts, _ = compiledCoder(t, fetchingInputs(t, &spec.PublicFetch{Unreviewed: true}))
	if !ts.Fetch.Public || ts.Fetch.Review || len(ts.Fetch.Hosts) != 0 {
		t.Fatalf("an unreviewed fetch %+v", ts.Fetch)
	}

	plan, ts, _ = compiledCoder(t, fetchingInputs(t, nil))
	if plan.Capabilities.PublicFetch != nil || ts.Fetch.Enabled || plan.Capabilities.Fetches() {
		t.Errorf("a plan with no grant has a fetch: %+v", ts.Fetch)
	}
}

// TestAPersistentAgentsFetchIsRefusedWhereItIsNotTheirs: an agent that does
// not declare it, a run that is not persistent, the coding toolchain and a
// host that is not a name are each refused.
func TestAPersistentAgentsFetchIsRefusedWhereItIsNotTheirs(t *testing.T) {
	refused := func(name string, in Inputs, want string) {
		t.Helper()
		_, err := Compile(in, t.TempDir())
		var pr *PolicyRefusal
		if !errors.As(err, &pr) || !strings.Contains(pr.Reason, want) {
			t.Errorf("%s: %v, want a refusal saying %q", name, err, want)
		}
	}
	good := func() *spec.PublicFetch { return &spec.PublicFetch{} }
	in := fetchingInputs(t, good())
	in.Manifest = parseManifest(t, strings.Replace(fetchingYAML(), "    fetch: true\n", "    memory: true\n", 1))
	refused("an agent that declares no fetch", in, "declares capabilities.persistent.fetch")

	in = fetchingInputs(t, good())
	in.Manifest = parseManifest(t, strings.Replace(fetchingYAML(), "modes: [persistent]", "modes: [autonomous, persistent]", 1))
	in.Mode, in.AgentFiles = manifest.ModeAutonomous, nil
	refused("a run that is not persistent", in, "declares capabilities.persistent.fetch")

	in = fetchingInputs(t, good())
	in.Coder = &spec.CoderGrant{Commands: true}
	refused("the coding toolchain", in, "beside the coding toolchain")

	for _, h := range []string{"https://a.example.com", "a.example.com:8080", "a.example.com/x", ""} {
		refused("host "+h, fetchingInputs(t, &spec.PublicFetch{Hosts: []string{h}}), "host names")
	}
}
