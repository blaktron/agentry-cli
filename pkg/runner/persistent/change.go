package persistent

// A change to an agent's configuration: its name and personality, its share
// folder, the servers and packs the person added, a roster switch. One
// function applies a change to a Config, whoever makes it: the CLI on a
// stopped agent, holding its lock, and the supervisor of a running one,
// which the change reaches over the owner socket. A change that turns on
// something the person has not consented to on this machine is refused
// until they have.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/blaktron/agentry/pkg/manifest"

	"github.com/blaktron/agentry-cli/pkg/knowledge"
	"github.com/blaktron/agentry-cli/pkg/managed"
	"github.com/blaktron/agentry-cli/pkg/runner/mcpinstall"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
)

// Change is one change to an agent's configuration; a field left unset is
// left as it is.
type Change struct {
	// Name and Personality are the person's for the agent; "" clears one.
	Name        *string `json:"name,omitempty"`
	Personality *string `json:"personality,omitempty"`
	// Share is the share folder, absolute; "" is the agent's default.
	Share *string `json:"share,omitempty"`
	// RunOnStart starts the agent when its client starts.
	RunOnStart *bool `json:"runOnStart,omitempty"`
	// Model is the id of the saved model the agent runs on; "" follows the
	// default. The client resolves a name to its id first.
	Model *string `json:"model,omitempty"`
	// AddServer adds an MCP server, on; RemoveServer removes one by its
	// roster id or its store id.
	AddServer    *manifest.MCPServer `json:"addServer,omitempty"`
	RemoveServer string              `json:"removeServer,omitempty"`
	// AddKnowledge adds a pack of the local store by name, on;
	// RemoveKnowledge removes one.
	AddKnowledge    string `json:"addKnowledge,omitempty"`
	RemoveKnowledge string `json:"removeKnowledge,omitempty"`
	// Switch turns a roster entry on or off.
	Switch *Switch `json:"switch,omitempty"`
	// AddBrowserSites limit a persistent agent's browser to hosts (host
	// names or "*." suffixes), adding them to the list; RemoveBrowserSites
	// take some off. Emptying the list makes the browser reach any public
	// website again, which asks the person to agree.
	AddBrowserSites    []string `json:"addBrowserSites,omitempty"`
	RemoveBrowserSites []string `json:"removeBrowserSites,omitempty"`
	// AddFetchSites and RemoveFetchSites are the same for a persistent
	// agent's fetch.
	AddFetchSites    []string `json:"addFetchSites,omitempty"`
	RemoveFetchSites []string `json:"removeFetchSites,omitempty"`
	// DevHost saves the Coding agent's dev server, on; ClearDevHost removes
	// it. Its sign-in is saved in the keychain before, by the client that
	// asked the person for it.
	DevHost      *DevHost `json:"devHost,omitempty"`
	ClearDevHost bool     `json:"clearDevHost,omitempty"`
	// AddPort publishes one of the Coding agent's ports, on; RemovePort
	// takes one away by its name.
	AddPort    *Port  `json:"addPort,omitempty"`
	RemovePort string `json:"removePort,omitempty"`
	// AddSkill adds a skill InstallSkill kept, on; RemoveSkill takes away
	// one the person added, by its name. A built-in skill is switched, not
	// removed.
	AddSkill    *AddedSkill `json:"addSkill,omitempty"`
	RemoveSkill string      `json:"removeSkill,omitempty"`
	// SetSecret records a secret the person stored, on, its value already
	// kept in the keychain by the client that asked them for it, or one set
	// again; RemoveSecret takes one away, by its name. Neither carries a
	// value.
	// AddSubagent adds a subagent the client checked is installed on this
	// computer and runs autonomously, on; RemoveSubagent takes away one the
	// person added, by its reference.
	AddSubagent    *AddedSubagent `json:"addSubagent,omitempty"`
	RemoveSubagent string         `json:"removeSubagent,omitempty"`
	SetSecret      *StoredSecret  `json:"setSecret,omitempty"`
	RemoveSecret   string         `json:"removeSecret,omitempty"`
	// SetAccount records one of the Coding agent's git host accounts, on,
	// its token already kept in the keychain by the client that asked for
	// it, or one whose token was set again; RemoveAccount takes one away,
	// by its host. Neither carries a token.
	SetAccount    *GitAccount `json:"setAccount,omitempty"`
	RemoveAccount string      `json:"removeAccount,omitempty"`
	// SetCalendarFeed records one of the Assistant's calendar feeds, on,
	// its address already kept in the keychain by the client that asked for
	// it (CalendarKeychainAccount), or one whose address was set again;
	// RemoveCalendarFeed takes one away, by its name. Neither carries an
	// address.
	SetCalendarFeed    *CalendarFeed `json:"setCalendarFeed,omitempty"`
	RemoveCalendarFeed string        `json:"removeCalendarFeed,omitempty"`
	// SetMessenger records a messenger account, on, its credential already
	// kept in the keychain by the client that asked for it
	// (MessengerKeychainAccount), or one whose credential was set again;
	// RemoveMessenger takes one away, by its kind. Neither carries a
	// credential.
	SetMessenger    *MessengerAccount `json:"setMessenger,omitempty"`
	RemoveMessenger string            `json:"removeMessenger,omitempty"`
	// OpenPairing opens a pairing on a messenger, for the code whose digest
	// it carries.
	OpenPairing *PairingChange `json:"openPairing,omitempty"`
	// MailProvider enables or disables one of the agent's mail providers,
	// by its key. Disabling keeps the provider's sign-in, its keychain
	// entries and its volume, and its switches and agreements as they were;
	// enabling it again puts its servers back on the roster as they were.
	MailProvider *MailProviderSwitch `json:"mailProvider,omitempty"`
	// MicrosoftClient records the person's own Entra client for Microsoft
	// 365, and the tenant to sign in on when it names one; it enables the
	// Microsoft mail provider. A sign-in made with another client is kept
	// until the next one.
	MicrosoftClient *MicrosoftClient `json:"microsoftClient,omitempty"`
	// MicrosoftSignoff is what mail Microsoft 365 sends or drafts ends
	// with; empty for nothing.
	MicrosoftSignoff *string `json:"microsoftSignoff,omitempty"`
	// Release takes the published agent's release as its install record now
	// names it: the next segment starts from it, and what it has on that
	// the person has not agreed to is asked about now.
	Release bool `json:"release,omitempty"`
	// SignIn keeps an image server's sign-in record as its set-up left it
	// (setup.go): never a credential, which stays on the server's volume
	// and in the keychain.
	SignIn *SignInRecord `json:"signIn,omitempty"`
	// Consent says the person consented to what this change turns on, as
	// the lines a ConsentError listed say it.
	Consent bool `json:"consent,omitempty"`
}

