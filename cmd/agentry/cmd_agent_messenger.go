// agentry agent messenger: the messengers a persistent agent is reached on,
// each an account the person makes on the service and pairs with their own
// (pkg/runner/persistent).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/blaktron/agentry-cli/pkg/managed"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/persistent"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage/messenger"
)

const agentMessengerLong = "A messenger lets you talk to a persistent agent from a messaging app, away\n" +
	"from this computer: each message you send there becomes a turn of the\n" +
	"agent's conversation, as in Agentry, and its answer comes back there. The\n" +
	"Assistant, the Coding agent and the persistent agents you install can each\n" +
	"have one of each kind; the agent must be running (agentry agent start) to\n" +
	"answer.\n\n" +
	"Telegram, through a bot of your own:\n" +
	"  1. In Telegram, open @BotFather, send /newbot and choose a name and a\n" +
	"     username ending in \"bot\". BotFather answers with the bot's token.\n" +
	"  2. agentry agent messenger add assistant telegram, and paste the token.\n\n" +
	"Discord, through a bot of your own:\n" +
	"  1. In Discord's developer portal (discord.com/developers), make an\n" +
	"     application; on its Bot page, reset and copy the bot's token.\n" +
	"  2. On its Installation page, add the bot to a server of yours (scope\n" +
	"     bot, no permission), so you can open a direct message with it.\n" +
	"  3. agentry agent messenger add assistant discord, and paste the token.\n\n" +
	"Slack, through an app of your own in your workspace:\n" +
	"  1. agentry agent messenger manifest slack prints an app manifest. At\n" +
	"     api.slack.com/apps, create an app from it and install it.\n" +
	"  2. Copy the bot's token (xoxb-, OAuth & Permissions) and make an\n" +
	"     app-level token with connections:write (xapp-, Basic Information).\n" +
	"  3. agentry agent messenger add assistant slack, and paste both.\n\n" +
	"Matrix, through an account of its own on any homeserver:\n" +
	"  1. Make an account for the agent, on your homeserver or another.\n" +
	"  2. agentry agent messenger add assistant matrix --homeserver\n" +
	"     https://matrix.example.org --user @agent:example.org, and type its\n" +
	"     password: Agentry signs in once and keeps the session's access\n" +
	"     token, never the password. Without --user, paste an access token.\n" +
	"  3. Start a direct chat with that account, with encryption off: the\n" +
	"     agent's account holds no encryption keys, so it cannot read an\n" +
	"     encrypted chat, and your homeserver can read this one. The\n" +
	"     homeserver must be on a public address: the messenger's container\n" +
	"     reaches public addresses alone.\n\n" +
	"Google Chat, through a Chat app of your own, with no relay in between\n" +
	"(it needs a Google Workspace account):\n" +
	"  1. In a Google Cloud project of yours, make a Pub/Sub topic and a pull\n" +
	"     subscription of it, a service account with the Pub/Sub Subscriber\n" +
	"     role on that subscription, and a JSON key for the account.\n" +
	"  2. Configure a Chat app (Google Chat API, Configuration): turn on\n" +
	"     interactive features, make it available in direct messages, choose\n" +
	"     Cloud Pub/Sub as the connection and give it the topic. Allow\n" +
	"     chat-api-push@system.gserviceaccount.com to publish to the topic.\n" +
	"  3. agentry agent messenger add assistant googlechat-pubsub\n" +
	"     --subscription projects/<project>/subscriptions/<name> < key.json\n" +
	"  The role reaches pubsub.googleapis.com, chat.googleapis.com and\n" +
	"  oauth2.googleapis.com, and nothing of SecureAgentry's is on the path.\n\n" +
	"Teams, Google Chat and SMS, through a relay you run: these services deliver\n" +
	"by calling a public address, which this computer has not, so the messages\n" +
	"come through the messenger relay program (docs.secureagentry.net,\n" +
	"messenger-relay), which you run on an address of your own, with your own\n" +
	"Azure Bot, Chat app or Twilio number. Agentry runs no relay for you.\n" +
	"  1. Run the relay and make a pairing document for this computer:\n" +
	"     messenger-relay device new --config relay.yaml --id laptop > pairing.json\n" +
	"  2. agentry agent messenger add assistant teams < pairing.json\n" +
	"     (or googlechat, or sms). The pairing holds the relay's address and\n" +
	"     public key, which Agentry checks before it sends the relay anything,\n" +
	"     and the device's key. No account credential of any kind is sent to a\n" +
	"     relay.\n" +
	"  3. agentry agent start assistant, then agentry agent messenger pair\n" +
	"     assistant teams: the relay makes the code, and it is shown here.\n" +
	"  The messages pass your relay's server, which reads them in transit and\n" +
	"  keeps none; text only, direct messages only. The relay must be on a public\n" +
	"  https address. SMS costs what your Twilio plan charges for each message,\n" +
	"  and a person who sends STOP to the number is opted out by Twilio.\n\n" +
	"Signal, through a device linked to a Signal account of its own:\n" +
	"  1. Make a Signal account for the agent, on a spare number: Signal has no\n" +
	"     chat with oneself that a linked device reads, so the agent's account\n" +
	"     is not your own.\n" +
	"  2. agentry agent messenger add assistant signal --link shows a code.\n" +
	"     In Signal on the agent's account, open Settings, Linked devices, Link\n" +
	"     new device, and scan it. Name the device with --device-name.\n" +
	"  3. Pair it from your own Signal account, below. Signal runs in a\n" +
	"     container of its own that holds the device's keys on a volume of\n" +
	"     this computer's container engine, needs an amd64 engine, and is not\n" +
	"     offered with --on.\n\n" +
	"Then pair it: agentry agent messenger pair assistant <messenger> shows a\n" +
	"code; send it to the account from your own within 10 minutes. Each\n" +
	"credential is checked with its service, kept in your system keychain, and\n" +
	"adding it asks you to agree to what the service carries.\n\n" +
	"Only the account that sent the code reaches the agent; anyone else who\n" +
	"writes to it is ignored and never answered, and so is every group, server\n" +
	"channel and Slack channel. Telegram, Discord, Slack and Matrix do not\n" +
	"encrypt a bot's conversation end to end, so each can read it; Signal's is\n" +
	"encrypted to the device Agentry links, which reads it here. Send /stop to\n" +
	"stop what the agent is doing. Nothing is approved from a messenger: what the agent asks\n" +
	"your agreement to waits for you in Agentry. A message sent while the agent\n" +
	"answers another waits, and the waiting ones go together as its next turn.\n" +
	"One account reaches one agent: give each agent its own.\n\n" +
	"An agent on a remote runhost keeps its messengers connected while this\n" +
	"computer is off: add, pair, list, test and remove it there with --on\n" +
	"<runhost>. The credential is read and agreed to here, and kept in the\n" +
	"runhost's store, encrypted; a Matrix password signs in here, and the\n" +
	"runhost is given the session's access token alone.\n\n" +
	"The credential stays in your keychain; Agentry hands it to one container of\n" +
	"its own alone, which reaches that service's hosts and nothing else, and the\n" +
	"agent is never given it. A messenger is a roster entry, switched with\n" +
	"agentry agent grant <name> messenger:<messenger> on|off, which starts or\n" +
	"stops it at once. The runner policy's allowMessengers and messengerKinds\n" +
	"can refuse messengers on this computer.\n\n" +
	"  agentry agent messenger add assistant telegram < token.txt\n" +
	"  agentry agent messenger pair assistant telegram\n" +
	"  agentry agent messenger list assistant\n" +
	"  agentry agent messenger test assistant telegram\n" +
	"  agentry agent messenger remove assistant telegram\n" +
	"  agentry agent messenger add assistant signal --link\n" +
	"  agentry agent messenger add assistant telegram --on lab\n" +
	"  agentry agent messenger manifest slack"

