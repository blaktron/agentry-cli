package engine

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/owner"
)

// deadOwner is the owner labels of a process that has exited: a child
// started, its start time read, then reaped.
func deadOwner(t *testing.T) map[string]string {
	t.Helper()
	self := owner.Labels()
	if self == nil {
		t.Skip("no owner identity on this platform: nothing is labelled, nothing is swept")
	}
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	start, ok := owner.StartTime(pid)
	_ = cmd.Wait()
	if !ok {
		t.Skip("the child exited before its start time was read")
	}
	return map[string]string{owner.LabelHost: self[owner.LabelHost], owner.LabelPID: strconv.Itoa(pid), owner.LabelStart: strconv.FormatUint(start, 10)}
}

func withRun(l map[string]string, run string) map[string]string {
	m := map[string]string{"agentry.run": run}
	for k, v := range l {
		m[k] = v
	}
	return m
}

// TestSweepRemovesOnlyWhatADeadRunLeft: a crashed run's containers, its
// network and its session volume go; a live sibling run's containers, a
// container from another host or namespace, and one with no owner labels
// (created before they existed) all stay.
func TestSweepRemovesOnlyWhatADeadRunLeft(t *testing.T) {
	dead := deadOwner(t)
	live := owner.Labels()
	f := &dockerx.Fake{Containers: []dockerx.Labeled{
		{Name: "agentry-dead0001-gateway", Labels: withRun(dead, "dead0001")},
		{Name: "agentry-dead0001-agent", Labels: withRun(dead, "dead0001")},
		{Name: "agentry-mcpinstall-srv", Labels: dead}, // no run: nothing else to remove
		{Name: "agentry-live0002-gateway", Labels: withRun(live, "live0002")},
		{Name: "agentry-else0003-gateway", Labels: withRun(map[string]string{owner.LabelHost: "another.host.0", owner.LabelPID: "1", owner.LabelStart: "1"}, "else0003")},
		{Name: "agentry-old00004-gateway", Labels: map[string]string{"agentry.run": "old00004"}},
	}}
	var stderr strings.Builder
	SweepAbandoned(context.Background(), f, &stderr)

	ops := f.Ops()
	for _, want := range []string{
		"RemoveForce:agentry-dead0001-gateway", "RemoveForce:agentry-dead0001-agent", "RemoveForce:agentry-mcpinstall-srv",
		"NetworkRemove:agentry-dead0001-net", "NetworkRemove:agentry-dead0001-egress", "NetworkRemove:agentry-dead0001-web", "VolumeRemove:agentry-dead0001-session",
	} {
		if !slices.Contains(ops, want) {
			t.Errorf("missing %s in %v", want, ops)
		}
	}
	for _, op := range ops {
		for _, kept := range []string{"live0002", "else0003", "old00004"} {
			if strings.Contains(op, kept) {
				t.Errorf("the sweep touched %s: %s", kept, op)
			}
		}
	}
	// The containers go before the network and the volume they use.
	if slices.Index(ops, "NetworkRemove:agentry-dead0001-net") < slices.Index(ops, "RemoveForce:agentry-dead0001-agent") {
		t.Errorf("network removed before its containers: %v", ops)
	}
	if !strings.Contains(stderr.String(), "removed 3 container(s)") {
		t.Errorf("stderr = %q, want the sweep to say what it removed", stderr.String())
	}

	// A container docker would not remove is named, and is not counted as
	// removed.
	stuck := &removeFails{Fake: &dockerx.Fake{Containers: []dockerx.Labeled{
		{Name: "agentry-dead0009-gateway", Labels: withRun(dead, "dead0009")},
		{Name: "agentry-dead0009-agent", Labels: withRun(dead, "dead0009")},
	}}, name: "agentry-dead0009-agent"}
	stderr.Reset()
	SweepAbandoned(context.Background(), stuck, &stderr)
	if !strings.Contains(stderr.String(), "removed 1 container(s) a run whose process had died left behind: agentry-dead0009-gateway") {
		t.Errorf("stderr = %q, want the one container removed", stderr.String())
	}
	if !strings.Contains(stderr.String(), "warning: could not remove 1 container(s) a run whose process had died left behind: agentry-dead0009-agent (docker rm -fv <name>)") {
		t.Errorf("stderr = %q, want the container docker would not remove", stderr.String())
	}
}

