package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage/messenger"
)

// Signal's account is held by signal-cli, in a container of its own beside
// the messenger role (messenger.Kind.Sidecar). An account of it has, on the
// account's internal network:
//
//   - the relay, the runner image's TLS router, the one container with a leg
//     out, which passes a connection whose handshake names one of Signal's
//     hosts to that host and refuses every other, resolving each name itself
//     and dialling only public addresses. signal-cli takes no HTTP proxy, so
//     it is not given one: its container's host entries send each of
//     Signal's names to the router's address, and it still checks Signal's
//     own certificate end to end;
//   - signal-cli's daemon, from the pinned image, as its own user, on a
//     read-only root with a scratch for the library its native build
//     unpacks. It holds the linked device's keys on a volume of this
//     account's own, which no other container mounts, and serves JSON-RPC on
//     a socket in a second, short-lived volume it shares with the role;
//   - the role, which has no network and no volume but that socket's.
//
// When the daemon ends, the role's link is closed, so the supervisor starts
// the account again from the top.

// signalSocketDir is where the socket volume is mounted in both containers.
const signalSocketDir = "/run/signal-cli"

// signalStateDir is where signal-cli keeps its account, in its image.
const signalStateDir = "/var/lib/signal-cli"

// signalScratch is the daemon's scratch: executable, since the native build
// writes libsignal's library there and loads it.
const signalScratch = "/tmp:exec,size=256m,mode=1777"

type signalDaemon struct {
	id, net, relayName string
	hosts              []string
	labels             map[string]string
	lim                policy.Limits
	docker             policy.DockerPolicy
	undo               *[]func(context.Context)
}

// signalRun is a started daemon.
type signalRun struct {
	account   string
	runVolume string
	runtime   string
	// gone is closed when the daemon's container ends.
	gone <-chan struct{}
}

// hostEntries are the host entries that send each of hosts' names to addr.
func hostEntries(hosts []string, addr string) []string {
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		name, _, err := net.SplitHostPort(h)
		if err != nil {
			name = h
		}
		out = append(out, name+":"+addr)
	}
	return out
}

// signalDaemonSpec is signal-cli's container: the pinned image, its own
// user, every capability dropped, a read-only root and no network but the
// account's internal one.
func signalDaemonSpec(name string, p MessengerParams, sd signalDaemon, relayAddr string, argv []string, mounts []dockerx.Mount) dockerx.RunSpec {
	s := readOnlyRoot(hardened(dockerx.RunSpec{
		Name: name, Image: p.SignalImage, Network: sd.net, Labels: sd.labels, Argv: argv,
		ExtraHosts: hostEntries(sd.hosts, relayAddr), Mounts: mounts, NoLog: true,
	}, sd.lim), signalScratch)
	if relayAddr == "" {
		s.ExtraHosts = nil
	}
	s.Runtime = sd.docker.Runtime
	return s
}

// startSignalDaemon starts signal-cli's daemon for p and registers what to
// undo. The account's volume is made when it is not there.
func startSignalDaemon(ctx context.Context, d dockerx.Client, p MessengerParams, sd signalDaemon) (*signalRun, error) {
	if p.SignalImage == "" || p.SignalVolume == "" {
		return nil, errors.New("a Signal account needs signal-cli's image and its volume")
	}
	account := strings.TrimSpace(p.Token)
	if account == "" {
		return nil, errors.New("the Signal account has no id")
	}
	if err := ensureSignalImage(ctx, d, p.SignalImage); err != nil {
		return nil, err
	}
	relayIP, err := d.ContainerIP(ctx, sd.relayName, sd.net)
	if err != nil || relayIP == "" {
		return nil, fmt.Errorf("the messenger relay's address on its network: %v", err)
	}
	if err := d.VolumeCreate(ctx, p.SignalVolume, p.VolumeLabels); err != nil {
		return nil, fmt.Errorf("make the volume %s: %w", p.SignalVolume, err)
	}
	runVolume := "agentry-" + sd.id + "-signal-run"
	if err := d.VolumeCreate(ctx, runVolume, sd.labels); err != nil {
		return nil, fmt.Errorf("make the socket's volume: %w", err)
	}
	*sd.undo = append(*sd.undo, func(c context.Context) { _ = d.VolumeRemove(c, runVolume) })
	name := containerName(sd.id, "signal-cli")
	spec := signalDaemonSpec(name, p, sd, relayIP, []string{"daemon", "--socket=" + signalSocketDir + "/socket", "--no-receive-stdout"}, []dockerx.Mount{
		{Source: p.SignalVolume, Target: signalStateDir},
		{Source: runVolume, Target: signalSocketDir},
	})
	rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	gone := make(chan struct{})
	logw := p.Log
	if logw == nil {
		logw = io.Discard
	}
	go func() {
		defer close(gone)
		_, err := dockerx.RunForegroundUnder(rctx, d, spec, "signal-cli", nil, io.Discard, logw)
		if err != nil && rctx.Err() == nil {
			_, _ = fmt.Fprintf(logw, "signal-cli ended: %v\n", err)
		}
	}()
	*sd.undo = append(*sd.undo, func(c context.Context) {
		// SIGTERM: the daemon closes its store and exits.
		_ = d.Stop(c, name, 10)
		_ = d.RemoveForce(c, name)
		cancel()
		select {
		case <-gone:
		case <-time.After(15 * time.Second):
		}
	})
	return &signalRun{account: account, runVolume: runVolume, runtime: sd.docker.Runtime, gone: gone}, nil
}