// messengerAPI is the messengers' address for add and test: the service's
// own, but in a test.
var messengerAPI = ""

func newAgentMessengerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "messenger",
		Short: "Add, pair, list, test and remove the messengers a persistent agent is reached on",
		Long:  agentMessengerLong,
	}
	cmd.AddCommand(newAgentMessengerAddCmd(), newAgentMessengerPairCmd(), newAgentMessengerListCmd(), newAgentMessengerTestCmd(), newAgentMessengerRemoveCmd(), newAgentMessengerManifestCmd())
	return cmd
}

// messengerArgs are the agent and the messenger kind two arguments name.
func messengerArgs(agent, kind string) (persistent.Agent, messenger.Kind, error) {
	a, err := cliAgent(agent)
	if err != nil {
		return a, messenger.Kind{}, err
	}
	if !a.TakesMessengers() {
		return a, messenger.Kind{}, engine.Classify(engine.ExitUsage, fmt.Errorf("the %s agent takes no messenger", a.Name))
	}
	k, ok := messenger.Lookup(kind)
	if !ok {
		return a, k, engine.Classify(engine.ExitUsage, fmt.Errorf("%q is not a messenger Agentry knows (%s)", kind, strings.Join(messenger.Names(), ", ")))
	}
	return a, k, nil
}