// relayOf is a relay the gateway of a run made through the run's docker
// filter: the run's labels, and no owner's.
func relayOf(name, run string) dockerx.Labeled {
	return dockerx.Labeled{Name: name, Labels: map[string]string{runLabel: run, gatewayOwnerLabel: run}}
}

// TestSweepRemovesTheRelaysOfADeadRun: the relays of a killed run name no
// owner and hold its relay networks. They go with the run its model proxy's
// owner labels prove dead, before the networks. A live run's relays stay,
// and so does everything of a run one of whose containers belongs to a
// process that cannot be judged from here.
func TestSweepRemovesTheRelaysOfADeadRun(t *testing.T) {
	dead := deadOwner(t)
	elsewhere := map[string]string{owner.LabelHost: "another.host.0", owner.LabelPID: "1", owner.LabelStart: "1"}
	f := &dockerx.Fake{Containers: []dockerx.Labeled{
		{Name: "agentry-dead0011-proxy", Labels: withRun(dead, "dead0011")},
		relayOf("docker-mcp-l4proxy-dead", "dead0011"),
		relayOf("docker-mcp-l7proxy-dead", "dead0011"),
		{Name: "agentry-live0011-proxy", Labels: withRun(owner.Labels(), "live0011")},
		relayOf("docker-mcp-l4proxy-live", "live0011"),
		{Name: "agentry-both0011-installer", Labels: withRun(dead, "both0011")},
		{Name: "agentry-both0011-gateway", Labels: withRun(elsewhere, "both0011")},
		relayOf("docker-mcp-l4proxy-both", "both0011"),
	}}
	for _, r := range []string{"dead0011", "live0011", "both0011"} {
		internal, out := relayNetworks(r)
		for _, n := range []string{internal, out} {
			f.Networks = append(f.Networks, dockerx.Labeled{Name: n, Labels: map[string]string{runLabel: r}})
		}
	}
	var stderr strings.Builder
	SweepAbandoned(context.Background(), f, &stderr)

	ops := f.Ops()
	internal, out := relayNetworks("dead0011")
	for _, relay := range []string{"docker-mcp-l4proxy-dead", "docker-mcp-l7proxy-dead"} {
		gone := slices.Index(ops, "RemoveForce:"+relay)
		if gone < 0 {
			t.Errorf("the dead run's relay %s is still there: %v", relay, ops)
		}
		for _, n := range []string{internal, out} {
			if at := slices.Index(ops, "NetworkRemove:"+n); at < gone {
				t.Errorf("%s removed at %d, before the relay on it at %d", n, at, gone)
			}
		}
	}
	for _, op := range ops {
		if op == "RemoveForce:agentry-both0011-installer" || !strings.HasPrefix(op, "RemoveForce:") && !strings.HasPrefix(op, "NetworkRemove:") && !strings.HasPrefix(op, "VolumeRemove:") {
			continue
		}
		if strings.Contains(op, "live") || strings.Contains(op, "both") {
			t.Errorf("the sweep touched a run that may still go on: %s", op)
		}
	}
	if !strings.Contains(stderr.String(), "removed 4 container(s) a run whose process had died left behind: agentry-both0011-installer, agentry-dead0011-proxy, docker-mcp-l4proxy-dead, docker-mcp-l7proxy-dead") {
		t.Errorf("stderr = %q, want every container removed named", stderr.String())
	}
}