// MailProviderSwitch enables (On) or disables a mail provider.
type MailProviderSwitch struct {
	Key string `json:"key"`
	On  bool   `json:"on"`
}

// MicrosoftClient is an Entra client id and, optionally, a tenant.
type MicrosoftClient struct {
	ClientID string `json:"clientID"`
	Tenant   string `json:"tenant,omitempty"`
}

// Switch is a roster switch.
type Switch struct {
	ID string `json:"id"`
	On bool   `json:"on"`
}

// The bounds of what a person writes for the agent.
const (
	MaxNameBytes        = 64
	MaxPersonalityBytes = 32 << 10
)

// ConsentError refuses a change, or a start, that turns on entries the
// person has not consented to on this machine: Entries are their lines.
type ConsentError struct {
	Agent   string
	Entries []RosterEntry
}

func (e *ConsentError) Error() string {
	lines := make([]string, 0, len(e.Entries))
	for _, en := range e.Entries {
		lines = append(lines, en.Line)
	}
	return fmt.Sprintf("the %s agent would be given what you have not agreed to on this computer: %s", e.Agent, strings.Join(lines, "; "))
}

// Unconsented are the roster's entries that are on and whose consent
// sentence the person has not agreed to as it stands.
func Unconsented(r Roster, c Config) []RosterEntry {
	var out []RosterEntry
	for _, e := range r {
		if e.On && !e.Fixed && !e.noConsent && !e.agreed(c.Consented[e.ID]) {
			out = append(out, e)
		}
	}
	return out
}

// agreed says the person's recorded agreement is an agreement to the entry
// as it reads now: its sentence, or one alike it.
func (e RosterEntry) agreed(recorded string) bool {
	return recorded != "" && (recorded == e.Line || slices.Contains(e.alike, recorded) || (e.covered != nil && e.covered(recorded)))
}

// RecordConsent records the person's agreement to every entry that is on.
func RecordConsent(r Roster, c *Config) {
	if c.Consented == nil {
		c.Consented = map[string]string{}
	}
	for _, e := range r {
		if e.On && !e.Fixed {
			c.Consented[e.ID] = e.Line
		}
	}
}

// ApplyChange applies ch to c for the agent a, under the runner home home.
// It answers whether the change alters what a segment is given, so a
// running agent's next turn starts a new segment, and refuses with a
// ConsentError a change that turns on what the person has not agreed to,
// unless ch.Consent says they have. The sentences it asks with say the
// malware check is off, as BuildRoster's do.
func ApplyChange(home string, a Agent, c *Config, ch Change) (restart bool, err error) {
	return applyChange(home, a, c, ch, false)
}

// modelOnly says the change sets the saved model and nothing else.
func (ch Change) modelOnly() bool {
	rest := ch
	rest.Model = nil
	return ch.Model != nil && reflect.ValueOf(rest).IsZero()
}

// personaOnly says the change sets the name or the personality and
// nothing else.
func (ch Change) personaOnly() bool {
	rest := ch
	rest.Name, rest.Personality = nil, nil
	return reflect.ValueOf(rest).IsZero()
}