// homeMessengerAllowed is the runner home's policy's judgement of a
// messenger, allowing it where the policy cannot be read, as a new home has
// none.
func homeMessengerAllowed(home string) func(string) (bool, string) {
	pol, _, err := policy.Load(policy.PathIn(home))
	if err != nil {
		pol = policy.Default()
	}
	return managed.Hold(pol).MessengerAllowed
}

// checkHomeserver is a Matrix account's homeserver as add keeps it, refused
// unless it is a public https:// address.
func checkHomeserver(server string) (string, error) {
	if _, err := messenger.ServerHost(server); err != nil || !strings.HasPrefix(server, "https://") {
		if err == nil {
			err = fmt.Errorf("%q is not https://: a homeserver is reached over TLS", server)
		}
		return "", fmt.Errorf("--homeserver: %w", err)
	}
	return strings.TrimRight(server, "/"), nil
}

// readMessengerCredential reads an account's credential the way its kind
// gives it: a Slack app's two tokens, a Matrix account's access token or,
// with user, its password, which signs in once on server and is never kept;
// any other kind's one token.
func readMessengerCredential(cmd *cobra.Command, k messenger.Kind, server, user, subscription string) (string, error) {
	switch {
	case k.Name == messenger.KindSlack:
		in := cmd.InOrStdin()
		if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			app, err := readSecretValue(cmd, "Slack app-level token (xapp-)", "the app-level token")
			if err != nil {
				return "", err
			}
			bot, err := readSecretValue(cmd, "Slack bot token (xoxb-)", "the bot's token")
			if err != nil {
				return "", err
			}
			return app + " " + bot, nil
		}
		// From a file or a pipe: both tokens, on one line or two.
		b, err := io.ReadAll(io.LimitReader(in, persistent.MaxSecretBytes+3))
		if err != nil {
			return "", fmt.Errorf("read the tokens from stdin: %w", err)
		}
		app, bot, err := messenger.SlackTokens(string(b))
		if err != nil {
			return "", err
		}
		return app + " " + bot, nil
	case k.Relay:
		b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), persistent.MaxSecretBytes+3))
		if err != nil {
			return "", fmt.Errorf("read the pairing document from stdin: %w", err)
		}
		var out bytes.Buffer
		if err := json.Compact(&out, bytes.TrimSpace(b)); err != nil {
			return "", errors.New("that is not a pairing document: it is the JSON the relay's `device new` command prints")
		}
		return out.String(), nil
	case k.Name == messenger.KindGoogleChatPubSub:
		if subscription == "" {
			return "", errors.New("--subscription names the Pub/Sub subscription, as projects/<project>/subscriptions/<name>")
		}
		b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), persistent.MaxSecretBytes+3))
		if err != nil {
			return "", fmt.Errorf("read the key file from stdin: %w", err)
		}
		return messenger.NewPubSubCredential(string(b), subscription)
	case k.Name == messenger.KindMatrix && user != "":
		password, err := readSecretValue(cmd, "Password of "+user, "the password")
		if err != nil {
			return "", err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
		defer cancel()
		api := server
		if messengerAPI != "" {
			api = messengerAPI
		}
		return messenger.MatrixLogin(ctx, api, user, password)
	}
	return readSecretValue(cmd, k.Title+" "+k.Account+" token", "the "+k.Account+"'s token")
}

