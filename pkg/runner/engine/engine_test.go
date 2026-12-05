// Engine lifecycle tests against the fake docker client: ordering, env
// and mount resolution, budget enforcement, failure classification, and
// the invariants (teardown on every path, secrets scoping, agent
// container topology). These run a REAL compiled plan — compile + engine
// together — so drift between the two layers fails here, not on a docker
// host.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/blaktron/agentry/pkg/manifest"

	"github.com/blaktron/agentry-cli/internal/runreport"
	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/compile"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/probe"
)

const engineManifest = `schemaVersion: "2"
name: engine-test
namespace: demo
modes: [autonomous]
version: 1.0.0
summary: "engine lifecycle fixture"
entrypoints:
  instruction: SKILL.md
capabilities:
  network:
    egress: [api.example.com]
  filesystem:
    read: workspace
    write: workspace
  exec: { commands: [echo] }
  secrets: [ENGINE_TEST_TOKEN]
publish:
  include: [agent.yaml, SKILL.md]
`

// fixture compiles a real plan into a temp install layout.
func fixture(t *testing.T) (Params, *dockerx.Fake) {
	t.Helper()
	return fixtureWith(t, nil)
}

// fixtureWith is fixture with the policy edited before the compile —
// the way an operator's policy file shapes a plan.
func fixtureWith(t *testing.T, edit func(*policy.Policy)) (Params, *dockerx.Fake) {
	t.Helper()
	return fixtureEdited(t, edit, nil)
}

// fixtureEdited is fixtureWith with the manifest edited before the compile
// too — the way an author's agent.yaml shapes a plan.
func fixtureEdited(t *testing.T, edit func(*policy.Policy), editManifest func(*manifest.Manifest)) (Params, *dockerx.Fake) {
	t.Helper()
	m, err := manifest.Parse([]byte(engineManifest))
	if err != nil {
		t.Fatal(err)
	}
	if editManifest != nil {
		editManifest(m)
	}
	installDir := t.TempDir()
	ws := filepath.Join(installDir, "workspace")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "SKILL.md"), []byte("Do the engine test.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol := policy.Default()
	pol.Images.Runner = "agentry-runner:test"
	pol.Exec.Packages = map[string]string{"echo": "busybox"} // the fixture declares exec: [echo]
	// The tests of the malware check take all of it, as a sandbox host
	// does; the default, off on this computer, has tests of its own.
	on := true
	pol.MalwareCheck = &on
	if edit != nil {
		edit(pol)
	}
	planDir := filepath.Join(installDir, "plan")
	plan, err := compile.Compile(compile.Inputs{
		Manifest: m, Digest: "sha256:feedface", Source: "local",
		WorkspaceDir: ws, Policy: pol, PolicySHA: "sha", RunnerImage: "agentry-runner:test",
	}, planDir)
	if err != nil {
		t.Fatal(err)
	}
	ad, err := adapter.Get(adapter.DefaultName)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENGINE_TEST_TOKEN", "sekret-value-1234")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test-key")
	return Params{
		Plan:         plan,
		PlanDir:      planDir,
		WorkspaceSrc: ws,
		RunRoot:      installDir,
		OutDir:       t.TempDir(),
		Task:         strings.NewReader("the task text"),
		Adapter:      ad,
		Policy:       pol,
		Budgets:      spec.Budgets{TimeoutSeconds: 30, MaxTurns: 10},
		Attestation:  receipt.Attestation{State: "local"},
		Stderr:       os.Stderr,
		RunID:        "cafe0000",
	}, &dockerx.Fake{}
}

// happyFake scripts a successful run: probe ok, agent emits two tool
// calls, usage, and a final message.
func happyFake(f *dockerx.Fake) {
	f.Foreground = map[string]*dockerx.FakeForeground{
		"-probe": {Handler: probeListing()},
		"-agent": {Stdout: strings.Join([]string{
			`{"type":"tool_call","tool":"fs_read"}`,
			`{"type":"tool_call","tool":"write_report"}`,
			`{"type":"agent_choice","message":{"content":"final answer"}}`,
			`{"type":"stream_stopped","usage":{"input_tokens":100,"output_tokens":40,"cost":0.05}}`,
		}, "\n") + "\n"},
	}
	f.LogsByName = map[string]string{"agentry-cafe0000-gateway": "gateway said hi\n"}
}

// probeListing plays the gateway probe: healthy, and with --list-tools (a
// session's) it reports tools as the gateway's catalog beyond the run's own
// grant, the way the runner's probe prints it.
func probeListing(tools ...string) func(context.Context, dockerx.RunSpec, io.Reader, io.Writer, io.Writer) (int, error) {
	return func(_ context.Context, r dockerx.RunSpec, _ io.Reader, stdout, _ io.Writer) (int, error) {
		if slices.Contains(r.Argv, "--list-tools") {
			b, _ := json.Marshal(probe.Listing{Tools: append([]string{}, tools...)})
			_, _ = stdout.Write(append(b, '\n'))
		}
		return 0, nil
	}
}

