package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/gateway"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage"
)

// The live Signal test: the pinned signal-cli image and the runner image
// built here, on a real engine, with no Signal account. It lists the
// accounts of an empty store (none), then starts an account the store does
// not hold and requires the role's own refusal, which only a role that
// reached the daemon's socket through the shared volume, as the daemon's
// user, can give. Linking a device needs a phone, so the link itself is not
// run. It runs only when asked: AGENTRY_LIVE_SIGNAL=1 on a host with docker.
func TestLiveSignalDaemonAndRoleMeetOnTheSocket(t *testing.T) {
	if os.Getenv("AGENTRY_LIVE_SIGNAL") != "1" {
		t.Skip("set AGENTRY_LIVE_SIGNAL=1 to run the live Signal test")
	}
	ctx := t.Context()
	d := dockerx.New()
	if err := d.Available(ctx); err != nil {
		t.Skipf("no docker: %v", err)
	}
	work := t.TempDir()
	pol := policy.Default()
	pol.Docker.Runtime = os.Getenv("AGENTRY_LIVE_RUNTIME")
	runnerTag := pol.RunnerImageTag(runnerimage.ContentVersion())
	if err := gateway.EnsureRunnerImage(ctx, d, pol, runnerTag, filepath.Join(work, "img"), os.Stderr); err != nil {
		t.Fatal(err)
	}
	var id [8]byte
	_, _ = rand.Read(id[:])
	volume := "agentry-livetest-signal-" + hex.EncodeToString(id[:])
	t.Cleanup(func() { _ = d.VolumeRemove(context.WithoutCancel(ctx), volume) })
	k := signalKind(t)
	p := MessengerParams{
		Kind: k, Token: "+15550100", Image: runnerTag, Policy: pol, Dir: filepath.Join(work, "msg"), Log: os.Stderr,
		SignalImage: pol.Images.SignalCLIImage(), SignalVolume: volume,
		VolumeLabels: map[string]string{PersistentLabel: "livetest"},
	}
	out, errText, code, err := RunSignal(ctx, d, SignalRun{Params: p, Argv: []string{"--output=json", "listAccounts"}})
	if err != nil || code != 0 {
		t.Fatalf("listAccounts: exit %d, %v: %s", code, err, errText)
	}
	t.Logf("listAccounts on an empty store: %q", strings.TrimSpace(out))
	if _, err := parseSignalAccounts(out); err == nil || !strings.Contains(err.Error(), "not in signal-cli's store") {
		t.Fatalf("parse of an empty store = %v", err)
	}
	l, err := StartMessenger(ctx, d, p)
	if err == nil {
		l.Close(context.WithoutCancel(ctx))
		t.Fatal("started an account the store does not hold")
	}
	t.Logf("the role's answer: %v", err)
	if !strings.Contains(err.Error(), "+15550100") && !strings.Contains(strings.ToLower(err.Error()), "not") {
		t.Fatalf("unexpected refusal: %v", err)
	}
}
