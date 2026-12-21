// The Signal messenger: its account is a device Agentry links to the person's
// own Signal account, kept by signal-cli in a container of its own
// (pkg/runner/engine, messenger_signal.go), so adding one is a link the
// person scans, not a token they paste.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/gateway"
	"github.com/blaktron/agentry-cli/pkg/runner/persistent"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage"
	"github.com/blaktron/agentry-cli/runnerimage/messenger"
)

// defaultSignalDeviceName is the name the linked device has in Signal's list
// of linked devices.
const defaultSignalDeviceName = "Agentry"

// linkSignal links the device, as engine.LinkSignal does; a variable so a
// test can stand in for the phone.
var linkSignal = engine.LinkSignal

// signalStoreID is a new id for the volume that holds one linked device's
// keys.
func signalStoreID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// homePolicy is the runner home's policy, the default where there is none.
func homePolicy(home string) *policy.Policy {
	pol, _, err := policy.Load(policy.PathIn(home))
	if err != nil {
		return policy.Default()
	}
	return pol
}

// signalParams are what the engine needs to run signal-cli for agent a on
// the store with id store.
func signalParams(home string, a persistent.Agent, k messenger.Kind, pol *policy.Policy, runnerTag, store string, dir string) engine.MessengerParams {
	return engine.MessengerParams{
		Kind: k, Image: runnerTag, Policy: pol, Dir: dir, Log: io.Discard,
		SignalImage:  pol.Images.SignalCLIImage(),
		SignalVolume: persistent.SignalVolumeIn(home, a.Name, store),
		VolumeLabels: engine.PersistentVolumeLabels(a.Name, persistent.HomeID(home)),
	}
}

// signalEngine is the container engine ready for Signal: running, on a
// machine signal-cli's image is built for, with that image and the runner's
// present.
func signalEngine(cmd *cobra.Command, home string, pol *policy.Policy) (dockerx.Client, string, error) {
	d := agentDocker()
	if err := d.Available(cmd.Context()); err != nil {
		return nil, "", engine.Classify(engine.ExitCLI, err)
	}
	if arch, err := d.ServerArch(cmd.Context()); err == nil && arch != "amd64" {
		return nil, "", engine.Classify(engine.ExitUsage, fmt.Errorf("signal-cli's image is built for amd64 alone, and this container engine is %s: Signal needs an amd64 machine", arch))
	}
	if err := ensureImage(cmd, d, pol.Images.SignalCLIImage()); err != nil {
		return nil, "", engine.Classify(engine.ExitGateway, err)
	}
	runnerTag := pol.RunnerImageTag(runnerimage.ContentVersion())
	if err := gateway.EnsureRunnerImage(cmd.Context(), d, pol, runnerTag, homeImageDir(home), cmd.ErrOrStderr()); err != nil {
		return nil, "", engine.Classify(engine.ExitGateway, err)
	}
	return d, runnerTag, nil
}

