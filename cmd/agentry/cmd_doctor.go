// `agentry doctor`: the "check my setup" verb the converted agents lost
// with their doctor.sh. `setup` prepares a machine; `doctor` reports,
// without changing anything, whether a scheduled `agentry run` would get
// past its preflight — policy and model, the container engine and the
// pinned images, the registry, and for a specific ref the verified
// install, its MCP server store, its profile and every declared secret
// (the exit-11 refusal, predicted instead of met at 03:00).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/blaktron/agentry/pkg/manifest"

	"github.com/blaktron/agentry-cli/internal/version"
	"github.com/blaktron/agentry-cli/pkg/installed"
	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/gateway"
	"github.com/blaktron/agentry-cli/pkg/runner/harnessprobe"
	"github.com/blaktron/agentry-cli/pkg/runner/installdir"
	"github.com/blaktron/agentry-cli/pkg/runner/localinstall"
	"github.com/blaktron/agentry-cli/pkg/runner/localrun"
	"github.com/blaktron/agentry-cli/pkg/runner/mcpinstall"
	"github.com/blaktron/agentry-cli/pkg/runner/modelkey"
	"github.com/blaktron/agentry-cli/pkg/runner/modelsignin"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/profile"
	"github.com/blaktron/agentry-cli/pkg/runner/setup"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage"
)

// newDockerClient is swapped by tests for a dockerx.Fake.
var newDockerClient = func() dockerx.Client { return dockerx.New() }

// modelKeyPresent asks the OS keychain for a stored model key without
// returning it; a seam for tests, which have no keychain. Doctor reads
// the entry itself (modelkey.Confirm) rather than trusting the presence
// marker a settings page reads, so it never says ok about a key removed
// behind the marker's back.
var modelKeyPresent = modelkey.Confirm

// doctorHTTPTimeout bounds the registry liveness probe.
const doctorHTTPTimeout = 10 * time.Second

// doctorCheck is one line of the report.
type doctorCheck struct {
	// Name is the short check id (policy, docker, image:gateway, …).
	Name string `json:"name"`
	// Status is "ok", "warn" or "fail".
	Status string `json:"status"`
	// Detail says what was found, never a secret value.
	Detail string `json:"detail,omitempty"`
	// Remedy says what to do about a failed or warned check, in one line.
	Remedy string `json:"remedy,omitempty"`
}

// doctorReport is the whole run.
type doctorReport struct {
	Ref    string        `json:"ref,omitempty"`
	Checks []doctorCheck `json:"checks"`
}

func (r *doctorReport) add(name, status, format string, args ...any) {
	r.Checks = append(r.Checks, doctorCheck{Name: name, Status: status, Detail: fmt.Sprintf(format, args...)})
}
func (r *doctorReport) ok(name, f string, a ...any)   { r.add(name, "ok", f, a...) }
func (r *doctorReport) warn(name, f string, a ...any) { r.add(name, "warn", f, a...) }

// failFix is a failed check: every one carries the remedy beside the
// finding, so a report never ends a failure without saying what to do.
// warnFix is a warning with one.
func (r *doctorReport) failFix(name, remedy, f string, a ...any) {
	r.add(name, "fail", f, a...)
	r.Checks[len(r.Checks)-1].Remedy = remedy
}
func (r *doctorReport) warnFix(name, remedy, f string, a ...any) {
	r.add(name, "warn", f, a...)
	r.Checks[len(r.Checks)-1].Remedy = remedy
}

// Remedies said on more than one row.
const (
	remedySetup     = "run `agentry setup`"
	remedyNetwork   = "check the network connection, or pass --registry to use another registry"
	remedyLogin     = "run `agentry login`"
	remedyDocsCLI   = "download the current release from the registry's download page"
	remedyHarnessIn = "install it, or pass --adapter for another harness"
)

// Failed counts the checks a run would refuse on.
func (r *doctorReport) Failed() int {
	n := 0
	for _, c := range r.Checks {
		if c.Status == "fail" {
			n++
		}
	}
	return n
}

// doctorOpts carries the doctor command's flags.
type doctorOpts struct {
	local      string
	policyPath string
	adapter    string
}