func TestRunHappyPath(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	// The gateway's secrets file during the run: the invoking user's alone,
	// holding the secret under the gateway's key.
	var secretsMode os.FileMode
	var secretsFile string
	f.Foreground["-agent"].Before = func(dockerx.RunSpec) {
		path := filepath.Join(p.RunRoot, "runs", "cafe0000", "cfg", "gateway", "secrets.env")
		if fi, err := os.Stat(path); err == nil {
			secretsMode = fi.Mode().Perm()
		}
		b, _ := os.ReadFile(path) //nolint:gosec // the test's run dir
		secretsFile = string(b)
	}
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if env.Status != "ok" || env.ExitCode != ExitOK {
		t.Fatalf("envelope status=%s code=%d", env.Status, env.ExitCode)
	}
	if runtime.GOOS != "windows" && secretsMode != 0o600 {
		t.Errorf("secrets.env was mode %v during the run, want 0600", secretsMode)
	}
	if !strings.Contains(secretsFile, compile.SecretKey("ENGINE_TEST_TOKEN")+"=sekret-value-1234\n") {
		t.Errorf("secrets.env during the run:\n%s", secretsFile)
	}
	if string(env.Result) != `"final answer"` {
		t.Errorf("result = %s", env.Result)
	}
	if env.Usage.Turns != 2 || env.Usage.InputTokens != 100 || env.Usage.OutputTokens != 40 || env.Usage.CostUSD != 0.05 {
		t.Errorf("usage = %+v", env.Usage)
	}
	if env.Receipts.RunPlanSHA256 == "" {
		t.Error("envelope lacks plan hash")
	}
	// meta.json says which run this was and what it was held to.
	metaRaw, err := os.ReadFile(filepath.Join(p.OutDir, "receipts", "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		RunID   string         `json:"runId"`
		Adapter string         `json:"adapter"`
		Budgets map[string]int `json:"budgets"`
		Started string         `json:"started"`
		Ended   string         `json:"ended"`
	}
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.RunID != "cafe0000" || meta.Adapter != adapter.DefaultName || meta.Budgets["timeoutSeconds"] != 30 || meta.Budgets["maxTurns"] != 10 {
		t.Errorf("meta.json = %s", metaRaw)
	}
	started, serr := time.Parse(time.RFC3339, meta.Started)
	ended, eerr := time.Parse(time.RFC3339, meta.Ended)
	if serr != nil || eerr != nil || started.After(ended) || time.Since(started) > time.Hour || time.Until(ended) > time.Minute {
		t.Errorf("meta.json times: started %q ended %q (%v, %v)", meta.Started, meta.Ended, serr, eerr)
	}
	// A run with no review grant has no review record and no review line.
	if env.Review != nil || env.CapabilitiesEnforced["review.aiReview"] != "" {
		t.Errorf("a run with no review grant carries review %+v, line %q", env.Review, env.CapabilitiesEnforced["review.aiReview"])
	}

	// Execute order: network → proxy (+bridge) → gateway → probe →
	// agent; teardown afterwards in reverse. The gateway never joins the
	// bridge: the MCP servers it launches inherit its networks, and a
	// user-defined network beside the bridge is a mix docker refuses.
	ops := f.Ops()
	var idx = map[string]int{}
	for i, op := range ops {
		if _, seen := idx[op]; !seen {
			idx[op] = i
		}
	}
	order := []string{
		"NetworkCreate:agentry-cafe0000-net(internal=true)",
		"RunDetached:agentry-cafe0000-proxy",
		"NetworkConnect:bridge<-agentry-cafe0000-proxy",
		"RunDetached:agentry-cafe0000-gateway",
		"RunForeground:agentry-cafe0000-probe",
		"RunForeground:agentry-cafe0000-agent",
		"Stop:agentry-cafe0000-gateway",
		"NetworkRemove:agentry-cafe0000-net",
	}
	last := -1
	for _, want := range order {
		at, ok := idx[want]
		if !ok {
			t.Fatalf("missing op %q in %v", want, ops)
		}
		if at < last {
			t.Fatalf("op %q out of order in %v", want, ops)
		}
		last = at
	}

	// Topology: the agent container joins only the internal run network,
	// mounts only /plan, and never sees the docker socket.
	agent, ok := f.FindRun("-agent")
	if !ok {
		t.Fatal("agent run not recorded")
	}
	if agent.Network != "agentry-cafe0000-net" {
		t.Errorf("agent network = %q", agent.Network)
	}
	if !onlyPlanAndConversation(agent.Mounts) {
		t.Errorf("agent mounts = %+v", agent.Mounts)
	}
	for _, op := range ops {
		if op == "NetworkConnect:bridge<-agentry-cafe0000-agent" {
			t.Error("agent container was connected to the bridge network")
		}
		if op == "NetworkConnect:bridge<-agentry-cafe0000-gateway" {
			t.Error("gateway was connected to the bridge network: its MCP servers would inherit the mix docker refuses")
		}
	}
	if gw, ok := f.FindRun("-gateway"); !ok || gw.Network != "agentry-cafe0000-net" || len(gw.Publish) != 0 {
		t.Errorf("gateway run = %+v: must sit on the run network only and publish nothing", gw)
	} else if gw.Hostname == "" || gw.Hostname == gw.Name || strings.Contains(gw.Hostname, "agentry-cafe0000") {
		// The gateway finds "its" networks by looking up a container
		// named like its hostname; a hostname that is any run container's
		// name would make every MCP server inherit that network.
		t.Errorf("gateway hostname %q must not be a run container's name", gw.Hostname)
	}
	if !strings.Contains(agent.Mounts[0].Source, "cfg") || strings.Contains(agent.Mounts[0].Source, "@@") {
		t.Errorf("agent mount source unresolved: %q", agent.Mounts[0].Source)
	}
	if agent.Env["MCP_GATEWAY_TOKEN"] == "" || len(agent.Env["MCP_GATEWAY_TOKEN"]) != 32 {
		t.Errorf("agent gateway token = %q", agent.Env["MCP_GATEWAY_TOKEN"])
	}
	if agent.Env["ANTHROPIC_API_KEY"] != "sk-test-key" {
		t.Errorf("model key not resolved: %q", agent.Env["ANTHROPIC_API_KEY"])
	}
	if got := agent.Env["HTTPS_PROXY"]; got != "http://llm-proxy:3128" {
		t.Errorf("HTTPS_PROXY = %q", got)
	}

	// Secret scoping: the manifest secret's VALUE appears in no docker argv
	// or env — it lives only in secrets.env (deleted by teardown).
	for _, c := range f.Calls {
		for k, v := range c.Run.Env {
			if strings.Contains(v, "sekret-value-1234") && k != "ENGINE_TEST_TOKEN" {
				t.Errorf("secret value leaked into %s env %s", c.Run.Name, k)
			}
			if k == "ENGINE_TEST_TOKEN" {
				t.Errorf("manifest secret handed to container %s directly", c.Run.Name)
			}
		}
		for _, a := range c.Run.Argv {
			if strings.Contains(a, "sekret-value-1234") {
				t.Errorf("secret value leaked into %s argv", c.Run.Name)
			}
		}
	}

	// Gateway env: token + resolved bind allowlists.
	gw, _ := f.FindRun("gateway")
	if gw.Env["MCP_GATEWAY_AUTH_TOKEN"] != agent.Env["MCP_GATEWAY_TOKEN"] {
		t.Error("gateway and agent tokens differ")
	}
	if strings.Contains(gw.Env["MCP_GATEWAY_DOCKER_BIND_ALLOWED_PATHS"], "@@") {
		t.Errorf("bind allowlist unresolved: %q", gw.Env["MCP_GATEWAY_DOCKER_BIND_ALLOWED_PATHS"])
	}
	// The gateway's daemon socket is the run's filter, never the daemon's
	// own, and the receipt says so. Where the filter does not run (off
	// Linux) the gateway holds the daemon's own socket, and the receipt
	// says that instead.
	var sockMounts int
	for _, m := range gw.Mounts {
		if m.Target != DockerSocket {
			continue
		}
		sockMounts++
		switch {
		case filterSupported && (m.Source == DockerSocket || !strings.HasSuffix(m.Source, "/docker.sock")):
			t.Errorf("gateway mounts %q at the daemon socket, want the run's filter", m.Source)
		case !filterSupported && m.Source != DockerSocket:
			t.Errorf("gateway mounts %q at the daemon socket, want the daemon's own where the filter does not run", m.Source)
		}
	}
	if sockMounts != 1 {
		t.Errorf("gateway has %d daemon-socket mounts, want 1", sockMounts)
	}
	if !gw.DisableSELinuxLabel {
		t.Error("the gateway lost its SELinux exemption for the socket")
	}
	daemonSays := "only through this run's filter"
	if !filterSupported {
		daemonSays = "the per-run filter runs on Linux only"
	}
	if line := env.CapabilitiesEnforced["daemon"]; !strings.Contains(line, daemonSays) {
		t.Errorf("receipt daemon line = %q, want it to say %q", line, daemonSays)
	}

	// Task reached the agent's stdin.
	if got := f.Foreground["-agent"].GotStdin; got != "the task text" {
		t.Errorf("agent stdin = %q", got)
	}

	// Every container carries the run's label (the sweep finds them by it);
	// the proxy takes the plan's allow list on the plan's port under its
	// alias; the gateway's declared volume is labelled; the probe is bounded,
	// holds the token and goes with its run.
	for _, name := range []string{"-proxy", "-gateway", "-probe", "-agent"} {
		if c, _ := f.FindRun(name); c.Labels["agentry.run"] != "cafe0000" {
			t.Errorf("%s labels = %v, want the run's", name, c.Labels)
		}
	}
	proxy, _ := f.FindRun("-proxy")
	if want := []string{"proxy", "--allow", strings.Join(p.Plan.Proxy.Allow, ","), "--addr", fmt.Sprintf(":%d", spec.ProxyPort)}; !slices.Equal(proxy.Argv, want) || proxy.Alias != spec.ProxyAlias {
		t.Errorf("proxy argv %q alias %q, want %q under %q", proxy.Argv, proxy.Alias, want, spec.ProxyAlias)
	}
	if len(gw.Volumes) != 1 || gw.Volumes[0].Target != gatewayVolumeDir || gw.Volumes[0].Labels["agentry.run"] != "cafe0000" || gw.Alias != spec.GatewayAlias {
		t.Errorf("gateway volumes %+v alias %q", gw.Volumes, gw.Alias)
	}
	probe, _ := f.FindRun("-probe")
	if !slices.Equal(probe.Argv, []string{"probe", "--url", spec.GatewayURL(), "--token-env", spec.GatewayTokenEnv, "--timeout", "90"}) ||
		probe.Env[spec.GatewayTokenEnv] != agent.Env["MCP_GATEWAY_TOKEN"] || !probe.AutoRemove || !agent.AutoRemove {
		t.Errorf("probe %q env %v auto-remove %v, agent auto-remove %v", probe.Argv, probe.Env, probe.AutoRemove, agent.AutoRemove)
	}

	// Teardown: run dir gone, secrets.env gone; receipts remain.
	if _, err := os.Stat(filepath.Join(p.RunRoot, "runs", "cafe0000")); !os.IsNotExist(err) {
		t.Error("run dir survived teardown")
	}
	for _, rel := range []string{"result.json", "receipts/events.ndjson", "receipts/run-plan.json", "receipts/meta.json", "receipts/task.txt", "receipts/gateway.log", "reports"} {
		if _, err := os.Stat(filepath.Join(p.OutDir, rel)); err != nil {
			t.Errorf("output folder missing %s: %v", rel, err)
		}
	}
	// Redaction: no receipt file carries the token or secret.
	filepath.Walk(p.OutDir, func(path string, info os.FileInfo, err error) error { //nolint:errcheck
		if err != nil || info.IsDir() {
			return err
		}
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), "sekret-value-1234") || strings.Contains(string(b), agent.Env["MCP_GATEWAY_TOKEN"]) {
			t.Errorf("receipt %s leaks a secret or token", path)
		}
		return nil
	})
}

