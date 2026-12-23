// Package messenger is the messenger role of the runner image: the one
// container that holds a messenger account's credential and its connection
// to that messaging service, for a persistent agent the person can talk to
// from there. It reaches the service's own hosts through an allowlisting
// relay and nothing else, and it talks to the agent's supervisor over its
// standard input and output, which carry messages, typing and delivery
// reports and nothing else: no command reaches the agent through it.
//
// Part of the embedded runner-image build context: stdlib-only, enforced
// by a test in the parent package.
package messenger

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/blaktron/agentry-cli/runnerimage/netaddr"
)

// Kind is one messaging service a persistent agent can be reached on: what
// the consent says of it, the hosts its role reaches, how long one message
// may be and how an answer is written there. One table, read by the
// consent, the relay and the role.
type Kind struct {
	// Name is the kind's key: "telegram", as a roster id says it
	// (messenger:telegram) and the runner policy's messengerKinds name it.
	Name string
	// Title is how a person is shown it.
	Title string
	// Hosts are the host:port pairs the role reaches, through its relay,
	// and nothing else. A kind whose account names its own server (NamesServer)
	// has none: its relay reaches that server alone (HostsFor).
	Hosts []string
	// NamesServer says each account is on a server the person names (a
	// Matrix homeserver), which is the one host its role reaches.
	NamesServer bool
	// MaxMessage is the most characters one message there holds.
	MaxMessage int
	// EndToEnd says the service encrypts a conversation end to end, so it
	// cannot read the messages it carries.
	EndToEnd bool
	// Account is how the consent names the account the agent uses there.
	Account string
	// Format is how an answer is written there.
	Format Format
	// Typing says the service lets the account show that it is typing.
	Typing bool
	// MaxFileIn and MaxFileOut are the largest file, in bytes, the service
	// lets the role fetch from the person and send to them.
	MaxFileIn, MaxFileOut int64
	// Sidecar says a program of the service's own, in a container beside the
	// role, holds the account and its connection (signal-cli), and the role
	// only drives it over a socket the two containers share. The role then
	// has no network and no credential of its own: Hosts are what that other
	// container reaches, through a relay, and the account's keys stay on its
	// volume.
	Sidecar bool
	// TextOnly says the route carries no files: the consent says so instead
	// of offering them.
	TextOnly bool
	// Carriage is the consent's account of who carries the messages and who
	// can read them, where the kind's route is not the service's own alone:
	// a "%s" in it is the relay's host.
	Carriage string
	// Relay says the service delivers by calling a public address, so the
	// messages come through a relay the person runs: the account is a
	// pairing document, its Hosts are that relay's address alone, and the
	// relay, not Agentry, makes the pairing code.
	Relay bool
	// TerminalOnly says the account is set up from a terminal alone (agentry
	// agent messenger add), with a key file or a pairing document that a
	// window's form does not take: a client with a form offers the others.
	TerminalOnly bool
}

// The kinds: Telegram, through a bot the person makes with BotFather;
// Discord, through a bot of an application the person makes in Discord's
// developer portal; Slack, through an app the person makes in their
// workspace from the manifest Agentry gives (SlackManifest); Matrix,
// through an account on any homeserver; and Signal, through a device the
// person links to a Signal account of its own.
const (
	KindTelegram = "telegram"
	KindDiscord  = "discord"
	KindSlack    = "slack"
	KindMatrix   = "matrix"
	KindSignal   = "signal"
	// KindGoogleChatPubSub is Google Chat through the person's own Chat app
	// and Pub/Sub subscription, with no relay.
	KindGoogleChatPubSub = "googlechat-pubsub"
	// KindTeams, KindGoogleChat and KindSMS are the kinds that reach the
	// agent through a relay the person runs.
	KindTeams      = "teams"
	KindGoogleChat = "googlechat"
	KindSMS        = "sms"
)