// newDoctorCmd builds the doctor command.
func newDoctorCmd() *cobra.Command {
	var opts doctorOpts
	cmd := &cobra.Command{
		Use: "doctor [ns/name[@range]]",
		Example: `  # Is this computer ready to run QuickAgents?
  agentry doctor

  # Is it ready for this one, as JSON
  agentry doctor acme/pdf-summary --json`,
		Short: "Check that this machine (and optionally one QuickAgent) is ready to run",
		Long: "Report, without changing anything, whether `agentry run` would get past its\n" +
			"preflight on this machine: the operator policy and model, the container engine\n" +
			"(Docker Engine or podman: its version, its socket, whether it runs rootless,\n" +
			"and where a run's docker filter would run on it), the pinned\n" +
			"gateway/harness/runner images, the registry, the sign-in this computer has\n" +
			"for it, this CLI's version against the oldest the registry supports, and\n" +
			"whether the agentry on PATH is this program. With a ref\n" +
			"(or --local DIR) it also checks that QuickAgent's verified install, its\n" +
			"declared MCP servers' store, its MCP profile, and that every declared secret\n" +
			"resolves — the exit-11 refusal a scheduled run would otherwise meet.\n\n" +
			"Every failed check ends with a fix line saying what to do. Exit status 0\n" +
			"when every check passes (warnings allowed), 1 otherwise. --json prints the\n" +
			"report as JSON, each check with its name, status, detail and remedy. No\n" +
			"secret VALUE is ever printed.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := ""
			if len(args) == 1 {
				ref = args[0]
			}
			return runDoctor(cmd, ref, opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.local, "local", "", "check a local QuickAgent directory instead of a registry ref")
	f.StringVar(&opts.policyPath, "policy", "", "operator policy file (default ~/.agentry/runner/policy.yaml)")
	f.StringVar(&opts.adapter, "adapter", "", "also check this harness adapter's installation (e.g. claude)")
	return cmd
}

// runDoctor runs every check and prints the report.
func runDoctor(cmd *cobra.Command, ref string, opts doctorOpts) error {
	if ref != "" && opts.local != "" {
		return errors.New("pass either ns/name[@range] or --local DIR, not both")
	}
	home, err := runnerHome()
	if err != nil {
		return err
	}
	rep := &doctorReport{Ref: ref}
	if opts.local != "" {
		rep.Ref = "local:" + opts.local
	}

	// 1. Policy + model: the file setup writes; never created here.
	policyPath := opts.policyPath
	if policyPath == "" {
		if policyPath, err = policy.DefaultPath(); err != nil {
			return err
		}
	}
	pol := doctorPolicy(rep, policyPath)

	// 2. Docker + images (only the ones this run would need).
	docker := newDockerClient()
	var m *manifest.Manifest
	var meta *installdir.Meta
	var installDir string
	if pol != nil && (ref != "" || opts.local != "") {
		m, meta, installDir = doctorAgent(cmd, rep, home, ref, opts.local)
	}
	doctorDocker(cmd.Context(), rep, docker, pol, m)
	doctorHarness(cmd.Context(), rep, pol, opts.adapter)

	// 3. Registry reachability (always: a scheduled run resolves its ref
	// there unless the install is already cached).
	doctorRegistry(cmd.Context(), rep)
	doctorPath(rep)
	// The person's computer, as a run that uses it finds it.
	doctorDesktop(rep, home, m)

	// 4. The agent's declared commands against the catalog (a located
	// manifest is enough), then its store, profile and secrets.
	if pol != nil && m != nil {
		doctorExecCatalog(rep, pol, m)
	}
	if pol != nil && m != nil && meta != nil {
		doctorAgentState(rep, home, pol, m, meta, installDir)
	}

	if flags.jsonOut {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		printDoctorReport(cmd.OutOrStdout(), rep)
	}
	if n := rep.Failed(); n > 0 {
		failed := engine.Classify(engine.ExitCLI, fmt.Errorf("doctor: %d check(s) failed", n))
		if flags.jsonOut {
			return failed
		}
		// The text report has said it; the exit status says it again.
		return &reportedError{err: failed}
	}
	return nil
}

// doctorRunHarness reports the harness a run takes when it names none: the
// container harness the policy chooses, or the vendor's for a model paid by
// a model sign-in. A model the chosen harness does not reach fails here,
// before a run finds out.
func doctorRunHarness(rep *doctorReport, pol *policy.Policy) {
	chosen, runsOn := pol.RunContainerHarness(), adapter.DefaultFor(pol)
	switch {
	case runsOn != chosen:
		rep.ok("harness", "%s (the model is paid by %s, which runs on its vendor's harness; containerHarness is %s)", runsOn,
			policy.SignInSentence(policy.KeyKind(pol.Harness[adapter.DefaultName], pol.Model)), chosen)
	case chosen == adapter.AgentryHarnessAdapterName:
		if err := adapter.AgentryHarnessReaches(pol.Model); err != nil {
			rep.failFix("harness", "run `agentry harness use "+adapter.DefaultName+"`, or choose another model with `agentry setup`", "%s: %v", chosen, err)
			return
		}
		rep.ok("harness", "%s (the harness built into the runner; `agentry harness use %s` goes back to the default)", chosen, adapter.DefaultName)
	default:
		rep.ok("harness", "%s (Docker Agent, the default; `agentry harness use %s` chooses the harness built into the runner)", chosen, adapter.AgentryHarnessAdapterName)
	}
}

// doctorOverseer reports the Agentry harness's overseer: the saved model, or
// the reason the harness cannot use it. Nothing is reported for a policy with
// none.
func doctorOverseer(rep *doctorReport, pol *policy.Policy) {
	o := overseerOf(pol)
	if o == nil {
		return
	}
	if err := adapter.CheckOverseer(pol); err != nil {
		rep.failFix("overseer", "choose another saved model with `agentry harness overseer <saved-model>`, or turn it off with `agentry harness overseer off`", "%s: %v", o.Model, err)
		return
	}
	if !o.Active {
		rep.warn("overseer", "%s is set, but the Agentry harness is not the one chosen (%s): runs do not use it", o.Model, pol.RunContainerHarness())
		return
	}
	rep.ok("overseer", "%s, for %s", o.Model, pol.OverseerBlock.Occasions())
}

// doctorHarness reports the installation behind a host-run adapter: whether
// the executable resolves, which release it is, and whether the endpoint
// the policy points it at can be reached through the run's proxy at all. A
// scheduled `agentry run --adapter claude` fails on exactly these three
// things. The facts come from harnessprobe, which the desktop's wizard
// reads too; this renders them as checks.
func doctorHarness(ctx context.Context, rep *doctorReport, pol *policy.Policy, name string) {
	if name == "" {
		return
	}
	r := harnessprobe.Probe(ctx, pol, name)
	if !r.Known {
		rep.failFix("adapter", "pass one of the adapters `agentry run --help` lists", "%s", r.Reason)
		return
	}
	if !r.Host {
		rep.ok("adapter:"+name, "containerised harness; its image is checked above")
		return
	}
	check := "harness:" + name
	if !r.Found {
		rep.failFix(check, remedyHarnessIn, "%s", r.Reason)
		return
	}
	if len(r.Warnings) > 0 {
		for _, w := range r.Warnings {
			rep.warn(check, "%s", w)
		}
	} else if r.Source == harnessprobe.SourceKnown {
		rep.ok(check, "%s (%s) — a usual install location, not on this process's PATH", r.Path, r.Version)
	} else {
		rep.ok(check, "%s (%s)", r.Path, r.Version)
	}
	if r.Endpoint == nil {
		return
	}
	switch {
	case !r.Endpoint.Valid:
		rep.failFix(check+":endpoint", "set harness."+name+".baseUrl in the policy to the endpoint's https address", "harness.%s.baseUrl %q is not a URL", name, r.Endpoint.BaseURL)
	case r.Endpoint.Allowed:
		rep.ok(check+":endpoint", "%s is in model.proxyAllow", r.Endpoint.HostPort)
	default:
		rep.failFix(check+":endpoint", "add "+r.Endpoint.HostPort+" to model.proxyAllow in the policy", "harness.%s.baseUrl points at %s, which model.proxyAllow does not list: the run's proxy would deny it",
			name, r.Endpoint.HostPort)
	}
	if r.Endpoint.Valid {
		if w := setup.PlainHTTPWarning(r.Endpoint.BaseURL); w != "" {
			rep.warn(check+":endpoint", "%s", w)
		}
	}
}

// doctorPolicy loads the operator policy and checks the model block.
func doctorPolicy(rep *doctorReport, path string) *policy.Policy {
	pol, _, err := policy.Load(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			rep.failFix("policy", remedySetup, "%s does not exist", path)
		} else {
			rep.failFix("policy", "fix the file, or move it aside and run `agentry setup` to write a new one", "%s: %v", path, err)
		}
		return nil
	}
	rep.ok("policy", "%s", path)
	switch {
	case pol.Model.Provider == "" || pol.Model.Name == "":
		rep.failFix("model", remedySetup, "no provider or model configured")
	case policy.IsModelSignIn(pol.Model.APIKeyKind):
		// A model sign-in: the person's grant, kept in the model sign-in
		// store; doctor asks only whether one is kept.
		vendor := modelsignin.VendorOf(pol.Model.APIKeyKind)
		var r *modelsignin.Record
		h, err := runnerHome()
		if err == nil {
			r, err = modelsignin.Open(h, nil).Get(vendor)
		}
		switch {
		case err != nil && !errors.Is(err, modelsignin.ErrNone):
			rep.failFix("model", "run `agentry setup` to sign in again", "%s/%s: %v", pol.Model.Provider, pol.Model.Name, err)
		case err != nil:
			rep.failFix("model", "run `agentry setup` to sign in", "%s/%s spends %s (apiKeyKind %s) and none is kept on this computer", pol.Model.Provider, pol.Model.Name, policy.SignInSentence(pol.Model.APIKeyKind), pol.Model.APIKeyKind)
		case r.Broken != "":
			rep.failFix("model", "run `agentry setup` to sign in again", "%s/%s: the %s sign-in no longer works (%s)", pol.Model.Provider, pol.Model.Name, vendor, r.Broken)
		case vendor == modelsignin.Claude && r.ConfigDir == "":
			// Each Claude Code signs in where it runs: the image,
			// the default, is not signed in.
			rep.ok("model", "%s/%s (spends %s, signed in for the Claude Code installed on this computer only: runs need --adapter claude, or `agentry providers add anthropic --sign-in` for the image, the default)", pol.Model.Provider, pol.Model.Name, policy.SignInSentence(pol.Model.APIKeyKind))
		default:
			rep.ok("model", "%s/%s (spends %s, kept as the model sign-in %s; runs report tokens, not dollars)", pol.Model.Provider, pol.Model.Name, policy.SignInSentence(pol.Model.APIKeyKind), vendor)
		}
	case pol.Model.Provider == policy.ProviderAgentry:
		// Paid with Agentry credits: no key, a sign-in at the registry the
		// model endpoint is under.
		reg, err := policy.AgentryRegistry(pol.Model)
		switch tok, cerr := credentialFor(reg); {
		case err != nil:
			rep.failFix("model", "run `agentry setup --provider agentry`", "agentry: %v", err)
		case cerr != nil || tok == "":
			rep.failFix("model", "run `agentry login --registry "+reg+"`", "agentry: paid with Agentry credits at %s, and this computer is not signed in there", reg)
		default:
			rep.ok("model", "agentry (paid with your Agentry credits at %s; each run opens a credits session with your sign-in)", reg)
		}
	case policy.TakesNoKey(policy.HarnessPolicy{}, pol.Model):
		rep.ok("model", "%s/%s (an endpoint of your own that takes no key)", pol.Model.Provider, pol.Model.Name)
	case pol.Model.APIKeyEnv == "":
		rep.failFix("model", remedySetup, "%s/%s: no apiKeyEnv configured", pol.Model.Provider, pol.Model.Name)
	case os.Getenv(pol.Model.APIKeyEnv) == "" && policy.KeySource(policy.HarnessPolicy{}, pol.Model) == modelkey.SourceKeyring:
		// The variable is unset and the policy names the keychain as the
		// fallback: a run would read it from there.
		present, err := modelKeyPresent(pol.Model.KeyProvider())
		switch {
		case err != nil:
			rep.failFix("model", "export "+pol.Model.APIKeyEnv+" in the shell that runs agentry, or unlock the keychain and run doctor again", "%s/%s: $%s is not set and the OS keychain could not be asked: %v", pol.Model.Provider, pol.Model.Name, pol.Model.APIKeyEnv, err)
		case !present:
			rep.failFix("model", "run `agentry setup` to store the key in the keychain, or export "+pol.Model.APIKeyEnv+" in the shell that runs agentry", "%s/%s: $%s is not set and the OS keychain has no entry %s (apiKeySource keyring)", pol.Model.Provider, pol.Model.Name, pol.Model.APIKeyEnv, modelkey.Account(pol.Model.KeyProvider()))
		default:
			rep.ok("model", "%s/%s (key from the OS keychain entry %s; $%s unset)", pol.Model.Provider, pol.Model.Name, modelkey.Account(pol.Model.KeyProvider()), pol.Model.APIKeyEnv)
		}
	case os.Getenv(pol.Model.APIKeyEnv) == "":
		rep.failFix("model", "export "+pol.Model.APIKeyEnv+" in the shell that runs agentry, or run `agentry setup` to store the key in the OS keychain", "%s/%s: $%s is not set in this environment", pol.Model.Provider, pol.Model.Name, pol.Model.APIKeyEnv)
	default:
		rep.ok("model", "%s/%s (key from $%s)", pol.Model.Provider, pol.Model.Name, pol.Model.APIKeyEnv)
	}
	// A custom endpoint over plain http off this machine is allowed
	// and is worth a warning on every check.
	if w := setup.PlainHTTPWarning(pol.Model.BaseURL); w != "" {
		rep.warn("model:endpoint", "%s", w)
	}
	// The harness sizes a model of the person's own endpoint from the
	// policy unless its catalogue holds the id; without the window a long
	// run cannot compact and fails once the endpoint refuses it.
	if pol.Model.OwnEndpoint() && pol.Model.ContextWindow == 0 {
		rep.warnFix("model:context", "run `agentry setup` again: it asks the endpoint", "%s/%s: %s", pol.Model.Provider, pol.Model.Name, setup.UnknownWindowSentence(pol.Model.Name))
	}
	// A subscription token drives Claude Code alone; a machine whose
	// default adapter is the container harness cannot run with it, and
	// doctor says so before a run finds out.
	if policy.KeyKind(policy.HarnessPolicy{}, pol.Model) == policy.KeyKindSubscription {
		rep.warn("model:kind", "the key is an Anthropic subscription token (apiKeyKind subscription): runs through Claude Code only (`agentry run --adapter claude`); the container harness refuses it — store a Console API key for those")
	}
	doctorRunHarness(rep, pol)
	doctorOverseer(rep, pol)
	if pol.SecretSource.Mode == "envFile" {
		if _, err := os.Stat(pol.SecretSource.EnvFile); err != nil {
			rep.failFix("secretSource", "create the file, or point secretSource.envFile in the policy at the one you keep", "envFile %s: %v", pol.SecretSource.EnvFile, err)
		} else {
			rep.ok("secretSource", "envFile %s", pol.SecretSource.EnvFile)
		}
	} else {
		rep.ok("secretSource", "env")
	}
	// The exec catalog: what a declared exec command resolves to on
	// this machine beyond the commands every machine provides.
	if len(pol.Exec.Packages) == 0 {
		rep.ok("exec", "the commands every machine provides; none catalogued beyond them (exec.packages)")
	} else {
		var entries []string
		for _, c := range slices.Sorted(maps.Keys(pol.Exec.Packages)) {
			entries = append(entries, c+" → "+pol.Exec.Packages[c])
		}
		line := strings.Join(entries, ", ")
		if pol.Exec.APKMirror != "" {
			line += "; mirror " + pol.Exec.APKMirror
		}
		rep.ok("exec", "%s", line)
	}
	return pol
}

