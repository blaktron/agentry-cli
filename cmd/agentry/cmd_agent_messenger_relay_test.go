package main

import (
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/persistent"
)

func TestAgentMessengerAddRelayKindsTakeAPairingDocumentAlone(t *testing.T) {
	agentHome(t)
	keys := memSecrets{}
	old := agentSecrets
	agentSecrets = keys
	t.Cleanup(func() { agentSecrets = old })

	for name, in := range map[string]string{
		"an account token":         `{"token":"acct-placeholder"}`,
		"a bare token":             "acct-placeholder",
		"a document without a key": `{"version":1,"relay_url":"https://relay.example.test","key_id":"laptop"}`,
	} {
		for _, kind := range []string{"teams", "googlechat", "sms"} {
			_, _, err := runCLI(t, strings.NewReader(in), "agent", "messenger", "add", "assistant", kind, "--yes")
			if err == nil || exitCode(err) != engine.ExitUsage {
				t.Fatalf("%s for %s: %v, want a usage refusal", name, kind, err)
			}
			if _, has := keys[persistent.MessengerKeychainAccount("assistant", kind)]; has {
				t.Fatalf("%s for %s was kept", name, kind)
			}
		}
	}
	_, _, err := runCLI(t, strings.NewReader("{}"), "agent", "messenger", "add", "assistant", "sms", "--homeserver", "https://x.example.test", "--yes")
	if err == nil || !strings.Contains(err.Error(), "pairing document") {
		t.Fatalf("a homeserver for a relay kind: %v", err)
	}
}

func TestAgentMessengerHelpNamesTheRelayAndPromisesNoHostedOne(t *testing.T) {
	out, _, err := runCLI(t, nil, "agent", "messenger", "--help")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"messenger-relay", "No account credential of any kind is sent to a", "Agentry runs no relay for you"} {
		if !strings.Contains(out, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

func TestAgentMessengerPairRelayKindNeedsARunningAgent(t *testing.T) {
	agentHome(t)
	_, _, err := runCLI(t, nil, "agent", "messenger", "pair", "assistant", "sms")
	if err == nil {
		t.Fatal("paired a relay kind that was never added")
	}
}