// TestRunSweepsBeforeItBuilds: a run removes a dead run's leftovers before
// it creates its own network, and its own containers carry the owner labels
// the next run's sweep reads.
func TestRunSweepsBeforeItBuilds(t *testing.T) {
	dead := deadOwner(t)
	p, f := fixture(t)
	happyFake(f)
	f.Containers = []dockerx.Labeled{{Name: "agentry-dead0001-agent", Labels: withRun(dead, "dead0001")}}
	if _, err := Run(context.Background(), f, p); err != nil {
		t.Fatalf("Run: %v", err)
	}
	ops := f.Ops()
	swept, built := slices.Index(ops, "RemoveForce:agentry-dead0001-agent"), slices.Index(ops, "NetworkCreate:agentry-cafe0000-net(internal=true)")
	if swept < 0 || built < 0 || swept > built {
		t.Errorf("sweep at %d, network at %d, want the sweep first: %v", swept, built, ops)
	}
	gw, ok := f.FindRun("-gateway")
	if !ok {
		t.Fatal("no gateway run")
	}
	if gw.Labels[owner.LabelPID] != strconv.Itoa(os.Getpid()) || gw.Labels[owner.LabelHost] == "" || gw.Labels["agentry.run"] != "cafe0000" {
		t.Errorf("gateway labels = %v, want the run id and this process as owner", gw.Labels)
	}
}

// TestStartSessionSweepsBeforeItBuilds: an interactive session sweeps as a
// run does, before its own network.
func TestStartSessionSweepsBeforeItBuilds(t *testing.T) {
	dead := deadOwner(t)
	p, f := sessionFixture(t)
	happyFake(f)
	h := &fakeHarness{}
	f.Foreground["-agent"] = &dockerx.FakeForeground{Handler: h.handler}
	f.Containers = []dockerx.Labeled{{Name: "agentry-dead0001-agent", Labels: withRun(dead, "dead0001")}}
	s, err := StartSession(context.Background(), f, p)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	_, done := collect(s)
	if _, err := s.End(context.Background(), false); err != nil {
		t.Logf("end: %v", err)
	}
	<-done
	ops := f.Ops()
	swept := slices.Index(ops, "RemoveForce:agentry-dead0001-agent")
	built := -1
	for i, op := range ops {
		if strings.HasPrefix(op, "NetworkCreate:") {
			built = i
			break
		}
	}
	if swept < 0 || built < 0 || swept > built {
		t.Errorf("sweep at %d, network at %d, want the sweep first: %v", swept, built, ops)
	}
}

// TestSweepRemovesTheSourceNetworkOfARunKilledMidFetch: a run killed while
// an input source is fetched leaves the step's proxy and its network, whose
// name no run id alone determines. The network carries the run's labels, so
// the next run's sweep lists it by the run's label and removes it after the
// containers.
func TestSweepRemovesTheSourceNetworkOfARunKilledMidFetch(t *testing.T) {
	dead := deadOwner(t)
	p, f := fixture(t)
	happyFake(f)
	fg := withSource(t, &p, f, map[string]string{"README.md": "# r\n"}, nil)
	// What the docker host holds at the moment of the kill: the networks
	// the run had made while its fetch step ran.
	var atKill []dockerx.Labeled
	before := fg.Before
	fg.Before = func(r dockerx.RunSpec) {
		before(r)
		atKill = f.NetworkState()
	}
	if _, err := Run(context.Background(), f, p); err != nil {
		t.Fatalf("Run: %v", err)
	}
	src := sourceNetworkName("cafe0000", "repo")
	if !slices.ContainsFunc(atKill, func(n dockerx.Labeled) bool { return n.Name == src && n.Labels[runLabel] == "cafe0000" }) {
		t.Fatalf("the fetch step's network is not labelled with its run: %v", atKill)
	}

	// The process died there: its proxy, detached, outlived it.
	host := &dockerx.Fake{
		Containers: []dockerx.Labeled{{Name: containerName("cafe0000", "source-proxy-repo"), Labels: withRun(dead, "cafe0000")}},
		Networks:   atKill,
	}
	SweepAbandoned(context.Background(), host, nil)
	ops := host.Ops()
	proxyGone, netGone := slices.Index(ops, "RemoveForce:"+containerName("cafe0000", "source-proxy-repo")), slices.Index(ops, "NetworkRemove:"+src)
	if proxyGone < 0 || netGone < 0 || netGone < proxyGone {
		t.Fatalf("want the proxy removed, then its network: %v", ops)
	}
	for _, n := range host.NetworkState() {
		if n.Labels[runLabel] == "cafe0000" {
			t.Errorf("the dead run's network %s is still there", n.Name)
		}
	}
}