// doctorPodmanRuntime is doctor's docker:runtime and docker:gatewayRuntime
// on podman, where each name is tried rather than read from a table: podman
// lists every runtime its configuration names, installed or not. The
// resolvers check is the same as on docker.
func doctorPodmanRuntime(ctx context.Context, rep *doctorReport, d dockerx.Client, e dockerx.Engine, pol *policy.Policy) {
	want := pol.Docker.Runtime
	if e.CLI != dockerx.KindPodman {
		rep.failFix("docker:runtime", "drive podman with its own CLI (AGENTRY_ENGINE=podman), or unset docker.runtime", "%v", gateway.EnsurePodmanRuntime(ctx, d, e, pol))
		return
	}
	checker, ok := d.(dockerx.RuntimeChecker)
	if !ok {
		rep.failFix("docker:runtime", "unset docker.runtime, or drive podman with its own CLI", "docker.runtime %q cannot be checked on this podman client", want)
		return
	}
	rt, err := checker.CheckRuntime(ctx, want)
	if err != nil {
		rep.failFix("docker:runtime", gateway.PodmanRuntimeRecipe+", or unset docker.runtime", "policy docker.runtime %q: %v", want, err)
	} else {
		rep.ok("docker:runtime", "%s registered with podman at %s (podman --runtime %s info); a run holds it through a podman API service of its own, and every container is checked after create", want, rt.Path, want)
		if len(pol.Docker.Resolvers) == 0 {
			rep.warn("docker:resolvers", "policy docker.runtime is %q and docker.resolvers is empty: `agentry draft` will be refused (its web tools cannot reach the engine's DNS under %s), and the llm-proxy and the install proxy stay on podman's default — name the host's upstream name servers in docker.resolvers", want, want)
		} else {
			rep.ok("docker:resolvers", "under %s, the Drafter's web tools, the llm-proxy and the install proxy resolve through %s (docker.resolvers)", want, strings.Join(pol.Docker.Resolvers, ", "))
		}
	}
	switch gw := pol.Docker.GatewayRuntime; {
	case gw == "":
		rep.warn("docker:gatewayRuntime", "the gateway stays on podman's default: it reaches the run's docker filter through a host Unix socket, which %s opens only with %s — register a second wrapper script under a name of its own and set docker.gatewayRuntime", want, dockerx.HostUDSOpen)
	case err != nil:
		rep.warn("docker:gatewayRuntime", "%s not checked: docker.runtime %q is not registered (docker:runtime)", gw, want)
	default:
		reg, gerr := checker.CheckRuntime(ctx, gw)
		if gerr != nil {
			rep.failFix("docker:gatewayRuntime", gateway.PodmanRuntimeRecipe+", or unset docker.gatewayRuntime", "policy docker.gatewayRuntime %q: %v", gw, gerr)
			return
		}
		if werr := dockerx.CheckHostUDSWrapper(reg.Path, rt.Path, gw); werr != nil {
			rep.failFix("docker:gatewayRuntime", "fix the wrapper, or unset docker.gatewayRuntime", "policy docker.gatewayRuntime %v", werr)
		} else {
			rep.ok("docker:gatewayRuntime", "%s registered with podman at %s, a wrapper that runs %s with %s, for the gateway", gw, reg.Path, rt.Path, dockerx.HostUDSOpen)
		}
	}
}

