package persistent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/drafter"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/localrun"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

const browserKey = "capabilities:\n  persistent:\n    browser: true\n"

// TestTheBrowserIsARosterSwitchOffUntilAgreed: an agent that declares the
// browser has the entry, off for every agent, and a Without AI Review entry
// beside it; the Coding agent's own browser entry is its grant's, and an
// agent that declares neither has neither.
func TestTheBrowserIsARosterSwitchOffUntilAgreed(t *testing.T) {
	home := shortHome(t)
	t.Setenv("HOME", t.TempDir())
	a := assistantAgent(t)
	p := installPublished(t, home, "acme", "surfer", "1.0.0", publishedRelease{extra: browserKey})
	for name, ag := range map[string]Agent{"assistant": a, "published": p} {
		e, ok := BuildRoster(ag, Config{Enabled: true}, nil).Entry(EntryBrowser)
		if !ok || e.On || e.Kind != KindTools || !e.Sited || len(e.Sites) != 0 || !strings.Contains(e.Line, "any public website") {
			t.Errorf("%s: the browser entry %+v (%v)", name, e, ok)
		}
		if u, ok := BuildRoster(ag, Config{Enabled: true}, nil).Entry(EntryUnreviewed); !ok || u.On {
			t.Errorf("%s: the bypass entry %+v (%v)", name, u, ok)
		}
	}
	clocky := installPublished(t, home, "acme", "clocky", "1.0.0", publishedRelease{})
	if _, ok := BuildRoster(clocky, Config{Enabled: true}, nil).Entry(EntryBrowser); ok {
		t.Error("an agent that declares no browser has a browser entry")
	}
	if _, ok := BuildRoster(clocky, Config{Enabled: true}, nil).Entry(EntryUnreviewed); ok {
		t.Error("an agent that declares no web reach has the bypass entry")
	}
	// The Coding agent's browser is its grant's entry, not this one's.
	coder := coderAgent(t)
	if coder.ReachesBrowser() {
		t.Error("the Coding agent is given the persistent browser")
	}
	if _, ok := BuildRoster(coder, Config{Enabled: true}, nil).Entry(EntryUnreviewed); ok {
		t.Error("the Coding agent has the bypass entry")
	}

	// Switching it on asks, with AI Review on or off: the pages are read
	// by AI Review unless the person switched it off for the agent.
	c := Config{Enabled: true}
	on := Change{Switch: &Switch{ID: EntryBrowser, On: true}}
	on.Consent = false
	var ce *ConsentError
	if _, err := ApplyChange(home, a, &c, on); !errors.As(err, &ce) || !slices.ContainsFunc(ce.Entries, func(e RosterEntry) bool { return e.ID == EntryBrowser }) {
		t.Fatalf("the browser switched on without agreement: %v", err)
	}
	on.Consent = true
	if _, err := ApplyChange(home, a, &c, on); err != nil {
		t.Fatal(err)
	}
	if c.Switches[EntryUnreviewed] {
		t.Error("switching the browser on switched AI Review off")
	}
}

