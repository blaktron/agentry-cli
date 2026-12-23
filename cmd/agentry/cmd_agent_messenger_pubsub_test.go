package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/persistent"
)

const cliSubscription = "projects/home-project/subscriptions/chat-events"

// fakeGooglePubSub answers the token, and the subscription's read, for any
// assertion: the role's own tests check what is signed.
func fakeGooglePubSub(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	file, _ := json.Marshal(map[string]string{"type": "service_account", "client_email": "chat-app@home-project.iam.gserviceaccount.com",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"t","expires_in":3600}`))
		case "/v1/" + cliSubscription:
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := messengerAPI
	messengerAPI = srv.URL
	t.Cleanup(func() { messengerAPI = old })
	return string(file)
}

func TestAgentMessengerAddGoogleChatPubSub(t *testing.T) {
	home := agentHome(t)
	keys := memSecrets{}
	old := agentSecrets
	agentSecrets = keys
	t.Cleanup(func() { agentSecrets = old })
	keyFile := fakeGooglePubSub(t)
	account := persistent.MessengerKeychainAccount("assistant", "googlechat-pubsub")

	if _, _, err := runCLI(t, strings.NewReader(keyFile), "agent", "messenger", "add", "assistant", "googlechat-pubsub", "--yes"); err == nil || !strings.Contains(err.Error(), "--subscription") {
		t.Fatalf("without a subscription: %v", err)
	}
	if _, _, err := runCLI(t, strings.NewReader("not a key"), "agent", "messenger", "add", "assistant", "googlechat-pubsub", "--subscription", cliSubscription, "--yes"); err == nil || exitCode(err) != engine.ExitUsage {
		t.Fatalf("a malformed key file: %v", err)
	}
	_, asked, err := runCLI(t, strings.NewReader(keyFile), "agent", "messenger", "add", "assistant", "googlechat-pubsub", "--subscription", cliSubscription)
	if err == nil || !strings.Contains(asked, "no server of SecureAgentry's is on the path") {
		t.Fatalf("unagreed: %v\n%s", err, asked)
	}
	if _, has := keys[account]; has {
		t.Fatal("an unagreed messenger's key was kept")
	}
	out, errOut, err := runCLI(t, strings.NewReader(keyFile), "agent", "messenger", "add", "assistant", "googlechat-pubsub", "--subscription", cliSubscription, "--yes")
	if err != nil || strings.Contains(out+errOut, "PRIVATE KEY") {
		t.Fatalf("add: %v\n%s\n%s", err, out, errOut)
	}
	if !strings.Contains(keys[account], cliSubscription) {
		t.Fatal("the credential is not in the keychain")
	}
	cfg, err := persistent.LoadConfig(home, "assistant")
	if err != nil || len(cfg.Messengers) != 1 || cfg.Messengers[0].Account != cliSubscription {
		t.Fatalf("config: %v %+v", err, cfg.Messengers)
	}
	if strings.Contains(raw2(t, home), "PRIVATE KEY") {
		t.Fatal("config.yaml holds the key")
	}
}