// doctorLeftSockets, when no engine answers, names each socket file an
// engine left on this machine with nothing behind it: a stopped Docker
// Desktop, Colima or podman socket is where a person looks for the
// engine first, and the file alone proves nothing. An engine that answers
// and is refused for what it is has no need of the list.
func doctorLeftSockets(ctx context.Context, rep *doctorReport) {
	for _, s := range dockerx.LeftSockets(ctx, dockerx.HostSockets()) {
		rep.warn("docker:socket", "%s", s.Message())
	}
}

// doctorCredentialHelpers reads the docker CLI's configuration for a
// credential helper it names and PATH lacks: the CLI runs the helper for
// every pull the entry covers and fails the pull when it is not found, so a
// credsStore left by a Docker Desktop that is gone fails every pull on the
// engine that replaced it. podman's own CLI does not read that file, so
// nothing is checked when it is the engine.
func doctorCredentialHelpers(ctx context.Context, rep *doctorReport, d dockerx.Client) {
	if e, err := dockerx.DescribeEngine(ctx, d); err == nil && e.CLI == dockerx.KindPodman {
		return
	}
	for _, g := range dockerx.MissingCredentialHelpers(dockerx.ConfigFile(), nil) {
		if g.Store {
			rep.failFix("docker:credentials", "remove credsStore from "+g.Config+", or install "+g.Program, "%s names the credential helper %q as credsStore, and %s is not on PATH: the docker CLI fails every image pull on it (a leftover of Docker Desktop, when it is \"desktop\")", g.Config, g.Helper, g.Program)
			continue
		}
		rep.warn("docker:credentials", "%s names the credential helper %q for %s in credHelpers, and %s is not on PATH: the docker CLI fails a pull from %s until the entry is removed or the helper installed", g.Config, g.Helper, g.Registry, g.Program, g.Registry)
	}
}

// doctorEngineDown is the docker row when no engine answers: the engine
// this machine seems to have, with how to start it as the remedy; any
// other refusal as its own sentence.
func doctorEngineDown(rep *doctorReport, err error) {
	var u *dockerx.Unreachable
	if errors.As(err, &u) {
		rep.failFix("docker", u.Remedy, "%s", u.Problem())
		if flags.verbose {
			rep.Checks[len(rep.Checks)-1].Detail += " (" + u.Detail() + ")"
		}
		return
	}
	rep.failFix("docker", "install Docker Engine, Docker Desktop or podman and start it", "%v", err)
}

