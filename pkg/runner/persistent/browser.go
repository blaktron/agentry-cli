package persistent

// A persistent agent's browser, for an agent that declares
// capabilities.persistent.browser: a headless browser in a container of its
// own, which reaches public websites alone through the runner's browse
// proxy, any of them or the ones the person limited it to. The site list is
// the person's own setting, never the publisher's: it is kept in config.yaml
// and written into the browser entry's sentence, so adding a site to a
// list, or emptying it, asks again and removing a site asks nothing.

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"golang.org/x/net/idna"

	"github.com/blaktron/agentry-cli/pkg/drafter"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// MaxSites bounds a site list.
const MaxSites = 64

// browserBase is the browser's consent sentence up to its scope.
const (
	browserBase = "Drives a headless browser, in a container of its own that holds none of your files or keys and never types a secret, to "
	browserTail = ", on ports 80 and 443 through the runner's browse proxy, which refuses private, loopback, link-local and metadata addresses"
	// browserAny and browserOnly are the two scopes' words.
	browserAny  = "any public website"
	browserOnly = "these websites alone: "
)

// siteLine is a browser's or a fetch's sentence for its site list.
func siteLine(base, any, only, tail string, sites []string) string {
	if len(sites) == 0 {
		return base + any + tail
	}
	return base + only + strings.Join(sites, ", ") + tail
}

// siteCovered says the recorded site pattern admits the site pattern now:
// the same, or a "*." suffix that takes it in.
func siteCovered(recorded, site string) bool {
	if recorded == site {
		return true
	}
	suffix, ok := strings.CutPrefix(recorded, "*.")
	return ok && strings.HasSuffix(site, "."+suffix)
}

// siteListCovered builds the test that a recorded sentence reaches no
// further than the sentence now: an agreement to any public website covers
// a list, and an agreement to a list covers a list of sites it admits.
func siteListCovered(base, any, only, tail string, sites []string) func(recorded string) bool {
	return func(recorded string) bool {
		if len(sites) == 0 {
			return false
		}
		if recorded == base+any+tail {
			return true
		}
		list, ok := strings.CutPrefix(recorded, base+only)
		if !ok {
			return false
		}
		list, ok = strings.CutSuffix(list, tail)
		if !ok {
			return false
		}
		rec := strings.Split(list, ", ")
		return !slices.ContainsFunc(sites, func(s string) bool {
			return !slices.ContainsFunc(rec, func(r string) bool { return siteCovered(r, s) })
		})
	}
}

// CheckSite refuses a site that is not a host name, or a "*." suffix of
// one, and returns it as the browse proxy and the fetch tool compare it:
// lower case, in ASCII, with no dot at its end. An address, a scheme, a
// path or a port is refused: the list names hosts.
func CheckSite(site string) (string, error) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(site), "."))
	name := strings.TrimPrefix(h, "*.")
	switch {
	case name == "":
		return "", errors.New("a site is a host name, such as example.com or *.example.com")
	case strings.ContainsAny(name, "/:@?#*\\ \t%") || strings.Contains(name, ".."):
		return "", fmt.Errorf("%q is not a host name: give the host alone, such as example.com or *.example.com, with no scheme, port or path", site)
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return "", fmt.Errorf("%q is an address: name a host, such as example.com", site)
	}
	if !strings.Contains(name, ".") {
		return "", fmt.Errorf("%q is not a public host name (it has no dot)", site)
	}
	ascii, err := idna.Lookup.ToASCII(name)
	if err != nil || len(ascii) > 253 {
		return "", fmt.Errorf("%q is not a valid host name", site)
	}
	if strings.HasPrefix(h, "*.") {
		return "*." + ascii, nil
	}
	return ascii, nil
}

// addSite adds a checked site to a list, kept sorted without repeats.
func addSite(list []string, site string) ([]string, error) {
	h, err := CheckSite(site)
	if err != nil {
		return nil, err
	}
	if slices.Contains(list, h) {
		return list, nil
	}
	if len(list) >= MaxSites {
		return nil, fmt.Errorf("a site list holds at most %d sites", MaxSites)
	}
	return slices.Sorted(slices.Values(append(slices.Clone(list), h))), nil
}

// removeSite takes a site off a list.
func removeSite(list []string, site string) ([]string, error) {
	h, err := CheckSite(site)
	if err != nil {
		return nil, err
	}
	i := slices.Index(list, h)
	if i < 0 {
		return nil, fmt.Errorf("%s is not on the list", h)
	}
	return slices.Delete(slices.Clone(list), i, i+1), nil
}

// ReachesBrowser says the agent is given a persistent browser entry: it
// declares the key, and is not the Coding agent, whose own browser entry is
// its grant's.
func (a Agent) ReachesBrowser() bool {
	return a.Declared().Declares("browser") && !a.Codes()
}

// browserEntry is the persistent browser's roster entry.
func browserEntry(a Agent, c Config) RosterEntry {
	line := siteLine(browserBase, browserAny, browserOnly, browserTail, c.BrowserSites)
	return RosterEntry{ID: EntryBrowser, Kind: KindTools, Name: "Browser", GrantedBy: a.grantedBy(), Line: line, Sited: true, Sites: slices.Clone(c.BrowserSites),
		covered: siteListCovered(browserBase, browserAny, browserOnly, browserTail, c.BrowserSites)}
}

// openBrowser is the segment's browser: given when the agent declares it
// and its roster has it on. With AI Review switched off for the agent its
// results reach the agent unread; otherwise every result is read by AI
// Review first (the browser server runs in a container of the runner's and
// the tools server, which holds the key, proxies it), which takes the review
// configuration the segment's web tools or fetch already opened, or opens
// one. The browser container holds no key either way.
func openBrowser(ctx context.Context, a Agent, c Config, on func(id string) bool, openers Openers, web *engine.WebRun) (*spec.BrowserCap, *engine.WebRun, error) {
	if !a.ReachesBrowser() || !on(EntryBrowser) {
		return nil, nil, nil
	}
	b := &spec.BrowserCap{Persistent: true, Agreed: true}
	if len(c.BrowserSites) == 0 {
		b.Public = true
	} else {
		b.Hosts = slices.Clone(c.BrowserSites)
	}
	if on(EntryUnreviewed) {
		if why := unreviewedRefusal(currentManaged()); why != "" {
			return nil, nil, fmt.Errorf("%s: switch the browser off with agentry agent grant %s %s off", why, a.Name, EntryBrowser)
		}
		return b, nil, nil
	}
	b.Reviewed = true
	if web != nil {
		return b, nil, nil
	}
	if openers.Web == nil {
		return nil, nil, errors.New("the agent has the browser on, and this client cannot read the keys AI Review runs with")
	}
	scan, err := openers.Web(ctx)
	if err != nil {
		if errors.Is(err, drafter.ErrNoJevKey) {
			return nil, nil, fmt.Errorf("the browser's pages are read by AI Review with your own TypeSafe key: %w (set it; or read pages unread by AI Review with agentry agent grant %s %s on; or switch the browser off with agentry agent grant %s %s off)", err, a.Name, EntryUnreviewed, a.Name, EntryBrowser)
		}
		return nil, nil, fmt.Errorf("the browser's pages are read by AI Review: %w (switch the browser off with agentry agent grant %s %s off)", err, a.Name, EntryBrowser)
	}
	return b, scan, nil
}
