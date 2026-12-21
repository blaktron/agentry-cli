package main

import (
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/persistent"
)

// TestAgentConfigureBrowserSite: --browser-site limits the Assistant's
// browser to hosts, kept on its config and shown on its roster entry;
// adding a site to a list asks, a name that is not a host is refused as
// usage, --no-browser-site takes a site off, and the Coding agent, which
// has its own browser, takes none.
func TestAgentConfigureBrowserSite(t *testing.T) {
	home := agentHome(t)
	if _, _, err := runCLI(t, nil, "agent", "configure", "assistant", "--browser-site", "https://example.com/x", "--yes"); err == nil || !strings.Contains(err.Error(), "not a host name") {
		t.Fatalf("an address: %v", err)
	}
	if _, _, err := runCLI(t, nil, "agent", "configure", "assistant", "--browser-site", "Docs.Example.com", "--browser-site", "*.example.org", "--yes"); err != nil {
		t.Fatal(err)
	}
	c, err := persistent.LoadConfig(home, "assistant")
	if err != nil || strings.Join(c.BrowserSites, ",") != "*.example.org,docs.example.com" {
		t.Fatalf("the list: %v, %v", c.BrowserSites, err)
	}
	a, _ := agentNamed("assistant")
	if e, ok := persistent.BuildRoster(a, c, nil).Entry(persistent.EntryBrowser); !ok || !e.Sited || len(e.Sites) != 2 || !strings.Contains(e.Line, "these websites alone: *.example.org, docs.example.com") {
		t.Fatalf("the roster entry: %+v", e)
	}
	if _, _, err := runCLI(t, nil, "agent", "configure", "assistant", "--no-browser-site", "docs.example.com"); err != nil {
		t.Fatal(err)
	}
	if c, _ = persistent.LoadConfig(home, "assistant"); strings.Join(c.BrowserSites, ",") != "*.example.org" {
		t.Fatalf("the list after a removal: %v", c.BrowserSites)
	}
	if _, _, err := runCLI(t, nil, "agent", "configure", "assistant", "--no-browser-site", "nope.example.com"); err == nil {
		t.Fatal("removing a site that is not listed passed")
	}
	if _, _, err := runCLI(t, nil, "agent", "configure", "coder", "--browser-site", "example.com", "--yes"); err == nil || !strings.Contains(err.Error(), "has no browser") {
		t.Fatalf("the Coding agent: %v", err)
	}
}
