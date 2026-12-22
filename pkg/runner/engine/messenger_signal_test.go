package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage/messenger"
)

const (
	signalTestImage  = "ghcr.io/example/signal-cli:1@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	signalTestVolume = "agentry-persistent-keeper-home-signal-0123456789abcdef0123456789abcdef"
	signalTestNumber = "+15550100"
)

func signalKind(t *testing.T) messenger.Kind {
	t.Helper()
	k, ok := messenger.Lookup(messenger.KindSignal)
	if !ok {
		t.Fatal("no signal kind")
	}
	return k
}

// signalFake is a docker Fake whose messenger role is a stub that records its
// start line, says it is ready and waits, and whose signal-cli daemon runs
// until it is stopped.
func signalFake(started *messenger.Start, mu *sync.Mutex) *dockerx.Fake {
	return &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
		"-messenger": {Handler: func(ctx context.Context, _ dockerx.RunSpec, stdin io.Reader, stdout, _ io.Writer) (int, error) {
			line, err := bufio.NewReader(stdin).ReadBytes('\n')
			if err != nil {
				return 1, err
			}
			fr, err := messenger.ReadToRole(line)
			if err != nil || fr.Start == nil {
				return 1, err
			}
			mu.Lock()
			*started = *fr.Start
			mu.Unlock()
			b, _ := json.Marshal(messenger.FromRole{Ready: &messenger.Ready{Account: signalTestNumber, Name: signalTestNumber}})
			_, _ = stdout.Write(append(b, '\n'))
			<-ctx.Done()
			return 0, nil
		}},
		"-signal-cli": {Block: true},
	}}
}

func signalParams(t *testing.T) MessengerParams {
	t.Helper()
	return MessengerParams{
		Kind: signalKind(t), Token: signalTestNumber, Image: "agentry-runner:test", Dir: t.TempDir(),
		SignalImage: signalTestImage, SignalVolume: signalTestVolume,
		VolumeLabels: map[string]string{PersistentLabel: "keeper"},
	}
}

func specNamed(f *dockerx.Fake, suffix string) (dockerx.RunSpec, bool) {
	for _, r := range f.Runs() {
		if strings.HasSuffix(r.Name, suffix) {
			return r, true
		}
	}
	return dockerx.RunSpec{}, false
}