// doctorDocker checks the engine and the images a run would need.
func doctorDocker(ctx context.Context, rep *doctorReport, d dockerx.Client, pol *policy.Policy, m *manifest.Manifest) {
	if err := d.Available(ctx); err != nil {
		doctorEngineDown(rep, err)
		doctorLeftSockets(ctx, rep)
		doctorCredentialHelpers(ctx, rep, d)
		return
	}
	// The engine in the receipt's words, or why a run on it is refused:
	// podman with no API socket answering, an endpoint the run's docker
	// filter cannot be put in front of.
	line, err := engine.EngineLine(ctx, d)
	if err != nil {
		doctorEngineDown(rep, err)
		doctorCredentialHelpers(ctx, rep, d)
		return
	}
	rep.ok("docker", "%s", line)
	doctorCredentialHelpers(ctx, rep, d)
	if pol == nil {
		return
	}
	onPodman := false
	if pol.Docker.Runtime != "" || pol.Docker.GatewayRuntime != "" {
		if e, eerr := dockerx.DescribeEngine(ctx, d); eerr == nil && e.Kind == dockerx.KindPodman {
			onPodman = true
			doctorPodmanRuntime(ctx, rep, d, e, pol)
		}
	}
	if want := pol.Docker.Runtime; want != "" && !onPodman {
		// The policy's runtime is enforced, never preferred: a run on a
		// daemon without it stops at ensure, so doctor says so here,
		// with the fix.
		table, err := d.Runtimes(ctx)
		have := dockerx.SortedRuntimeNames(table)
		switch {
		case err != nil:
			rep.failFix("docker:runtime", "check that the engine answers `docker info`", "%v", err)
		case slices.Contains(have, want):
			rep.ok("docker:runtime", "%s registered on the daemon", want)
		default:
			rep.failFix("docker:runtime", "install "+want+" and register it in the daemon's runtimes, or unset docker.runtime", "policy docker.runtime is %q but the daemon has only: %s", want, strings.Join(have, ", "))
		}
		// The Drafter's web tools under a runtime resolve names only
		// through the host's own name servers: without them a draft is
		// refused at compile, so doctor says so first. The llm-proxy, the
		// install proxy and the relays take the runtime only with them.
		if len(pol.Docker.Resolvers) == 0 {
			rep.warn("docker:resolvers", "policy docker.runtime is %q and docker.resolvers is empty: `agentry draft` will be refused (its web tools cannot reach docker's DNS under %s), and the llm-proxy, the install proxy and the relays stay on the daemon's default — name the host's upstream name servers in docker.resolvers", want, want)
		} else {
			rep.ok("docker:resolvers", "under %s, the Drafter's web tools, the llm-proxy, the install proxy and, where the per-run docker filter runs, the relays resolve through %s (a host-run harness's proxy stays on the daemon's default)", want, strings.Join(pol.Docker.Resolvers, ", "))
		}
		// The gateway takes a runtime of its own, registered to open a
		// host Unix socket.
		switch gw := pol.Docker.GatewayRuntime; {
		case gw == "":
			rep.warn("docker:gatewayRuntime", "the gateway stays on the daemon's default: it reaches the run's docker filter through a host Unix socket, which %s opens only when registered with %s — register it again under a name of its own and set docker.gatewayRuntime", want, dockerx.HostUDSOpen)
		case err != nil:
			// docker:runtime has already failed for the unreadable table.
		case !slices.Contains(have, want):
			rep.warn("docker:gatewayRuntime", "%s not checked: docker.runtime %q is not registered (docker:runtime)", gw, want)
		case !slices.Contains(have, gw):
			rep.failFix("docker:gatewayRuntime", fmt.Sprintf("register %s again under that name with runtimeArgs [%q], or unset docker.gatewayRuntime", want, dockerx.HostUDSOpen), "policy docker.gatewayRuntime is %q but the daemon has only: %s", gw, strings.Join(have, ", "))
		default:
			if rerr := dockerx.CheckHostUDSRegistration(table, want, gw); rerr != nil {
				rep.failFix("docker:gatewayRuntime", "fix the registration in the daemon's runtimes, or unset docker.gatewayRuntime", "policy docker.gatewayRuntime: %v", rerr)
			} else {
				rep.ok("docker:gatewayRuntime", "%s registered on the daemon as %s with %s, for the gateway", gw, want, dockerx.HostUDSOpen)
			}
		}
	}
	images := []struct{ name, ref, fix string }{
		{"image:gateway", pol.Images.Gateway, "run `agentry setup`, which pulls it"},
	}
	// The runner's own harness is a role of the runner image: a machine
	// that runs on it needs no harness image pulled.
	if adapter.DefaultFor(pol) != adapter.AgentryHarnessAdapterName {
		images = append(images, struct{ name, ref, fix string }{"image:harness", pol.Images.HarnessDockerAgent, "run `agentry setup`, which pulls it"})
	}
	images = append(images, struct{ name, ref, fix string }{"image:runner", pol.RunnerImageTag(runnerimage.ContentVersion()), "run `agentry setup`, which builds it"})
	if m != nil {
		needNode, needPython := false, false
		for _, srv := range m.Capabilities.MCPServers {
			switch {
			case srv.NPM != "":
				needNode = true
			case srv.PyPI != "":
				needPython = true
			}
		}
		if needNode {
			images = append(images, struct{ name, ref, fix string }{"image:nodeRuntime", pol.Images.NodeRuntime, "run `agentry run " + m.Namespace + "/" + m.Name + " --prepare`, which pulls it"})
		}
		if needPython {
			images = append(images, struct{ name, ref, fix string }{"image:pythonRuntime", pol.Images.PythonRuntime, "run `agentry run " + m.Namespace + "/" + m.Name + " --prepare`, which pulls it"})
		}
	}
	for _, im := range images {
		if im.ref == "" {
			rep.failFix(im.name, "run `agentry setup` to pin the current images", "no image pinned in the policy")
			continue
		}
		ok, err := d.ImageExists(ctx, im.ref)
		switch {
		case err != nil:
			rep.failFix(im.name, "check that the engine answers `docker images`", "%s: %v", im.ref, err)
		case !ok:
			rep.failFix(im.name, im.fix, "%s is not present locally", im.ref)
		default:
			rep.ok(im.name, "%s", im.ref)
		}
	}
}