// TestTheBrowserIsGivenPublicOrTheListedHosts: the segment's grant is any
// public site with no list and the person's hosts with one; with AI Review
// on it is read by AI Review, with the scanner's configuration, and with the
// bypass it is unreviewed and needs no key.
func TestTheBrowserIsGivenPublicOrTheListedHosts(t *testing.T) {
	home := shortHome(t)
	t.Setenv("HOME", t.TempDir())
	a := assistantAgent(t)
	c := Config{Enabled: true}
	if _, err := ApplyChange(home, a, &c, Change{Switch: &Switch{ID: EntryBrowser, On: true}, Consent: true}); err != nil {
		t.Fatal(err)
	}
	scan := &engine.WebRun{Scan: toolsrv.WebScanJev, JevKey: "jev-test"}
	keyed := Openers{Web: func(context.Context) (*engine.WebRun, error) { return scan, nil }}
	apply := func(o Openers) (localrun.Grants, error) {
		g, _, done, err := ApplyWith(context.Background(), home, a, c, BuildRoster(a, c, nil), o, nil, fakeSecrets{})
		done()
		return g, err
	}
	g, err := apply(keyed)
	if err != nil || g.Browser == nil || !g.Browser.Public || !g.Browser.Persistent || !g.Browser.Reviewed || len(g.Browser.Hosts) != 0 || len(g.Browser.Secrets) != 0 || g.BrowserScan != scan {
		t.Fatalf("no list: %+v scan %v, %v", g.Browser, g.BrowserScan, err)
	}
	if _, err := ApplyChange(home, a, &c, Change{AddBrowserSites: []string{"Docs.Example.com", "*.example.org"}, Consent: true}); err != nil {
		t.Fatal(err)
	}
	if g, err = apply(keyed); err != nil || g.Browser == nil || g.Browser.Public || !g.Browser.Reviewed || !slices.Equal(g.Browser.Hosts, []string{"*.example.org", "docs.example.com"}) {
		t.Fatalf("a list: %+v, %v", g.Browser, err)
	}
	// No key: the start stops, naming the key and both switches.
	_, err = apply(Openers{Web: func(context.Context) (*engine.WebRun, error) { return nil, drafter.ErrNoJevKey }})
	if err == nil || !strings.Contains(err.Error(), "TypeSafe key") || !strings.Contains(err.Error(), "unreviewed on") || !strings.Contains(err.Error(), "browser off") {
		t.Fatalf("the browser with no key: %v", err)
	}
	// A client that cannot read the keys at all stops it too.
	if _, err := apply(Openers{}); err == nil {
		t.Fatal("the browser started with AI Review on and no way to read the keys")
	}
	// The bypass: unreviewed, no scanner, no key needed.
	if _, err := ApplyChange(home, a, &c, Change{Switch: &Switch{ID: EntryUnreviewed, On: true}, Consent: true}); err != nil {
		t.Fatal(err)
	}
	if g, err = apply(Openers{}); err != nil || g.Browser == nil || g.Browser.Reviewed || g.BrowserScan != nil {
		t.Fatalf("bypass: %+v scan %v, %v", g.Browser, g.BrowserScan, err)
	}
	// Switched off, it is not given.
	if _, err := ApplyChange(home, a, &c, Change{Switch: &Switch{ID: EntryBrowser, On: false}}); err != nil {
		t.Fatal(err)
	}
	if g, err = apply(Openers{}); err != nil || g.Browser != nil {
		t.Fatalf("switched off: %+v, %v", g.Browser, err)
	}
}

// TestTheBrowserSharesTheWebToolsScanner: with the web tools on, the one
// review configuration serves both, and fetch with the browser opens none
// of its own.
func TestTheBrowserSharesTheWebToolsScanner(t *testing.T) {
	home := shortHome(t)
	t.Setenv("HOME", t.TempDir())
	a := assistantAgent(t)
	c := Config{Enabled: true}
	for _, id := range []string{EntryWeb, EntryBrowser, EntryFetch} {
		if _, err := ApplyChange(home, a, &c, Change{Switch: &Switch{ID: id, On: true}, Consent: true}); err != nil {
			t.Fatal(err)
		}
	}
	opened := 0
	scan := &engine.WebRun{Scan: toolsrv.WebScanJev, JevKey: "jev-test"}
	o := Openers{Web: func(context.Context) (*engine.WebRun, error) { opened++; return scan, nil }}
	g, _, done, err := ApplyWith(context.Background(), home, a, c, BuildRoster(a, c, nil), o, nil, fakeSecrets{})
	if err != nil {
		t.Fatal(err)
	}
	done()
	if g.Browser == nil || !g.Browser.Reviewed || g.Fetch == nil || g.Web != scan {
		t.Fatalf("grants: browser %+v fetch %+v web %v", g.Browser, g.Fetch, g.Web)
	}
	if g.BrowserScan != nil || g.FetchScan != nil {
		t.Errorf("a second review configuration was opened: browser %v fetch %v", g.BrowserScan, g.FetchScan)
	}
}

// TestTheSiteListAsksOnlyWhenItWidens: adding a site to a non-empty list
// and emptying the list ask; removing a site, adding the first one and
// adding a site an agreed wildcard covers do not.
func TestTheSiteListAsksOnlyWhenItWidens(t *testing.T) {
	home := shortHome(t)
	t.Setenv("HOME", t.TempDir())
	a := assistantAgent(t)
	c := Config{Enabled: true}
	for _, ch := range []Change{
		{Switch: &Switch{ID: EntryUnreviewed, On: true}, Consent: true},
		{Switch: &Switch{ID: EntryBrowser, On: true}, Consent: true},
	} {
		if _, err := ApplyChange(home, a, &c, ch); err != nil {
			t.Fatal(err)
		}
	}
	asks := func(ch Change) bool {
		t.Helper()
		next := c
		_, err := ApplyChange(home, a, &next, ch)
		var ce *ConsentError
		if errors.As(err, &ce) {
			return true
		}
		if err != nil {
			t.Fatal(err)
		}
		c = next
		return false
	}
	if asks(Change{AddBrowserSites: []string{"a.example.com"}}) {
		t.Error("limiting an agreed any-site browser to one site asked")
	}
	if !asks(Change{AddBrowserSites: []string{"b.example.com"}}) {
		t.Error("adding a site to a list did not ask")
	}
	if _, err := ApplyChange(home, a, &c, Change{AddBrowserSites: []string{"b.example.com", "*.example.net"}, Consent: true}); err != nil {
		t.Fatal(err)
	}
	if asks(Change{RemoveBrowserSites: []string{"b.example.com"}}) {
		t.Error("removing a site asked")
	}
	if !asks(Change{AddBrowserSites: []string{"b.example.com"}}) {
		t.Error("putting back a site the agreement no longer names did not ask")
	}
	if asks(Change{AddBrowserSites: []string{"www.example.net"}}) {
		t.Error("a site an agreed *.example.net covers asked")
	}
	if asks(Change{RemoveBrowserSites: []string{"a.example.com", "www.example.net"}}) {
		t.Error("removing sites asked")
	}
	// Emptying a list widens it to any public website: it asks.
	if !asks(Change{RemoveBrowserSites: []string{"*.example.net"}}) {
		t.Error("emptying the list did not ask")
	}
	if _, err := ApplyChange(home, a, &c, Change{RemoveBrowserSites: []string{"nope.example.com"}}); err == nil {
		t.Error("removing a site that is not listed passed")
	}
}