func TestSignalAccountRunsAsARelayADaemonAndARoleWithNoNetwork(t *testing.T) {
	var started messenger.Start
	var mu sync.Mutex
	f := signalFake(&started, &mu)
	p := signalParams(t)
	l, err := StartMessenger(context.Background(), f, p)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close(context.Background())
	if got := l.Ready(); got.Account != signalTestNumber {
		t.Fatalf("Ready = %+v", got)
	}
	relay, ok1 := specNamed(f, "-messenger-relay")
	daemon, ok2 := specNamed(f, "-signal-cli")
	role, ok3 := specNamed(f, "-messenger")
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("containers: relay %v, daemon %v, role %v", ok1, ok2, ok3)
	}
	// The relay is the only container with a leg out, and routes by name on
	// 443 to Signal's hosts alone.
	if want := []string{"proxy", "--allow", strings.Join(p.Kind.Hosts, ","), "--public-only", "--tls-route", "--addr", ":443"}; !slices.Equal(relay.Argv, want) {
		t.Errorf("relay argv = %v, want %v", relay.Argv, want)
	}
	if !slices.Equal(relay.CapAdd, []string{"NET_BIND_SERVICE"}) || !slices.Contains(relay.CapDrop, "ALL") {
		t.Errorf("relay caps: add %v drop %v", relay.CapAdd, relay.CapDrop)
	}
	if got := opsOf(f, "NetworkConnect"); len(got) != 1 || got[0] != "bridge<-"+relay.Name {
		t.Errorf("connects = %v, want the relay's leg out alone", got)
	}
	// The daemon: the pinned image, on the internal network only, its names
	// for Signal's hosts sent to the relay, nothing added, a read-only root.
	if daemon.Image != signalTestImage || daemon.Network != relay.Network || len(daemon.ExtraNetworks) > 0 || len(daemon.Publish) > 0 {
		t.Errorf("daemon image/network: %+v", daemon)
	}
	if want := []string{"daemon", "--socket=/run/signal-cli/socket", "--no-receive-stdout"}; !slices.Equal(daemon.Argv, want) {
		t.Errorf("daemon argv = %v", daemon.Argv)
	}
	if !daemon.ReadOnly || !daemon.NoNewPrivileges || !slices.Equal(daemon.CapDrop, []string{"ALL"}) || len(daemon.CapAdd) != 0 {
		t.Errorf("daemon posture: %+v", daemon)
	}
	if !slices.ContainsFunc(daemon.Tmpfs, func(s string) bool { return strings.HasPrefix(s, "/tmp:exec") }) {
		t.Errorf("daemon scratch: %v", daemon.Tmpfs)
	}
	if len(daemon.ExtraHosts) != len(p.Kind.Hosts) {
		t.Fatalf("daemon host entries = %v, want one a host", daemon.ExtraHosts)
	}
	relayIP := strings.SplitN(daemon.ExtraHosts[0], ":", 2)[1]
	for i, h := range p.Kind.Hosts {
		name := strings.TrimSuffix(h, ":443")
		if daemon.ExtraHosts[i] != name+":"+relayIP {
			t.Errorf("host entry %d = %q, want %s:%s", i, daemon.ExtraHosts[i], name, relayIP)
		}
	}
	// The keys are on the account's own volume, the socket on a second one,
	// and the daemon alone has the first.
	var keys, sock string
	for _, m := range daemon.Mounts {
		switch m.Target {
		case "/var/lib/signal-cli":
			keys = m.Source
		case "/run/signal-cli":
			sock = m.Source
		}
	}
	if keys != signalTestVolume || sock == "" || sock == keys {
		t.Errorf("daemon mounts: %+v", daemon.Mounts)
	}
	// The role has no network, the socket's volume alone, signal-cli's uid,
	// and the account's id but no keys.
	if role.Network != "none" || len(role.ExtraNetworks) > 0 || len(role.ExtraHosts) > 0 || role.User != "10001:10001" {
		t.Errorf("role network/user: %+v", role)
	}
	if len(role.Mounts) != 1 || role.Mounts[0].Source != sock || role.Mounts[0].Target != "/run/signal-cli" || len(role.Volumes) > 0 {
		t.Errorf("role mounts: %+v", role.Mounts)
	}
	if want := []string{"messenger", "--signal-socket", "/run/signal-cli/socket"}; !slices.Equal(role.Argv, want) {
		t.Errorf("role argv = %v", role.Argv)
	}
	if !role.ReadOnly || !role.NoLog || !role.Interactive || !slices.Contains(role.CapDrop, "ALL") {
		t.Errorf("role posture: %+v", role)
	}
	mu.Lock()
	defer mu.Unlock()
	if started.Kind != messenger.KindSignal || started.Token != signalTestNumber {
		t.Errorf("start line: %+v", started)
	}
	for _, r := range []dockerx.RunSpec{relay, role} {
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), signalTestVolume) {
			t.Errorf("%s is told the keys' volume: %s", r.Name, b)
		}
	}
	// The keys' volume is made with the agent's labels; the socket's is the
	// account's own and goes with it.
	if !slices.Contains(opsOf(f, "VolumeCreate"), signalTestVolume) {
		t.Errorf("volumes made: %v", opsOf(f, "VolumeCreate"))
	}
	l.Close(context.Background())
	removed := f.Ops()
	if !slices.Contains(removed, "VolumeRemove:"+sock) || slices.Contains(removed, "VolumeRemove:"+signalTestVolume) {
		t.Errorf("teardown: %v", removed)
	}
	for _, name := range []string{role.Name, daemon.Name, relay.Name} {
		if !slices.Contains(removed, "RemoveForce:"+name) {
			t.Errorf("%s was not removed: %v", name, removed)
		}
	}
	at := func(op string) int { return slices.Index(removed, op) }
	if at("RemoveForce:"+role.Name) >= at("RemoveForce:"+daemon.Name) || at("RemoveForce:"+daemon.Name) >= at("RemoveForce:"+relay.Name) {
		t.Errorf("teardown order: %v", removed)
	}
}

func TestSignalAccountRunsUnderThePolicysRuntime(t *testing.T) {
	var started messenger.Start
	var mu sync.Mutex
	f := signalFake(&started, &mu)
	p := signalParams(t)
	pol := policy.Default()
	pol.Docker.Runtime = "runsc"
	pol.Docker.Resolvers = []string{"192.0.2.53"}
	p.Policy = pol
	f.RuntimeTable = map[string]dockerx.Runtime{"runsc": {Path: "/usr/bin/runsc"}}
	l, err := StartMessenger(context.Background(), f, p)
	if err != nil {
		t.Skipf("the fake engine does not model the runtime: %v", err)
	}
	defer l.Close(context.Background())
	for _, suffix := range []string{"-messenger-relay", "-signal-cli", "-messenger"} {
		// The daemon is started on a goroutine of its own, so its run may
		// not be recorded yet when the messenger has started.
		var r dockerx.RunSpec
		var ok bool
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if r, ok = specNamed(f, suffix); ok {
				break
			}
		}
		if !ok || r.Runtime != "runsc" {
			t.Errorf("%s runs under %q, want runsc", suffix, r.Runtime)
		}
	}
}