func newAgentMessengerAddCmd() *cobra.Command {
	var yes, link bool
	var server, user, deviceName, subscription string
	cmd := &cobra.Command{
		Use:   "add <name> <messenger>",
		Short: "Add a messenger account to a persistent agent, or set its credential again",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, k, err := messengerArgs(args[0], args[1])
			if err != nil {
				return err
			}
			home, err := runnerHome()
			if err != nil {
				return err
			}
			if ok, why := homeMessengerAllowed(home)(k.Name); !ok {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("%s: %s", k.Title, why))
			}
			if k.Sidecar {
				if server != "" || user != "" {
					return engine.Classify(engine.ExitUsage, fmt.Errorf("--homeserver and --user are for a Matrix account, not %s", k.Title))
				}
				if !link {
					return engine.Classify(engine.ExitUsage, fmt.Errorf("%s has no token to paste: Agentry links a device to your %s account, and you scan its code in the app: agentry agent messenger add %s %s --link", k.Title, k.Title, a.Name, k.Name))
				}
				return addSignalDevice(cmd, a, k, home, yes, deviceName)
			}
			if link || cmd.Flags().Changed("device-name") {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("--link and --device-name are for Signal, which links a device, not %s", k.Title))
			}
			if k.Relay {
				if server != "" || user != "" || subscription != "" {
					return engine.Classify(engine.ExitUsage, fmt.Errorf("--homeserver, --user and --subscription are not for %s: it takes the pairing document of your relay on stdin", k.Title))
				}
			} else if k.NamesServer {
				if server, err = checkHomeserver(server); err != nil {
					return engine.Classify(engine.ExitUsage, err)
				}
			} else if server != "" || user != "" {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("--homeserver and --user are for a Matrix account, not %s", k.Title))
			}
			token, err := readMessengerCredential(cmd, k, server, user, subscription)
			if err != nil {
				return engine.Classify(engine.ExitUsage, err)
			}
			if err := messenger.CheckCredentialShape(k.Name, token); err != nil {
				return engine.Classify(engine.ExitUsage, err)
			}
			if k.Relay {
				if server, err = messenger.RelayServer(token); err != nil {
					return engine.Classify(engine.ExitUsage, err)
				}
			}
			if err := persistent.CheckSecretValue(token); err != nil {
				return engine.Classify(engine.ExitUsage, err)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			ready, err := messenger.Check(ctx, messenger.Credential{Kind: k.Name, Token: token, Server: server}, messengerAPI)
			if err != nil {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("%s did not take the credential: %w", k.Title, err))
			}
			if other := persistent.MessengerAccountOf(home, k.Name, ready.Account); other != "" && other != a.Name {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("%s is the %s agent's %s %s: one %s reaches one agent, so make another for this one", ready.Name, other, k.Title, k.Account, k.Account))
			}
			account := persistent.MessengerKeychainAccount(a.Name, k.Name)
			previous, _ := agentSecrets.Get(account)
			if err := agentSecrets.Set(account, token); err != nil {
				return engine.Classify(engine.ExitCLI, err)
			}
			m := persistent.MessengerAccount{Kind: k.Name, Account: ready.Account, Name: ready.Name, Server: server, Set: time.Now().UTC()}
			r, running, err := configureAgent(cmd, home, a, persistent.Change{SetMessenger: &m}, yes)
			if err != nil {
				if previous != "" {
					_ = agentSecrets.Set(account, previous)
				} else {
					_ = agentSecrets.Delete(account)
				}
				return err
			}
			if k.Relay {
				// A pairing that no longer belongs to the account's device is
				// not kept: its token would only be refused.
				if c, err := persistent.LoadConfig(home, a.Name); err == nil {
					if acct, ok := persistent.MessengerOf(c, k.Name); ok && acct.Peer == nil {
						_ = agentSecrets.Delete(persistent.MessengerBindingAccount(a.Name, k.Name))
					}
				}
			}
			if flags.jsonOut {
				return emitJSON(cmd.OutOrStdout(), struct {
					Agent   string                      `json:"agent"`
					Account persistent.MessengerAccount `json:"messenger"`
				}{a.Name, m})
			}
			w := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(w, "%s took the credential of %s, now kept in %s.\n", k.Title, safeTerminalText(ready.Name, 80), persistent.KeptIn)
			printChangedMessenger(w, a, r, running)
			_, _ = fmt.Fprintf(w, "Next, pair your own %s account: agentry agent messenger pair %s %s%s\n", k.Title, a.Name, k.Name, onThisRunhost())
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "agree to what the messenger carries without being asked")
	cmd.Flags().StringVar(&server, "homeserver", "", "a Matrix account's homeserver, as https://matrix.example.org")
	cmd.Flags().BoolVar(&link, "link", false, "Signal: link a device to your Signal account by scanning a code in the Signal app")
	cmd.Flags().StringVar(&deviceName, "device-name", defaultSignalDeviceName, "Signal: the name the linked device has in the app's list of linked devices")
	cmd.Flags().StringVar(&subscription, "subscription", "", "Google Chat over Pub/Sub: the subscription's name, projects/<project>/subscriptions/<name>; the service account's key file is read from stdin")
	cmd.Flags().StringVar(&user, "user", "", "a Matrix account's user id, to sign in with its password instead of pasting an access token")
	return cmd
}