// applyChange is ApplyChange for an agent that runs under a policy whose
// malware check is malwareCheck (BuildRosterUnder).
func applyChange(home string, a Agent, c *Config, ch Change, malwareCheck bool) (restart bool, err error) {
	// An agent that runs only in Agentry Desktop keeps its configuration
	// there, except the saved model it runs on: that is the person's choice
	// of model on this computer, which a removal of the model moves.
	if a.DesktopOnly && !ch.modelOnly() {
		return false, fmt.Errorf("%s %w: its configuration is Agentry Desktop's", a.Title, ErrDesktopOnly)
	}
	if err := managedChangeRefusal(a, ch, currentManaged()); err != nil {
		return false, err
	}
	next := *c
	// A change to what the agent is given is newer than one it took back;
	// a name or personality, which the agent can set itself, leaves the
	// record.
	if !ch.personaOnly() {
		next.NotApplied = nil
	}
	next.Switches = cloneMap(c.Switches)
	next.Consented = cloneMap(c.Consented)
	next.Servers = slices.Clone(c.Servers)
	next.Knowledge = slices.Clone(c.Knowledge)
	next.BrowserSites = slices.Clone(c.BrowserSites)
	next.FetchSites = slices.Clone(c.FetchSites)
	next.Skills = slices.Clone(c.Skills)
	next.Subagents = slices.Clone(c.Subagents)
	next.Secrets = slices.Clone(c.Secrets)
	next.Accounts = slices.Clone(c.Accounts)
	next.CalendarFeeds = slices.Clone(c.CalendarFeeds)
	next.Messengers = slices.Clone(c.Messengers)
	next.ServerFailures = cloneMap(c.ServerFailures)
	if ch.Name != nil {
		name, err := cleanName(*ch.Name)
		if err != nil {
			return false, err
		}
		next.DisplayName = name
	}
	if ch.Personality != nil {
		if p := a.Persona; p != nil && !p.Editable {
			return false, fmt.Errorf("the persona %s ships with is locked by its publisher: it may be renamed, and its personality is the publisher's", a.Ref)
		}
		if len(*ch.Personality) > MaxPersonalityBytes || !utf8.ValidString(*ch.Personality) {
			return false, fmt.Errorf("a personality is UTF-8 text of at most %d KiB", MaxPersonalityBytes>>10)
		}
		next.Personality = strings.TrimSpace(*ch.Personality)
	}
	if ch.RunOnStart != nil {
		next.RunOnStart = *ch.RunOnStart
	}
	if ch.Model != nil {
		id := strings.TrimSpace(*ch.Model)
		if id != "" && !policy.IsModelID(id) {
			return false, fmt.Errorf("%q is not a saved model's id (agentry models list names each one's)", id)
		}
		next.Model = id
	}
	if ch.Share != nil {
		if *ch.Share != "" {
			if err := CheckShareFolder(home, *ch.Share); err != nil {
				return false, err
			}
		}
		next.Share = *ch.Share
	}
	if srv := ch.AddServer; srv != nil {
		if err := checkServer(*srv); err != nil {
			return false, err
		}
		if err := checkPersonServer(a, next, *srv); err != nil {
			return false, err
		}
		id := ServerEntryID(*srv)
		if slices.ContainsFunc(next.Servers, func(s manifest.MCPServer) bool { return ServerEntryID(s) == id }) {
			return false, fmt.Errorf("the %s agent already has the server %s; remove it first to change it", a.Name, serverName(*srv))
		}
		next.Servers = append(next.Servers, *srv)
		delete(next.Switches, id)
		delete(next.Switches, id+shareSuffix)
		delete(next.ServerFailures, id)
	}
	if id := ch.RemoveServer; id != "" {
		if !strings.HasPrefix(id, serverPrefix) {
			id = serverPrefix + id
		}
		i := slices.IndexFunc(next.Servers, func(s manifest.MCPServer) bool { return ServerEntryID(s) == id })
		if o, ok := offeredServer(a, next, id); ok && i < 0 {
			return false, fmt.Errorf("%s comes with the %s agent and cannot be removed: switch it off (agentry agent grant %s %s off)", o.Name, a.Name, a.Name, id)
		}
		if i < 0 {
			return false, fmt.Errorf("the %s agent has no server %s", a.Name, strings.TrimPrefix(id, serverPrefix))
		}
		next.Servers = slices.Delete(next.Servers, i, i+1)
		delete(next.Switches, id)
		delete(next.Switches, id+shareSuffix)
		delete(next.Consented, id)
		delete(next.ServerFailures, id)
	}
	if sa := ch.AddSubagent; sa != nil {
		if err := addSubagent(a, &next, *sa); err != nil {
			return false, err
		}
	}
	if ref := ch.RemoveSubagent; ref != "" {
		if err := removeSubagent(a, &next, ref); err != nil {
			return false, err
		}
	}
	if k := ch.AddKnowledge; k != "" {
		if err := knowledge.ValidName(k); err != nil {
			return false, err
		}
		if slices.Contains(a.Packs, k) {
			return false, fmt.Errorf("%s ships a knowledge pack named %s, which it always searches: give yours another name", a.Ref, k)
		}
		if slices.Contains(next.Knowledge, k) {
			return false, fmt.Errorf("the %s agent already searches the pack %s", a.Name, k)
		}
		next.Knowledge = append(next.Knowledge, k)
		delete(next.Switches, KnowledgeEntryID(k))
	}
	if k := ch.RemoveKnowledge; k != "" {
		i := slices.Index(next.Knowledge, k)
		if i < 0 {
			return false, fmt.Errorf("the %s agent has no pack %s", a.Name, k)
		}
		next.Knowledge = slices.Delete(next.Knowledge, i, i+1)
		delete(next.Switches, KnowledgeEntryID(k))
		delete(next.Consented, KnowledgeEntryID(k))
	}
	if ch.DevHost != nil || ch.ClearDevHost {
		if !a.Codes() {
			return false, fmt.Errorf("the %s agent has no dev server: the Coding agent alone is given one", a.Name)
		}
		if ch.DevHost != nil && ch.ClearDevHost {
			return false, errors.New("a change saves a dev server or removes it, not both")
		}
	}
	if d := ch.DevHost; d != nil {
		if err := d.check(); err != nil {
			return false, err
		}
		dh := *d
		// Saved again, its sign-in in the keychain may be new: the stamp
		// restarts the segment that holds the old one. A client's own
		// stamp is never kept.
		dh.SavedAt = time.Now().UTC()
		next.DevHost = &dh
		delete(next.Switches, EntryDevHost)
	}
	if ch.ClearDevHost {
		if next.DevHost == nil {
			return false, fmt.Errorf("the %s agent has no dev server", a.Name)
		}
		next.DevHost = nil
		delete(next.Switches, EntryDevHost)
		delete(next.Consented, EntryDevHost)
	}
	if len(ch.AddBrowserSites)+len(ch.RemoveBrowserSites) > 0 {
		if !a.ReachesBrowser() {
			return false, fmt.Errorf("the %s agent has no browser: a persistent agent that declares capabilities.persistent.browser alone has one", a.Name)
		}
		var err error
		for _, s := range ch.AddBrowserSites {
			if next.BrowserSites, err = addSite(next.BrowserSites, s); err != nil {
				return false, err
			}
		}
		for _, s := range ch.RemoveBrowserSites {
			if next.BrowserSites, err = removeSite(next.BrowserSites, s); err != nil {
				return false, err
			}
		}
	}
	if len(ch.AddFetchSites)+len(ch.RemoveFetchSites) > 0 {
		if !a.ReachesFetch() {
			return false, fmt.Errorf("the %s agent has no fetch: a persistent agent that declares capabilities.persistent.fetch alone has one", a.Name)
		}
		var err error
		for _, s := range ch.AddFetchSites {
			if next.FetchSites, err = addSite(next.FetchSites, s); err != nil {
				return false, err
			}
		}
		for _, s := range ch.RemoveFetchSites {
			if next.FetchSites, err = removeSite(next.FetchSites, s); err != nil {
				return false, err
			}
		}
	}
	if ch.AddPort != nil || ch.RemovePort != "" {
		if !a.Codes() {
			return false, fmt.Errorf("the %s agent publishes no ports: the Coding agent alone serves programs", a.Name)
		}
	}
	if p := ch.AddPort; p != nil {
		if err := p.check(); err != nil {
			return false, err
		}
		for _, q := range next.Ports {
			switch {
			case q.Name == p.Name:
				return false, fmt.Errorf("the %s agent already has a port named %s (%s)", a.Name, q.Name, q.Address())
			case q.Port == p.Port:
				return false, fmt.Errorf("the %s agent already publishes port %d, as %s", a.Name, q.Port, q.Name)
			}
		}
		if len(next.Ports) >= MaxPorts {
			return false, fmt.Errorf("the %s agent publishes at most %d ports", a.Name, MaxPorts)
		}
		next.Ports = append(slices.Clone(next.Ports), *p)
		delete(next.Switches, PortEntryID(p.Name))
	}
	if name := ch.RemovePort; name != "" {
		i := slices.IndexFunc(next.Ports, func(q Port) bool { return q.Name == name })
		if i < 0 {
			return false, fmt.Errorf("the %s agent has no port named %s", a.Name, name)
		}
		next.Ports = slices.Delete(slices.Clone(next.Ports), i, i+1)
		delete(next.Switches, PortEntryID(name))
		delete(next.Consented, PortEntryID(name))
	}
	if s := ch.AddSkill; s != nil {
		if err := addSkill(home, a, &next, *s); err != nil {
			return false, err
		}
	}
	if n := ch.RemoveSkill; n != "" {
		if err := removeSkill(a, &next, n); err != nil {
			return false, err
		}
	}
	if sec := ch.SetSecret; sec != nil {
		if err := addSecret(a, &next, *sec); err != nil {
			return false, err
		}
	}
	if n := ch.RemoveSecret; n != "" {
		if err := removeSecret(a, &next, n); err != nil {
			return false, err
		}
	}
	if acct := ch.SetAccount; acct != nil {
		if err := addAccount(a, &next, *acct); err != nil {
			return false, err
		}
	}
	if h := ch.RemoveAccount; h != "" {
		if _, err := removeAccount(a, &next, h); err != nil {
			return false, err
		}
	}
	if f := ch.SetCalendarFeed; f != nil {
		if err := addCalendarFeed(a, &next, *f); err != nil {
			return false, err
		}
	}
	if rec := ch.SignIn; rec != nil {
		if err := recordSignIn(a, &next, *rec); err != nil {
			return false, err
		}
	}
	if mp := ch.MailProvider; mp != nil {
		if err := switchMailProvider(a, &next, mp.Key, mp.On); err != nil {
			return false, err
		}
	}
	if mc := ch.MicrosoftClient; mc != nil {
		if err := setMicrosoftClient(a, &next, mc.ClientID, mc.Tenant); err != nil {
			return false, err
		}
	}
	if so := ch.MicrosoftSignoff; so != nil {
		if err := setMicrosoftSignoff(a, &next, *so); err != nil {
			return false, err
		}
	}
	if m := ch.SetMessenger; m != nil {
		if other := MessengerAccountOf(home, m.Kind, m.Account); other != "" && other != a.Name {
			return false, fmt.Errorf("that %s account is the %s agent's: one account reaches one agent, so give this agent an account of its own", m.Kind, other)
		}
		if err := addMessenger(a, &next, *m); err != nil {
			return false, err
		}
	}
	if k := ch.RemoveMessenger; k != "" {
		if err := removeMessenger(a, &next, k); err != nil {
			return false, err
		}
	}
	if p := ch.OpenPairing; p != nil {
		if err := openPairing(a, &next, p.Kind, MessengerPairing{CodeDigest: p.CodeDigest, Until: p.Until}); err != nil {
			return false, err
		}
	}
	if n := ch.RemoveCalendarFeed; n != "" {
		if _, err := removeCalendarFeed(a, &next, n); err != nil {
			return false, err
		}
	}
	if sw := ch.Switch; sw != nil && strings.HasPrefix(sw.ID, serverPrefix) && strings.HasSuffix(sw.ID, shareSuffix) {
		if err := switchServerShare(a, &next, *sw); err != nil {
			return false, err
		}
	} else if sw != nil {
		r := BuildRosterUnder(a, next, nil, malwareCheck)
		e, ok := r.Entry(sw.ID)
		hb, _ := r.Entry(EntryHeartbeat)
		switch {
		case !ok:
			if p, hidden := hiddenProvider(a, next, sw.ID); hidden {
				return false, fmt.Errorf("%q is %s's, a mail provider not enabled for the %s agent: enable it first (agentry agent configure %s --mail-provider %s)", sw.ID, p.Name, a.Name, a.Name, p.Key)
			}
			return false, fmt.Errorf("the %s agent has no entry %q (agentry agent show %s lists them)", a.Name, sw.ID, a.Name)
		case e.Fixed:
			return false, fmt.Errorf("%s is not switched: the %s agent always has it", e.Name, a.Name)
		case e.Locked && !sw.On:
			return false, lockedSwitchRefusal(r, sw.ID, sw.On)
		case e.State == StateNeedsSignIn && sw.On:
			return false, fmt.Errorf("%s is a package server that signs in by OAuth, which a persistent agent cannot be given in this version", e.Name)
		case sw.ID == EntryBrowser && sw.On && a.ReachesBrowser() && !next.Switches[EntryUnreviewed]:
			return false, browserNeedsBypass(a.Name)
		case sw.ID == EntryUnreviewed && sw.On && e.Reason != "":
			return false, errors.New(e.Reason)
		case sw.ID == EntryMeetings && sw.On && !hb.On:
			return false, fmt.Errorf("%s needs the %s agent's heartbeat, which arms each recording close to its meeting: switch it on first (agentry agent grant %s %s on)", e.Name, a.Name, a.Name, EntryHeartbeat)
		}
		if next.Switches == nil {
			next.Switches = map[string]bool{}
		}
		next.Switches[sw.ID] = sw.On
		// Switching a failed server, off or on, is how the person asks for
		// its install again: on, it is installed at once while the agent
		// runs, else at its next start.
		delete(next.ServerFailures, sw.ID)
	}
	// What this change turns on that the person has not agreed to: an entry
	// that was on and unagreed before, as it read then, is the start's to
	// ask about, not this change's.
	// A change that takes a newly installed release asks about everything
	// the release has on that the person has not agreed to.
	before := map[string]bool{}
	for _, e := range Unconsented(BuildRosterUnder(a, *c, nil, malwareCheck), *c) {
		if !ch.Release {
			before[e.ID+"\x00"+e.Line] = true
		}
	}
	var widened []RosterEntry
	for _, e := range Unconsented(BuildRosterUnder(a, next, nil, malwareCheck), next) {
		if !before[e.ID+"\x00"+e.Line] {
			widened = append(widened, e)
		}
	}
	if len(widened) > 0 {
		if !ch.Consent {
			return false, &ConsentError{Agent: a.Name, Entries: widened}
		}
		if next.Consented == nil {
			next.Consented = map[string]string{}
		}
		for _, e := range widened {
			next.Consented[e.ID] = e.Line
		}
	}
	// A site list that narrowed keeps what the person agreed to as what it
	// says now, so putting a site back asks again unless the agreement
	// already named it.
	for _, e := range BuildRosterUnder(a, next, nil, malwareCheck) {
		if rec := next.Consented[e.ID]; e.covered != nil && e.On && rec != "" && rec != e.Line && e.agreed(rec) {
			next.Consented[e.ID] = e.Line
		}
	}
	restart = grantsKey(home, a, *c) != grantsKey(home, a, next)
	*c = next
	return restart, nil
}

