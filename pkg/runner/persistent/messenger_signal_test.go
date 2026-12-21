package persistent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/runnerimage/messenger"
)

func TestSignalConsentSaysWhereTheKeysAre(t *testing.T) {
	k, _ := messenger.Lookup(messenger.KindSignal)
	line := messengerLine(k, MessengerAccount{Kind: k.Name, Account: "+15550100", Name: "+15550100"})
	for _, want := range []string{"linked to +15550100", "encrypted end to end", "unencrypted there", "signal-cli", "chat.signal.org", "removing the messenger removes the volume", "ignored, never answered"} {
		if !strings.Contains(line, want) {
			t.Errorf("the consent line lacks %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "does not encrypt") {
		t.Errorf("the line says Signal is not end to end encrypted: %s", line)
	}
}

func TestSignalVolumesAreOfOneAgentAndHome(t *testing.T) {
	home := shortHome(t)
	store := strings.Repeat("ab", 16)
	v := SignalVolumeIn(home, "assistant", store)
	if !strings.HasPrefix(v, SignalVolumePrefix(home, "assistant")) || !strings.HasSuffix(v, store) {
		t.Fatalf("volume %q", v)
	}
	if v == SignalVolumeIn(home, "coder", store) || v == SignalVolumeIn(shortHome(t), "assistant", store) {
		t.Errorf("another agent's or home's volume has the same name: %q", v)
	}
	labels := engine.PersistentVolumeLabels("assistant", HomeID(home))
	other := SignalVolumeIn(home, "assistant", strings.Repeat("cd", 16))
	d := &dockerx.Fake{Volumes: []dockerx.Labeled{
		{Name: v, Labels: labels},
		{Name: other, Labels: labels},
		{Name: DataVolumeIn(home, "assistant"), Labels: labels},
	}}
	if err := RemoveSignalVolumes(context.Background(), d, home, "assistant", other); err != nil {
		t.Fatal(err)
	}
	got := d.Ops()
	if !slices.Contains(got, "VolumeRemove:"+v) || slices.Contains(got, "VolumeRemove:"+other) || slices.Contains(got, "VolumeRemove:"+DataVolumeIn(home, "assistant")) {
		t.Errorf("removed: %v", got)
	}
}

func TestResetAllRemovesTheSignalStore(t *testing.T) {
	home := shortHome(t)
	a, err := Lookup("assistant")
	if err != nil {
		t.Fatal(err)
	}
	old := resetSecrets
	resetSecrets = fakeSecrets{}
	t.Cleanup(func() { resetSecrets = old })
	if err := SaveConfig(home, a.Name, Config{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	v := SignalVolumeIn(home, "assistant", strings.Repeat("ab", 16))
	d := &dockerx.Fake{Volumes: []dockerx.Labeled{{Name: v, Labels: engine.PersistentVolumeLabels("assistant", HomeID(home))}}}
	if err := Reset(context.Background(), home, a.Name, d); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(d.Ops(), "VolumeRemove:"+v) {
		t.Errorf("Reset left the Signal store: %v", d.Ops())
	}
	d = &dockerx.Fake{Volumes: []dockerx.Labeled{{Name: v, Labels: engine.PersistentVolumeLabels("assistant", HomeID(home))}}}
	if err := ResetAgent(context.Background(), home, a.Name, d); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(d.Ops(), "VolumeRemove:"+v) {
		t.Errorf("a reset that drops the messengers left the Signal store: %v", d.Ops())
	}
	d = &dockerx.Fake{Volumes: []dockerx.Labeled{{Name: v, Labels: engine.PersistentVolumeLabels("assistant", HomeID(home))}}}
	if err := ResetHistory(context.Background(), home, a.Name, d); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(d.Ops(), "VolumeRemove:"+v) {
		t.Errorf("a reset of the history alone removed the Signal store: %v", d.Ops())
	}
}