// pairHint says where the person sends the pairing code from.
func pairHint(k messenger.Kind, acct persistent.MessengerAccount) string {
	name := safeTerminalText(acct.Name, 80)
	switch k.Name {
	case messenger.KindDiscord:
		return "From your own Discord account, open a direct message with " + name + " (from its profile, in a server you share) and send"
	case messenger.KindSlack:
		return "In Slack, open " + name + " under Apps, and in its Messages tab send"
	case messenger.KindMatrix:
		return "From your own Matrix account, start a direct chat with " + name + ", with encryption off, and send"
	case messenger.KindGoogleChatPubSub:
		return "In Google Chat, open a direct message with your Chat app (" + name + ") and send"
	case messenger.KindTeams:
		return "In Teams, open a chat with the bot of your Azure Bot app (the relay it calls is " + name + ") and send"
	case messenger.KindGoogleChat:
		return "In Google Chat, open a direct message with your Chat app (the relay it calls is " + name + ") and send"
	case messenger.KindSMS:
		return "From your own phone, send a text message to your Twilio number (the relay it calls is " + name + ") that says"
	case messenger.KindSignal:
		return "From your own Signal account, which must not be the one " + name + " is linked to (Signal has no chat with oneself that a linked device reads: use a number of its own for the agent), open a chat with " + name + " and send"
	}
	return "From your own " + k.Title + " account, send " + name
}

// removeHint says how the account itself is deleted on its service.
// relayToldFlag is whether the relay was told, for a relay kind; nil for the
// others.
func relayToldFlag(k messenger.Kind, note string) *bool {
	if !k.Relay {
		return nil
	}
	v := note == ""
	return &v
}

// unbindAtRelay tells the relay that this device's pairing is over, with the
// token the keychain holds. It returns why the relay was not told, or "" when
// it was told or there was no pairing to end. The caller deletes what is kept
// whatever it returns.
func unbindAtRelay(cmd *cobra.Command, agent string, k messenger.Kind) string {
	doc, err := agentSecrets.Get(persistent.MessengerKeychainAccount(agent, k.Name))
	if err != nil || doc == "" {
		return ""
	}
	b := persistent.LoadMessengerBinding(agentSecrets, agent, k.Name)
	if b == nil {
		return ""
	}
	p, err := messenger.ParseRelayCredential(doc)
	if err != nil {
		return "the pairing document is not readable"
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	if err := messenger.Unbind(ctx, messenger.Credential{Kind: k.Name, Token: doc, Server: p.RelayURL}, messenger.Binding{ID: b.ID, Token: b.Token}, messengerAPI); err != nil {
		return safeTerminalText(err.Error(), 200)
	}
	return ""
}

func removeHint(k messenger.Kind) string {
	switch k.Name {
	case messenger.KindTelegram:
		return " (BotFather's /deletebot)"
	case messenger.KindDiscord:
		return " (the application, in the developer portal)"
	case messenger.KindSlack:
		return " (the app, at api.slack.com/apps)"
	case messenger.KindMatrix:
		return " (its session too, in your Matrix client's sessions)"
	case messenger.KindGoogleChatPubSub:
		return " (the Chat app's configuration and the service account's key, in your Google Cloud project)"
	case messenger.KindTeams, messenger.KindGoogleChat, messenger.KindSMS:
		return " (and the device in your relay's `devices:` list, then a reload of the relay)"
	case messenger.KindSignal:
		return " (Settings, Linked devices, in the Signal app)"
	}
	return ""
}

func newAgentMessengerManifestCmd() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:   "manifest slack",
		Short: "Print the Slack app manifest to create a messenger's app from",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !strings.EqualFold(args[0], messenger.KindSlack) {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("only Slack's app is made from a manifest; %q needs none", args[0]))
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), messenger.SlackManifest(name))
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "Agentry", "the app's name, as Slack shows it")
	return cmd
}

