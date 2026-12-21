package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/persistent"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
)

const signalCLINumber = "+15550100"

// signalDocker puts a fake container engine under the commands, with the
// images present, and the phone's scan in place of signal-cli's link.
func signalDocker(t *testing.T, scanned func(p engine.MessengerParams)) *dockerx.Fake {
	t.Helper()
	f := &dockerx.Fake{ExistingImages: map[string]bool{policy.DefaultSignalCLIImage: true}}
	prevD, prevL := agentDocker, linkSignal
	agentDocker = func() dockerx.Client { return f }
	linkSignal = func(_ context.Context, _ dockerx.Client, p engine.MessengerParams, name string, onURI func(string)) (string, error) {
		onURI("sgnl://linkdevice?uuid=abc&pub_key=def")
		if scanned != nil {
			scanned(p)
		}
		return signalCLINumber, nil
	}
	t.Cleanup(func() { agentDocker, linkSignal = prevD, prevL })
	return f
}

// TestAgentMessengerAddSignalLinksADevice: Signal has no token to paste, so
// add needs --link; it draws the link's code, keeps the account and the
// store's id in the keychain, and never the keys' volume's contents.
func TestAgentMessengerAddSignalLinksADevice(t *testing.T) {
	home := agentHome(t)
	keys := memSecrets{}
	old := agentSecrets
	agentSecrets = keys
	t.Cleanup(func() { agentSecrets = old })
	var volume string
	f := signalDocker(t, func(p engine.MessengerParams) { volume = p.SignalVolume })
	f.ExistingImages[policy.Default().RunnerImageTag("")] = true
	account := persistent.MessengerKeychainAccount("assistant", "signal")

	if _, _, err := runCLI(t, strings.NewReader(""), "agent", "messenger", "add", "assistant", "signal", "--yes"); err == nil || exitCode(err) != engine.ExitUsage || !strings.Contains(err.Error(), "--link") {
		t.Fatalf("add with no --link: %v", err)
	}
	if _, _, err := runCLI(t, strings.NewReader(""), "agent", "messenger", "add", "assistant", "telegram", "--link", "--yes"); err == nil || !strings.Contains(err.Error(), "for Signal") {
		t.Fatalf("--link on Telegram: %v", err)
	}
	if _, _, err := runCLI(t, strings.NewReader(""), "agent", "messenger", "add", "assistant", "signal", "--link", "--homeserver", "https://x.example"); err == nil || !strings.Contains(err.Error(), "Matrix") {
		t.Fatalf("--homeserver on Signal: %v", err)
	}

	_, asked, err := runCLI(t, strings.NewReader(""), "agent", "messenger", "add", "assistant", "signal", "--link")
	if err == nil || !strings.Contains(asked, "Takes your messages on Signal") {
		t.Fatalf("unagreed: %v\n%s", err, asked)
	}
	if _, has := keys[account]; has {
		t.Fatal("an unagreed device's account was kept")
	}
	if !slices.Contains(f.Ops(), "VolumeRemove:"+volume) {
		t.Errorf("an unagreed link left its keys' volume: %v", f.Ops())
	}

	out, errOut, err := runCLI(t, strings.NewReader(""), "agent", "messenger", "add", "assistant", "signal", "--link", "--yes")
	if err != nil {
		t.Fatalf("add: %v\n%s\n%s", err, out, errOut)
	}
	for _, want := range []string{"Link new device", "sgnl://linkdevice?uuid=abc", "linked a device named \"Agentry\" to " + signalCLINumber, "messenger pair assistant signal"} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	if !strings.ContainsAny(out, "█▀▄") {
		t.Errorf("no code drawn:\n%s", out)
	}
	cred := keys[account]
	acct, store, ok := strings.Cut(cred, " ")
	if !ok || acct != signalCLINumber || len(store) != 32 || !strings.HasSuffix(volume, "-signal-"+store) {
		t.Fatalf("credential %q, volume %q", cred, volume)
	}
	cfg, err := persistent.LoadConfig(home, "assistant")
	if err != nil || len(cfg.Messengers) != 1 || cfg.Messengers[0].Account != signalCLINumber || cfg.Messengers[0].Kind != "signal" {
		t.Fatalf("config: %v %+v", err, cfg.Messengers)
	}
	if strings.Contains(out+errOut, store) {
		t.Errorf("the store's id is printed:\n%s", out+errOut)
	}
}

// TestAgentMessengerRemoveSignalRemovesItsKeys: removing the messenger
// removes the volume that held the device's keys, and nothing else's.
func TestAgentMessengerRemoveSignalRemovesItsKeys(t *testing.T) {
	home := agentHome(t)
	keys := memSecrets{}
	old := agentSecrets
	agentSecrets = keys
	t.Cleanup(func() { agentSecrets = old })
	var volume string
	f := signalDocker(t, func(p engine.MessengerParams) { volume = p.SignalVolume })
	f.ExistingImages[policy.Default().RunnerImageTag("")] = true
	if _, _, err := runCLI(t, strings.NewReader(""), "agent", "messenger", "add", "assistant", "signal", "--link", "--yes"); err != nil {
		t.Fatal(err)
	}
	labels := engine.PersistentVolumeLabels("assistant", persistent.HomeID(home))
	f.Volumes = append(f.Volumes,
		dockerx.Labeled{Name: volume, Labels: labels},
		dockerx.Labeled{Name: persistent.DataVolumeIn(home, "assistant"), Labels: labels})
	out, _, err := runCLI(t, nil, "agent", "messenger", "remove", "assistant", "signal")
	if err != nil || !strings.Contains(out, "Linked devices") {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	ops := f.Ops()
	if !slices.Contains(ops, "VolumeRemove:"+volume) || slices.Contains(ops, "VolumeRemove:"+persistent.DataVolumeIn(home, "assistant")) {
		t.Errorf("volumes removed: %v", ops)
	}
	if _, has := keys[persistent.MessengerKeychainAccount("assistant", "signal")]; has {
		t.Error("the account is still in the keychain")
	}
}

// TestAgentMessengerSignalIsNotOfferedOnARunhost: a Signal device is linked
// where the container engine is, from this terminal.
func TestAgentMessengerSignalIsNotOfferedOnARunhost(t *testing.T) {
	cmd := newAgentMessengerCmd()
	_ = cmd
	_, _, err := runhostAgentValue(newAgentMessengerAddCmd(), "lab", "messenger", []string{"add", "assistant", "signal"}, []string{"--link=true"})
	if err == nil || !strings.Contains(err.Error(), "without --on") {
		t.Fatalf("Signal on a runhost: %v", err)
	}
}

// TestAgentMessengerAddSignalJSONKeepsStdoutToTheResult: the link's code goes
// to standard error, so standard output parses as the result.
func TestAgentMessengerAddSignalJSONKeepsStdoutToTheResult(t *testing.T) {
	agentHome(t)
	old := agentSecrets
	agentSecrets = memSecrets{}
	t.Cleanup(func() { agentSecrets = old })
	f := signalDocker(t, nil)
	f.ExistingImages[policy.Default().RunnerImageTag("")] = true
	out, errOut, err := runCLI(t, strings.NewReader(""), "agent", "messenger", "add", "assistant", "signal", "--link", "--yes", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Agent string `json:"agent"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Agent != "assistant" {
		t.Fatalf("stdout is not the result: %v\n%s", err, out)
	}
	if !strings.Contains(errOut, "sgnl://linkdevice") {
		t.Errorf("the code is not on standard error:\n%s", errOut)
	}
}