// kinds are the messengers this build knows, in the order a person is shown
// them.
var kinds = []Kind{
	{
		Name: KindTelegram, Title: "Telegram",
		Hosts: []string{"api.telegram.org:443"},
		// Telegram's sendMessage takes at most 4096 characters of text
		// after its entities are parsed.
		MaxMessage: 4096,
		Account:    "bot",
		Format:     FormatHTML,
		Typing:     true,
		// A bot downloads files of 20 MiB at most, and uploads 50 MiB.
		MaxFileIn: telegramMaxDownload, MaxFileOut: 50 << 20,
	},
	{
		Name: KindDiscord, Title: "Discord",
		// The REST API and the gateway's WebSocket. The role always opens
		// the gateway at this address and never resumes at another, since
		// the relay reaches no other.
		// Attachments are served from its two content hosts.
		Hosts: []string{"discord.com:443", "gateway.discord.gg:443", "cdn.discordapp.com:443", "media.discordapp.net:443"},
		// A message's content holds at most 2000 characters.
		MaxMessage: 2000,
		Account:    "bot",
		Format:     FormatMarkdown,
		Typing:     true,
		// A message holds attachments of 10 MiB in all unless the server
		// that holds the conversation is boosted, which a direct message is
		// not.
		MaxFileIn: MaxFileBytes, MaxFileOut: 10 << 20,
	},
	{
		Name: KindSlack, Title: "Slack",
		// The Web API, the two addresses Socket Mode's connections are
		// opened at, and the host files are uploaded to and downloaded from.
		Hosts: []string{"slack.com:443", "wss-primary.slack.com:443", "wss-backup.slack.com:443", "files.slack.com:443"},
		// Slack takes far longer text, but asks for at most 4000
		// characters a message.
		MaxMessage: 4000,
		Account:    "app",
		Format:     FormatSlack,
		MaxFileIn:  MaxFileBytes, MaxFileOut: MaxFileBytes,
	},
	{
		Name: KindMatrix, Title: "Matrix",
		NamesServer: true,
		// An event is at most 64 KiB, and a message carries its text twice
		// (HTML and plain), each escaped in JSON.
		MaxMessage: 8000,
		Account:    "account",
		Format:     FormatHTML,
		Typing:     true,
		// A homeserver's own limit applies; its refusal is reported.
		MaxFileIn: MaxFileBytes, MaxFileOut: MaxFileBytes,
	},
	{
		Name: KindSignal, Title: "Signal",
		Sidecar: true,
		// What signal-cli reaches once its device is linked: the messaging
		// service's websocket, the storage service, the three attachment
		// hosts, contact discovery and the two secure-value-recovery hosts.
		// These are the hosts of Signal's own TLS proxy, less the ones a
		// call, an update check and a link preview use.
		Hosts: []string{
			"chat.signal.org:443", "storage.signal.org:443",
			"cdn.signal.org:443", "cdn2.signal.org:443", "cdn3.signal.org:443",
			"cdsi.signal.org:443", "svr2.signal.org:443", "svrb.signal.org:443",
		},
		// A message longer than this is shown in the apps behind a "read
		// more" attachment, so an answer is split before it.
		MaxMessage: 2000,
		EndToEnd:   true,
		Account:    "linked device",
		Format:     FormatPlain,
		Typing:     true,
		// Signal's attachments are far larger; the role holds a file whole.
		MaxFileIn: MaxFileBytes, MaxFileOut: MaxFileBytes,
	},
	{
		Name: KindGoogleChatPubSub, Title: "Google Chat (own app, Pub/Sub)",
		// Pub/Sub for the app's events, the Chat API for its answers, and
		// Google's token address for the service account's sign-in.
		Hosts: []string{"pubsub.googleapis.com:443", "chat.googleapis.com:443", "oauth2.googleapis.com:443"},
		// The Chat API takes 32,000 bytes a message; an answer is cut well
		// below it.
		MaxMessage:   4000,
		Account:      "Chat app",
		Format:       FormatPlain,
		TerminalOnly: true, TextOnly: true,
		Carriage: "Google carries them, from your own Chat app through a Pub/Sub subscription of your own Google Cloud project, and no server of SecureAgentry's is on the path; Google does not encrypt them end to end, so it can read what you and the agent write there, and anyone who may publish to the Pub/Sub topic can also send the agent messages as if they were you, which it treats as yours",
	},
	{
		Name: KindTeams, Title: "Microsoft Teams", NamesServer: true, Relay: true,
		// The relay's text limit is far below Teams' own.
		MaxMessage: 4000, Account: "relay device", Format: FormatPlain, TerminalOnly: true, TextOnly: true,
		Carriage: "Microsoft carries them to the relay you run, %s, which passes them to the agent: Microsoft and that relay's server can read what you and the agent write there (the relay keeps none), none of it is encrypted end to end, whoever runs that relay, or holds its key, can also send the agent messages as if they were you, which it treats as yours, and no server of SecureAgentry's is on the path",
	},
	{
		Name: KindGoogleChat, Title: "Google Chat (through your relay)", NamesServer: true, Relay: true,
		MaxMessage: 4000, Account: "relay device", Format: FormatPlain, TerminalOnly: true, TextOnly: true,
		Carriage: "Google carries them to the relay you run, %s, which passes them to the agent: Google and that relay's server can read what you and the agent write there (the relay keeps none), none of it is encrypted end to end, whoever runs that relay, or holds its key, can also send the agent messages as if they were you, which it treats as yours, and no server of SecureAgentry's is on the path",
	},
	{
		Name: KindSMS, Title: "SMS", NamesServer: true, Relay: true,
		// Twilio takes 1,600 characters a message and sends a longer one as
		// several segments, each billed.
		MaxMessage: 1600, Account: "relay device", Format: FormatPlain, TerminalOnly: true, TextOnly: true,
		Carriage: "Twilio and your phone's carrier carry them as text messages to the relay you run, %s, which passes them to the agent: they, and that relay's server, can read what you and the agent write there (the relay keeps none), none of it is encrypted end to end, whoever runs that relay, or holds its key, can also send the agent messages as if they were you, which it treats as yours, your carrier or plan may charge for each message, and no server of SecureAgentry's is on the path",
	},
}