func TestRunKeepRunDirStillDeletesSecrets(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	p.KeepRunDir = true
	if _, err := Run(context.Background(), f, p); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(p.RunRoot, "runs", "cafe0000")
	if _, err := os.Stat(runDir); err != nil {
		t.Fatalf("run dir should be kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "cfg", "gateway", "secrets.env")); !os.IsNotExist(err) {
		t.Fatal("secrets.env survived --keep-run-dir")
	}
	// Rendered catalog must carry real paths, spelled as the gateway reads
	// them (on Windows /c/…).
	b, err := os.ReadFile(filepath.Join(runDir, "cfg", "gateway", "catalog.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "@@RUN_") {
		t.Error("rendered catalog still has placeholders")
	}
	if !strings.Contains(string(b), gatewayHostPath(runDir, gatewayOS)) {
		t.Error("rendered catalog lacks the run workspace path")
	}
}

// TestInputsStagedIntoRun pins: --file items land under runs/<id>/inputs,
// basename-rooted, and the rendered plan carries no unresolved inputs
// placeholder.
func TestInputsStagedIntoRun(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	p.KeepRunDir = true
	inputFile := filepath.Join(t.TempDir(), "incident.json")
	if err := os.WriteFile(inputFile, []byte(`{"id":42}`), 0o644); err != nil {
		t.Fatal(err)
	}
	inputDir := filepath.Join(t.TempDir(), "attachments")
	if err := os.MkdirAll(inputDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inputDir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	p.InputPaths = []string{inputFile, inputDir}
	if _, err := Run(context.Background(), f, p); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(p.RunRoot, "runs", "cafe0000")
	for _, rel := range []string{"inputs/incident.json", "inputs/attachments/a.txt"} {
		if _, err := os.Stat(filepath.Join(runDir, rel)); err != nil {
			t.Errorf("staged input missing: %s (%v)", rel, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(runDir, "cfg", "gateway", "catalog.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), gatewayHostPath(filepath.Join(runDir, "inputs"), gatewayOS)+":/inputs:ro") {
		t.Errorf("rendered catalog lacks the ro inputs mount:\n%s", b)
	}
}

func TestInputsDuplicateBasenameRefused(t *testing.T) {
	p, f := fixture(t)
	d1, d2 := t.TempDir(), t.TempDir()
	for _, d := range []string{d1, d2} {
		if err := os.WriteFile(filepath.Join(d, "same.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p.InputPaths = []string{filepath.Join(d1, "same.txt"), filepath.Join(d2, "same.txt")}
	_, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitCLI || !strings.Contains(err.Error(), "basename") {
		t.Fatalf("duplicate basenames must refuse with exit %d, got %v", ExitCLI, err)
	}
}

// TestSecretOverridesBeatEnvironment pins the resolution order: the MCP
// profile's value (SecretOverrides) satisfies a secret the environment
// does not have.
func TestSecretOverridesBeatEnvironment(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	_ = os.Unsetenv("ENGINE_TEST_TOKEN")
	p.SecretOverrides = map[string]string{"ENGINE_TEST_TOKEN": "from-profile"}
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatalf("override should satisfy the secret: %v", err)
	}
	if env.Status != "ok" {
		t.Fatalf("status = %s", env.Status)
	}
	// The override value is held to the same rule as env-sourced values:
	// never in any container env or argv.
	for _, c := range f.Calls {
		for k, v := range c.Run.Env {
			if strings.Contains(v, "from-profile") {
				t.Errorf("profile secret leaked into %s env %s", c.Run.Name, k)
			}
		}
	}

	// An override with no value is no override: the policy source answers.
	t.Setenv("ENGINE_TEST_TOKEN", "from-the-environment")
	p.SecretOverrides = map[string]string{"ENGINE_TEST_TOKEN": ""}
	values, err := secretValues(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := values[compile.SecretKey("ENGINE_TEST_TOKEN")]; got != "from-the-environment" {
		t.Errorf("an empty override gave %q, want the environment's value", got)
	}
}

func TestMissingSecretRefusesBeforeDocker(t *testing.T) {
	p, f := fixture(t)
	_ = os.Unsetenv("ENGINE_TEST_TOKEN")
	env, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitPolicy {
		t.Fatalf("want exit %d, got %v", ExitPolicy, err)
	}
	if env.Status != "error" || !strings.Contains(env.Error, "ENGINE_TEST_TOKEN") {
		t.Fatalf("envelope must name the missing secret: %+v", env)
	}
	for _, op := range f.Ops() {
		if strings.HasPrefix(op, "Run") || strings.HasPrefix(op, "Network") {
			t.Fatalf("docker touched before secret check: %v", f.Ops())
		}
	}
	// The refusal names the source the secrets were looked for in.
	if !strings.Contains(env.Error, "or the "+p.Policy.SecretSource.Mode+" source") {
		t.Errorf("the refusal does not name the secret source: %s", env.Error)
	}

	// Several missing secrets are named in order, whatever order they were
	// found in: the plan's own come first, and the coding agent's stored
	// secret that sorts among them is found last.
	p2, f2 := fixtureEdited(t, nil, func(m *manifest.Manifest) {
		m.Capabilities.Secrets = append(m.Capabilities.Secrets, "SECRET_E", "SECRET_B", "SECRET_D", "SECRET_A", "SECRET_C")
	})
	p2.Plan.Capabilities.Coder = &spec.CoderGrant{Commands: true, Secrets: []string{"MID_CODER"}}
	_ = os.Unsetenv("ENGINE_TEST_TOKEN")
	env2, err := Run(context.Background(), f2, p2)
	wantReason(t, env2, err, &receipt.Reason{Code: receipt.ReasonSecretMissing, Names: []string{"ENGINE_TEST_TOKEN", "MID_CODER", "SECRET_A", "SECRET_B", "SECRET_C", "SECRET_D", "SECRET_E"}})
	if !strings.Contains(env2.Error, "ENGINE_TEST_TOKEN, MID_CODER, SECRET_A, SECRET_B, SECRET_C, SECRET_D, SECRET_E") {
		t.Errorf("the refusal does not list the secrets in order: %s", env2.Error)
	}
}

func TestMissingModelKeyRefuses(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	_ = os.Unsetenv("ANTHROPIC_API_KEY")
	_, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitPolicy {
		t.Fatalf("want exit %d, got %v", ExitPolicy, err)
	}
	if !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Fatalf("error must name the variable: %v", err)
	}
}

func TestGatewayProbeFailureClassifiedAndTornDown(t *testing.T) {
	p, f := fixture(t)
	f.Foreground = map[string]*dockerx.FakeForeground{"-probe": {ExitCode: 1}}
	f.LogsByName = map[string]string{"agentry-cafe0000-gateway": "bind: cannot listen\n"}
	env, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitGateway {
		t.Fatalf("want exit %d, got %v", ExitGateway, err)
	}
	// The step it stopped in, for a driver that keeps no error text.
	if env == nil || env.Stage != receipt.StageInfra {
		t.Errorf("stage = %v, want %q", env, receipt.StageInfra)
	}
	if !strings.Contains(err.Error(), "cannot listen") {
		t.Errorf("gateway diagnostics missing from error: %v", err)
	}
	ops := f.Ops()
	joined := strings.Join(ops, " ")
	for _, want := range []string{"Stop:agentry-cafe0000-gateway", "RemoveForce:agentry-cafe0000-proxy", "NetworkRemove:agentry-cafe0000-net"} {
		if !strings.Contains(joined, want) {
			t.Errorf("teardown after failure missing %s: %v", want, ops)
		}
	}
}

// A run that fails preparing itself, before any container, names that
// step.
func TestAFailureBeforeTheContainersIsStagePrepare(t *testing.T) {
	p, f := fixture(t)
	p.Task = iotest.ErrReader(errors.New("the task file vanished"))
	env, err := Run(context.Background(), f, p)
	if err == nil || env == nil || env.Stage != receipt.StagePrepare {
		t.Fatalf("err %v, envelope %+v; want stage %q", err, env, receipt.StagePrepare)
	}
}

func TestAgentNonZeroExitIsHarnessClass(t *testing.T) {
	p, f := fixture(t)
	f.Foreground = map[string]*dockerx.FakeForeground{
		"-probe": {ExitCode: 0},
		"-agent": {
			Stdout: `{"type":"agent_choice","message":{"content":"half an answer"}}` + "\n" + `{"type":"error","message":{"content":"model refused"}}` + "\n",
			Stderr: "boot: ENGINE_TEST_TOKEN=sekret-value-1234\nfatal: no model\n", ExitCode: 3,
		},
	}
	env, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitHarness {
		t.Fatalf("want exit %d, got %v", ExitHarness, err)
	}
	if env == nil || env.Stage != receipt.StageAgent {
		t.Errorf("stage = %v, want %q", env, receipt.StageAgent)
	}
	if !strings.Contains(err.Error(), "model refused") {
		t.Errorf("harness error detail missing: %v", err)
	}
	// The exit code, the harness's own error and the masked stderr tail, in
	// that order, and the agent's last message still the run's answer.
	if want := "agent exited 3\nharness error: model refused\nagent stderr tail:\nboot: ENGINE_TEST_TOKEN=[redacted]\nfatal: no model"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to hold %q", err.Error(), want)
	}
	if string(env.Result) != `"half an answer"` {
		t.Errorf("result = %s, want the agent's last message", env.Result)
	}

	// A container docker could not run is the gateway class, not the harness's.
	p2, f2 := fixture(t)
	f2.Foreground = map[string]*dockerx.FakeForeground{
		"-probe": {ExitCode: 0},
		"-agent": {Err: errors.New("cannot attach")},
	}
	_, err = Run(context.Background(), f2, p2)
	if !errors.As(err, &ce) || ce.Code != ExitGateway || !strings.Contains(err.Error(), "agent container failed to run") {
		t.Fatalf("want exit %d naming the container, got %v", ExitGateway, err)
	}
}

func TestTurnBudgetKillsRun(t *testing.T) {
	p, f := fixture(t)
	p.Budgets.MaxTurns = 2
	many := strings.Repeat(`{"type":"tool_call"}`+"\n", 5)
	f.Foreground = map[string]*dockerx.FakeForeground{
		"-probe": {ExitCode: 0},
		"-agent": {Stdout: many, Block: true},
	}
	env, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitBudget {
		t.Fatalf("want exit %d, got %v", ExitBudget, err)
	}
	if env.Usage.Turns < 3 {
		t.Errorf("turns = %d, want >2", env.Usage.Turns)
	}
	if !strings.Contains(err.Error(), "turn budget exceeded (2 tool calls)") {
		t.Errorf("error = %q, want the budget named", err.Error())
	}
	if lim := (*LimitReached)(nil); !errors.As(err, &lim) || lim.Limit != LimitTurns || lim.Managed {
		t.Errorf("the failure names its limit as %+v", lim)
	}

	// The limit itself is within the budget, one past it is not.
	for _, tc := range []struct {
		name string
		max  int
		stop bool
	}{{"as many calls as the budget", 2, false}, {"one call past the budget", 1, true}} {
		t.Run(tc.name, func(t *testing.T) {
			p, f := fixture(t)
			happyFake(f) // two tool calls
			p.Budgets.MaxTurns = tc.max
			env, err := Run(context.Background(), f, p)
			if !tc.stop {
				if err != nil || env.Status != "ok" || env.Usage.Turns != 2 {
					t.Fatalf("a run of exactly its budget: %v (%+v)", err, env)
				}
				return
			}
			var ce *ClassifiedError
			if !errors.As(err, &ce) || ce.Code != ExitBudget || !strings.Contains(err.Error(), "turn budget exceeded (1 tool calls)") {
				t.Fatalf("want exit %d naming the budget, got %v", ExitBudget, err)
			}
		})
	}
}

// The cost ceiling stops a run whose harness reports a running cost past
// it, and not one that reports exactly the ceiling.
func TestCostBudgetKillsRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ceiling float64
		stop    bool
	}{{"a ceiling the cost reaches", 0.05, false}, {"a ceiling the cost passes", 0.04, true}} {
		t.Run(tc.name, func(t *testing.T) {
			p, f := fixture(t)
			happyFake(f) // reports a running cost of $0.05
			p.Budgets.MaxCostUSD = tc.ceiling
			env, err := Run(context.Background(), f, p)
			if !tc.stop {
				if err != nil || env.Status != "ok" || env.Usage.CostUSD != 0.05 {
					t.Fatalf("a run that reached its ceiling: %v (%+v)", err, env)
				}
				return
			}
			var ce *ClassifiedError
			if !errors.As(err, &ce) || ce.Code != ExitBudget || !strings.Contains(err.Error(), "cost budget exceeded (harness reported $0.0500, budget $0.04)") {
				t.Fatalf("want exit %d naming the cost and the ceiling, got %v", ExitBudget, err)
			}
			if env.ExitCode != ExitBudget || env.Status != "error" {
				t.Fatalf("envelope = %+v", env)
			}
			if lim := (*LimitReached)(nil); !errors.As(err, &lim) || lim.Limit != LimitCost || lim.Managed {
				t.Errorf("the failure names its limit as %+v", lim)
			}
		})
	}

	// A harness the provider turned away before its first tool call is started
	// again, and what the first start spent counts against the ceiling.
	t.Run("the cost of an earlier start counts", func(t *testing.T) {
		was := capacityWait
		capacityWait = 10 * time.Millisecond
		t.Cleanup(func() { capacityWait = was })
		p, f := fixture(t)
		happyFake(f)
		p.Budgets.MaxCostUSD = 0.07 // each start costs less; the two together cost $0.08
		var starts int
		turnedAway := `{"type":"stream_stopped","usage":{"input_tokens":7,"output_tokens":0,"cost":0.03}}` + "\n" +
			`{"type":"error","error":"model failed: 529 Overloaded {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}","code":"model_error"}` + "\n"
		answered := f.Foreground["-agent"].Stdout
		f.Foreground["-agent"] = &dockerx.FakeForeground{Handler: func(_ context.Context, _ dockerx.RunSpec, _ io.Reader, stdout, _ io.Writer) (int, error) {
			starts++
			if starts == 1 {
				_, err := io.WriteString(stdout, turnedAway)
				return 1, err
			}
			_, err := io.WriteString(stdout, answered)
			return 0, err
		}}
		_, err := Run(context.Background(), f, p)
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitBudget || !strings.Contains(err.Error(), "cost budget exceeded (harness reported $0.0800, budget $0.07)") {
			t.Fatalf("want exit %d naming both starts' cost, got %v after %d starts", ExitBudget, err, starts)
		}
	})
}

func TestTimeoutKillsRun(t *testing.T) {
	p, f := fixture(t)
	p.Budgets.TimeoutSeconds = 1
	f.Foreground = map[string]*dockerx.FakeForeground{
		"-probe": {ExitCode: 0},
		"-agent": {Block: true},
	}
	_, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitTimeout || !strings.Contains(err.Error(), "run timed out after 1s") {
		t.Fatalf("want exit %d naming the timeout, got %v", ExitTimeout, err)
	}
	if lim := (*LimitReached)(nil); !errors.As(err, &lim) || lim.Limit != LimitTime || lim.Managed {
		t.Errorf("the failure names its limit as %+v", lim)
	}
}

func TestRunWithoutTimeoutHasNoAgentDeadlineAndRecordsZero(t *testing.T) {
	p, f := fixture(t)
	p.Budgets.TimeoutSeconds = 0
	happyFake(f)
	agentOutput := f.Foreground["-agent"].Stdout
	observed := make(chan error, 1)
	f.Foreground["-agent"] = &dockerx.FakeForeground{
		Handler: func(ctx context.Context, _ dockerx.RunSpec, _ io.Reader, stdout, _ io.Writer) (int, error) {
			contextErr := ctx.Err()
			if deadline, ok := ctx.Deadline(); ok {
				contextErr = fmt.Errorf("agent has deadline %s", deadline)
			}
			observed <- contextErr
			_, err := io.WriteString(stdout, agentOutput)
			return 0, err
		},
	}
	env, err := Run(context.Background(), f, p)
	if err != nil || env == nil || env.Status != "ok" || env.ExitCode != ExitOK {
		t.Fatalf("untimed run: envelope=%+v error=%v", env, err)
	}
	select {
	case err := <-observed:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("the fake agent never observed its context")
	}
	b, err := os.ReadFile(filepath.Join(p.OutDir, "receipts", "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Budgets map[string]int `json:"budgets"`
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		t.Fatal(err)
	}
	if timeout, present := meta.Budgets["timeoutSeconds"]; !present || timeout != 0 {
		t.Fatalf("receipt timeoutSeconds = %d, present=%t; want explicit zero", timeout, present)
	}
}

func TestJSONResultKindEnforced(t *testing.T) {
	p, _ := fixture(t)
	// Recompile with an output schema so ResultKind flips to json.
	if err := os.WriteFile(filepath.Join(p.WorkspaceSrc, compile.OutputSchemaFile), []byte(`{"type":"object","required":["answer"],"properties":{"answer":{"type":"integer"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse([]byte(engineManifest))
	if err != nil {
		t.Fatal(err)
	}
	planDir := filepath.Join(t.TempDir(), "plan")
	plan, err := compile.Compile(compile.Inputs{
		Manifest: m, Digest: "sha256:feedface", Source: "local",
		WorkspaceDir: p.WorkspaceSrc, Policy: p.Policy, PolicySHA: "sha",
		RunnerImage: "agentry-runner:test",
	}, planDir)
	if err != nil {
		t.Fatal(err)
	}
	p.Plan, p.PlanDir = plan, planDir

	t.Run("garbage output is exit 17", func(t *testing.T) {
		f := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
			"-probe": {ExitCode: 0},
			"-agent": {Stdout: `{"type":"agent_choice","message":{"content":"not json at all"}}` + "\n"},
		}}
		q := p
		q.OutDir = t.TempDir()
		_, err := Run(context.Background(), f, q)
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitOutputSchema || !strings.Contains(err.Error(), "is not valid JSON") {
			t.Fatalf("want exit %d naming the JSON, got %v", ExitOutputSchema, err)
		}
	})
	// A schema violation: valid JSON that violates the schema is exit 17
	// too, with the violation named.
	t.Run("schema violation is exit 17", func(t *testing.T) {
		line, _ := json.Marshal(map[string]any{"type": "agent_choice", "message": map[string]any{"content": `{"answer":"forty-two"}`}})
		f := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
			"-probe": {ExitCode: 0},
			"-agent": {Stdout: string(line) + "\n"},
		}}
		q := p
		q.OutDir = t.TempDir()
		_, err := Run(context.Background(), f, q)
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitOutputSchema || !strings.Contains(err.Error(), "does not satisfy") {
			t.Fatalf("want exit %d naming the violation, got %v", ExitOutputSchema, err)
		}
	})
	// The shape of a real run (docker-agent 1.128.0, qwen3.8-flash-next):
	// every tool ran, then the model streamed its whole answer as
	// reasoning and sent no message. The run is still refused, and the
	// reason says where the answer went.
	t.Run("an answer only in reasoning is exit 17 with its reason", func(t *testing.T) {
		f := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
			"-probe": {ExitCode: 0},
			"-agent": {Stdout: strings.Join([]string{
				`{"type":"stream_started"}`,
				`{"type":"tool_call","tool_call":{"id":"c1","function":{"name":"list_inputs","arguments":"{}"}}}`,
				`{"type":"tool_call_response","tool_call_id":"c1","response":"a.csv"}`,
				`{"type":"message_added"}`,
				`{"type":"agent_choice_reasoning","content":"{\"answer\""}`,
				`{"type":"agent_choice_reasoning","content":":42}"}`,
				`{"type":"token_usage","usage":{"input_tokens":10,"output_tokens":5,"cost":0}}`,
				`{"type":"stream_stopped","reason":"normal"}`,
			}, "\n") + "\n"},
		}}
		q := p
		q.OutDir = t.TempDir()
		env, err := Run(context.Background(), f, q)
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitOutputSchema || !strings.Contains(err.Error(), "reasoning") {
			t.Fatalf("want exit %d naming the reasoning, got %v", ExitOutputSchema, err)
		}
		if env == nil || env.Reason == nil || env.Reason.Code != receipt.ReasonAnswerInReasoning {
			t.Fatalf("envelope reason = %+v, want %s", env, receipt.ReasonAnswerInReasoning)
		}
		if env.Stage != receipt.StageOutput || env.Usage.Turns != 1 {
			t.Fatalf("stage %q, turns %d; want output, 1", env.Stage, env.Usage.Turns)
		}
		if string(env.Result) == `{"answer":42}` {
			t.Fatal("the reasoning was taken as the result")
		}
	})
	t.Run("a failed answer after reasoning carries no reasoning reason", func(t *testing.T) {
		f := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
			"-probe": {ExitCode: 0},
			"-agent": {Stdout: `{"type":"agent_choice_reasoning","content":"thinking"}` + "\n" +
				`{"type":"agent_choice","content":"not json"}` + "\n"},
		}}
		q := p
		q.OutDir = t.TempDir()
		env, err := Run(context.Background(), f, q)
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitOutputSchema {
			t.Fatalf("want exit %d, got %v", ExitOutputSchema, err)
		}
		if env == nil || env.Reason != nil {
			t.Fatalf("reason = %+v, want none", env.Reason)
		}
	})
	t.Run("a schema violation before trailing reasoning keeps its own error", func(t *testing.T) {
		f := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
			"-probe": {ExitCode: 0},
			"-agent": {Stdout: `{"type":"agent_choice","content":"{\"answer\":\"forty-two\"}"}` + "\n" +
				`{"type":"agent_choice_reasoning","content":"done"}` + "\n"},
		}}
		q := p
		q.OutDir = t.TempDir()
		env, err := Run(context.Background(), f, q)
		if err == nil || !strings.Contains(err.Error(), "does not satisfy") || env.Reason != nil {
			t.Fatalf("want the schema violation and no reason, got %v (reason %+v)", err, env.Reason)
		}
	})
	t.Run("fenced json accepted", func(t *testing.T) {
		final := map[string]any{
			"type":    "agent_choice",
			"message": map[string]any{"content": "```json\n{\"answer\":42}\n```"},
		}
		line, err := json.Marshal(final)
		if err != nil {
			t.Fatal(err)
		}
		f := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
			"-probe": {ExitCode: 0},
			"-agent": {Stdout: string(line) + "\n"},
		}}
		q := p
		q.OutDir = t.TempDir()
		env, err := Run(context.Background(), f, q)
		if err != nil {
			t.Fatalf("fenced JSON should parse: %v", err)
		}
		if string(env.Result) != `{"answer":42}` {
			t.Errorf("result = %s", env.Result)
		}
	})
	t.Run("a fence with no language is unwrapped too", func(t *testing.T) {
		line, _ := json.Marshal(map[string]any{"type": "agent_choice", "message": map[string]any{"content": "```\n{\"answer\":42}\n```"}})
		f := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
			"-probe": {ExitCode: 0},
			"-agent": {Stdout: string(line) + "\n"},
		}}
		q := p
		q.OutDir = t.TempDir()
		env, err := Run(context.Background(), f, q)
		if err != nil {
			t.Fatalf("plain-fenced JSON should parse: %v", err)
		}
		if string(env.Result) != `{"answer":42}` {
			t.Errorf("result = %s", env.Result)
		}
	})
	// A tool call written as text is exit 14 in a text run; in a json run the
	// message is simply not the declared JSON, exit 17.
	t.Run("a tool call written as text is not json", func(t *testing.T) {
		leaked := "Let me try that approach again.\n</parameter>\n</function>\n</tool_call>"
		line, _ := json.Marshal(map[string]any{"type": "agent_choice", "message": map[string]any{"content": leaked}})
		f := &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
			"-probe": {ExitCode: 0},
			"-agent": {Stdout: string(line) + "\n"},
		}}
		q := p
		q.OutDir = t.TempDir()
		_, err := Run(context.Background(), f, q)
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitOutputSchema {
			t.Fatalf("want exit %d, got %v", ExitOutputSchema, err)
		}
	})
	answered := func() *dockerx.Fake {
		line, _ := json.Marshal(map[string]any{"type": "agent_choice", "message": map[string]any{"content": `{"answer":42}`}})
		return &dockerx.Fake{Foreground: map[string]*dockerx.FakeForeground{
			"-probe": {ExitCode: 0},
			"-agent": {Stdout: string(line) + "\n"},
		}}
	}
	schemaPath := filepath.Join(p.WorkspaceSrc, compile.OutputSchemaFile)
	// The schema the run reads is the one the plan was compiled with.
	t.Run("a schema changed after the compile is refused", func(t *testing.T) {
		orig, err := os.ReadFile(schemaPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.WriteFile(schemaPath, orig, 0o644) })
		if err := os.WriteFile(schemaPath, []byte(`{"type":"object"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		q := p
		q.OutDir = t.TempDir()
		_, err = Run(context.Background(), answered(), q)
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitVerify || !strings.Contains(err.Error(), "does not match the plan's recorded digest") {
			t.Fatalf("want exit %d naming the digest, got %v", ExitVerify, err)
		}
	})
	t.Run("a schema that is gone is refused", func(t *testing.T) {
		orig, err := os.ReadFile(schemaPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.WriteFile(schemaPath, orig, 0o644) })
		if err := os.Remove(schemaPath); err != nil {
			t.Fatal(err)
		}
		q := p
		q.OutDir = t.TempDir()
		_, err = Run(context.Background(), answered(), q)
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitCompile || !strings.Contains(err.Error(), "read "+compile.OutputSchemaFile) {
			t.Fatalf("want exit %d naming the file, got %v", ExitCompile, err)
		}
	})
	t.Run("a schema that does not compile is refused", func(t *testing.T) {
		orig, err := os.ReadFile(schemaPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.WriteFile(schemaPath, orig, 0o644) })
		if err := os.WriteFile(schemaPath, []byte(`{"type":"nonsense"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		plan := *p.Plan
		plan.Output.SchemaSHA256 = "" // the digest check is for a schema that was recorded
		q := p
		q.Plan, q.OutDir = &plan, t.TempDir()
		_, err = Run(context.Background(), answered(), q)
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitCompile || !strings.Contains(err.Error(), compile.OutputSchemaFile+":") {
			t.Fatalf("want exit %d naming the file, got %v", ExitCompile, err)
		}
	})
}

// serverFixture is fixture with one declared MCP server in the plan and a
// server store, the shape a run with capabilities.mcpServers has.
func serverFixture(t *testing.T) (Params, *dockerx.Fake) {
	t.Helper()
	p, f := fixture(t)
	srv := spec.MCPServerSpec{
		Name: "mcp-npm-scope-server-x", Source: "npm", Package: "@scope/server-x", Version: "1.2.3",
		Image: "node:22-alpine", Command: []string{"/opt/agentry-mcp/npm-scope-server-x/node_modules/.bin/server-x"},
		StoreSubdir: "npm-scope-server-x", Egress: []string{"api.example"},
	}
	plan, err := compile.Compile(compile.Inputs{
		Manifest: mustManifest(t), Digest: "sha256:feedface", Source: "local",
		WorkspaceDir: p.WorkspaceSrc, Policy: p.Policy, PolicySHA: "sha", RunnerImage: "agentry-runner:test",
		MCPServers: []spec.MCPServerSpec{srv},
	}, p.PlanDir)
	if err != nil {
		t.Fatal(err)
	}
	p.Plan = plan
	p.ServersDir = t.TempDir()
	return p, f
}

func mustManifest(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse([]byte(engineManifest))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestDeclaredServerThatDidNotStartFailsTheRun: the gateway logs "Can't
// start <server>" and carries on without it; the engine must not — a
// run without a declared server is not the run the contract described,
// so it is the gateway/environment failure class, with the gateway's
// own line in the error and no agent container run.
func TestDeclaredServerThatDidNotStartFailsTheRun(t *testing.T) {
	p, f := serverFixture(t)
	happyFake(f)
	f.LogsByName = map[string]string{"agentry-cafe0000-gateway": strings.Join([]string{
		"- Those servers are enabled: agentry-tools, mcp-npm-scope-server-x",
		"- mcp-npm-scope-server-x: Error: cannot open /data: read-only file system",
		"  > Can't start mcp-npm-scope-server-x: failed to connect: calling \"initialize\": EOF",
		"> 3 tools listed in 1.2s",
	}, "\n") + "\n"}
	_, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitGateway {
		t.Fatalf("want exit %d, got %v", ExitGateway, err)
	}
	if !strings.Contains(err.Error(), "@scope/server-x") || !strings.Contains(err.Error(), "Can't start mcp-npm-scope-server-x") || !strings.Contains(err.Error(), "read-only file system") {
		t.Errorf("error must name the server, quote the gateway and carry the server's own output: %v", err)
	}
	for _, op := range f.Ops() {
		if strings.HasPrefix(op, "RunForeground:agentry-cafe0000-agent") {
			t.Error("the agent ran without its declared server")
		}
	}
	if r := receipt.ReasonOf(err); r == nil || r.Code != receipt.ReasonMCPStartFailed || !slices.Equal(r.Names, []string{"npm:@scope/server-x"}) {
		t.Errorf("reason = %+v, want the server named", r)
	}

	// A server that started and could not list its tools is refused the same way.
	p2, f2 := serverFixture(t)
	happyFake(f2)
	f2.LogsByName = map[string]string{"agentry-cafe0000-gateway": "  > Can't list tools mcp-npm-scope-server-x: calling \"tools/list\": EOF\n"}
	_, err = Run(context.Background(), f2, p2)
	if !errors.As(err, &ce) || ce.Code != ExitGateway || !strings.Contains(err.Error(), "@scope/server-x") || !strings.Contains(err.Error(), "Can't list tools mcp-npm-scope-server-x") {
		t.Errorf("a server that could not list its tools: %v", err)
	}

	// The tail of the server's own output is its last fifteen lines.
	p3, f3 := serverFixture(t)
	happyFake(f3)
	var logLines []string
	for i := 1; i <= 20; i++ {
		logLines = append(logLines, fmt.Sprintf("- mcp-npm-scope-server-x: output-%02d", i))
	}
	logLines = append(logLines, "  > Can't start mcp-npm-scope-server-x: failed to connect: EOF")
	f3.LogsByName = map[string]string{"agentry-cafe0000-gateway": strings.Join(logLines, "\n") + "\n"}
	_, err = Run(context.Background(), f3, p3)
	if err == nil || !strings.Contains(err.Error(), "server output tail:\noutput-06\n") || !strings.HasSuffix(err.Error(), "\noutput-20") || strings.Contains(err.Error(), "output-05") {
		t.Errorf("the server output tail: %v", err)
	}
}

// TestTheToolsServerThatDidNotStartFailsTheRun: the gateway carries on
// without the run's own tools server when it cannot start it or list its
// tools, and the engine does not: the agent would have none of its tools.
func TestTheToolsServerThatDidNotStartFailsTheRun(t *testing.T) {
	for name, line := range map[string]string{
		"it did not start":      "  > Can't start agentry-tools: failed to connect: calling \"initialize\": EOF",
		"it did not list tools": "  > Can't list tools agentry-tools: calling \"tools/list\": EOF",
	} {
		t.Run(name, func(t *testing.T) {
			p, f := fixture(t)
			happyFake(f)
			f.LogsByName = map[string]string{"agentry-cafe0000-gateway": "- Those servers are enabled: agentry-tools\n" + line + "\n"}
			_, err := Run(context.Background(), f, p)
			var ce *ClassifiedError
			if !errors.As(err, &ce) || ce.Code != ExitGateway || !strings.Contains(err.Error(), "the run's tools server did not start") || !strings.Contains(err.Error(), strings.TrimSpace(line)) {
				t.Fatalf("want exit %d naming the tools server and quoting the gateway, got %v", ExitGateway, err)
			}
			if _, ran := f.FindRun("-agent"); ran {
				t.Error("the agent ran without its tools server")
			}
		})
	}
}

// TestDeclaredServerStartedRunsTheAgent: the same plan with a clean
// gateway log runs to completion.
func TestDeclaredServerStartedRunsTheAgent(t *testing.T) {
	p, f := serverFixture(t)
	happyFake(f)
	f.LogsByName = map[string]string{"agentry-cafe0000-gateway": "- Those servers are enabled: agentry-tools, mcp-npm-scope-server-x\n> 4 tools listed in 1.2s\n"}
	env, err := Run(context.Background(), f, p)
	if err != nil || env.Status != "ok" {
		t.Fatalf("run with a started server failed: %v", err)
	}
}

// TestReceiptNamesResolvedExecPackages: the resolved versions the exec
// image build recorded are appended to the receipt's exec line, after
// the compiled text, so the receipt names the packages as installed; a
// run with none appends nothing.
func TestReceiptNamesResolvedExecPackages(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	p.Plan.Enforcement["exec"] = "run_command restricted to argv0 allowlist + shim PATH {git}; …"
	p.ExecPackages = []string{"git-2.49.1-r0", "jq-1.8.2-r0"}
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatal(err)
	}
	got := env.CapabilitiesEnforced["exec"]
	if !strings.HasPrefix(got, "run_command restricted") || !strings.HasSuffix(got, "; packages resolved at image build: git-2.49.1-r0, jq-1.8.2-r0") {
		t.Fatalf("exec line = %q", got)
	}
	// The plan's own map is not rewritten under the caller's feet.
	if strings.Contains(p.Plan.Enforcement["exec"], "resolved at image build") {
		t.Fatal("the plan's enforcement map was mutated")
	}

	p2, f2 := fixture(t)
	happyFake(f2)
	env2, err := Run(context.Background(), f2, p2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(env2.CapabilitiesEnforced["exec"], "resolved at image build") {
		t.Fatalf("no packages, yet the receipt claims a build: %q", env2.CapabilitiesEnforced["exec"])
	}
}

// TestRunInterruptedTearsDownAndWritesEnvelope: a cancelled context —
// main's SIGINT — ends the agent, runs the teardown on the way out, and
// writes result.json with status error and the word "interrupted" under
// the cli class, so an interrupted run leaves its receipts where a
// process killed by the signal left nothing.
func TestRunInterruptedTearsDownAndWritesEnvelope(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	f.Foreground["-agent"] = &dockerx.FakeForeground{Block: true}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	env, err := Run(ctx, f, p)
	if err == nil {
		t.Fatal("an interrupted run must fail")
	}
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitCLI || ce.Err.Error() != "interrupted" {
		t.Fatalf("classification: %v", err)
	}
	if env == nil || env.Status != "error" || env.Error != "interrupted" {
		t.Fatalf("envelope: %+v", env)
	}
	b, rerr := os.ReadFile(filepath.Join(p.OutDir, "result.json"))
	if rerr != nil {
		t.Fatalf("result.json not written: %v", rerr)
	}
	if !strings.Contains(string(b), `"exitClass": "cli"`) || !strings.Contains(string(b), `"error": "interrupted"`) {
		t.Fatalf("result.json: %s", b)
	}
	ops := f.Ops()
	joined := strings.Join(ops, "\n")
	if !strings.Contains(joined, "Stop:agentry-cafe0000-gateway") || !strings.Contains(joined, "NetworkRemove:agentry-cafe0000-net") {
		t.Fatalf("teardown did not run: %v", ops)
	}
}

// TestReceiptsRedactSecretsFromLogs: a declared server that prints its
// environment, an agent whose stderr echoes a credential and a gateway
// line that quotes one all leave their values out of the receipts —
// gateway.log, proxy.log, agent-stderr.log, result.json and the run's
// error — while a receipt that carries none is written byte for byte as
// the container produced it.
func TestReceiptsRedactSecretsFromLogs(t *testing.T) {
	const secret, apiKey, serverSecret = "sekret-value-1234", "sk-test-key", "server-sekret-5678"
	t.Run("start failure quotes the server's output masked", func(t *testing.T) {
		p, f := serverFixture(t)
		happyFake(f)
		// The server's own secret is resolved from the same source as the
		// agent's and masked the same way.
		p.Plan.MCPServers[0].Secrets = []string{"SERVER_TEST_TOKEN"}
		t.Setenv("SERVER_TEST_TOKEN", serverSecret)
		f.LogsByName = map[string]string{"agentry-cafe0000-gateway": strings.Join([]string{
			"- Those servers are enabled: agentry-tools, mcp-npm-scope-server-x",
			"- mcp-npm-scope-server-x: env: ENGINE_TEST_TOKEN=" + secret + " SERVER_TEST_TOKEN=" + serverSecret,
			"- mcp-npm-scope-server-x: Error: 401 from api.example with token " + serverSecret,
			"  > Can't start mcp-npm-scope-server-x: failed to connect: calling \"initialize\": EOF",
		}, "\n") + "\n"}
		env, err := Run(context.Background(), f, p)
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitGateway {
			t.Fatalf("want exit %d, got %v", ExitGateway, err)
		}
		for name, text := range map[string]string{"error": err.Error(), "envelope": env.Error} {
			if strings.Contains(text, secret) || strings.Contains(text, serverSecret) {
				t.Errorf("%s carries a secret: %s", name, text)
			}
			if !strings.Contains(text, "ENGINE_TEST_TOKEN=[redacted] SERVER_TEST_TOKEN=[redacted]") || !strings.Contains(text, "token [redacted]") || !strings.Contains(text, "Can't start mcp-npm-scope-server-x") {
				t.Errorf("%s lost the masked tail or the gateway's line: %s", name, text)
			}
		}
		b, rerr := os.ReadFile(filepath.Join(p.OutDir, "result.json"))
		if rerr != nil || strings.Contains(string(b), secret) || strings.Contains(string(b), serverSecret) {
			t.Errorf("result.json: %v %s", rerr, b)
		}
	})
	t.Run("receipts of a completed run", func(t *testing.T) {
		p, f := fixture(t)
		happyFake(f)
		assertReceiptsRedact(t, p, f)
	})
}

// assertReceiptsRedact runs a completed run whose harness, gateway and
// result carry ENGINE_TEST_TOKEN's value and the model key, and holds
// every receipt to the masked form.
func assertReceiptsRedact(t *testing.T, p Params, f *dockerx.Fake) {
	t.Helper()
	const secret, apiKey = "sekret-value-1234", "sk-test-key"
	f.Foreground["-agent"].Stdout = strings.Replace(f.Foreground["-agent"].Stdout, "final answer", "the key is "+apiKey+" and the token "+secret, 1)
	f.Foreground["-agent"].Stderr = "harness boot\nDEBUG env ENGINE_TEST_TOKEN=" + secret + "\nANTHROPIC_API_KEY=" + apiKey + "\n"
	f.LogsByName = map[string]string{
		"agentry-cafe0000-gateway": "- Those servers are enabled: agentry-tools\n- agentry-tools: fetch: Authorization: Bearer " + secret + "\n",
		"agentry-cafe0000-proxy":   "allow api.example:443\n",
	}
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, want := string(env.Result), `"the key is [redacted] and the token [redacted]"`; got != want {
		t.Errorf("result = %s, want %s", got, want)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(env.Receipts.Dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return string(b)
	}
	if got := read("gateway.log"); strings.Contains(got, secret) || !strings.Contains(got, "Bearer [redacted]") {
		t.Errorf("gateway.log = %q", got)
	}
	if got := read("agent-stderr.log"); got != "harness boot\nDEBUG env ENGINE_TEST_TOKEN=[redacted]\nANTHROPIC_API_KEY=[redacted]\n" {
		t.Errorf("agent-stderr.log = %q", got)
	}
	// The event stream is the run's primary receipt: masked line by
	// line as it arrives, the harness's JSON still parseable.
	if got := read("events.ndjson"); strings.Contains(got, secret) || strings.Contains(got, apiKey) || !strings.Contains(got, `"content":"the key is [redacted] and the token [redacted]"`) {
		t.Errorf("events.ndjson = %q", got)
	}
	// Nothing to mask: byte-identical to what the container produced.
	if got := read("proxy.log"); got != "allow api.example:443\n" {
		t.Errorf("proxy.log = %q", got)
	}
	b, err := os.ReadFile(filepath.Join(p.OutDir, "result.json"))
	if err != nil || strings.Contains(string(b), secret) || strings.Contains(string(b), apiKey) {
		t.Errorf("result.json leaks: %v %s", err, b)
	}
	// What a reader is later shown of the run is read from those receipts:
	// its report, as text and as JSON, and its transcript carry the masked
	// form too.
	report, err := runreport.Load(p.OutDir)
	if err != nil {
		t.Fatalf("the run's report: %v", err)
	}
	var text bytes.Buffer
	if err := report.Text(&text); err != nil {
		t.Fatal(err)
	}
	doc, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{"the report": text.String(), "the report as JSON": string(doc), "the transcript": report.Transcript()} {
		if strings.Contains(got, secret) || strings.Contains(got, apiKey) {
			t.Errorf("%s carries a secret: %s", name, got)
		}
	}
	if got := report.Transcript(); !strings.Contains(got, "the key is [redacted] and the token [redacted]") {
		t.Errorf("the transcript lost the masked answer: %s", got)
	}
}

// A policy runtime reaches every container class that holds under it: the
// agent — the stranger's code — and the gateway's health probe, each with
// the run network's aliases pinned; the runner's own proxy and gateway
// stay on the daemon's default, and the receipt names each class and why;
// without one, no container is asked for a runtime and the receipt says
// nothing.
func TestRunUnderAPolicyRuntime(t *testing.T) {
	p, f := fixtureWith(t, func(pol *policy.Policy) { pol.Docker.Runtime = "runsc" })
	happyFake(f)
	// A plan compiled with an older line says less; the receipt's line is
	// the run's own.
	p.Plan.Enforcement["runtime"] = "runsc: a plan's older line"
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if p.Plan.Runtime() != "runsc" {
		t.Fatalf("plan runtime = %q", p.Plan.Runtime())
	}
	for _, sandboxed := range []string{"-agent", "-probe"} {
		c, ok := f.FindRun(sandboxed)
		if !ok || c.Runtime != "runsc" {
			t.Fatalf("%s runtime = %q (found %v), want runsc", sandboxed, c.Runtime, ok)
		}
		if len(c.ExtraHosts) != 2 || !strings.HasPrefix(c.ExtraHosts[0], "gateway:") || !strings.HasPrefix(c.ExtraHosts[1], "llm-proxy:") {
			t.Fatalf("%s extra hosts = %v, want the gateway and llm-proxy aliases pinned", sandboxed, c.ExtraHosts)
		}
	}
	for _, infra := range []string{"-proxy", "-gateway"} {
		c, ok := f.FindRun(infra)
		if !ok {
			t.Fatalf("no %s container ran", infra)
		}
		if c.Runtime != "" || len(c.ExtraHosts) != 0 {
			t.Errorf("%s holds no sandbox and must stay on the daemon's default: runtime=%q hosts=%v", c.Name, c.Runtime, c.ExtraHosts)
		}
	}
	line := env.CapabilitiesEnforced["runtime"]
	launched := "the tools server, which the gateway launches, is given runsc by the run's docker filter"
	if !filterSupported {
		launched = "the tools server, which the gateway launches, takes the daemon's default: the docker filter that sets the runtime runs on Linux only"
	}
	for _, want := range []string{"runsc: created with docker --runtime runsc, each checked by reading the runtime the engine gave it back before it starts: the agent container", "the gateway's health probe",
		launched, "daemon's default runtime", "the llm-proxy (", "the gateway ("} {
		if !strings.Contains(line, want) {
			t.Errorf("receipt runtime line lacks %q: %q", want, line)
		}
	}
	// The fixture declares the agent's own egress, whose fetch reaches its
	// host through the gateway's L7 relay.
	if strings.Contains(line, "older line") || !strings.Contains(line, "the relays (") {
		t.Errorf("receipt runtime line = %q: the plan's text, or no relays for a run whose agent declares egress", line)
	}
}

// With the host's name servers named, the llm-proxy runs under the
// runtime too, on an egress network of the run's own joined at create and
// reading the run's own resolv.conf; with docker.gatewayRuntime, the
// gateway under that. Nothing is connected after start.
func TestRunUnderARuntimeWithTheHostsResolvers(t *testing.T) {
	p, f := fixtureWith(t, func(pol *policy.Policy) {
		pol.Docker.Runtime = "runsc"
		pol.Docker.GatewayRuntime = "runsc-uds"
		pol.Docker.Resolvers = []string{"192.0.2.53"}
	})
	happyFake(f)
	var conf string
	prev := f.OnDetached
	f.OnDetached = func(r dockerx.RunSpec) {
		if strings.HasSuffix(r.Name, "-proxy") {
			for _, m := range r.Mounts {
				if m.Target == "/etc/resolv.conf" {
					b, _ := os.ReadFile(m.Source)
					conf = string(b)
				}
			}
		}
		if prev != nil {
			prev(r)
		}
	}
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	proxy, ok := f.FindRun("-proxy")
	if !ok {
		t.Fatal("no proxy ran")
	}
	if proxy.Runtime != "runsc" || len(proxy.ExtraNetworks) != 1 || !strings.HasSuffix(proxy.ExtraNetworks[0], "-egress") {
		t.Fatalf("proxy runtime=%q networks=%v, want runsc on the run's egress network", proxy.Runtime, proxy.ExtraNetworks)
	}
	for _, m := range proxy.Mounts {
		if m.Target == "/etc/resolv.conf" && !m.ReadOnly {
			t.Errorf("the proxy's resolv.conf is writable: %+v", m)
		}
	}
	if !strings.Contains(conf, "nameserver 192.0.2.53\n") {
		t.Errorf("the resolv.conf the proxy started with = %q", conf)
	}
	created := false
	for _, c := range f.Calls {
		if c.Op == "NetworkConnect" {
			t.Errorf("a connect after start under the runtime: %s", c.Arg)
		}
		if c.Op == "NetworkCreate" && c.Arg == proxy.ExtraNetworks[0]+"(internal=false)" {
			created = true
		}
	}
	if !created {
		t.Errorf("the egress network %s was never created", proxy.ExtraNetworks[0])
	}
	line := env.CapabilitiesEnforced["runtime"]
	if !filterSupported {
		// The gateway's runtime opens the filter's socket, and the filter
		// gives the relays theirs: neither applies where it does not run,
		// and the line says so.
		if gw, _ := f.FindRun("-gateway"); gw.Runtime != "" {
			t.Errorf("gateway runtime = %q without the docker filter, want the daemon's default", gw.Runtime)
		}
		for _, want := range []string{"the llm-proxy (on an egress network of the run's own", "docker.gatewayRuntime is not applied",
			"; the llm-proxy resolves host names through 192.0.2.53 (docker.resolvers)"} {
			if !strings.Contains(line, want) {
				t.Errorf("receipt runtime line lacks %q: %q", want, line)
			}
		}
		return
	}
	if gw, _ := f.FindRun("-gateway"); gw.Runtime != "runsc-uds" {
		t.Errorf("gateway runtime = %q, want runsc-uds", gw.Runtime)
	}
	for _, want := range []string{"the llm-proxy (on an egress network of the run's own", "the gateway is created with docker --runtime runsc-uds",
		"through 192.0.2.53 (docker.resolvers)", "no container class of the run is on the daemon's default runtime",
		// Several classes: joined with "and", the relays' clause theirs
		// alone, and "each".
		"; the llm-proxy and the relays (which the filter gives runsc) resolve host names through 192.0.2.53 (docker.resolvers), from a resolv.conf of the run's own bound read-only in place of docker's, each created with every network it joins"} {
		if !strings.Contains(line, want) {
			t.Errorf("receipt runtime line lacks %q: %q", want, line)
		}
	}
}

// A host-run harness's proxy publishes ports to the host and stays on the
// daemon's default even with resolvers; so does the gateway without
// docker.gatewayRuntime, and the line names both.
func TestTheRuntimeLineNamesWhatStaysOnTheDefault(t *testing.T) {
	withFilter(t, true)
	p, _ := fixtureWith(t, func(pol *policy.Policy) {
		pol.Docker.Runtime = "runsc"
		pol.Docker.Resolvers = []string{"192.0.2.53"}
	})
	p.Plan.Harness.Host = &spec.HostProcessSpec{}
	line := runtimeLine(p)
	for _, want := range []string{"the llm-proxy (it publishes ports to the host-run harness)", "the gateway (it reaches the daemon through a host Unix socket", "the relays (which the filter gives runsc)"} {
		if !strings.Contains(line, want) {
			t.Errorf("line lacks %q: %q", want, line)
		}
	}
	if proxySandboxed(p.Plan) {
		t.Error("a host harness's proxy is sandboxed")
	}
	// One class named takes the singular (the line must not read "the
	// llm-proxy resolve").
	p.Plan.Harness.Host = nil
	servers := p.Plan.MCPServers
	p.Plan.MCPServers = []spec.MCPServerSpec{{Name: "osv", Egress: []string{"api.osv.dev"}}}
	if line := runtimeLine(p); !strings.Contains(line, "; the llm-proxy, the MCP server install proxy and the relays (which the filter gives runsc) resolve host names through 192.0.2.53") {
		t.Errorf("three classes: %q", line)
	}
	p.Plan.MCPServers = servers
	p.Plan.Capabilities.WebTools, p.Plan.Capabilities.EgressMode = true, "none"
	p.Plan.MCPServers = nil
	if relaysNeeded(p.Plan) {
		t.Fatalf("the lone-class case still needs relays: %+v", p.Plan.Capabilities)
	}
	if line := runtimeLine(p); !strings.Contains(line, "; the llm-proxy resolves host names through 192.0.2.53 (docker.resolvers), from a resolv.conf of the run's own bound read-only in place of docker's, created with every network it joins") ||
		strings.Contains(line, "each created") {
		t.Errorf("a lone class: %q", line)
	}

	// Where the docker filter does not run, the gateway holds the daemon's
	// own socket and is not given its runtime, the relays keep the default,
	// and the line never ends by claiming no class is on the default.
	p, f := fixtureWith(t, func(pol *policy.Policy) {
		pol.Docker.Runtime = "runsc"
		pol.Docker.GatewayRuntime = "runsc-uds"
		pol.Docker.Resolvers = []string{"192.0.2.53"}
	})
	withFilter(t, false)
	line = runtimeLine(p)
	for _, bad := range []string{"no container class", "the gateway is created with docker --runtime", "the relays (which the filter gives"} {
		if strings.Contains(line, bad) {
			t.Errorf("without the filter the line says %q: %q", bad, line)
		}
	}
	for _, want := range []string{"the tools server (the docker filter does not run here)", "the relays (the docker filter that gives them runsc does not run here)", "docker.gatewayRuntime is not applied"} {
		if !strings.Contains(line, want) {
			t.Errorf("without the filter the line lacks %q: %q", want, line)
		}
	}
	if gatewaySandboxed(p.Plan) {
		t.Error("the gateway is sandboxed without the filter")
	}
	_ = f
}

// The receipt's runtime line follows the run: relays and servers when the
// plan declares them, and, where the docker filter does not run, the
// gateway's containers on the daemon's default.
func TestTheRuntimeLineNamesEachClass(t *testing.T) {
	withFilter(t, true)
	p, _ := fixtureWith(t, func(pol *policy.Policy) { pol.Docker.Runtime = "runsc" })
	p.Plan.MCPServers = []spec.MCPServerSpec{{Name: "osv", Egress: []string{"api.osv.dev"}}}
	line := runtimeLine(p)
	for _, want := range []string{"the MCP server installer", "the tools server and the declared MCP servers", "relay links pinned", "the MCP server install proxy (", "the relays ("} {
		if !strings.Contains(line, want) {
			t.Errorf("line lacks %q: %q", want, line)
		}
	}
	// An interactive session names its store's one-shot only when it runs
	// one; a host harness has no agent container, and says so.
	p.Plan.Mode = "interactive"
	p.Plan.Harness.Session = &spec.SessionSpec{}
	if line := runtimeLine(p); strings.Contains(line, "one-shot") {
		t.Errorf("a session without a store owner: %q", line)
	}
	p.Plan.Harness.Session.StoreOwner = "agent"
	if line := runtimeLine(p); !strings.Contains(line, "the session store's one-shot") {
		t.Errorf("a session with a store owner: %q", line)
	}
	p.Plan.Mode, p.Plan.Harness.Session = "autonomous", nil
	p.Plan.Harness.Host = &spec.HostProcessSpec{}
	if line := runtimeLine(p); strings.Contains(line, "the agent container") || !strings.Contains(line, "a host process, under no container runtime") {
		t.Errorf("a host harness: %q", line)
	}
	p.Plan.Harness.Host = nil
	withFilter(t, false)
	if line := runtimeLine(p); !strings.Contains(line, "take the daemon's default: the docker filter") || strings.Contains(line, "given runsc") {
		t.Errorf("without the filter: %q", line)
	}
}

func TestRunWithoutAPolicyRuntimeAsksForNone(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, c := range f.Calls {
		if strings.HasPrefix(c.Op, "Run") && (c.Run.Runtime != "" || len(c.Run.ExtraHosts) != 0) {
			t.Errorf("%s created with a runtime or pinned hosts nobody set: %q %v", c.Run.Name, c.Run.Runtime, c.Run.ExtraHosts)
		}
		if c.Op == "ContainerIP" {
			t.Errorf("a run without a runtime inspected a container's address")
		}
	}
	if _, ok := env.CapabilitiesEnforced["runtime"]; ok {
		t.Fatal("the receipt names a runtime the policy never set")
	}
	if p.Plan.Docker != nil {
		t.Fatal("a plan compiled without docker.runtime carries a docker block")
	}
}

// Every container the engine starts drops every capability, cannot gain
// privileges and is bounded by the policy's limits, the defaults when it
// sets none; the proxy, the probe and the agent run on a read-only root
// (the agent's writable paths the adapter's); the gateway passes the
// limits to what it launches; the receipt names it all.
func TestRunContainersAreHardened(t *testing.T) {
	for _, tc := range []struct {
		name string
		lim  policy.Limits
		want policy.Limits
	}{
		{"defaults", policy.Limits{}, policy.Limits{}.WithDefaults()},
		{"the policy's", policy.Limits{Memory: "512m", CPUs: 3, Pids: 64}, policy.Limits{Memory: "512m", CPUs: 3, Pids: 64}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, f := fixtureWith(t, func(pol *policy.Policy) { pol.Docker.Limits = tc.lim })
			happyFake(f)
			// A caller's line never replaces the engine's own, and is kept
			// where the engine states none.
			p.Enforced = map[string]string{"containers": "the caller's own line", "caller.extra": "kept"}
			env, err := Run(context.Background(), f, p)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if env.CapabilitiesEnforced["caller.extra"] != "kept" || env.CapabilitiesEnforced["containers"] == "the caller's own line" {
				t.Errorf("a caller's lines: containers %q, extra %q", env.CapabilitiesEnforced["containers"], env.CapabilitiesEnforced["caller.extra"])
			}
			for _, name := range []string{"-proxy", "-gateway", "-probe", "-agent"} {
				c, ok := f.FindRun(name)
				if !ok {
					t.Fatalf("no %s container ran", name)
				}
				wantAdd := ""
				if name == "-gateway" {
					wantAdd = "DAC_READ_SEARCH"
				}
				if len(c.CapDrop) != 1 || c.CapDrop[0] != "ALL" || strings.Join(c.CapAdd, ",") != wantAdd || !c.NoNewPrivileges {
					t.Errorf("%s: cap-drop %v cap-add %v no-new-privileges %v", c.Name, c.CapDrop, c.CapAdd, c.NoNewPrivileges)
				}
				if c.Memory != tc.want.Memory || c.CPUs != tc.want.CPUs || c.PidsLimit != tc.want.Pids {
					t.Errorf("%s: memory %q cpus %d pids %d, want %+v", c.Name, c.Memory, c.CPUs, c.PidsLimit, tc.want)
				}
				wantRO := name != "-gateway"
				if c.ReadOnly != wantRO || (wantRO && len(c.Tmpfs) == 0) {
					t.Errorf("%s: read-only %v tmpfs %v, want read-only %v", c.Name, c.ReadOnly, c.Tmpfs, wantRO)
				}
			}
			agent, _ := f.FindRun("-agent")
			if strings.Join(agent.Tmpfs, ",") != strings.Join(p.Plan.Harness.Agent.Tmpfs, ",") || len(agent.Tmpfs) == 0 {
				t.Errorf("agent tmpfs %v, want the adapter's %v", agent.Tmpfs, p.Plan.Harness.Agent.Tmpfs)
			}
			gw, _ := f.FindRun("-gateway")
			args := strings.Join(gw.Argv, " ")
			if !strings.Contains(args, fmt.Sprintf("--cpus %d --memory %s", tc.want.CPUs, tc.want.Memory)) {
				t.Errorf("gateway argv does not bound what it launches: %s", args)
			}
			line := env.CapabilitiesEnforced["containers"]
			if !strings.Contains(line, "all capabilities dropped, no-new-privileges") ||
				!strings.Contains(line, fmt.Sprintf("memory %s, cpus %d, pids %d", tc.want.Memory, tc.want.CPUs, tc.want.Pids)) ||
				!strings.Contains(line, "the agent (tmpfs /tmp, /work, /home/docker-agent)") || !strings.Contains(line, "DAC_READ_SEARCH alone") {
				t.Errorf("receipt containers line = %q", line)
			}
			// What the gateway's launched containers get is said for the
			// platform the run is on.
			launched := "their capabilities and root as it leaves them"
			if filterSupported {
				launched = "through this run's docker filter the run's pids bound and every capability dropped"
			}
			if !strings.Contains(line, launched) {
				t.Errorf("receipt containers line lacks %q: %q", launched, line)
			}
		})
	}
	// With no policy at all the bounds are the defaults.
	if got := (Params{}).limits(); got != (policy.Limits{}).WithDefaults() {
		t.Errorf("limits with no policy = %+v", got)
	}
	// The line names the classes a plan has: an installer for package
	// servers, the store's one-shot for a conversation.
	withInstaller, _ := serverFixture(t)
	plain, _ := fixture(t)
	conversation, _ := sessionFixture(t)
	for _, tc := range []struct {
		name, want string
		params     Params
		has        bool
	}{
		{"package servers", "the MCP server installer", withInstaller, true},
		{"a run with none", "the MCP server installer", plain, false},
		{"a conversation", "the session store's one-shot chown keeps CHOWN alone", conversation, true},
		{"a run that can be resumed", "the session store's one-shot chown keeps CHOWN alone", plain, true},
		{"a one-shot run that keeps no conversation", "the session store's one-shot chown keeps CHOWN alone", withoutResume(plain), false},
	} {
		if got := strings.Contains(withContainers(nil, tc.params)["containers"], tc.want); got != tc.has {
			t.Errorf("%s: the containers line names %q = %v, want %v", tc.name, tc.want, got, tc.has)
		}
	}
}

// TestRunPlanReceiptIsThePlanThatRan: receipts/run-plan.json is the plan the
// run executed, byte for byte the encoding runPlanSha256 hashes — including
// the run's own additions to the verified plan (the MCP vulnerability verdict
// lands on Enforcement after the compile) — not plan.json re-read from the
// install dir.
func TestRunPlanReceiptIsThePlanThatRan(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	p.Plan.Enforcement["mcpServers.vulnerabilities"] = "run-time verdict, not on disk"
	if _, err := Run(context.Background(), f, p); err != nil {
		t.Fatalf("Run: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(p.OutDir, "receipts", "run-plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := p.Plan.Hash()
	if err != nil {
		t.Fatal(err)
	}
	if got := sha256Hex(b); got != want {
		t.Fatalf("run-plan.json hashes to %s, the receipt names %s", got, want)
	}
	if !strings.Contains(string(b), "run-time verdict") {
		t.Fatal("run-plan.json is missing the run's own enforcement line")
	}
}

// TestRunRefusesAPlanFileChangedAfterVerification: a generated plan file
// is held to the verified plan's hash as the run reads it, so an edit made
// after ensurePlan verified the plan — or a file the plan never listed —
// is refused with the verify class, not mounted.
func TestRunRefusesAPlanFileChangedAfterVerification(t *testing.T) {
	for name, edit := range map[string]func(planDir string) error{
		"changed": func(planDir string) error {
			return os.WriteFile(filepath.Join(planDir, "gateway", "catalog.yaml"), []byte("tampered\n"), 0o644)
		},
		"added": func(planDir string) error {
			return os.WriteFile(filepath.Join(planDir, "gateway", "extra.yaml"), []byte("x: 1\n"), 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, f := fixture(t)
			happyFake(f)
			if err := edit(p.PlanDir); err != nil {
				t.Fatal(err)
			}
			_, err := Run(context.Background(), f, p)
			var ce *ClassifiedError
			if !errors.As(err, &ce) || ce.Code != ExitVerify || !strings.Contains(err.Error(), "changed after the plan was verified") {
				t.Fatalf("want the verify-class refusal, got %v", err)
			}
			if _, ok := f.FindRun("gateway"); ok {
				t.Fatal("the gateway was started on a changed plan")
			}
		})
	}
}

// The envelope names the operator policy file the run enforced, how its
// path was chosen, and the digest the plan recorded for it: a run under
// --policy and a run under a relocated runner home each say so, and a
// caller that names no file leaves the block out, so older readers see
// nothing new.
func TestEnvelopeNamesThePolicyFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		flag string
		home bool
		want string
	}{
		{"flag", "custom-policy.yaml", false, receipt.PolicySourceFlag},
		{"env", "", true, receipt.PolicySourceEnv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv(policy.HomeEnv, "")
			if tc.home {
				t.Setenv(policy.HomeEnv, t.TempDir())
			}
			file, err := policy.Resolve(tc.flag)
			if err != nil {
				t.Fatal(err)
			}
			path := file.Path
			p, f := fixture(t)
			happyFake(f)
			p.PolicyFile = &file
			env, err := Run(context.Background(), f, p)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if env.Policy == nil || env.Policy.Path != path || env.Policy.Source != tc.want || env.Policy.SHA256 != p.Plan.PolicySHA256 || env.Policy.SHA256 == "" {
				t.Fatalf("policy = %+v, want path %s source %s sha %s", env.Policy, path, tc.want, p.Plan.PolicySHA256)
			}
			raw, err := env.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Policy map[string]string `json:"policy"`
			}
			if err := json.Unmarshal(raw, &wire); err != nil {
				t.Fatal(err)
			}
			if wire.Policy["path"] != path || wire.Policy["source"] != tc.want || wire.Policy["sha256"] != p.Plan.PolicySHA256 {
				t.Fatalf("envelope json policy = %v", wire.Policy)
			}
		})
	}
	p, f := fixture(t)
	happyFake(f)
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	raw, _ := env.Marshal()
	if env.Policy != nil || strings.Contains(string(raw), `"policy":`) {
		t.Fatalf("a caller that names no policy file got a policy block: %s", raw)
	}
}