// switchServerShare sets a server's switch that lets it see the share
// folder: refused for a server the share is never given to
// (ServerMaySeeShare), and for an agent with no share folder.
func switchServerShare(a Agent, c *Config, sw Switch) error {
	id := strings.TrimSuffix(sw.ID, shareSuffix)
	i := slices.IndexFunc(c.Servers, func(s manifest.MCPServer) bool { return ServerEntryID(s) == id })
	switch {
	case i < 0:
		return fmt.Errorf("the %s agent has no server %s (agentry agent show %s lists them)", a.Name, strings.TrimPrefix(id, serverPrefix), a.Name)
	case a.ShareName == "":
		return fmt.Errorf("the %s agent has no share folder", a.Name)
	}
	if err := ServerMaySeeShare(c.Servers[i]); err != nil && sw.On {
		return err
	}
	if c.Switches == nil {
		c.Switches = map[string]bool{}
	}
	if sw.On {
		c.Switches[sw.ID] = true
	} else {
		delete(c.Switches, sw.ID)
	}
	return nil
}

// grantsKey is what of a configuration a segment is given, under the runner
// home home: two configs with the same key give a segment the same grants.
// A server counts once it is ready (serverReady), so a change that adds a
// server restarts nothing, and the install that makes it ready does.
func grantsKey(home string, a Agent, c Config) string {
	return grantsKeyWith(a, c, func(srv manifest.MCPServer) bool { return serverReady(home, a, c, srv) })
}