// roleSpec is base as the role of a Signal account: no network, the socket's
// volume and signal-cli's own uid, which alone may open the socket.
func (sr *signalRun) roleSpec(base dockerx.RunSpec, name, image string, _ policy.Limits) dockerx.RunSpec {
	base.Name, base.Image = name, image
	base.Network, base.Alias, base.ExtraHosts = "none", "", nil
	base.Argv = []string{"messenger", "--signal-socket", messenger.SignalSocket}
	base.User = "10001:10001"
	base.Mounts = []dockerx.Mount{{Source: sr.runVolume, Target: signalSocketDir}}
	base.Runtime = sr.runtime
	return base
}

// SignalRun is one signal-cli command run to its end, with the network of
// the account's relay: linking a device, asking for the accounts a volume
// holds, sending a test message.
type SignalRun struct {
	// Params carry the runner image, the signal-cli image and volume, the
	// policy and the kind.
	Params MessengerParams
	// Argv follows signal-cli's own options (its --config is the image's).
	Argv []string
	// Stdin, when set, is the command's standard input.
	Stdin io.Reader
	// Online lets the command reach Signal's hosts through the relay; off, it
	// has no network at all.
	Online bool
	// OnLine, when set, gets each line of the command's standard output as
	// it is written.
	OnLine func(string)
}

// RunSignal runs r and answers what the command wrote to standard output,
// its standard error and its exit code. Every container it starts is removed,
// with the network, whatever the outcome; the account's volume stays.
func RunSignal(ctx context.Context, d dockerx.Client, r SignalRun) (stdout, stderr string, code int, err error) {
	p := r.Params
	if p.SignalImage == "" || p.SignalVolume == "" {
		return "", "", 0, errors.New("a Signal command needs signal-cli's image and its volume")
	}
	if p.Log == nil {
		p.Log = io.Discard
	}
	if err := ensureSignalImage(ctx, d, p.SignalImage); err != nil {
		return "", "", 0, err
	}
	id, err := NewRunID()
	if err != nil {
		return "", "", 0, err
	}
	labels := runLabels(id)
	lim := policy.Limits{}.WithDefaults()
	var docker policy.DockerPolicy
	if p.Policy != nil {
		docker = p.Policy.Docker
		lim = docker.Limits.WithDefaults()
	}
	var undo []func(context.Context)
	defer func() {
		keep := context.WithoutCancel(ctx)
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i](keep)
		}
	}()
	if err := d.VolumeCreate(ctx, p.SignalVolume, p.VolumeLabels); err != nil {
		return "", "", 0, fmt.Errorf("make the volume %s: %w", p.SignalVolume, err)
	}
	name := containerName(id, "signal-cli-run")
	sd := signalDaemon{id: id, hosts: p.Kind.Hosts, labels: labels, lim: lim, docker: docker, undo: &undo}
	relayAddr := ""
	if r.Online {
		netName := "agentry-" + id + "-msg"
		if err := d.NetworkCreate(ctx, netName, true, labels); err != nil {
			return "", "", 0, fmt.Errorf("create the Signal command's network: %w", err)
		}
		undo = append(undo, func(c context.Context) { _ = d.NetworkRemove(c, netName) })
		relayName := containerName(id, "messenger-relay")
		if _, _, err := startMessengerRelay(ctx, d, p, relaySpec{
			id: id, net: netName, name: relayName, hosts: p.Kind.Hosts, labels: labels, lim: lim, docker: docker, tlsRoute: true,
		}, &undo); err != nil {
			return "", "", 0, err
		}
		if relayAddr, err = d.ContainerIP(ctx, relayName, netName); err != nil || relayAddr == "" {
			return "", "", 0, fmt.Errorf("the messenger relay's address on its network: %v", err)
		}
		sd.net = netName
	}
	spec := signalDaemonSpec(name, p, sd, relayAddr, r.Argv, []dockerx.Mount{{Source: p.SignalVolume, Target: signalStateDir}})
	spec.NoLog = true
	spec.Interactive = r.Stdin != nil
	if !r.Online {
		spec.Network = "none"
	}
	undo = append(undo, func(c context.Context) { _ = d.RemoveForce(c, name) })
	var out, errOut bytes.Buffer
	var w io.Writer = &out
	if r.OnLine != nil {
		w = io.MultiWriter(&out, &lineWriter{fn: r.OnLine})
	}
	code, err = dockerx.RunForegroundUnder(ctx, d, spec, "signal-cli", r.Stdin, w, &errOut)
	return out.String(), errOut.String(), code, err
}