// An Unsafe Mode exec image build that could not install a package or an
// extra goes on without it, and the receipt says so apart from what did
// install, with the reason: the forced failure here is the one a mirror
// or a vanished package gives.
func TestReceiptNamesWhatAnUnsafeBuildDidNotInstall(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	p.Plan.Enforcement["exec"] = "UNSAFE MODE: run_command restricted to the argv0 allowlist {analyzeHeadless, strings}; …"
	p.ExecPackages = []string{
		"binutils=2.45-7",
		"pip decompyle3==3.9.3 sha256:ab12",
		spec.ExecNotInstalledPrefix + "ghidra (E: Unable to locate package ghidra)",
		spec.ExecNotInstalledPrefix + "analyzeHeadless (/usr/share/ghidra/support/analyzeHeadless is not in the image)",
	}
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatal(err)
	}
	want := "UNSAFE MODE: run_command restricted to the argv0 allowlist {analyzeHeadless, strings}; …" +
		"; packages resolved at image build: binutils=2.45-7, pip decompyle3==3.9.3 sha256:ab12" +
		"; NOT installed at image build (the commands named are absent from this run unless the base image already carries them): ghidra (E: Unable to locate package ghidra); analyzeHeadless (/usr/share/ghidra/support/analyzeHeadless is not in the image)"
	if got := env.CapabilitiesEnforced["exec"]; got != want {
		t.Fatalf("exec line:\n%s\nwant\n%s", got, want)
	}

	// With nothing installed at all, the line claims no resolved packages.
	p2, f2 := fixture(t)
	happyFake(f2)
	p2.Plan.Enforcement["exec"] = "UNSAFE MODE: run_command restricted to the argv0 allowlist {strings}; …"
	p2.ExecPackages = []string{spec.ExecNotInstalledPrefix + "ghidra (E: Unable to locate package ghidra)"}
	env2, err := Run(context.Background(), f2, p2)
	if err != nil {
		t.Fatal(err)
	}
	want2 := "UNSAFE MODE: run_command restricted to the argv0 allowlist {strings}; …" +
		"; NOT installed at image build (the commands named are absent from this run unless the base image already carries them): ghidra (E: Unable to locate package ghidra)"
	if got := env2.CapabilitiesEnforced["exec"]; got != want2 {
		t.Fatalf("exec line:\n%s\nwant\n%s", got, want2)
	}
}

// onlyPlanAndConversation reports whether an autonomous agent container's
// mounts are the plan, read-only, and the run's own conversation store, the
// session volume, and nothing else.
func onlyPlanAndConversation(mounts []dockerx.Mount) bool {
	if len(mounts) != 2 {
		return false
	}
	plan, store := mounts[0], mounts[1]
	return plan.Target == "/plan" && plan.ReadOnly &&
		store.Target == spec.SessionMount && !store.ReadOnly && store.Source == sessionVolumeName("cafe0000")
}

// withoutResume is p for a plan whose harness keeps no conversation.
func withoutResume(p Params) Params {
	plan := *p.Plan
	plan.Harness.Resume = nil
	p.Plan = &plan
	return p
}