// doctorRegistry probes the configured registry's liveness endpoint, then
// reports the sign-in this computer has for it and this CLI's version
// against the oldest the registry still supports.
func doctorRegistry(ctx context.Context, rep *doctorReport) {
	reg := registryURL()
	ctx, cancel := context.WithTimeout(ctx, doctorHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reg+"/healthz", nil)
	if err != nil {
		rep.failFix("registry", "pass --registry with the registry's https address", "%s: %v", reg, err)
		return
	}
	res, err := httpClient.Do(req)
	if err != nil {
		var ru *registryUnreachable
		if errors.As(err, &ru) {
			detail := fmt.Sprintf("cannot reach %s (%s)", ru.registry, ru.cause)
			if flags.verbose {
				detail += ": " + ru.Detail()
			}
			rep.failFix("registry", remedyNetwork, "%s", detail)
			return
		}
		rep.failFix("registry", remedyNetwork, "cannot reach %s: %v", reg, err)
		return
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	if res.StatusCode != http.StatusOK {
		rep.failFix("registry", "try again in a moment; if it keeps answering so, the registry is down", "%s/healthz answered %d", reg, res.StatusCode)
		return
	}
	rep.ok("registry", "%s reachable", reg)
	token, err := credentialFor(reg)
	switch {
	case err != nil:
		rep.failFix("signin", remedyLogin, "%v", err)
	case token == "":
		rep.warnFix("signin", remedyLogin, "not signed in to %s: public QuickAgents only", reg)
	default:
		rep.ok("signin", "signed in to %s", reg)
	}
	doctorCLIVersion(ctx, rep, reg, token)
}

// doctorCLIVersion is the version row: this CLI against the oldest version
// the registry still supports, from its /meta. A development build has no
// version to compare.
func doctorCLIVersion(ctx context.Context, rep *doctorReport, reg, token string) {
	have := version.Version
	client, err := newAPIClient(reg, token)
	if err != nil {
		rep.ok("version", "agentry %s", have)
		return
	}
	resp, err := client.GetMetaWithResponse(ctx)
	if err != nil || resp.JSON200 == nil {
		rep.ok("version", "agentry %s (the registry's minimum could not be read)", have)
		return
	}
	minv := ""
	if resp.JSON200.MinCLIVersion != nil {
		minv = strings.TrimSpace(*resp.JSON200.MinCLIVersion)
	}
	if minv == "" {
		rep.ok("version", "agentry %s (the registry states no minimum)", have)
		return
	}
	if _, ok := parseSemver(have); !ok || strings.HasSuffix(have, "-dev") || strings.HasPrefix(have, "0.0.0") {
		rep.ok("version", "agentry %s, a development build (the registry supports %s and later)", have, minv)
		return
	}
	cmp, ok := compareSemver(have, minv)
	switch {
	case !ok || cmp >= 0:
		rep.ok("version", "agentry %s (the registry supports %s and later)", have, minv)
	case majorOf(have) < majorOf(minv):
		rep.failFix("version", remedyDocsCLI, "agentry %s is a major behind the oldest version %s supports, %s; its API contract has moved", have, reg, minv)
	default:
		rep.warnFix("version", remedyDocsCLI, "agentry %s is older than the oldest version %s supports, %s", have, reg, minv)
	}
}

// doctorPath is the path row: whether the agentry a shell finds on PATH is
// this program, so the commands doctor and the docs name run this build.
func doctorPath(rep *doctorReport) {
	exe, err := os.Executable()
	if err != nil {
		rep.warn("path", "this program's own path is unknown: %v", err)
		return
	}
	exe = resolvedPath(exe)
	dir := filepath.Dir(exe)
	found, err := exec.LookPath("agentry")
	switch {
	case err != nil:
		rep.warnFix("path", "add "+dir+" to PATH in your shell's profile, then open a new shell", "agentry is not on PATH; this program is %s", exe)
	case resolvedPath(found) == exe:
		rep.ok("path", "agentry on PATH is this program (%s)", exe)
	default:
		rep.warnFix("path", "put "+dir+" ahead on PATH, or remove the other agentry", "the agentry on PATH is another program, %s; this one is %s", found, exe)
	}
}

// resolvedPath follows symlinks and cleans a path, so two names of one
// file compare equal.
func resolvedPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	return filepath.Clean(p)
}

