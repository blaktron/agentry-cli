package engine

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/blaktron/agentry-cli/runnerimage/sockfilter"

	"github.com/blaktron/agentry-cli/pkg/runner/browser"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// Container hardening. Every container the engine starts for a run drops
// every capability, cannot gain privileges through a setuid binary, and is
// bounded in memory, CPUs and processes by the policy's docker.limits. The
// proxy and the probe are the runner's own binary and write nothing, so
// their root is read-only; the agent's is read-only when its adapter says
// where the harness writes instead. The gateway keeps a writable root: it
// is a vendor image, and what it writes is its own business. The tool and
// server containers the gateway launches are not ours to shape: it gives
// them no-new-privileges itself, and the limits pass through its --cpus
// and --memory flags.

// limits is the run's per-container bounds, defaults filled in.
func (p Params) limits() policy.Limits {
	if p.Policy == nil {
		return policy.Limits{}.WithDefaults()
	}
	return p.Policy.Docker.Limits.WithDefaults()
}

// exitWords is how the agent container's exit code reads: a container the
// runner did not stop itself (ctx), and that was killed, says what most
// likely killed it.
func (p Params) exitWords(ctx context.Context, code int) string {
	if code == dockerx.ExitKilled && ctx.Err() == nil {
		return fmt.Sprintf("agent exited %d: it was killed, most likely for passing its memory limit of %s (docker.limits.memory in the policy)", code, p.limits().Memory)
	}
	return fmt.Sprintf("agent exited %d", code)
}

// hardened is spec with the posture every run container takes.
func hardened(s dockerx.RunSpec, lim policy.Limits) dockerx.RunSpec {
	return s.WithPosture(lim.Memory, lim.CPUs, lim.Pids)
}

// hardenedAgent is the agent container's spec with the posture, and its
// root read-only when the adapter says where the harness writes; the exec
// path and the interactive session share it.
func hardenedAgent(s dockerx.RunSpec, p Params) dockerx.RunSpec {
	s = hardened(s, p.limits())
	if a := p.Plan.Harness.Agent; a.ReadOnlyRoot {
		s = readOnlyRoot(s, a.Tmpfs...)
	}
	return s
}

// readOnlyRoot is spec with a read-only root and tmpfs as its scratch.
func readOnlyRoot(s dockerx.RunSpec, tmpfs ...string) dockerx.RunSpec {
	s.ReadOnly = true
	s.Tmpfs = tmpfs
	return s
}

// gatewayLimitArgs are the flags that bound the containers the gateway
// launches, the same bounds as the run's own.
func gatewayLimitArgs(lim policy.Limits) []string {
	return []string{"--cpus", strconv.Itoa(lim.CPUs), "--memory", lim.Memory}
}

// enforcedAtStart is the receipt's enforcement map as a run or a session
// opens: the plan's lines, the exec packages' versions, the containers'
// posture, and the run's own knowledge and decode lines. One function for
// both paths, so a line added to one is on the other.
func enforcedAtStart(p Params) map[string]string {
	e := withContainers(enforcedWithPackages(p.Plan.Enforcement, p.ExecPackages), p)
	e = withKnowledge(e, p.Knowledge, p.Plan.Capabilities.ExecCommands)
	e = withVoice(e, p.Voice, p.Plan.Capabilities.ExecCommands)
	if c := p.Plan.Capabilities.Coder; c != nil && c.Commands {
		// The Coding agent's programs are any program, in the same container.
		for _, k := range []string{"knowledge", "voice"} {
			if l, ok := e[k]; ok {
				e[k] = l + "; the Coding agent's programs run in that container and can read it too, and with its open egress on can send it anywhere"
			}
		}
	}
	e = withReportTheme(e, p.Plan.Tools, p.ReportTheme)
	e = withDecoded(e, p.Decoded)
	// A caller's line never replaces one the engine states itself.
	for k, v := range p.Enforced {
		if _, set := e[k]; !set {
			e[k] = v
		}
	}
	return e
}