// grantsKeyWith is grantsKey with ready saying which servers count: a
// segment's own key counts the servers it was given.
func grantsKeyWith(a Agent, c Config, ready func(manifest.MCPServer) bool) string {
	r := BuildRoster(a, c, nil)
	type key struct {
		On        []string
		Share     string
		Servers   []manifest.MCPServer
		Knowledge []string
		Skills    []string
		Secrets   []string
		Accounts  []string
		Calendars []string
		// Given are the image servers' and the dev server's signatures.
		Given Signatures
		// AppLink is the app link's tool set, which a first subagent added,
		// or the last removed, changes.
		AppLink string
	}
	counted := map[string]bool{}
	servers := agentServers(a, c)
	for _, s := range servers {
		counted[s.ID()] = ready(s.Server)
	}
	k := key{AppLink: a.AppLinkWith(c)}
	for _, e := range r {
		// The heartbeat and the meetings switch are read when they are used:
		// switching them restarts nothing.
		if readAtUse(e.ID) {
			continue
		}
		// An image server and its switches count as they are given,
		// below: one on and waiting for its sign-in gives nothing yet.
		if e.Kind == KindServerSwitch {
			continue
		}
		if e.On && (e.Kind != KindServer || counted[e.ID]) {
			k.On = append(k.On, e.ID+"="+e.Line)
		}
	}
	// What an image server and the dev server are given beyond being on:
	// a set-up done or a dev server saved again restarts the segment.
	k.Given = configSignatures(a, c, r)
	k.Share, _ = ShareFolder(a, c)
	// An added skill counts by its files' digest, so one removed and added
	// again with other files before a turn restarts the segment.
	for _, s := range c.Skills {
		if e, ok := r.Entry(SkillEntryID(s.Name)); ok && e.On {
			k.Skills = append(k.Skills, s.Name+"="+s.Digest)
		}
	}
	for _, s := range servers {
		if e, ok := r.Entry(s.ID()); ok && e.On && counted[e.ID] {
			k.Servers = append(k.Servers, givenServer(c, s))
		}
	}
	// A stored secret counts on or off, since one that is off is withheld,
	// and by when its value was set, so setting it again restarts the
	// segment. Its value is never part of the key.
	for _, s := range c.Secrets {
		e, _ := r.Entry(SecretEntryID(s.Name))
		k.Secrets = append(k.Secrets, fmt.Sprintf("%s=%t@%s", s.Name, e.On, s.Set.UTC().Format(time.RFC3339Nano)))
	}
	// So for a git host account: on or off, and by everything a program is
	// given of it and when its token was set. Its token is never part of
	// the key.
	for _, g := range c.Accounts {
		e, _ := r.Entry(AccountEntryID(g.Host))
		b, _ := json.Marshal(struct {
			Account GitAccount
			On      bool
		}{g, e.On})
		k.Accounts = append(k.Accounts, string(b))
	}
	// So for a calendar feed: on or off, its host, when its address was set
	// and whether it is signed in. Its address and sign-in are never part of
	// the key.
	for _, f := range c.CalendarFeeds {
		e, _ := r.Entry(CalendarEntryID(f.Name))
		k.Calendars = append(k.Calendars, fmt.Sprintf("%s@%s=%t@%s/%t", f.Name, f.Host, e.On, f.Set.UTC().Format(time.RFC3339Nano), f.SignedIn))
	}
	b, _ := json.Marshal(k)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// cleanName is a name as the agent goes by it: one line of printable text.
func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if len(name) > MaxNameBytes || !utf8.ValidString(name) {
		return "", fmt.Errorf("a name is at most %d bytes of text", MaxNameBytes)
	}
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return "", errors.New("a name is one line of printable text")
		}
	}
	return name, nil
}