// doctorAgent locates the QuickAgent: a cached verified install for a
// registry ref (resolved without downloading), or a local directory.
func doctorAgent(cmd *cobra.Command, rep *doctorReport, home, ref, local string) (*manifest.Manifest, *installdir.Meta, string) {
	if local != "" {
		m, err := localrun.ManifestFrom(local)
		if err != nil {
			rep.failFix("manifest", "fix agent.yaml in "+local+"; `agentry validate "+local+"` names each problem", "%s: %v", local, err)
			return nil, nil, ""
		}
		digest, err := localrun.TreeDigest(local)
		if err != nil {
			rep.failFix("manifest", "check that every file under "+local+" can be read", "%s: %v", local, err)
			return nil, nil, ""
		}
		rep.ok("manifest", "%s/%s@%s (%s)", m.Namespace, m.Name, m.Version, local)
		meta := &installdir.Meta{Ref: fmt.Sprintf("%s/%s@%s", m.Namespace, m.Name, m.Version),
			Namespace: m.Namespace, Name: m.Name, Version: m.Version, Digest: digest, Source: "local"}
		// A local tree installs under the same digest-keyed layout as a
		// registry ref (cmd_run.go), so its cached plans are checkable too.
		installDir := installdir.ReleaseDir(home, m.Namespace, m.Name, m.Version, digest)
		if _, ierr := installdir.Inspect(installDir, digest); ierr != nil {
			if errors.Is(ierr, installdir.ErrNotInstalled) {
				rep.warn("install", "not installed yet — `agentry run --local %s --prepare` verifies and installs it", local)
			} else {
				// A local directory is its own source: a cached copy that
				// differs is replaced from it by the next run, never refused,
				// so the repair a registry install names does not apply.
				rep.warn("install", "the cached copy at %s is not what was laid down from %s — the next run lays it down again from the directory", installDir, local)
			}
			return m, meta, ""
		}
		rep.ok("install", "verified install %s", installDir)
		return m, meta, installDir
	}
	parsed, err := manifest.ParseRef(ref)
	if err != nil {
		rep.failFix("resolve", "pass the QuickAgent as ns/name, with @version or @range to pick a release", "%v", err)
		return nil, nil, ""
	}
	// A local install is checked where a run reads it, against
	// its integrity record, with no registry to resolve.
	if meta, installDir, ok, lerr := localinstall.Materialize(home, parsed.Namespace, parsed.Name, parsed.Range); ok {
		if lerr != nil {
			rep.failFix("install", "run `agentry install --local DIR --allow-unsigned --repair` from the folder it came from", "%v", lerr)
			return nil, nil, ""
		}
		rep.ok("resolve", "%s: installed from a local folder, unsigned (%s) — a run needs --allow-unsigned", meta.Ref, installdir.DigestSuffix(meta.Digest))
		m, merr := localrun.ManifestFrom(filepath.Join(installDir, "workspace"))
		if merr != nil {
			rep.failFix("install", "run `agentry install --local DIR --allow-unsigned --repair` from the folder it came from", "%v", merr)
			return nil, nil, ""
		}
		rep.ok("install", "verified install %s", installDir)
		return m, meta, installDir
	}
	reg := registryURL()
	token, err := credentialFor(reg)
	if err != nil {
		rep.failFix("resolve", remedyLogin, "%v", err)
		return nil, nil, ""
	}
	client, err := newAPIClientChecked(cmd, reg, token)
	if err != nil {
		rep.failFix("resolve", remedyDocsCLI, "%v", err)
		return nil, nil, ""
	}
	res, err := resolveRef(cmd.Context(), client, ref, false)
	if err != nil {
		line, _ := describeError(err)
		remedy := "check the name with `agentry search`, and that this sign-in may read it"
		var ru *registryUnreachable
		if errors.As(err, &ru) {
			remedy = remedyNetwork
		}
		rep.failFix("resolve", remedy, "%s: %s", ref, line)
		return nil, nil, ""
	}
	if res.Yanked {
		rep.warn("resolve", "%s/%s@%s is YANKED (%s)", res.Namespace, res.Name, res.Version, res.Digest)
	} else {
		rep.ok("resolve", "%s/%s@%s (%s)", res.Namespace, res.Name, res.Version, res.Digest)
	}
	installDir := installdir.ReleaseDir(home, res.Namespace, res.Name, res.Version, res.Digest)
	meta, ierr := installdir.Inspect(installDir, res.Digest)
	var changed *installdir.ChangedError
	switch {
	case errors.As(ierr, &changed):
		// What a run refuses, said here first.
		changed.Ref = fmt.Sprintf("%s/%s@%s", res.Namespace, res.Name, res.Version)
		rep.failFix("install", "run `agentry install "+ref+" --repair` to lay it down again from a fresh download", "%v", changed)
		return nil, nil, ""
	case errors.Is(ierr, installdir.ErrNotInstalled):
		rep.warn("install", "not installed yet — `agentry run %s --prepare` downloads, verifies and installs it", ref)
		return nil, nil, ""
	case errors.Is(ierr, installdir.ErrNoRecord):
		rep.warn("install", "%s has no integrity record from this runner home (laid down by an older CLI) — the next run fetches it again and checks it as a first fetch is", installDir)
		return nil, nil, ""
	case ierr != nil:
		rep.failFix("install", "run `agentry install "+ref+" --repair` to lay it down again", "%s: %v", installDir, ierr)
		return nil, nil, ""
	}
	m, err := localrun.ManifestFrom(filepath.Join(installDir, "workspace"))
	if err != nil {
		rep.failFix("install", "run `agentry install "+ref+" --repair` to lay it down again", "%s: %v", installDir, err)
		return nil, nil, ""
	}
	rep.ok("install", "verified install %s", installDir)
	return m, meta, installDir
}

// doctorExecCatalog checks a QuickAgent's declared exec commands against
// the machine's catalog: what the compiler will refuse, said here first.
func doctorExecCatalog(rep *doctorReport, pol *policy.Policy, m *manifest.Manifest) {
	cmds := m.Capabilities.Exec.Commands
	if len(cmds) == 0 {
		return
	}
	var missing, mapped []string
	for _, c := range cmds {
		if pkg := pol.Exec.Package(c); pkg == "" {
			missing = append(missing, c)
		} else {
			mapped = append(mapped, c+" → "+pkg)
		}
	}
	if len(missing) > 0 {
		rep.failFix("exec", "name each one's apk package under exec.packages in the policy", "declared command(s) not in this machine's exec.packages catalog: %s; a run is refused at plan time", strings.Join(missing, ", "))
		return
	}
	rep.ok("exec", "declared commands catalogued: %s", strings.Join(mapped, ", "))
}