// lineWriter gives each complete line written to it to fn.
type lineWriter struct {
	fn  func(string)
	buf bytes.Buffer
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.buf.Write(b)
	for {
		line, err := w.buf.ReadString('\n')
		if err != nil {
			w.buf.WriteString(line)
			break
		}
		w.fn(strings.TrimRight(line, "\r\n"))
	}
	if w.buf.Len() > 64<<10 {
		w.buf.Reset()
	}
	return len(b), nil
}

// ensureSignalImage pulls signal-cli's image, by the digest it is pinned to,
// when the engine does not have it.
func ensureSignalImage(ctx context.Context, d dockerx.Client, ref string) error {
	ok, err := d.ImageExists(ctx, ref)
	if err != nil || ok {
		return err
	}
	if err := d.Pull(ctx, ref); err != nil {
		return fmt.Errorf("pull signal-cli's image: %w", err)
	}
	return nil
}

// signalLinkWait bounds how long linking waits for the person to scan the
// code: the link request signal-cli makes lapses on its own after a few
// minutes.
const signalLinkWait = 5 * time.Minute

// LinkSignal links a new device to the person's Signal account, on p's
// volume: signal-cli prints a link whose code the person scans from Signal's
// own app (Settings, Linked devices), onURI is called with it, and the
// command ends when the phone has approved. It answers the account the
// volume then holds. signal-cli reaches Signal's hosts through the account's
// relay alone, and nothing else is mounted.
func LinkSignal(ctx context.Context, d dockerx.Client, p MessengerParams, deviceName string, onURI func(uri string)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, signalLinkWait)
	defer cancel()
	linked := false
	_, errText, code, err := RunSignal(ctx, d, SignalRun{
		Params: p, Argv: []string{"link", "-n", deviceName}, Online: true,
		OnLine: func(line string) {
			if strings.HasPrefix(line, "sgnl://") && onURI != nil {
				onURI(line)
			}
			if strings.HasPrefix(line, "Associated with:") {
				linked = true
			}
		},
	})
	switch {
	case ctx.Err() != nil:
		return "", errors.New("no one scanned the code in time: run the command again for a new one")
	case err != nil:
		return "", err
	case code != 0:
		return "", fmt.Errorf("signal-cli could not link a device (exit %d): %s", code, lastLine(errText))
	case !linked:
		return "", errors.New("signal-cli ended without linking a device")
	}
	return SignalAccount(ctx, d, p)
}

// SignalAccount is the account p's volume holds: the number signal-cli names
// it by, or the account's id when it has none. A volume that holds none, or
// several, is an error.
func SignalAccount(ctx context.Context, d dockerx.Client, p MessengerParams) (string, error) {
	out, errText, code, err := RunSignal(ctx, d, SignalRun{Params: p, Argv: []string{"--output=json", "listAccounts"}})
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("signal-cli could not list its accounts (exit %d): %s", code, lastLine(errText))
	}
	return parseSignalAccounts(out)
}

// parseSignalAccounts reads listAccounts' JSON: an array of accounts, each
// with a number, or an id when the account has none.
func parseSignalAccounts(out string) (string, error) {
	var accts []struct {
		Number string `json:"number"`
		UUID   string `json:"uuid"`
		ACI    string `json:"aci"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &accts); err != nil {
		return "", fmt.Errorf("signal-cli's list of accounts is not what Agentry reads: %w", err)
	}
	var names []string
	for _, a := range accts {
		switch {
		case a.Number != "":
			names = append(names, a.Number)
		case a.ACI != "":
			names = append(names, a.ACI)
		case a.UUID != "":
			names = append(names, a.UUID)
		}
	}
	switch len(names) {
	case 0:
		return "", errors.New("the linked device is not in signal-cli's store")
	case 1:
		return names[0], nil
	}
	return "", errors.New("signal-cli's store holds more than one account")
}

// lastLine is the last non-empty line of text, trimmed and bounded: what a
// failed command said last.
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	l := strings.TrimSpace(lines[len(lines)-1])
	if len(l) > 200 {
		l = l[:200]
	}
	if l == "" {
		return "no message"
	}
	return l
}