// launchedLine is the containers line's part for the tool and MCP server
// containers the gateway launches. Where the run's docker filter runs it sets
// their capabilities (sockfilter's capabilities); without it (a platform
// the filter does not run on) they keep what the gateway leaves them.
func launchedLine(filtered bool) string {
	if !filtered {
		return "; the tool and MCP server containers the gateway launches get the same memory and cpus through its flags and the no-new-privileges its documentation gives them, their capabilities and root as it leaves them"
	}
	return "; the tool and MCP server containers the gateway launches get the same memory and cpus through its flags and the no-new-privileges its documentation gives them, " +
		"and through this run's docker filter the run's pids bound and every capability dropped, a class keeping only its own: " +
		"the runner's tools servers " + strings.Join(sockfilter.ToolsCapabilities(), ", ") +
		"; a declared MCP server " + strings.Join(sockfilter.ServerReadCapabilities(), ", ") + " to read its package, and " +
		strings.Join(sockfilter.ServerWriteCapabilities(), ", ") + " too where it writes a folder of the run's; a relay none; their root as their image leaves it"
}

// withContainers adds the receipt's line for the posture above, naming
// what this run's containers were given and the two exceptions.
func withContainers(enforced map[string]string, p Params) map[string]string {
	lim := p.limits()
	out := maps.Clone(enforced)
	if out == nil {
		out = map[string]string{}
	}
	out["daemon"] = daemonLine(nil)
	containers := []string{"the llm proxy", "the gateway", "the probe"}
	readOnly := []string{"the llm proxy", "the probe"}
	switch {
	case p.Plan.Harness.Host != nil:
		// The harness is a host process: there is no agent container.
	case p.Plan.Harness.Agent.ReadOnlyRoot:
		containers = append(containers, "the agent")
		var paths []string
		for _, t := range p.Plan.Harness.Agent.Tmpfs {
			path, _, _ := strings.Cut(t, ":")
			paths = append(paths, path)
		}
		readOnly = append(readOnly, "the agent (tmpfs "+strings.Join(paths, ", ")+")")
	default:
		containers = append(containers, "the agent")
	}
	if spec.HasPackageServers(p.Plan.MCPServers) {
		containers = append(containers, "the MCP server installer")
	}
	if p.Plan.Browser != nil {
		containers = append(containers, "the browse proxy")
		readOnly = append(readOnly, "the browse proxy (tmpfs /tmp)")
	}
	if p.Plan.Browser.Hubbed() {
		containers = append(containers, "the browser server")
		readOnly = append(readOnly, "the browser server (tmpfs "+browser.Home+", /tmp)")
	}
	hostLink := ""
	if p.Plan.HostLink != nil {
		// The host link is one of the gateway's containers (below); it
		// runs as the person's uid, its sign-ins read-only, and reaches
		// nothing but its relays.
		hostLink = "; the host link (" + p.Plan.HostLink.Image + ") is one of those the gateway launches, run as the invoking user with no network but one relay a target host"
	}
	line := strings.Join(containers, ", ") +
		fmt.Sprintf(": all capabilities dropped, no-new-privileges, memory %s, cpus %d, pids %d", lim.Memory, lim.CPUs, lim.Pids) +
		"; the gateway keeps DAC_READ_SEARCH alone, to read the run's secrets file" +
		"; read-only root: " + strings.Join(readOnly, ", ")
	if p.Plan.Conversational() || p.Plan.Harness.Resume != nil {
		line += "; the session store's one-shot chown keeps CHOWN alone"
	}
	if spec.SharesAny(p.Plan.MCPServers) {
		line += "; the share outbox's one-shot, run only when a container saved there what the person cannot read or remove, keeps CHOWN, DAC_READ_SEARCH and FOWNER alone, on no network, given the outbox alone, with a read-only root"
	}
	browserLine := ""
	if p.Plan.Browser.Hubbed() {
		seccomp := "with the seccomp profile that lets Chromium's own sandbox run (moby's default plus clone, unshare, setns and chroot)"
		if p.Plan.Runtime() != "" {
			seccomp = "under " + p.Plan.Runtime() + " with Docker's default seccomp profile"
		}
		browserLine = "; the browser server (" + p.Plan.Browser.Image + ") is started by the runner, not the gateway, run as the invoking user with no capability, a read-only root (tmpfs " + browser.Home + ", /tmp), no key, share or data volume, on an internal network that only the browse proxy and the tools server share, " + seccomp
	}
	if p.Plan.GatewayBrowser() != nil {
		// The browser server is one of the gateway's containers, held by
		// the docker filter to its class.
		seccomp := "with the seccomp profile that lets Chromium's own sandbox run (moby's default plus clone, unshare, setns and chroot)"
		if p.Plan.Runtime() != "" {
			seccomp = "under " + p.Plan.Runtime() + " with Docker's default seccomp profile"
		}
		browserLine = "; the browser server (" + p.Plan.Browser.Image + ") is one of those the gateway launches, run as the invoking user with no capability, a read-only root (tmpfs " + browser.Home + ", /tmp) and no network but one relay to the browse proxy, " + seccomp
	}
	line += launchedLine(filterSupported) + hostLink + browserLine
	out["containers"] = line
	if p.Plan.Runtime() != "" {
		out["runtime"] = runtimeLine(p)
	}
	return out
}

