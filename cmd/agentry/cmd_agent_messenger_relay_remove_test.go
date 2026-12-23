package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/persistent"
)

// relayPairingDoc is a pairing document of a relay that is not reachable.
func relayPairingDoc(t *testing.T) string {
	t.Helper()
	relay, _, _ := ed25519.GenerateKey(rand.Reader)
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	b, _ := json.Marshal(map[string]any{"version": 1, "relay_url": "https://relay.example.test", "relay_key": base64.StdEncoding.EncodeToString(relay),
		"key_id": "laptop", "private_key": base64.StdEncoding.EncodeToString(dev.Seed())})
	return string(b)
}

// Removing a relay messenger tells the relay when it can, deletes the pairing's
// token and the document either way, and says so when the relay was not told.
func TestAgentMessengerRemoveRelayDeletesWhatItKeepsAndSaysWhenTheRelayWasNotTold(t *testing.T) {
	home := agentHome(t)
	keys := memSecrets{}
	old, oldAPI := agentSecrets, messengerAPI
	agentSecrets, messengerAPI = keys, "ws://127.0.0.1:1"
	t.Cleanup(func() { agentSecrets, messengerAPI = old, oldAPI })

	a, err := persistent.Lookup("assistant")
	if err != nil {
		t.Fatal(err)
	}
	c := persistent.Config{Enabled: true}
	persistent.RecordConsent(persistent.BuildRoster(a, c, nil), &c)
	m := persistent.MessengerAccount{Kind: "sms", Account: "laptop@relay.example.test", Name: "device laptop", Server: "https://relay.example.test", Set: time.Now().UTC()}
	if _, err := persistent.ApplyChange(home, a, &c, persistent.Change{SetMessenger: &m, Consent: true}); err != nil {
		t.Fatal(err)
	}
	c.Messengers[0].Peer = &persistent.MessengerPeer{Sender: "b1", Chat: "b1", Paired: time.Now().UTC()}
	if err := persistent.SaveConfig(home, "assistant", c); err != nil {
		t.Fatal(err)
	}
	keys[persistent.MessengerKeychainAccount("assistant", "sms")] = relayPairingDoc(t)
	keys[persistent.MessengerBindingAccount("assistant", "sms")] = `{"id":"b1","token":"tok-b1"}`

	out, errOut, err := runCLI(t, nil, "agent", "messenger", "remove", "assistant", "sms")
	if err != nil {
		t.Fatalf("remove: %v\n%s\n%s", err, out, errOut)
	}
	if len(keys) != 0 {
		t.Fatalf("the keychain still holds %v", keys)
	}
	if !strings.Contains(out+errOut, "could not be told") || !strings.Contains(out+errOut, "relay") {
		t.Fatalf("the person was not told the relay was not told:\n%s\n%s", out, errOut)
	}
	if strings.Contains(out+errOut, "tok-b1") {
		t.Fatal("the pairing's token was printed")
	}
}

func TestSafeTerminalTextStripsWhatReordersOrHides(t *testing.T) {
	got := safeTerminalText("a\x1b[31mb\u202ec\u200bd\ne", 80)
	for _, bad := range []string{"\x1b", "\u202e", "\u200b", "\n"} {
		if strings.Contains(got, bad) {
			t.Fatalf("%q still holds %q", got, bad)
		}
	}
	if !strings.Contains(got, "a") || !strings.Contains(got, "e") {
		t.Fatalf("%q lost the text", got)
	}
}
