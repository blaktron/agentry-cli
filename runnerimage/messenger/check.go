package messenger

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/blaktron/agentry-cli/runnerimage/messenger/relayproto"
)

// What a client on the person's own computer does with an account before
// and after it is added: check that the service takes its credential, and
// send the paired person a test message. Both go straight to the service,
// as the person's own use of their account, never through an agent.

// Credential is a messenger account's credential, as the keychain keeps it,
// and the account's own server where its kind has one.
type Credential struct {
	Kind   string
	Token  string
	Server string
}

// The shapes of the credentials each service gives.
var (
	// BotFather's token: the bot's id, a colon and its secret.
	telegramToken = regexp.MustCompile(`^[0-9]{3,20}:[A-Za-z0-9_-]{30,64}$`)
	// The developer portal's bot token: three base64url parts joined by dots.
	discordToken = regexp.MustCompile(`^[A-Za-z0-9_-]{18,40}\.[A-Za-z0-9_-]{4,10}\.[A-Za-z0-9_-]{20,64}$`)
	slackToken   = regexp.MustCompile(`^xox[ab]-[A-Za-z0-9-]{20,}$|^xapp-[A-Za-z0-9-]{20,}$`)
	// An access token is the homeserver's own, of no fixed shape: printable
	// and without a space.
	matrixToken = regexp.MustCompile(`^[\x21-\x7e]{16,1000}$`)
)

// CheckCredentialShape refuses a credential that is not the kind's shape,
// before anything is sent with it.
func CheckCredentialShape(kind, token string) error {
	switch kind {
	case KindTelegram:
		if !telegramToken.MatchString(token) {
			return errors.New("that is not a Telegram bot token: BotFather gives one as digits, a colon and about 35 letters, digits, - and _")
		}
		return nil
	case KindDiscord:
		if !discordToken.MatchString(token) {
			return errors.New("that is not a Discord bot token: the developer portal's Bot page gives one as three parts of letters, digits, - and _ joined by dots")
		}
		return nil
	case KindSlack:
		app, bot, err := SlackTokens(token)
		if err != nil {
			return err
		}
		if !slackToken.MatchString(app) || !slackToken.MatchString(bot) {
			return errors.New("those are not Slack tokens: an app-level token begins xapp- and a bot's begins xoxb-")
		}
		return nil
	case KindMatrix:
		if !matrixToken.MatchString(token) {
			return errors.New("that is not a Matrix access token: one is printable text of at least 16 characters, with no space")
		}
		return nil
	case KindSignal:
		if _, _, err := SignalCredentialParts(token); err != nil {
			return err
		}
		return nil
	case KindGoogleChatPubSub:
		_, _, err := parsePubSubCredential(token)
		return err
	case KindTeams, KindGoogleChat, KindSMS:
		_, err := ParseRelayCredential(token)
		return err
	}
	return fmt.Errorf("%q is not a messenger this build knows", kind)
}

// CredentialParts are the values a credential is made of, each masked on its
// own wherever it would appear: a Slack credential's two tokens, any other
// credential whole.
func CredentialParts(kind, token string) []string {
	if kind == KindSignal {
		// The account's number is the person's own and is no secret; the
		// store's id names the volume that holds the device's keys.
		if _, store, err := SignalCredentialParts(token); err == nil {
			return []string{store}
		}
		return nil
	}
	if kind == KindGoogleChatPubSub {
		return pubsubParts(token)
	}
	if k, ok := Lookup(kind); ok && k.Relay {
		parts := []string{token}
		if p, err := ParseRelayCredential(token); err == nil {
			parts = append(parts, p.PrivateKey)
		}
		return parts
	}
	if kind == KindSlack {
		if app, bot, err := SlackTokens(token); err == nil {
			return []string{token, app, bot}
		}
	}
	return []string{token}
}

// clientFor is c's client, reaching the service directly from this
// computer: at api when it is not "" (a test's server), else at the
// service's own address or the account's server.
func clientFor(c Credential, api string) (client, error) {
	if err := CheckCredentialShape(c.Kind, c.Token); err != nil {
		return nil, err
	}
	k, ok := Lookup(c.Kind)
	if !ok {
		return nil, fmt.Errorf("%q is not a messenger this build knows", c.Kind)
	}
	if k.NamesServer {
		if _, err := ServerHost(c.Server); err != nil {
			return nil, err
		}
		if api == "" {
			api = c.Server
		}
	}
	if k.Sidecar {
		return nil, fmt.Errorf("%s runs in a container of its own, which the CLI starts to ask it", k.Title)
	}
	return newClient(k.Name, api, c.Token, "", "")
}