// addSignalDevice links a device to the person's Signal account, keeps its
// account and its store's id as the messenger's credential, and saves the
// messenger.
func addSignalDevice(cmd *cobra.Command, a persistent.Agent, k messenger.Kind, home string, yes bool, deviceName string) error {
	pol := homePolicy(home)
	d, runnerTag, err := signalEngine(cmd, home, pol)
	if err != nil {
		return err
	}
	store, err := signalStoreID()
	if err != nil {
		return engine.Classify(engine.ExitCLI, err)
	}
	work := persistent.Dir(home, a.Name)
	if err := os.MkdirAll(work, 0o700); err != nil {
		return engine.Classify(engine.ExitCLI, err)
	}
	dir, err := os.MkdirTemp(work, "signal-link-")
	if err != nil {
		return engine.Classify(engine.ExitCLI, err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	p := signalParams(home, a, k, pol, runnerTag, store, dir)
	// A store a failed or refused add leaves is removed; the one the
	// agent runs on, until this one takes over, is not.
	keep := false
	defer func() {
		if !keep {
			_ = d.VolumeRemove(context.WithoutCancel(cmd.Context()), p.SignalVolume)
		}
	}()
	w := cmd.OutOrStdout()
	// The link is for the person's eyes: with --json, standard output is the
	// result alone.
	lw := w
	if flags.jsonOut {
		lw = cmd.ErrOrStderr()
	}
	account, err := linkSignal(cmd.Context(), d, p, deviceName, func(uri string) {
		_, _ = fmt.Fprintln(lw, "On your phone, open Signal, then Settings, Linked devices, Link new device, and scan this code:")
		_, _ = fmt.Fprintln(lw)
		if qr, qerr := renderQR(uri); qerr == nil {
			_, _ = fmt.Fprint(lw, qr)
		}
		_, _ = fmt.Fprintf(lw, "\nOr open this link on the phone: %s\n\nWaiting for the phone…\n", uri)
	})
	if err != nil {
		return engine.Classify(engine.ExitUsage, fmt.Errorf("the Signal device was not linked: %w", err))
	}
	token, err := messenger.SignalCredential(account, store)
	if err != nil {
		return engine.Classify(engine.ExitCLI, err)
	}
	if other := persistent.MessengerAccountOf(home, k.Name, account); other != "" && other != a.Name {
		return engine.Classify(engine.ExitUsage, fmt.Errorf("%s is the %s agent's %s %s: one %s reaches one agent, so link another for this one", account, other, k.Title, k.Account, k.Account))
	}
	keychain := persistent.MessengerKeychainAccount(a.Name, k.Name)
	previous, _ := agentSecrets.Get(keychain)
	if err := agentSecrets.Set(keychain, token); err != nil {
		return engine.Classify(engine.ExitCLI, err)
	}
	m := persistent.MessengerAccount{Kind: k.Name, Account: account, Name: account, Set: time.Now().UTC()}
	r, running, err := configureAgent(cmd, home, a, persistent.Change{SetMessenger: &m}, yes)
	if err != nil {
		if previous != "" {
			_ = agentSecrets.Set(keychain, previous)
		} else {
			_ = agentSecrets.Delete(keychain)
		}
		return err
	}
	keep = true
	// The device a re-link replaces is dropped from this computer once the
	// agent has moved to the new one; it stays in Signal's list of linked
	// devices until the person removes it there.
	if rerr := removeOtherSignalStores(cmd.Context(), d, home, a.Name, p.SignalVolume); rerr != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "The earlier device's keys are still on this computer's container engine: %v\n", rerr)
	}
	if flags.jsonOut {
		return emitJSON(w, struct {
			Agent   string                      `json:"agent"`
			Account persistent.MessengerAccount `json:"messenger"`
		}{a.Name, m})
	}
	_, _ = fmt.Fprintf(w, "\nSignal linked a device named %q to %s. Its keys are on a volume of this computer's container engine, and the account is kept in %s.\n", deviceName, account, persistent.KeptIn)
	printChangedMessenger(w, a, r, running)
	_, _ = fmt.Fprintf(w, "Next, pair your own Signal account: agentry agent messenger pair %s %s%s\n", a.Name, k.Name, onThisRunhost())
	return nil
}

// removeOtherSignalStores removes the agent's Signal stores but keep's,
// trying for a few seconds: the container that held one ends as the agent
// takes its new account.
func removeOtherSignalStores(ctx context.Context, d dockerx.Client, home, agent, keep string) error {
	var err error
	for range 15 {
		if err = persistent.RemoveSignalVolumes(ctx, d, home, agent, keep); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
	return err
}

// removeSignalStores removes a Signal messenger's store from this computer's
// container engine, once the agent has stopped using it.
func removeSignalStores(cmd *cobra.Command, home string, a persistent.Agent) error {
	d := agentDocker()
	if err := d.Available(cmd.Context()); err != nil {
		return fmt.Errorf("the container engine is not reachable (%v): the device's keys remain on it", err)
	}
	return removeOtherSignalStores(cmd.Context(), d, home, a.Name, "")
}

// testSignal is messenger test for Signal: the store holds the account the
// messenger names. A message cannot be sent from here, because signal-cli
// holds its store open while the agent runs, and one process alone may.
func testSignal(cmd *cobra.Command, a persistent.Agent, k messenger.Kind, home string, acct persistent.MessengerAccount, token string) error {
	account, store, err := messenger.SignalCredentialParts(token)
	if err != nil {
		return engine.Classify(engine.ExitUsage, fmt.Errorf("%w: agentry agent messenger add %s %s --link", err, a.Name, k.Name))
	}
	if account != acct.Account {
		return engine.Classify(engine.ExitUsage, fmt.Errorf("the credential in %s is %s's, not %s's: link the device again", persistent.KeptIn, account, acct.Account))
	}
	w := cmd.OutOrStdout()
	if held, _ := persistent.Held(home, a.Name); held {
		_, _ = fmt.Fprintf(w, "The %s agent is running and holds the Signal device's store open, so it is not opened again here: agentry agent messenger list %s shows whether it is connected.\n", a.Name, a.Name)
		return nil
	}
	pol := homePolicy(home)
	d, runnerTag, err := signalEngine(cmd, home, pol)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
	defer cancel()
	p := signalParams(home, a, k, pol, runnerTag, store, "")
	got, err := engine.SignalAccount(ctx, d, p)
	if err != nil {
		if errors.Is(err, ctx.Err()) {
			err = errors.New("signal-cli did not answer in time")
		}
		return engine.Classify(engine.ExitUsage, fmt.Errorf("the Signal device's store: %w: link the device again", err))
	}
	if got != account {
		return engine.Classify(engine.ExitUsage, fmt.Errorf("the Signal device's store holds %s, not %s: link the device again", got, account))
	}
	_, _ = fmt.Fprintf(w, "The Signal device's store holds %s. No test message is sent: Signal's device is open to one process, and the agent's is the one that sends. Start the agent and message it.\n", account)
	return nil
}