// checkServer refuses a server the manifest's own rules refuse, and one a
// persistent agent cannot be given.
func checkServer(srv manifest.MCPServer) error {
	m := &manifest.Manifest{SchemaVersion: "2", Name: "check", Namespace: "check", Version: "1.0.0", Summary: "check",
		Modes:        []manifest.Mode{manifest.ModePersistent},
		Capabilities: manifest.Capabilities{MCPServers: []manifest.MCPServer{srv}}}
	if blocking := manifest.Blocking(manifest.Validate(m)); len(blocking) > 0 {
		// The server's own findings: the rest are the stand-in manifest's.
		var msgs []string
		for _, e := range blocking {
			if is, ok := manifest.AsIssue(e); ok && strings.HasPrefix(is.Path, "capabilities.mcpServers") {
				msgs = append(msgs, is.Message)
			}
		}
		if len(msgs) > 0 {
			return fmt.Errorf("the server is not one a QuickAgent may declare: %s", strings.Join(msgs, "; "))
		}
	}
	if mcpinstall.IDFor(srv) == "" {
		return errors.New("the server names no package and no address")
	}
	return nil
}

// effectivePersona is the name and the personality the agent goes by: an
// organization's lock, else the person's for each, else an organization's
// default, else the persona its release ships. A locked persona's
// text is the release's whatever the person set; its name is still theirs
// to change.
func effectivePersona(a Agent, c Config) (name, personality string) {
	// An organization's managed settings may name the Assistant and give
	// it a personality, locked or as a default (ManagedConfig).
	c, _ = ManagedConfig(a, c, currentManaged())
	name, personality = c.DisplayName, c.Personality
	if p := a.Persona; p != nil {
		if name == "" {
			name = p.Name
		}
		if !p.Editable || personality == "" {
			personality = p.Text
		}
	}
	return name, personality
}