// Check asks the service who the account is, as the role does when it
// starts: the account's id and name there. api is the service's address,
// empty for its own.
func Check(ctx context.Context, c Credential, api string) (Ready, error) {
	cl, err := clientFor(c, api)
	if err != nil {
		return Ready{}, err
	}
	if rc, ok := cl.(*relayClient); ok {
		defer rc.closeAll()
	}
	return cl.connect(ctx)
}

// SendTest sends text to chat on the account, plain.
func SendTest(ctx context.Context, c Credential, api, chat, text string) error {
	cl, err := clientFor(c, api)
	if err != nil {
		return err
	}
	k, _ := Lookup(c.Kind)
	if k.Relay {
		return errors.New("a relay holds the pairing for the running agent, so a test message is not sent from here")
	}
	if _, err := cl.connect(ctx); err != nil {
		return err
	}
	return cl.send(ctx, chat, Part{Rich: strings.TrimSpace(escapeFor(k.Format, text)), Plain: text})
}

// signalAccountID is a Signal account as signal-cli names it: its phone
// number, or for an account with none, its account id.
var signalAccountID = regexp.MustCompile(`^(\+[0-9]{6,15}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)

// signalStoreID names the volume that holds the linked device's keys: 128
// random bits, in hex.
var signalStoreID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// SignalCredential is a Signal messenger's credential as the keychain
// keeps it: the account signal-cli names and the id of the volume that holds
// the linked device's keys, joined by a space.
func SignalCredential(account, store string) (string, error) {
	cred := account + " " + store
	if _, _, err := SignalCredentialParts(cred); err != nil {
		return "", err
	}
	return cred, nil
}

// SignalCredentialParts splits a Signal credential into the account and the
// store's id.
func SignalCredentialParts(cred string) (account, store string, err error) {
	account, store, ok := strings.Cut(strings.TrimSpace(cred), " ")
	if !ok || !signalAccountID.MatchString(account) || !signalStoreID.MatchString(store) {
		return "", "", errors.New("that is not a Signal device: it is made by linking one (agentry agent messenger add <name> signal)")
	}
	return account, store, nil
}

// Unbind tells the relay that the pairing b is over: the device signs in with
// the pairing's token, which the relay then forgets. A relay that cannot be
// reached, or does not answer, is an error; the caller drops the token it
// keeps either way. A relay that does not hold the token has nothing to end.
func Unbind(ctx context.Context, c Credential, b Binding, api string) error {
	k, ok := Lookup(c.Kind)
	if !ok || !k.Relay {
		return errors.New("only a messenger that pairs through a relay has a pairing to end")
	}
	rc, err := newRelayClient(c.Kind, api, c.Token, "")
	if err != nil {
		return err
	}
	defer rc.closeAll()
	rc.setBinding(&b)
	ws, wf, err := rc.handshake(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = ws.c.Close() }()
	held := false
	for _, a := range wf.Accepted {
		held = held || a.ID == b.ID
	}
	if !held {
		return nil
	}
	if err := rc.write(ws, &relayproto.Frame{Type: relayproto.TypeUnbind, ID: "u1", Binding: &relayproto.Binding{ID: b.ID, Kind: c.Kind}}); err != nil {
		return err
	}
	for {
		f, err := rc.frame(ws, relayStep)
		if err != nil {
			return fmt.Errorf("the relay's answer: %s", rc.scrub(err.Error()))
		}
		switch {
		case f.Type == relayproto.TypeAck && f.Ref == "u1":
			return nil
		case f.Type == relayproto.TypeError && f.Ref == "u1":
			return fmt.Errorf("the relay refused to end the pairing: %s", cleanRelayText(f.Code, 40))
		case f.Type == relayproto.TypeUnbound && f.Binding != nil && f.Binding.ID == b.ID:
			return nil
		}
	}
}
