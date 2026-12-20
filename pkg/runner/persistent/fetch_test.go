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

const fetchKey = "capabilities:\n  persistent:\n    fetch: true\n"

// TestFetchIsARosterSwitchOffUntilAgreed: an agent that declares fetch has
// the entry, off for every agent and with its site list, and Without AI
// Review beside it; the Coding agent has neither; switching it on asks.
func TestFetchIsARosterSwitchOffUntilAgreed(t *testing.T) {
	home := shortHome(t)
	t.Setenv("HOME", t.TempDir())
	a := assistantAgent(t)
	p := installPublished(t, home, "acme", "caller", "1.0.0", publishedRelease{extra: fetchKey})
	for name, ag := range map[string]Agent{"assistant": a, "published": p} {
		e, ok := BuildRoster(ag, Config{Enabled: true}, nil).Entry(EntryFetch)
		if !ok || e.On || e.Kind != KindTools || !e.Sited || len(e.Sites) != 0 || !strings.Contains(e.Line, "any public address") || !strings.Contains(e.Line, "AI Review") {
			t.Errorf("%s: the fetch entry %+v (%v)", name, e, ok)
		}
		if u, ok := BuildRoster(ag, Config{Enabled: true}, nil).Entry(EntryUnreviewed); !ok || u.On || !strings.Contains(u.Line, "fetch") {
			t.Errorf("%s: the bypass entry %+v (%v)", name, u, ok)
		}
	}
	if _, ok := BuildRoster(coderAgent(t), Config{Enabled: true}, nil).Entry(EntryFetch); ok {
		t.Error("the Coding agent has a fetch entry")
	}
	c := Config{Enabled: true}
	var ce *ConsentError
	if _, err := ApplyChange(home, a, &c, Change{Switch: &Switch{ID: EntryFetch, On: true}}); !errors.As(err, &ce) {
		t.Fatalf("fetch switched on without agreement: %v", err)
	}
	if _, err := ApplyChange(home, a, &c, Change{Switch: &Switch{ID: EntryFetch, On: true}, Consent: true}); err != nil {
		t.Fatal(err)
	}
	// A site list needs an agent that declares fetch.
	clocky := installPublished(t, home, "acme", "clocky", "1.0.0", publishedRelease{})
	if _, err := ApplyChange(home, clocky, &Config{Enabled: true}, Change{AddFetchSites: []string{"a.example.com"}}); err == nil {
		t.Error("a fetch list on an agent with no fetch")
	}
}