// personaKey is the digest of the name and personality the agent is given.
func personaKey(a Agent, c Config) string {
	name, personality := effectivePersona(a, c)
	if name == "" && personality == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(name + "\x00" + personality))
	return hex.EncodeToString(sum[:])
}

// personaFrame is what a turn starts with when the agent has not yet been
// given its name and personality as they stand: each quoted, so nothing in
// them can pass for the frame around it. The personality is taken on within
// the agent's instructions, never above them.
func personaFrame(a Agent, c Config) string {
	name, personality := effectivePersona(a, c)
	switch {
	case name == "" && personality == "":
		return "(The person cleared the name and personality they had given you. Go back to being " + ownName(a) + ", as your instructions describe.)\n\n"
	case personality == "":
		return "(Your name, as it is set for you in Agentry: " + strconv.Quote(name) + ". Go by that name from now on.)\n\n"
	case name == "":
		return "(Your personality, as it is set for you in Agentry: " + strconv.Quote(personality) + ". Take it on from now on, within your instructions.)\n\n"
	}
	return "(Your name and your personality, as they are set for you in Agentry: " + strconv.Quote(name) + ", and " +
		strconv.Quote(personality) + ". Go by that name and take on that personality from now on, within your instructions.)\n\n"
}

// ownName is how the persona frame names the agent it goes back to being:
// a built-in by its title, a published agent by its name, quoted.
func ownName(a Agent) string {
	if a.Published() {
		return strconv.Quote(a.Title)
	}
	return "the " + a.Title
}