// doctorAgentState checks the server store, the profile and the secrets
// for one located QuickAgent.
func doctorAgentState(rep *doctorReport, home string, pol *policy.Policy, m *manifest.Manifest, meta *installdir.Meta, installDir string) {
	doctorAdvisories(rep, meta)
	profDir := profile.Dir(home, meta.Namespace, meta.Name, meta.Version, installdir.DigestSuffix(meta.Digest))
	if n := len(mcpinstall.Packages(m.Capabilities.MCPServers)); n > 0 {
		serversDir := mcpinstall.StoreDir(profDir)
		missing := []string{}
		for _, srv := range mcpinstall.Packages(m.Capabilities.MCPServers) {
			sm, err := mcpinstall.LoadMeta(serversDir, mcpinstall.IDFor(srv))
			if err != nil || sm == nil || sm.Package != mcpinstall.PackageOf(srv) || sm.Version != srv.Version {
				missing = append(missing, srv.SourceID()+"@"+srv.Version)
			}
		}
		if len(missing) > 0 {
			rep.warn("mcpServers", "%d of %d declared server(s) not in the signature store (%s) — `agentry run --prepare` installs them", len(missing), n, strings.Join(missing, ", "))
		} else {
			rep.ok("mcpServers", "%d declared server(s) installed in the signature store", n)
		}
		// The registry's vulnerability verdict: what a run would
		// refuse on, warn about, or could not check.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		statuses := mcpinstall.CheckVulnerabilities(ctx, nil, registryURL(), m.Capabilities.MCPServers)
		cancel()
		for _, st := range statuses {
			switch {
			case st.Refuses() && !pol.MCPServers.AllowVulnerable:
				rep.failFix("mcpServers.vulnerabilities", "pin a fixed version of the server"+fixedNote(st)+", or set mcpServers.allowVulnerable in the policy", "%s: %s; a run refuses it", st.Ref, st.Describe(st.Refusing()))
			case st.Refuses():
				rep.warn("mcpServers.vulnerabilities", "%s: %s, allowed by policy mcpServers.allowVulnerable%s", st.Ref, st.Describe(st.Refusing()), fixedNote(st))
			case st.Status == "vulnerable":
				rep.warn("mcpServers.vulnerabilities", "%s: %s, below the refusal bar — a run proceeds", st.Ref, st.Describe(st.Advisories))
			case st.Status == "error" && len(st.Advisories) > 0:
				rep.warn("mcpServers.vulnerabilities", "%s: the registry's last lookup failed; it last knew %s, below the refusal bar — a run proceeds", st.Ref, st.Describe(st.Advisories))
			case st.Status == "error":
				rep.warn("mcpServers.vulnerabilities", "%s: the registry's last lookup failed and it knows no advisories for this version — a run proceeds", st.Ref)
			case st.Status == "unknown":
				rep.warn("mcpServers.vulnerabilities", "%s: the registry has not scanned this version (no manifest declared it yet)", st.Ref)
			case st.Status == "unreachable":
				rep.warn("mcpServers.vulnerabilities", "%s: could not ask the registry (%s) — a run proceeds unchecked", st.Ref, st.Err)
			case st.Status == mcpinstall.StatusRemote:
				continue // a remote server is no package version; nothing to look up
			case !st.NoKnownAdvisories():
				rep.warn("mcpServers.vulnerabilities", "%s: %s — a run proceeds; a newer agentry may know it", st.Ref, st.Words())
			default:
				rep.ok("mcpServers.vulnerabilities", "%s: no known advisories as of %s", st.Ref, st.CheckedAt.UTC().Format("2006-01-02"))
			}
		}
	}
	if installDir != "" {
		// One plan per run mode (plan/<mode>/); a plan from an older CLI
		// is stale and `agentry run --prepare` recompiles it in place.
		for _, mode := range m.SupportedModes() {
			b, err := os.ReadFile(filepath.Join(installDir, "plan", string(mode), "plan.json")) //nolint:gosec // our install layout
			switch {
			case err != nil:
				rep.warn("plan."+string(mode), "no compiled plan yet (compiled at first run, or by `agentry run --prepare`)")
			case localrun.PlanVersionOf(b) != spec.PlanVersion:
				rep.warn("plan."+string(mode), "compiled by an older CLI (plan version %s, want %s) — `agentry run --prepare` recompiles it", localrun.PlanVersionOf(b), spec.PlanVersion)
			default:
				rep.ok("plan."+string(mode), "compiled (plan version %s)", spec.PlanVersion)
			}
		}
	}

	secrets := allSecretNames(m)
	prof, err := profile.Load(profDir)
	switch {
	case err != nil:
		rep.failFix("profile", "run `agentry run "+meta.Namespace+"/"+meta.Name+" --reconfigure-profile` to write it again", "%s: %v", profDir, err)
	case prof == nil && len(secrets) > 0:
		rep.warn("profile", "no MCP profile — secrets resolve from the %s source (an interactive run offers guided setup)", pol.SecretSource.Mode)
	case prof == nil:
		rep.ok("profile", "none needed (no declared secrets)")
	case prof.Digest != meta.Digest:
		rep.warn("profile", "profile is for digest %s, install is %s", prof.Digest, meta.Digest)
	default:
		rep.ok("profile", "%s (%d secret(s) held)", profDir, len(prof.Secrets))
	}
	if len(secrets) == 0 {
		return
	}
	var overrides map[string]string
	if prof != nil {
		overrides = prof.Secrets
	}
	// An optional secret that would not resolve is a note, not a failure:
	// the run starts without it. Only a required one refuses.
	missing, absent := []string{}, []string{}
	for _, name := range secrets {
		switch {
		case engine.SecretResolvable(name, overrides, pol.SecretSource):
		case m.Capabilities.IsOptionalSecret(name):
			absent = append(absent, name)
		default:
			missing = append(missing, name)
		}
	}
	note := ""
	if len(absent) > 0 {
		note = fmt.Sprintf("; optional and not set, so a run goes without them: %s", strings.Join(absent, ", "))
	}
	if len(missing) > 0 {
		rep.failFix("secrets", "set them in the "+pol.SecretSource.Mode+" source, or run `agentry run "+meta.Namespace+"/"+meta.Name+" --reconfigure-profile`", "%d of %d declared secret(s) would not resolve (run refuses with exit %d): %s%s",
			len(missing), len(secrets), engine.ExitPolicy, strings.Join(missing, ", "), note)
		return
	}
	if len(absent) > 0 {
		required := 0
		for _, name := range secrets {
			if !m.Capabilities.IsOptionalSecret(name) {
				required++
			}
		}
		rep.ok("secrets", "all %d required secret(s) resolve%s", required, note)
		return
	}
	rep.ok("secrets", "all %d declared secret(s) resolve", len(secrets))
}

// printDoctorReport renders the text form.
func printDoctorReport(w io.Writer, rep *doctorReport) {
	if rep.Ref != "" {
		_, _ = fmt.Fprintf(w, "agentry doctor — %s\n", rep.Ref)
	} else {
		_, _ = fmt.Fprintln(w, "agentry doctor — machine checks (pass a ref to check one QuickAgent)")
	}
	for _, c := range rep.Checks {
		mark := map[string]string{"ok": paint(w, colorGreen, "ok  "), "warn": paint(w, colorYellow, "warn"), "fail": paint(w, colorRed, "FAIL")}[c.Status]
		_, _ = fmt.Fprintf(w, "  %s  %-18s %s\n", mark, c.Name, c.Detail)
		if c.Remedy != "" {
			_, _ = fmt.Fprintf(w, "        %-18s %s\n", "fix", c.Remedy)
		}
	}
	if n := rep.Failed(); n > 0 {
		_, _ = fmt.Fprintf(w, "%d check(s) failed\n", n)
	} else {
		_, _ = fmt.Fprintln(w, "ready")
	}
}

func fixedNote(st mcpinstall.VulnStatus) string {
	if f := st.FixedIn(); len(f) > 0 {
		return " (fixed in " + strings.Join(f, ", ") + ")"
	}
	return ""
}

// doctorAdvisories reports the advisories on a registry release this
// machine holds, asked with its digest: a warning per advisory, and a
// warning when they could not be checked, which is never read as none. A
// QuickAgent installed from a folder has no registry to ask.
func doctorAdvisories(rep *doctorReport, meta *installdir.Meta) {
	if meta.Source == installed.SourceLocal || meta.Namespace == "" {
		return
	}
	ref := meta.Namespace + "/" + meta.Name + "@" + meta.Version
	reg := registryURL()
	token, err := credentialFor(reg)
	if err != nil {
		token = ""
	}
	client, err := newAPIClient(reg, token)
	if err != nil {
		rep.warn("advisories", "%s: advisories could not be checked: %v", ref, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	h := lookupHeldAdvisories(ctx, client, meta.Namespace, meta.Name, meta.Digest)
	switch {
	case h.Err != "" || h.Unknown:
		rep.warn("advisories", "%s: %s", ref, advisoriesLine(h))
	case len(h.Advisories) == 0:
		rep.ok("advisories", "%s: no advisories", ref)
	default:
		for _, a := range h.Advisories {
			rep.warn("advisories", "%s: %s advisory: %s (affects %s)", ref, a.Severity, a.Summary, a.Affected)
		}
	}
}