func TestCheckSite(t *testing.T) {
	for in, want := range map[string]string{
		"Example.COM": "example.com", "*.Example.com.": "*.example.com", " docs.example.com ": "docs.example.com", "bücher.example": "xn--bcher-kva.example",
	} {
		if got, err := CheckSite(in); err != nil || got != want {
			t.Errorf("%q: %q, %v (want %q)", in, got, err, want)
		}
	}
	for _, in := range []string{"", "*.", "localhost", "10.0.0.1", "::1", "https://example.com", "example.com/x", "example.com:8080", "a..b.com", "*.*.example.com", "user@example.com"} {
		if got, err := CheckSite(in); err == nil {
			t.Errorf("%q passed as %q", in, got)
		}
	}
}

// TestTheBrowserReachesThePlanAsThePersistentAgents: the segment's plan
// has the browser server in public scope, or the person's hosts, and the
// receipt's roster records the list.
func TestTheBrowserReachesThePlan(t *testing.T) {
	home := shortHome(t)
	t.Setenv("HOME", t.TempDir())
	p := installPublished(t, home, "acme", "surfer", "1.0.0", publishedRelease{extra: browserKey})
	c := Config{Enabled: true, BrowserSites: []string{"docs.example.com"}, Switches: map[string]bool{EntryBrowser: true, EntryUnreviewed: true}}
	RecordConsent(BuildRoster(p, c, nil), &c)
	g, _, done, err := ApplyWith(context.Background(), home, p, c, BuildRoster(p, c, nil), Openers{}, nil, fakeSecrets{})
	if err != nil {
		t.Fatal(err)
	}
	done()
	sp, err := localrun.Segment{Release: p.Release, Home: home, Policy: policy.Default(), PolicySHA: "s", Build: "test", Grants: g}.Plan(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	b := sp.Plan.Capabilities.Browser
	if b == nil || b.Public || !b.Persistent || !slices.Equal(b.Hosts, []string{"docs.example.com"}) || sp.Plan.Browser == nil {
		t.Fatalf("the plan's browser %+v (%v)", b, sp.Plan.Browser)
	}
	if line := sp.Plan.Enforcement["browser"]; !strings.Contains(line, "docs.example.com") || !strings.Contains(line, "limited this agent's browser") {
		t.Fatalf("the plan's browser line: %q", line)
	}
	r := BuildRoster(p, c, nil).Receipt()
	i := slices.IndexFunc(r, func(e receipt.RosterEntry) bool { return e.ID == EntryBrowser })
	if i < 0 || !r[i].On || !r[i].Sited || !slices.Equal(r[i].Sites, []string{"docs.example.com"}) {
		t.Fatalf("the receipt's roster: %+v", r)
	}
	// A segment with no browser grant has none.
	g.Browser = nil
	sp, err = localrun.Segment{Release: p.Release, Home: home, Policy: policy.Default(), PolicySHA: "s", Build: "test", Grants: g}.Plan(context.Background(), nil)
	if err != nil || sp.Plan.Capabilities.Browser != nil || sp.Plan.Browser != nil {
		t.Fatalf("no grant: %+v, %v", sp.Plan.Capabilities.Browser, err)
	}
}

// TestAConfigWithASiteListIsNotReadByAnOlderBuild: a list is written at a
// version of its own.
func TestAConfigWithASiteListIsNotWrittenAtAnOlderVersion(t *testing.T) {
	home := shortHome(t)
	if err := SaveConfig(home, "assistant", Config{Enabled: true, BrowserSites: []string{"a.example.com"}}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig(home, "assistant")
	if err != nil || got.Version != siteListsVersion || !slices.Equal(got.BrowserSites, []string{"a.example.com"}) {
		t.Fatalf("%+v, %v", got, err)
	}
}
