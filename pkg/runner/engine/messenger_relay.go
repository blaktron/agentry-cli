package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// relaySpec is what a messenger account's relay needs.
type relaySpec struct {
	id, net, name string
	hosts         []string
	labels        map[string]string
	lim           policy.Limits
	docker        policy.DockerPolicy
	// tlsRoute makes it a TLS router on port 443 rather than a CONNECT
	// proxy: for a program that cannot be given a proxy and reaches the
	// hosts by name, which its container's host entries send to the router.
	tlsRoute bool
}

// signalRelayPort is the port a TLS router listens on: the one a program
// reaching a host by name dials.
const signalRelayPort = 443

// startMessengerRelay starts the account's relay on its network, with the
// one leg out, and registers what to undo. It returns the relay's name and
// whether it runs sandboxed.
func startMessengerRelay(ctx context.Context, d dockerx.Client, p MessengerParams, rs relaySpec, undo *[]func(context.Context)) (string, bool, error) {
	argv := []string{"proxy", "--allow", strings.Join(rs.hosts, ","), "--public-only", "--addr", fmt.Sprintf(":%d", spec.ProxyPort)}
	if rs.tlsRoute {
		argv = []string{"proxy", "--allow", strings.Join(rs.hosts, ","), "--public-only", "--tls-route", "--addr", fmt.Sprintf(":%d", signalRelayPort)}
	}
	relay := readOnlyRoot(hardened(dockerx.RunSpec{
		Name: rs.name, Image: p.Image, Network: rs.net, Alias: messengerRelayAlias, Labels: rs.labels, Argv: argv,
	}, rs.lim), "/tmp")
	if rs.tlsRoute {
		// Port 443 is below the unprivileged range.
		relay.CapAdd = []string{"NET_BIND_SERVICE"}
	}
	// Under the runtime where the host's name servers are known: its leg out
	// a network of its own joined at create, and a resolv.conf naming them.
	sandboxed := false
	if rs.docker.Runtime != "" {
		resolvers := rs.docker.Resolvers
		if len(resolvers) == 0 {
			resolvers = lookupUpstreamsForMessenger()
		}
		if len(resolvers) > 0 {
			sandboxed = true
			if err := os.MkdirAll(p.Dir, 0o700); err != nil {
				return "", false, err
			}
			resolv := filepath.Join(p.Dir, "resolv.conf")
			if err := os.WriteFile(resolv, policy.ResolvConf(resolvers), 0o644); err != nil { //nolint:gosec // read by the relay's user; names name servers alone
				return "", false, err
			}
			egress := "agentry-" + rs.id + "-msgout"
			if err := d.NetworkCreate(ctx, egress, false, rs.labels); err != nil {
				return "", false, fmt.Errorf("create the messenger relay's network out: %w", err)
			}
			*undo = append(*undo, func(c context.Context) { _ = d.NetworkRemove(c, egress) })
			relay.ExtraNetworks = []string{egress}
			relay.Runtime = rs.docker.Runtime
			relay.Mounts = append(relay.Mounts, dockerx.Mount{Source: resolv, Target: policy.ResolvConfTarget, ReadOnly: true, Relabel: true})
		}
	}
	if rs.docker.Runtime != "" && !sandboxed {
		_, _ = fmt.Fprintf(p.Log, "the messenger relay runs on the engine's default runtime, not %s: neither the policy's docker.resolvers nor this machine names a name server it could read under it; the role runs under %s\n", rs.docker.Runtime, rs.docker.Runtime)
	}
	if err := dockerx.RunDetachedUnder(ctx, d, relay, "messenger relay"); err != nil {
		return "", false, fmt.Errorf("start the messenger's relay: %w", err)
	}
	*undo = append(*undo, func(c context.Context) { _ = d.RemoveForce(c, rs.name) })
	if !sandboxed {
		if err := d.NetworkConnect(ctx, "bridge", rs.name); err != nil {
			return "", false, fmt.Errorf("connect the messenger's relay: %w", err)
		}
	}
	return rs.name, sandboxed, nil
}