// printChangedMessenger says when a messenger change takes effect: at once
// for a running agent, which starts or stops its messenger without a
// restart.
func printChangedMessenger(w io.Writer, a persistent.Agent, r persistent.Roster, running bool) {
	if running {
		_, _ = fmt.Fprintf(w, "Saved. The %s agent takes it now.\n", a.Name)
	} else {
		_, _ = fmt.Fprintf(w, "Saved. The %s agent takes it when it next starts (agentry agent start %s%s).\n", a.Name, a.Name, onThisRunhost())
	}
	printRoster(w, r)
}

func newAgentMessengerPairCmd() *cobra.Command {
	var noWait bool
	cmd := &cobra.Command{
		Use:   "pair <name> <messenger>",
		Short: "Show a code to send from your own messenger account, which pairs it with the agent",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, k, err := messengerArgs(args[0], args[1])
			if err != nil {
				return err
			}
			home, err := runnerHome()
			if err != nil {
				return err
			}
			c, err := persistent.LoadConfig(home, a.Name)
			if err != nil {
				return engine.Classify(engine.ExitCLI, err)
			}
			acct, ok := persistent.MessengerOf(c, k.Name)
			if !ok {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("the %s agent has no %s messenger: agentry agent messenger add %s %s%s", a.Name, k.Title, a.Name, k.Name, onThisRunhost()))
			}
			since := time.Now().UTC()
			var code string
			var p persistent.MessengerPairing
			running := true
			if k.Relay {
				// The relay makes the code; the agent's messenger asks for it.
				ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
				offer, err := persistent.RequestPairOffer(ctx, home, a.Name, k.Name)
				cancel()
				if err != nil {
					return engine.Classify(engine.ExitUsage, fmt.Errorf("the %s agent's %s messenger gave no code: %w (it must be running and connected to its relay: agentry agent start %s)", a.Name, k.Title, err, a.Name))
				}
				code, p.Until = offer.Code, time.Unix(offer.Until, 0).UTC()
				if offer.Until == 0 {
					p.Until = since.Add(persistent.PairingValidFor)
				}
			} else {
				var err error
				code, p, err = persistent.NewPairingCode(since)
				if err != nil {
					return engine.Classify(engine.ExitCLI, err)
				}
				_, running, err = configureAgent(cmd, home, a, persistent.PairingChangeFor(k.Name, p), false)
				if err != nil {
					return err
				}
			}
			if flags.jsonOut {
				return emitJSON(cmd.OutOrStdout(), struct {
					Agent   string    `json:"agent"`
					Kind    string    `json:"messenger"`
					Code    string    `json:"code"`
					Until   time.Time `json:"until"`
					Running bool      `json:"running"`
				}{a.Name, k.Name, code, p.Until, running})
			}
			w := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(w, "%s this code before %s:\n\n    %s\n\n",
				pairHint(k, acct), p.Until.Local().Format("15:04"), shownCode(k, code))
			if !running {
				_, _ = fmt.Fprintf(w, "The %s agent is not running, and takes the code only while it runs: start it now (agentry agent start %s%s).\n", a.Name, a.Name, onThisRunhost())
			}
			if acct.Peer != nil {
				_, _ = fmt.Fprintln(w, "The account paired now stays paired until another sends the code.")
			}
			if noWait {
				return nil
			}
			_, _ = fmt.Fprintln(w, "Waiting for it…")
			for time.Now().Before(p.Until) {
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(2 * time.Second):
				}
				c, err := persistent.LoadConfig(home, a.Name)
				if err != nil {
					continue
				}
				for _, m := range c.Messengers {
					if m.Kind == k.Name && m.Peer != nil && !m.Peer.Paired.Before(since) {
						_, _ = fmt.Fprintf(w, "Paired: your %s account reaches the %s agent from now on.\n", k.Title, a.Name)
						return nil
					}
				}
			}
			return engine.Classify(engine.ExitUsage, fmt.Errorf("the code expired before %s sent it: run agentry agent messenger pair %s %s%s again", k.Title, a.Name, k.Name, onThisRunhost()))
		},
	}
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "show the code and return, without waiting for it to be sent")
	return cmd
}

func newAgentMessengerListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list <name>",
		Short: "List a persistent agent's messengers, whether each is paired, and its connection",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := cliAgent(args[0])
			if err != nil {
				return err
			}
			home, err := runnerHome()
			if err != nil {
				return err
			}
			st, err := readAgentState(cmd.Context(), home, a)
			if err != nil {
				return err
			}
			if flags.jsonOut {
				return emitJSON(cmd.OutOrStdout(), struct {
					Agent      string                      `json:"agent"`
					Messengers []persistent.MessengerState `json:"messengers"`
				}{a.Name, st.Messengers})
			}
			printMessengers(cmd.OutOrStdout(), a, st.Messengers)
			return nil
		},
	}
}

// printMessengers prints an agent's messengers, one a line.
func printMessengers(w io.Writer, a persistent.Agent, ms []persistent.MessengerState) {
	if len(ms) == 0 {
		_, _ = fmt.Fprintf(w, "The %s agent has no messenger: agentry agent messenger add %s <%s>%s\n", a.Name, a.Name, strings.Join(messenger.Names(), "|"), onThisRunhost())
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "  MESSENGER\tACCOUNT\tSWITCH\tPAIRED\tCONNECTION")
	for _, m := range ms {
		on := "off"
		if m.On {
			on = "on"
		}
		paired := "no"
		switch {
		case m.Paired:
			paired = "yes, " + m.PairedAt.Local().Format("2 Jan 2006 15:04")
		case m.Pairing:
			paired = "no, a code is taken until " + m.PairingUntil.Local().Format("15:04")
		}
		conn := m.Connection
		switch {
		case m.Refused != "":
			conn = "refused: " + m.Refused
		case conn == "":
			conn = "the agent is not running"
		}
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", m.Title, safeTerminalText(m.Name, 80), on, paired, safeTerminalText(conn, 300))
	}
	_ = tw.Flush()
}

func newAgentMessengerTestCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "test <name> <messenger>",
		Short: "Check a messenger's credential with the service, and send its paired person a test message",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, k, err := messengerArgs(args[0], args[1])
			if err != nil {
				return err
			}
			home, err := runnerHome()
			if err != nil {
				return err
			}
			c, err := persistent.LoadConfig(home, a.Name)
			if err != nil {
				return engine.Classify(engine.ExitCLI, err)
			}
			acct, ok := persistent.MessengerOf(c, k.Name)
			if !ok {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("the %s agent has no %s messenger", a.Name, k.Title))
			}
			token, err := agentSecrets.Get(persistent.MessengerKeychainAccount(a.Name, k.Name))
			if err != nil {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("the %s credential is not in %s (%v): agentry agent messenger add %s %s%s", k.Title, persistent.KeptIn, err, a.Name, k.Name, onThisRunhost()))
			}
			if k.Sidecar {
				return testSignal(cmd, a, k, home, acct, token)
			}
			if k.Relay {
				return testRelay(cmd, a, k, acct, token)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			cred := messenger.Credential{Kind: k.Name, Token: token, Server: acct.Server}
			ready, err := messenger.Check(ctx, cred, messengerAPI)
			if err != nil {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("%s did not take the credential: %w", k.Title, err))
			}
			w := cmd.OutOrStdout()
			if ready.Account != acct.Account {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("the credential in %s is %s's, not %s's: add it again", persistent.KeptIn, ready.Name, acct.Name))
			}
			_, _ = fmt.Fprintf(w, "%s takes the credential of %s.\n", k.Title, safeTerminalText(ready.Name, 80))
			if acct.Peer == nil {
				_, _ = fmt.Fprintf(w, "No account is paired, so no test message was sent: agentry agent messenger pair %s %s%s\n", a.Name, k.Name, onThisRunhost())
				return nil
			}
			msg := "A test from Agentry on " + yourMachine() + ": this " + k.Account + " reaches you. The agent did not write this."
			if err := messenger.SendTest(ctx, cred, messengerAPI, acct.Peer.Chat, msg); err != nil {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("the test message was not sent: %w", err))
			}
			_, _ = fmt.Fprintf(w, "Sent a test message to your paired %s account.\n", k.Title)
			return nil
		},
	}
}

func newAgentMessengerRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name> <messenger>",
		Short: "Remove a messenger from a persistent agent, and its credential from where it is kept",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, k, err := messengerArgs(args[0], args[1])
			if err != nil {
				return err
			}
			home, err := runnerHome()
			if err != nil {
				return err
			}
			// A relay is told the pairing is over while the token that proves it
			// is still held; what is kept here is deleted whether it was told
			// or not.
			relayNote := ""
			if k.Relay {
				relayNote = unbindAtRelay(cmd, a.Name, k)
			}
			r, running, err := configureAgent(cmd, home, a, persistent.Change{RemoveMessenger: k.Name}, false)
			if err != nil {
				return err
			}
			if err := agentSecrets.Delete(persistent.MessengerKeychainAccount(a.Name, k.Name)); err != nil {
				return engine.Classify(engine.ExitCLI, err)
			}
			if k.Relay {
				if err := agentSecrets.Delete(persistent.MessengerBindingAccount(a.Name, k.Name)); err != nil {
					return engine.Classify(engine.ExitCLI, err)
				}
			}
			var kept error
			if k.Sidecar {
				kept = removeSignalStores(cmd, home, a)
				if kept != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "The device's keys are still on this computer's container engine: %v\n", kept)
				}
			}
			if flags.jsonOut {
				return emitJSON(cmd.OutOrStdout(), struct {
					Agent      string `json:"agent"`
					Removed    string `json:"removed"`
					RelayTold  *bool  `json:"relay_told,omitempty"`
					RelayError string `json:"relay_error,omitempty"`
				}{a.Name, k.Name, relayToldFlag(k, relayNote), relayNote})
			}
			w := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(w, "Removed %s from the %s agent and its credential from %s. The %s itself is still yours on %s: delete it there%s if you no longer want it.\n", k.Title, a.Name, persistent.KeptIn, k.Account, k.Title, removeHint(k))
			if relayNote != "" {
				_, _ = fmt.Fprintf(w, "The relay could not be told the pairing is over (%s): the pairing stays there until it expires, or until you take this device out of its devices list.\n", relayNote)
			}
			printChangedMessenger(w, a, r, running)
			return nil
		},
	}
}

// shownCode is a pairing code as the person is shown it: a relay's own, as it
// made it, or Agentry's in two groups.
func shownCode(k messenger.Kind, code string) string {
	if k.Relay {
		return code
	}
	return persistent.FormatPairingCode(code)
}

// testRelay signs the device in to its relay, which checks the relay's key
// and the device's own, and sends nothing: a second connection that held the
// pairing's token would take the pairing from the running agent.
func testRelay(cmd *cobra.Command, a persistent.Agent, k messenger.Kind, acct persistent.MessengerAccount, token string) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
	defer cancel()
	ready, err := messenger.Check(ctx, messenger.Credential{Kind: k.Name, Token: token, Server: acct.Server}, messengerAPI)
	if err != nil {
		return engine.Classify(engine.ExitUsage, fmt.Errorf("the relay did not take the device: %w", err))
	}
	w := cmd.OutOrStdout()
	if ready.Account != acct.Account {
		return engine.Classify(engine.ExitUsage, fmt.Errorf("the pairing document kept in %s is another device's: add it again", persistent.KeptIn))
	}
	_, _ = fmt.Fprintf(w, "The relay proved itself with the key you paired and took %s.\n", safeTerminalText(ready.Name, 80))
	_, _ = fmt.Fprintf(w, "No test message is sent: the relay holds the pairing for the running agent, and a second connection would take it. Write to the agent from %s to try it.\n", k.Title)
	return nil
}