// proxySandboxed says whether the run's llm-proxy runs under the plan's
// runtime: only with the host's name servers to read, and never for a
// host-run harness, whose proxy publishes ports to the host.
func proxySandboxed(plan *spec.Plan) bool {
	return len(plan.SandboxResolvers()) > 0 && plan.Harness.Host == nil
}

// relaysSandboxed says whether the run's relays run under its runtime:
// the docker filter gives it to them, with the run's resolv.conf, where
// it runs and the host's name servers are named.
func relaysSandboxed(plan *spec.Plan) bool {
	return filterSupported && relaysNeeded(plan) && len(plan.SandboxResolvers()) > 0
}

// gatewaySandboxed says whether the gateway runs under
// docker.gatewayRuntime: only through the docker filter, whose socket is
// the one the registration's --host-uds=open opens. Where the filter does
// not run the gateway holds the daemon's own socket, and no sandbox is
// claimed for it.
func gatewaySandboxed(plan *spec.Plan) bool {
	return filterSupported && plan.GatewayRuntime() != ""
}

// runtimeLine is the receipt's account of the policy's runtime: which of
// the run's container classes it holds, and why each other one takes the
// daemon's default. It is written at run time, not read from the plan,
// because two of its facts are the run's: whether the filter that gives
// the gateway's containers the runtime runs here, and what the run starts.
func runtimeLine(p Params) string {
	rt := p.Plan.Runtime()
	servers := spec.HasPackageServers(p.Plan.MCPServers)
	rs := p.Plan.SandboxResolvers()
	eng := p.engine()
	podman := eng.Kind == dockerx.KindPodman
	// On podman every container the gateway creates goes through an API
	// service of the run's own with rt as its default (podmanservice.go),
	// where the CLI serves the filter (a run under a runtime is refused on
	// podman otherwise), so the relays are under it whether or not the
	// host's name servers are named.
	viaService := podman && filterSupported && (p.place == nil || p.place.inProcess)
	engineCLI := dockerx.KindDocker
	if podman {
		engineCLI = dockerx.KindPodman
	}
	var under []string
	if p.Plan.Harness.Host == nil {
		under = append(under, "the agent container (the QuickAgent's code)")
		if storeOwner(p) != "" {
			under = append(under, "the session store's one-shot")
		}
	}
	if servers {
		under = append(under, "the MCP server installer")
	}
	under = append(under, "the gateway's health probe")
	if proxySandboxed(p.Plan) {
		under = append(under, "the llm-proxy (on an egress network of the run's own, joined at create)")
	}
	line := rt + ": created with " + engineCLI + " --runtime " + rt + ", each checked by reading the runtime the engine gave it back before it starts: " + strings.Join(under, ", ") +
		" (each finds the containers it talks to through /etc/hosts, since a sandboxed network stack does not reach the engine's embedded DNS)"
	if gatewaySandboxed(p.Plan) {
		line += "; the gateway is created with " + engineCLI + " --runtime " + p.Plan.GatewayRuntime() + " (docker.gatewayRuntime), which opens the bind-mounted socket of the run's docker filter"
		if p.Plan.Capabilities.Desktop != nil {
			line += ", and so are the desktop link's entries, which the gateway launches and the filter gives that runtime, since they open the relay's socket in the run's volume, a host socket to a sandbox; the relay that makes that socket runs on the daemon's default runtime, because a socket a sandbox makes on a host-backed folder stays inside it"
		}
	}
	launched, is, takes := "the tools server", "is", "takes"
	if servers {
		launched, is, takes = "the tools server and the declared MCP servers", "are", "take"
	}
	switch {
	case viaService:
		line += "; " + launched + ", which the gateway launches, " + is + " created through a podman API service of the run's own started with --runtime " + rt +
			", whose default every container made through it takes, and the run's docker filter reads each one's runtime back natively and refuses a mismatch" +
			" (a server's relay links become /etc/hosts entries at the relay's address, since podman takes no link)"
	case filterSupported:
		line += "; " + launched + ", which the gateway launches, " + is + " given " + rt + " by the run's docker filter, which reads each one's runtime back and refuses a mismatch" +
			" (a server's relay links pinned into its /etc/hosts at the relay's address)"
	}
	if filterSupported {
		if rs := p.Plan.WebResolvers(); len(rs) > 0 {
			// The tools server that reaches past the host does so by
			// name: it resolves through the host's servers.
			line += "; " + pastHostServer(p.Plan) + " resolves host names through " + strings.Join(rs, ", ") + " (docker.resolvers), from a resolv.conf of the run's own"
		}
	} else {
		line += "; " + launched + ", which the gateway launches, " + takes + " the daemon's default: the docker filter that sets the runtime does not run on this platform"
	}
	if p.Plan.Harness.Host != nil {
		line += "; the harness is a host process, under no container runtime at all"
	}
	// The classes that resolve host names read the host's own name servers
	// under the runtime.
	var named []string
	if proxySandboxed(p.Plan) {
		named = append(named, "the llm-proxy")
	}
	if servers && len(rs) > 0 {
		named = append(named, "the MCP server install proxy")
	}
	if relaysSandboxed(p.Plan) {
		named = append(named, "the relays (which the filter gives "+rt+")")
	}
	if viaService && relaysNeeded(p.Plan) && !relaysSandboxed(p.Plan) {
		line += "; the relays run under " + rt + " through the run's podman API service too, resolving their declared hosts through podman's own name server on the network, and each is given the sysctl that lets it bind 443 as a plain user (net.ipv4.ip_unprivileged_port_start=0)"
	}
	if eng.SandboxUnlabelled(rt) {
		line += "; on this SELinux host each container under " + rt + " runs with its SELinux label disabled, which gVisor requires under podman: the runtime's isolation stands in for the label's"
	}
	if len(named) > 0 {
		// One class takes the singular, several an "each".
		verb, each := " resolve", "each "
		if len(named) == 1 {
			verb, each = " resolves", ""
		}
		line += "; " + joinAnd(named) + verb + " host names through " + strings.Join(rs, ", ") +
			" (docker.resolvers), from a resolv.conf of the run's own bound read-only in place of docker's, " + each + "created with every network it joins"
	}
	var gaps []string
	if !filterSupported {
		gaps = append(gaps, launched+" (the docker filter does not run here)")
	}
	switch {
	case proxySandboxed(p.Plan):
	case len(rs) > 0:
		gaps = append(gaps, "the llm-proxy (it publishes ports to the host-run harness)")
	default:
		gaps = append(gaps, "the llm-proxy (it resolves the model endpoint through docker's embedded DNS, which "+rt+" does not reach, and docker.resolvers names no server)")
	}
	if servers && len(rs) == 0 {
		gaps = append(gaps, "the MCP server install proxy (it resolves the registry the same way)")
	}
	switch {
	case !relaysNeeded(p.Plan) || relaysSandboxed(p.Plan) || viaService:
	case len(rs) == 0:
		gaps = append(gaps, "the relays (each resolves its declared host through docker's embedded DNS, which "+rt+" does not reach)")
	default:
		gaps = append(gaps, "the relays (the docker filter that gives them "+rt+" does not run here)")
	}
	switch {
	case gatewaySandboxed(p.Plan):
	case p.Plan.GatewayRuntime() != "":
		gaps = append(gaps, "the gateway (it holds the daemon's own socket where the docker filter does not run, so docker.gatewayRuntime is not applied)")
	default:
		gaps = append(gaps, "the gateway (it reaches the daemon through a host Unix socket, which "+rt+" does not open; docker.gatewayRuntime names no registration with --host-uds=open)")
	}
	if p.Plan.Browser != nil {
		// Started by the engine, not the gateway, for every browser
		// run: it resolves the browser's names itself.
		gaps = append(gaps, "the browse proxy (it resolves every name the browser asks for through docker's embedded DNS, which "+rt+" does not reach; it holds no secret and runs none of the run's code)")
	}
	if len(gaps) == 0 {
		return line + "; no container class of the run is on the daemon's default runtime"
	}
	return line + "; on the daemon's default runtime, as measured under " + rt + ": " + strings.Join(gaps, ", ")
}

// joinAnd lists items for a sentence: "a", "a and b", "a, b and c".
func joinAnd(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// storeOwner is the user the run's session store is given to before the
// harness starts: an interactive session's, or a resumable autonomous
// harness's; empty when the run keeps no store or gives it to no one.
func storeOwner(p Params) string {
	if p.Plan.Conversational() {
		if s := p.Plan.Harness.Session; s != nil {
			return s.StoreOwner
		}
		return ""
	}
	if r := p.Plan.Harness.Resume; r != nil {
		return r.StoreOwner
	}
	return ""
}