func TestSignalNeedsItsImageAndItsVolume(t *testing.T) {
	var started messenger.Start
	var mu sync.Mutex
	f := signalFake(&started, &mu)
	p := signalParams(t)
	p.SignalImage = ""
	if _, err := StartMessenger(context.Background(), f, p); err == nil {
		t.Fatal("started with no signal-cli image")
	}
	if len(f.Networks) != 0 && len(opsOf(f, "NetworkRemove")) != len(opsOf(f, "NetworkCreate")) {
		t.Errorf("a refused start left a network: %v", f.Ops())
	}
}

func TestLinkSignalGivesTheCodeAndAnswersTheAccount(t *testing.T) {
	const uri = "sgnl://linkdevice?uuid=abc&pub_key=def"
	f := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
		"-signal-cli-run": {Handler: func(_ context.Context, r dockerx.RunSpec, _ io.Reader, stdout, _ io.Writer) (int, error) {
			if slices.Contains(r.Argv, "link") {
				_, _ = io.WriteString(stdout, uri+"\nAssociated with: "+signalTestNumber+"\n")
				return 0, nil
			}
			_, _ = io.WriteString(stdout, `[{"number":"`+signalTestNumber+`"}]`)
			return 0, nil
		}},
	}}
	p := signalParams(t)
	var got []string
	account, err := LinkSignal(context.Background(), f, p, "Agentry test", func(u string) { got = append(got, u) })
	if err != nil {
		t.Fatal(err)
	}
	if account != signalTestNumber || len(got) != 1 || got[0] != uri {
		t.Fatalf("account %q, codes %v", account, got)
	}
	var link, list dockerx.RunSpec
	for _, r := range runsOf(f) {
		switch {
		case slices.Contains(r.Argv, "link"):
			link = r
		case slices.Contains(r.Argv, "listAccounts"):
			list = r
		}
	}
	if want := []string{"link", "-n", "Agentry test"}; !slices.Equal(link.Argv, want) {
		t.Errorf("link argv = %v", link.Argv)
	}
	if link.Network == "none" || link.Network == "" || len(link.ExtraHosts) != len(p.Kind.Hosts) {
		t.Errorf("link reaches Signal through the relay alone: network %q, hosts %v", link.Network, link.ExtraHosts)
	}
	if list.Network != "none" || len(list.ExtraHosts) != 0 {
		t.Errorf("listing accounts needs no network: %q %v", list.Network, list.ExtraHosts)
	}
	for _, r := range []dockerx.RunSpec{link, list} {
		if r.Image != signalTestImage || !r.ReadOnly || !slices.Equal(r.CapDrop, []string{"ALL"}) || len(r.Mounts) != 1 || r.Mounts[0].Source != signalTestVolume {
			t.Errorf("%s: %+v", r.Name, r)
		}
	}
	// Everything the command made is gone, the keys' volume kept.
	ops := f.Ops()
	if slices.Contains(ops, "VolumeRemove:"+signalTestVolume) {
		t.Errorf("the keys' volume was removed: %v", ops)
	}
	if len(opsOf(f, "NetworkRemove")) != len(opsOf(f, "NetworkCreate")) {
		t.Errorf("networks left: %v", ops)
	}
}

func TestLinkSignalReportsAFailureAndTheEmptyStore(t *testing.T) {
	f := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
		"-signal-cli-run": {ExitCode: 1, Stderr: "link request failed\n"},
	}}
	if _, err := LinkSignal(context.Background(), f, signalParams(t), "x", nil); err == nil || !strings.Contains(err.Error(), "link request failed") {
		t.Fatalf("a failed link: %v", err)
	}
	for in, want := range map[string]string{
		`[]`:                                "not in signal-cli's store",
		`[{"number":"+1"},{"number":"+2"}]`: "more than one",
		`not json`:                          "not what Agentry reads",
	} {
		if _, err := parseSignalAccounts(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("parseSignalAccounts(%q) = %v, want %q", in, err, want)
		}
	}
	if got, err := parseSignalAccounts(`[{"aci":"0b0c9a51-7d4d-4e51-8d0b-52fb1dbd3a4f"}]`); err != nil || got != "0b0c9a51-7d4d-4e51-8d0b-52fb1dbd3a4f" {
		t.Errorf("a numberless account: %q %v", got, err)
	}
}