// hostName is a DNS name: labels of letters, digits and hyphens, joined by
// dots.
var hostName = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// HostsFor are the host:port pairs an account of k reaches: the kind's own,
// or the server the account names.
func HostsFor(k Kind, server string) ([]string, error) {
	if !k.NamesServer {
		return k.Hosts, nil
	}
	h, err := ServerHost(server)
	if err != nil {
		return nil, err
	}
	return []string{h}, nil
}

// ServerHost is the host:port of an account's own server, given as an
// https:// address with no path, query or user: a Matrix homeserver's
// client address (https://matrix.example.org). The role's relay dials
// public addresses alone, so an address that is not one is refused; http://
// is taken for this computer alone, as a test's server is.
func ServerHost(server string) (string, error) {
	if server == "" {
		return "", errors.New("the account names no server: give its https:// address")
	}
	u, err := url.Parse(server)
	if err != nil || u.Host == "" || u.User != nil || strings.ContainsAny(server, "?#") || strings.Trim(u.Path, "/") != "" {
		return "", fmt.Errorf("%q is not a server's address: give it as https://host or https://host:port", server)
	}
	host, port := u.Hostname(), u.Port()
	// The host becomes the relay's allow list as it is: a name of letters,
	// digits, hyphens and dots, or an address, and nothing that list reads
	// as a separator.
	if net.ParseIP(host) == nil && !hostName.MatchString(host) {
		return "", fmt.Errorf("%q is not a server's address: its host is not a name", server)
	}
	if p, err := strconv.Atoi(port); port != "" && (err != nil || p < 1 || p > 65535) {
		return "", fmt.Errorf("%q is not a server's address: its port is not one", server)
	}
	switch u.Scheme {
	case "https":
		if port == "" {
			port = "443"
		}
		if ip := net.ParseIP(host); ip != nil && !publicIP(ip) {
			return "", fmt.Errorf("%q is not a public address: the messenger's container reaches public addresses alone, so a homeserver on your own network is not reached", server)
		}
	case "http":
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("%q is not https://: a server is reached over TLS", server)
		}
		if port == "" {
			port = "80"
		}
	default:
		return "", fmt.Errorf("%q is not https://: a server is reached over TLS", server)
	}
	return net.JoinHostPort(strings.ToLower(host), port), nil
}

// Names are the keys of the messengers this build knows.
func Names() []string {
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, k.Name)
	}
	return out
}

// Lookup is the kind named name, case not mattering.
func Lookup(name string) (Kind, bool) {
	for _, k := range kinds {
		if strings.EqualFold(k.Name, name) {
			return k, true
		}
	}
	return Kind{}, false
}

// MaxParts is the most messages one answer is sent as; an answer longer
// than that many ends by saying the rest is in Agentry.
const MaxParts = 5

// RestInAgentry ends the last part of an answer cut at MaxParts.
const RestInAgentry = "… The rest of this answer is in Agentry."

// publicIP says whether ip is an address of the public internet: not private,
// loopback, link-local, shared (carrier-grade NAT), documentation or
// unspecified.
func publicIP(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	return ok && netaddr.Public(a.Unmap())
}