// TestFetchIsGivenPublicOrTheListedHostsAndReadByAIReview: with AI Review
// on the segment's grant carries the scanner's configuration and a list
// narrows it; with the bypass the grant is unreviewed and no key is needed;
// with no key and AI Review on the start is refused naming both switches;
// the web tools' own scanner is reused when they are on.
func TestFetchIsGivenPublicOrTheListedHostsAndReadByAIReview(t *testing.T) {
	home := shortHome(t)
	t.Setenv("HOME", t.TempDir())
	a := assistantAgent(t)
	c := Config{Enabled: true}
	if _, err := ApplyChange(home, a, &c, Change{Switch: &Switch{ID: EntryFetch, On: true}, Consent: true}); err != nil {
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
	if err != nil || g.Fetch == nil || g.Fetch.Unreviewed || len(g.Fetch.Hosts) != 0 || g.FetchScan != scan {
		t.Fatalf("reviewed: %+v scan %v, %v", g.Fetch, g.FetchScan, err)
	}
	if _, err := ApplyChange(home, a, &c, Change{AddFetchSites: []string{"API.example.com", "*.example.org"}, Consent: true}); err != nil {
		t.Fatal(err)
	}
	if g, err = apply(keyed); err != nil || g.Fetch == nil || !slices.Equal(g.Fetch.Hosts, []string{"*.example.org", "api.example.com"}) {
		t.Fatalf("a list: %+v, %v", g.Fetch, err)
	}
	// No key: the refusal names the bypass and the switch.
	_, err = apply(Openers{Web: func(context.Context) (*engine.WebRun, error) { return nil, drafter.ErrNoJevKey }})
	if err == nil || !strings.Contains(err.Error(), "unreviewed on") || !strings.Contains(err.Error(), "fetch off") {
		t.Fatalf("fetch with no key: %v", err)
	}
	// The bypass: unreviewed, no scanner, no key needed.
	if _, err := ApplyChange(home, a, &c, Change{Switch: &Switch{ID: EntryUnreviewed, On: true}, Consent: true}); err != nil {
		t.Fatal(err)
	}
	if g, err = apply(Openers{}); err != nil || g.Fetch == nil || !g.Fetch.Unreviewed || g.FetchScan != nil {
		t.Fatalf("bypass: %+v scan %v, %v", g.Fetch, g.FetchScan, err)
	}
	// Switched off, it is not given.
	if _, err := ApplyChange(home, a, &c, Change{Switch: &Switch{ID: EntryFetch, On: false}}); err != nil {
		t.Fatal(err)
	}
	if g, err = apply(Openers{}); err != nil || g.Fetch != nil {
		t.Fatalf("off: %+v, %v", g.Fetch, err)
	}
}

// TestFetchReachesThePlan: the plan holds the person's fetch, the tools
// spec carries its hosts and review, the receipt's roster records the
// list, and a segment with no fetch grant has none.
func TestFetchReachesThePlan(t *testing.T) {
	home := shortHome(t)
	t.Setenv("HOME", t.TempDir())
	p := installPublished(t, home, "acme", "caller", "1.0.0", publishedRelease{extra: fetchKey})
	c := Config{Enabled: true, FetchSites: []string{"api.example.com"}, Switches: map[string]bool{EntryFetch: true}}
	RecordConsent(BuildRoster(p, c, nil), &c)
	scan := &engine.WebRun{Scan: toolsrv.WebScanJev, JevKey: "jev-test"}
	g, _, done, err := ApplyWith(context.Background(), home, p, c, BuildRoster(p, c, nil),
		Openers{Web: func(context.Context) (*engine.WebRun, error) { return scan, nil }}, nil, fakeSecrets{})
	if err != nil {
		t.Fatal(err)
	}
	done()
	plan := func(g localrun.Grants) *localrun.SegmentPlan {
		t.Helper()
		sp, err := localrun.Segment{Release: p.Release, Home: home, Policy: policy.Default(), PolicySHA: "s", Build: "test", Grants: g}.Plan(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return sp
	}
	sp := plan(g)
	f := sp.Plan.Capabilities.PublicFetch
	if f == nil || f.Unreviewed || !slices.Equal(f.Hosts, []string{"api.example.com"}) || !sp.Plan.Capabilities.Fetches() || !sp.Plan.Capabilities.ToolsReachPastHost() {
		t.Fatalf("the plan's fetch: %+v", f)
	}
	if line := sp.Plan.Enforcement["fetch"]; !strings.Contains(line, "api.example.com") || !strings.Contains(line, "read by AI Review") {
		t.Fatalf("the plan's fetch line: %q", line)
	}
	if sp.Plan.Capabilities.EgressMode != "none" {
		t.Fatalf("the manifest's egress changed to %q", sp.Plan.Capabilities.EgressMode)
	}
	r := BuildRoster(p, c, nil).Receipt()
	i := slices.IndexFunc(r, func(e receipt.RosterEntry) bool { return e.ID == EntryFetch })
	if i < 0 || !r[i].On || !r[i].Sited || !slices.Equal(r[i].Sites, []string{"api.example.com"}) {
		t.Fatalf("the receipt's roster: %+v", r)
	}
	g.Fetch, g.FetchScan = nil, nil
	if sp = plan(g); sp.Plan.Capabilities.PublicFetch != nil || sp.Plan.Capabilities.Fetches() {
		t.Fatalf("no grant: %+v", sp.Plan.Capabilities.PublicFetch)
	}
}