// backgroundEnded tells an agent that runs programs what a restart did to
// the ones it left running: they ran in the segment that ended.
const backgroundEnded = "Agentry restarted you for it, so every program you started in the background has ended: start again any you still need."

// changeFrame is what the first turn of a segment started by a change starts
// with: the entries the agent had and no longer has, and the reverse, each by
// its roster name and quoted, so nothing in a name can pass for the frame
// around it. continued says the segment continued the conversation, in which
// what was switched off may have worked. "" when the change gave and took
// nothing. joined are the servers, by roster id, that are on because their
// install finished: joinFrame tells those, not this frame.
func changeFrame(before, after Roster, continued bool, joined map[string]bool) string {
	given := func(r Roster) map[string]bool {
		m := map[string]bool{}
		for _, e := range r {
			if e.State == StateOn {
				m[e.ID] = true
			}
		}
		return m
	}
	had, has := given(before), given(after)
	var on, off []string
	for _, e := range after {
		if has[e.ID] && !had[e.ID] && !joined[e.ID] {
			on = append(on, strconv.Quote(e.Name))
		}
	}
	// A server kept that now sees the share folder, or no longer does.
	sees := func(r Roster) map[string]bool {
		m := map[string]bool{}
		for _, e := range r {
			if e.State == StateOn && e.Share {
				m[e.ID] = true
			}
		}
		return m
	}
	saw, seesNow := sees(before), sees(after)
	for _, e := range after {
		if !had[e.ID] || !has[e.ID] || saw[e.ID] == seesNow[e.ID] {
			continue
		}
		if seesNow[e.ID] {
			on = append(on, strconv.Quote(e.Name)+"'s view of the share folder")
		} else {
			off = append(off, strconv.Quote(e.Name)+"'s view of the share folder")
		}
	}
	for _, e := range before {
		if had[e.ID] && !has[e.ID] {
			off = append(off, strconv.Quote(e.Name))
		}
	}
	if len(on) == 0 && len(off) == 0 {
		return ""
	}
	var did, notes []string
	if len(off) > 0 {
		did = append(did, "switched off "+strings.Join(off, ", "))
		gone := "What was switched off is gone"
		if continued {
			gone += ", even by a path or a tool that worked earlier in this conversation"
		}
		notes = append(notes, gone+".")
	}
	if len(on) > 0 {
		did = append(did, "switched on "+strings.Join(on, ", "))
		notes = append(notes, "What was switched on is yours from this turn.")
	}
	if had[EntryCommands] {
		notes = append(notes, backgroundEnded)
	}
	return "(The person changed what you have in Agentry since your last turn: they " + strings.Join(did, ", and ") + ". " +
		strings.Join(notes, " ") + ")\n\n"
}

func cloneMap[V any](m map[string]V) map[string]V {
	if m == nil {
		return nil
	}
	out := make(map[string]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Configure applies a change to an agent: through its supervisor when it
// runs, which then writes its config alone, and under its owner lock when
// it does not, so no start reads a config half changed. running says which.
func Configure(ctx context.Context, home string, a Agent, client string, ch Change) (r Roster, running bool, err error) {
	owner, err := Acquire(home, a.Name, client)
	var held *HeldError
	if errors.As(err, &held) {
		r, err := RequestChange(ctx, home, a.Name, ch)
		return r, true, err
	}
	if err != nil {
		return nil, false, err
	}
	defer owner.Release()
	cfg, err := LoadConfig(home, a.Name)
	if err != nil {
		return nil, false, err
	}
	malwareCheck := HomeMalwareCheck(home)
	if _, err := applyChange(home, a, &cfg, ch, malwareCheck); err != nil {
		return nil, false, err
	}
	if err := SaveConfig(home, a.Name, cfg); err != nil {
		return nil, false, err
	}
	return BuildRosterUnder(a, cfg, nil, malwareCheck), false, nil
}

// HomeMalwareCheck is the malware-check setting of the policy in the runner
// home home, for a roster built while the agent is not running; off when
// that policy is missing or unreadable, as a new one has it.
func HomeMalwareCheck(home string) bool {
	pol, _, err := policy.Load(policy.PathIn(home))
	if err != nil {
		return managed.Hold(policy.Default()).MalwareCheckOn()
	}
	return managed.Hold(pol).MalwareCheckOn()
}

// AgreeToRoster records the person's agreement to everything the agent's
// roster has on, as a start asks for it: under the owner lock, so a running
// agent is refused.
func AgreeToRoster(home string, a Agent, client string) error {
	owner, err := Acquire(home, a.Name, client)
	if err != nil {
		return err
	}
	defer owner.Release()
	cfg, err := LoadConfig(home, a.Name)
	if err != nil {
		return err
	}
	RecordConsent(BuildRoster(a, cfg, nil), &cfg)
	return SaveConfig(home, a.Name, cfg)
}
