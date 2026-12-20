package engine

import (
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// TestTheBrowserScopeLineSaysWhoAllowedThePublicWeb: a public scope the
// person agreed to for the Coding agent is not credited to the policy's key.
func TestTheBrowserScopeLineSaysWhoAllowedThePublicWeb(t *testing.T) {
	b := &browserRun{proxy: "p"}
	if l := browserScopeLine(&spec.BrowserCap{Public: true, Agreed: true}, b); !strings.Contains(l, "agreed to for this agent") || strings.Contains(l, "allowPublicWeb") {
		t.Errorf("agreed: %q", l)
	}
	if l := browserScopeLine(&spec.BrowserCap{Public: true}, b); !strings.Contains(l, "browser.allowPublicWeb") {
		t.Errorf("a release's: %q", l)
	}
	if l := browserScopeLine(&spec.BrowserCap{Public: true, Agreed: true, Persistent: true}, b); !strings.Contains(l, "the persistent agent's browser") || strings.Contains(l, "Coding agent") || strings.Contains(l, "allowPublicWeb") {
		t.Errorf("a persistent agent's: %q", l)
	}
	if l := browserScopeLine(&spec.BrowserCap{Hosts: []string{"a.example.com"}, Agreed: true, Persistent: true}, b); !strings.Contains(l, "the hosts a.example.com") || strings.Contains(l, "any public site") {
		t.Errorf("a persistent agent's list: %q", l)
	}
	if got := browseProxyArgs(&spec.BrowserCap{Hosts: []string{"a.example.com", "*.example.org"}, Persistent: true}, b); strings.Join(got, " ") != "proxy --addr :3128 --browse-hosts a.example.com,*.example.org" {
		t.Errorf("a list's proxy arguments: %v", got)
	}
}

// TestTheCodingAgentsProgramsAreNamedBesideItsPack: the receipt's knowledge
// line says the Coding agent's programs can read an attached pack.
func TestTheCodingAgentsProgramsAreNamedBesideItsPack(t *testing.T) {
	p := Params{
		Plan:      &spec.Plan{Capabilities: spec.CapSummary{Coder: &spec.CoderGrant{Commands: true}}},
		Knowledge: []AttachedPack{{Name: "notes", Digest: "sha256:ab", Pages: 1, Bytes: 1}},
	}
	if l := enforcedAtStart(p)["knowledge"]; !strings.Contains(l, "the Coding agent's programs run in that container") {
		t.Errorf("knowledge line: %q", l)
	}
	p.Plan.Capabilities.Coder = &spec.CoderGrant{}
	if l := enforcedAtStart(p)["knowledge"]; strings.Contains(l, "Coding agent") {
		t.Errorf("with its programs off: %q", l)
	}
}
