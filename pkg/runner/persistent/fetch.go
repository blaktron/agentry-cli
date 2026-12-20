package persistent

// A persistent agent's fetch, for an agent that declares
// capabilities.persistent.fetch: the tools server's fetch tool for public
// addresses, any host or the ones the person listed. Its site list works as
// the browser's does (browser.go), and each text response is read by AI
// Review before the agent sees it unless the person runs the agent without
// it.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/blaktron/agentry/pkg/managedsettings"

	"github.com/blaktron/agentry-cli/pkg/drafter"
	"github.com/blaktron/agentry-cli/pkg/managed"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// EntryFetch is a persistent agent's fetch switch.
const EntryFetch = "fetch"

// The fetch sentence's parts around its scope.
const (
	fetchBase = "Fetches with the tools server's fetch tool (GET, POST, PUT, PATCH and DELETE, with a body it writes, no credential or cookie) from "
	fetchAny  = "any public address"
	fetchOnly = "these hosts alone: "
	// fetchTail is the sentence after its scope, as the person's own key
	// reads the responses.
	fetchTail = ", over http or https on ports 80 and 443, from its tools container, which then reaches the public web: " +
		"every text response is read by AI Review with your own TypeSafe key before the agent sees it, and one it flags is withheld; a response AI Review cannot read (an image, a binary, one larger than a result) is refused. " +
		"That container also holds your share, its own files and memory, and the knowledge packs it has, so what it reads there can be sent in a request"
)

// ReachesFetch says the agent is given a fetch entry: it declares the key,
// and is not the Coding agent, whose open egress is its own grant.
func (a Agent) ReachesFetch() bool {
	return a.Declared().Declares("fetch") && !a.Codes()
}

// fetchTailFor is fetchTail as the held managed settings and the agent's
// calendars say it: where an organization's credits pay for AI Review the
// sentence names the registry and the organization, and the container
// holds the calendar feeds' events too.
func fetchTailFor(a Agent, held managed.Effective) string {
	tail := fetchTail
	if reg, org := paidBy(held, managedsettings.ReviewSource); reg != "" {
		tail = strings.Replace(tail, "with your own TypeSafe key", "through "+reg+", paid with "+org+"'s credits,", 1)
	}
	if a.ReadsCalendars() {
		tail = strings.Replace(tail, ", and the knowledge packs it has, so", ", the knowledge packs it has and the events of the calendar feeds you add, so", 1)
	}
	return tail
}

// fetchEntry is the persistent fetch's roster entry.
func fetchEntry(a Agent, c Config, held managed.Effective) RosterEntry {
	tail := fetchTailFor(a, held)
	return RosterEntry{ID: EntryFetch, Kind: KindTools, Name: "Fetch", GrantedBy: a.grantedBy(),
		Line: siteLine(fetchBase, fetchAny, fetchOnly, tail, c.FetchSites), Sited: true, Sites: slices.Clone(c.FetchSites),
		covered: siteListCovered(fetchBase, fetchAny, fetchOnly, tail, c.FetchSites)}
}

// openFetch is the segment's fetch: given when the agent declares it and
// its roster has it on. With the bypass on it is given with no review; else
// its responses are read by the web tools' AI Review (web, when the
// segment has it) or by one opened for it, and a key that cannot be read
// stops the start, naming both the key and the bypass.
func openFetch(ctx context.Context, a Agent, c Config, on func(id string) bool, openers Openers, web *engine.WebRun) (*spec.PublicFetch, *engine.WebRun, error) {
	if !a.ReachesFetch() || !on(EntryFetch) {
		return nil, nil, nil
	}
	f := &spec.PublicFetch{Hosts: slices.Clone(c.FetchSites)}
	if on(EntryUnreviewed) {
		if why := unreviewedRefusal(currentManaged()); why != "" {
			return nil, nil, fmt.Errorf("%s: switch fetch off with agentry agent grant %s %s off", why, a.Name, EntryFetch)
		}
		f.Unreviewed = true
		return f, nil, nil
	}
	if web != nil {
		return f, nil, nil
	}
	if openers.Web == nil {
		return nil, nil, errors.New("the agent has fetch on, and this client cannot read the keys AI Review runs with")
	}
	scan, err := openers.Web(ctx)
	if err != nil {
		if errors.Is(err, drafter.ErrNoJevKey) {
			return nil, nil, fmt.Errorf("fetch reads every response through AI Review with your own TypeSafe key: %w (set it; or read responses unread by AI Review with agentry agent grant %s %s on; or switch fetch off with agentry agent grant %s %s off)", err, a.Name, EntryUnreviewed, a.Name, EntryFetch)
		}
		return nil, nil, fmt.Errorf("fetch reads every response through AI Review: %w (switch it off with agentry agent grant %s %s off)", err, a.Name, EntryFetch)
	}
	return f, scan, nil
}
