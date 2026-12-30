// Package policy loads the operator policy — the machine-side half of every run
// plan. The manifest says what an agent wants; the policy says what this
// operator's machine will provide: image pins, the model endpoint and its
// egress allowlist, whether wildcard egress is ever runnable, and where secret
// values come from. The policy participates in the plan hash, so changing it
// invalidates installed plans instead of silently changing what they mean.
package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/blaktron/agentry-cli/pkg/dirpublish"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/runnerimage/messenger"
	"github.com/blaktron/agentry-cli/runnerimage/websearch"
)

// runtimeNameRE is the shape of a daemon-registered runtime name (runc,
// runsc, io.containerd.runc.v2): something `--runtime` accepts verbatim.
var runtimeNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Version is the current policy schema major. Save writes version 1
// (Version1) while the policy holds nothing version 1 cannot say
// (models.go), and Load reads both.
const Version = "2"

// Default image pins. These are Agentry's own mirrors and builds, published
// from blaktron/agentry-dockerimages: each mirror's destination digest was
// verified equal to the upstream digest it mirrors, so the bytes are what the
// upstream tag named when it was pinned. Every default is pinned by digest
// (name:tag@sha256:…): the digest fixes the bytes and the tag is a label for a
// reader, so a tag pushed again, or a mistaken re-mirror, cannot change what a
// run pulls. Only the signature database (DefaultClamAVSignatures) is a tag,
// by design.
//
// DefaultGoBuilder is one of the two bases of the runner image. Its Go must be
// at least go.mod's go line, to the patch: the runner context's go.mod names
// that line (runnerimage) and an older builder refuses it, so a go bump
// re-mirrors and re-pins this in the same change. The image is built, not
// pulled, so the ref only ever reaches a Dockerfile FROM; the runtime base is
// pinned the same way in runnerimage/Dockerfile.
const (
	DefaultGatewayImage = "ghcr.io/blaktron/agentry-mcp-gateway:v0.44.3@sha256:bae58d801fd4b73f6ad91e609b8ce5ec8868713825f33a2bb20a98f956d0bd46"
	// DefaultHarnessImage is Docker Agent built from its pinned upstream
	// commit by agentry-dockerimages (build/docker-agent/), amd64 and arm64,
	// and signed keyless by that repository's docker-agent workflow on main;
	// CI holds this pin to that signature (scripts/verify-docker-agent-image.sh).
	// It is pinned by digest: the tag is a label, the digest the bytes, and
	// the receipt names it.
	DefaultHarnessImage = "ghcr.io/blaktron/agentry-docker-agent-src:1.174.0-2026.12.30.22@sha256:8a601563adf61e3b52d0958775edf6f1ced7cb10a2fec1bc05425d5aa3ea65ca"
	DefaultGoBuilder    = "ghcr.io/blaktron/agentry-golang-alpine:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa"
	// Runtime images that install and run declared npm/PyPI MCP servers.
	// Node is 26, the current release: a server whose engines.node needs a
	// newer major than its runtime's fails every tool call (the OSV advisory
	// server declares >=24.0.0 in every version, and 0.1.14 and later do
	// fail on 22, Promise.try).
	// Both are pinned by digest: an install pulls a runtime only when the
	// engine lacks the reference, so a tag would leave a machine on the
	// image it first pulled, CA bundle and all.
	DefaultNodeRuntime = "ghcr.io/blaktron/agentry-node-alpine:26-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33"
	// Python is Debian's (glibc), not Alpine's (musl): many PyPI packages
	// publish only manylinux wheels (onnxruntime, scikit-learn), and a
	// server that depends on one cannot resolve on musl at all.
	DefaultPythonRuntime = "ghcr.io/blaktron/agentry-python-slim:3.15-slim-trixie@sha256:0f67aa500f18586fe4e9bb124c4431661e28e5254fddab76027fc8b8fc751b8a"
	// The Node and Python the two default runtimes run, as `node --version`
	// and `python3 --version` print them in the digests images.tsv pins:
	// the versions a declared server's own engines.node
	// or requires_python must admit for its runs to work, which the Drafter
	// is told and its post-step holds. A test holds each to its image's tag.
	DefaultNodeVersion   = "26.15.1"
	DefaultPythonVersion = "3.15.3"
	// DefaultPythonFallbackRuntime is the Python runtime a PyPI server runs on
	// when its requires_python excludes DefaultPythonRuntime's Python but
	// admits this one: the previous Python line, on the same Debian base,
	// pinned by digest. A policy that sets pythonRuntime to its own image
	// never reaches it (mcpinstall.ChoosePython).
	DefaultPythonFallbackRuntime = "ghcr.io/blaktron/agentry-python-slim:3.14-slim-trixie@sha256:6d1ef73b35eb9aa9e2e268517bc82e2e8ec7a74dbac397b46c70b020331084d0"
	// DefaultPythonFallbackVersion is the Python that image runs, held to its
	// tag by a test as DefaultPythonVersion is.
	DefaultPythonFallbackVersion = "3.14.11"
	// DefaultUnsafeImage is the Unsafe Mode base: Kali with a
	// command index and an extras list, pinned by digest, amd64 and arm64.
	// It moves with a CLI release, re-pinned monthly. The index also holds
	// the programs the base itself carries through alternatives links or
	// that Contents left ambiguous.
	DefaultUnsafeImage = "ghcr.io/blaktron/agentry-unsafe-kali:2026.12.30.9@sha256:dd86d7efb6b8d062d27590f02d19211d7e00de15a686bcfa20e834e77a461b9c"
	// DefaultFilesImage is the files image, the decoders and the malware check
	// the decode step runs: pandoc, pdftotext, tesseract, Tika, libarchive and
	// clamscan on Alpine, amd64 and arm64, pinned by digest and pulled, never
	// built at run time. The digest is signed keyless by agentry-dockerimages'
	// files workflow, and CI holds this pin to that signature
	// (scripts/verify-files-image.sh); a run pulls by digest only.
	DefaultFilesImage = "ghcr.io/blaktron/agentry-files:2026.12.30.9@sha256:454ec3574543af1d387cd90ccadccf0800072d0f46b8207b624157949a6bd4e4"
	// DefaultHostlinkImage is the host link's base, the OpenSSH client a run
	// reaches a target host with: Alpine's ssh, sftp and ssh-keyscan, amd64 and
	// arm64, uid 10001, pinned by digest and pulled; the CLI copies its runner
	// binary in. Signed keyless by agentry-dockerimages' hostlink workflow, and
	// CI holds this pin to that signature (scripts/verify-hostlink-image.sh).
	DefaultHostlinkImage = "ghcr.io/blaktron/agentry-hostlink:2026.12.30.7@sha256:c9e8dad99e472f44b0da588269f16c2602d9211593458c155c4d4f1c5154f459"
	// DefaultBrowserImage is the browser server's image, for a release that
	// declares capabilities.browser: Microsoft's @playwright/mcp 0.0.88
	// driving Debian's open-source Chromium (its executable named by the
	// image's PLAYWRIGHT_MCP_EXECUTABLE_PATH) with a Chromium policy that
	// turns ECH off, on the debian:trixie-slim mirror, amd64 and arm64,
	// pinned by digest and pulled. Signed keyless by agentry-dockerimages'
	// browser workflow, and CI holds this pin to that signature
	// (scripts/verify-browser-image.sh).
	DefaultBrowserImage = "ghcr.io/blaktron/agentry-browser:2026.12.30.7@sha256:9e32f5edfd7ff3721886650c3d062de1f6c53da9bca3c46ac08d0b8390ede03b"
	// DefaultCoderImage is the Coding agent's toolchain, the base its exec
	// container is built on: Debian 13's build tools (GCC, Make, CMake,
	// pkg-config), Git, curl, Python 3 with pip and venv, Go and Node with
	// npm, the git hosts' CLIs (gh, glab, tea) and the scanners osv-scanner
	// and gitleaks, amd64 and arm64, uid 10001, no setuid file, no sudo and
	// no SSH client, pinned by digest and pulled; the CLI copies its runner
	// binary in. Signed keyless by agentry-dockerimages' coder workflow, and
	// CI holds this pin to that signature (scripts/verify-coder-image.sh).
	DefaultCoderImage = "ghcr.io/blaktron/agentry-coder:2026.12.30.8@sha256:0e54d3b6264f95a3107f9d7a6b826ff250a1da203d8ba8bbe594ae7ebe9b2abe"
	// DefaultGogImage is gog, the Google Workspace CLI whose `gog mcp` mode
	// serves Gmail, Calendar, Drive, Docs and Sheets as MCP tools, read-only
	// unless started with --allow-write: built from gog's pinned source,
	// amd64 and arm64, uid 10001, pinned by digest. Signed keyless by
	// agentry-dockerimages' gog workflow, and CI holds this pin to that
	// signature (scripts/verify-gog-image.sh).
	DefaultGogImage = "ghcr.io/blaktron/agentry-gog:0.52.0-2026.12.30.6@sha256:0470359cc7fee5e3d8d6bc616bb5cd29bf57e1b0d2f67798f750beb098990241"
	// DefaultMS365Image is Softeria's ms-365-mcp-server, the Microsoft 365
	// and Outlook.com MCP server: mail, calendar, contacts and OneDrive over
	// stdio, the tools each switch allows named by --enabled-tools, its token
	// cache sealed by the image's own keeper under a key the runner gives
	// it, its account tools left out of stdio mode: built from its pinned
	// source with Microsoft Graph's OpenAPI documents pinned, amd64 and
	// arm64, uid 10001, pinned by digest. Signed keyless by
	// agentry-dockerimages' ms365 workflow, and CI holds this pin to that
	// signature (scripts/verify-ms365-image.sh).
	DefaultMS365Image = "ghcr.io/blaktron/agentry-ms365:0.208.4-2026.12.30.6@sha256:765b32ef901366f08586bea600e20cc39c616a48cc99f5c7dec2a9040e52648e"
	// DefaultSignalCLIImage is signal-cli, the program that holds a Signal
	// messenger's linked device and its connection to Signal: the project's
	// native Linux release at a pinned commit, serving JSON-RPC on a Unix
	// socket, on the debian:trixie-slim mirror, amd64 only (its native
	// library has no other build), uid 10001, no setuid file, pinned by
	// digest and pulled. GPL-3.0, with its source in the image. Signed
	// keyless by agentry-dockerimages' signal-cli workflow, and CI holds this
	// pin to that signature (scripts/verify-signal-cli-image.sh).
	DefaultSignalCLIImage = "ghcr.io/blaktron/agentry-signal-cli:0.14.11-2026.12.30.3@sha256:e2a07edbcc51fe527c53f0b1402cd90e82da628698773f2b3f7b0a064aeaa7b6"
	// DefaultClamAVSignatures is the ClamAV signature bundle the decode step
	// checks every input against: a tag agentry-dockerimages' clamav-db
	// workflow moves daily, only ever to a digest it has signed. It is not
	// pinned, by design; the CLI verifies that signature at each refresh
	// (pkg/runner/clamdb).
	DefaultClamAVSignatures = "ghcr.io/blaktron/agentry-clamav-db:latest"
	// Default trusted repositories for capabilities.mcpServers.
	DefaultNPMRegistry  = "https://registry.npmjs.org"
	DefaultPyPIRegistry = "https://pypi.org"
)

// Policy is the whole operator policy file (closed schema; unknown keys
// are errors so a typo cannot silently disable a control).
type Policy struct {
	// PolicyVersion pins the schema ("1" or "2").
	PolicyVersion string `yaml:"policyVersion"`
	// Images pins every image the runner may pull or build.
	Images Images `yaml:"images"`
	// Model configures the LLM the default adapter drives: in a version 1
	// file, the one model block; read from a version 2 file, the default
	// saved model as the compiler reads it (never written there).
	Model Model `yaml:"model,omitempty"`
	// Providers are the credentials the saved models are paid with, by
	// provider id (version 2; models.go).
	Providers map[string]Provider `yaml:"providers,omitempty"`
	// Models are the saved models, at most MaxSavedModels (version 2).
	Models []SavedModel `yaml:"models,omitempty"`
	// Default is the id of the saved model a run uses unless it names
	// another (version 2).
	Default string `yaml:"default,omitempty"`
	// AllowWildcardEgress gates manifest `network.egress: "*"`.
	// Default false: a wildcard agent is refused at compile time.
	AllowWildcardEgress bool `yaml:"allowWildcardEgress"`
	// AllowPersistentReleases lets a persistent release run as a persistent
	// agent on this computer: one installed from the registry, or an
	// author's own folder. Unset is true; false refuses every persistent
	// agent but the ones built into Agentry.
	AllowPersistentReleases *bool `yaml:"allowPersistentReleases,omitempty"`
	// AllowMessengers lets the person add a messenger (Telegram and the
	// others) to a persistent agent, so they can talk to it from there.
	// Unset is true; false refuses every messenger, and an agent that has
	// one runs without it.
	AllowMessengers *bool `yaml:"allowMessengers,omitempty"`
	// MessengerKinds, when set, are the only messengers allowed, by name
	// (telegram). Unset allows every one this build knows.
	MessengerKinds []string `yaml:"messengerKinds,omitempty"`
	// Browser governs a release's browser (capabilities.browser):
	// whether one may reach any public site.
	Browser BrowserPolicy `yaml:"browser,omitempty"`
	// Desktop governs a release's use of the person's own computer
	// (capabilities.desktop): whether at all, whether the whole screen,
	// and whether a server the person configured themself.
	Desktop DesktopPolicy `yaml:"desktop,omitempty"`
	// SecretSource is where declared secret values are resolved from.
	SecretSource SecretSource `yaml:"secretSource"`
	// DataAccessServers maps a manifest dataAccess category to operator
	// catalog server-entry YAML files to attach for agents declaring it
	// (default empty).
	DataAccessServers map[string][]string `yaml:"dataAccessServers,omitempty"`
	// Budgets are the default hard stops. A run's flags override them, and
	// a built-in package run on this computer starts from a longer timeout
	// of its own (localrun.Builtin.LocalBudgets).
	Budgets Budgets `yaml:"budgets"`
	// Sessions caps interactive sessions.
	Sessions Sessions `yaml:"sessions"`
	// Profiles configures MCP-profile behavior.
	Profiles Profiles `yaml:"profiles,omitempty"`
	// MCPRegistries is where declared capabilities.mcpServers resolve:
	// npm and PyPI by default, private mirrors here.
	MCPRegistries MCPRegistries `yaml:"mcpRegistries,omitempty"`
	// MCPServers governs the registry's vulnerability verdict on declared
	// servers.
	MCPServers MCPServersPolicy `yaml:"mcpServers,omitempty"`
	// Harness holds per-adapter settings for the adapters that run the
	// person's own installation of a harness, keyed by adapter name.
	Harness map[string]HarnessPolicy `yaml:"harness,omitempty"`
	// ContainerHarness is the container harness a run uses when it names
	// none and its model is paid by a key, a connected account or credits:
	// docker-agent or agentry-harness. Unset is docker-agent. A model paid
	// by a model sign-in runs on its vendor's harness whatever this says.
	ContainerHarness string `yaml:"containerHarness,omitempty"`
	// OverseerBlock is the overseer of the Agentry harness (key overseer):
	// a saved model that reads the whole run and advises the run's model.
	// Unset is off; a client released before the key existed refuses a
	// policy that holds it.
	OverseerBlock *OverseerPolicy `yaml:"overseer,omitempty"`
	// Exec is the operator's exec catalog: which binaries this machine
	// provides to a QuickAgent that declares `exec: {commands}`, and from
	// where.
	Exec ExecPolicy `yaml:"exec,omitempty"`
	// Docker is how the runner drives the daemon beyond the images: the
	// OCI runtime a run's containers are created with.
	Docker DockerPolicy `yaml:"docker,omitempty"`
	// Judge names where the person's own AI Review (TypeSafe Jev) key comes
	// from, for local work that needs a scan: a draft made on this computer.
	// Unset takes $TYPESAFE_API_KEY from the environment.
	Judge JudgeKey `yaml:"judge,omitempty"`
	// WebSearch names the person's own search provider and where its key
	// comes from, for a local draft's web_search. Unset, a local draft
	// has no web search (its web_read and registry_search still work).
	WebSearch WebSearchKey `yaml:"webSearch,omitempty"`
	// Hosts narrows the target hosts a run may reach: any address the person
	// names is reachable but loopback and link-local, and these lists narrow
	// the rest.
	Hosts HostsPolicy `yaml:"hosts,omitempty"`
	// HybridAnalysis names where the Hybrid Analysis key comes from, with which
	// the risky types among a run's inputs are looked up by SHA-256 Unset takes
	// $HYBRID_API_KEY from the environment, as a sandbox host hands the
	// platform's; no key, no lookup, and the receipt says so.
	HybridAnalysis HybridAnalysisKey `yaml:"hybridAnalysis,omitempty"`
	// MalwareCheck turns on the malware check of a local run's inputs:
	// ClamAV, and the Hybrid Analysis lookup when a key is set. Unset or
	// false, a local run checks only the executables among its inputs, and
	// only when the QuickAgent declares commands. A sandbox host's runs are
	// always checked, whatever this says.
	MalwareCheck *bool `yaml:"malwareCheck,omitempty"`

	// view is Model as the lists last made it, so a change a caller makes to
	// Model is folded into the default saved model (models.go).
	view Model
	// runOn is the saved model a run's view of the policy is on (ForRun);
	// nil for a policy as it was read.
	runOn *SavedModel
	// held is what an organization's managed settings hold this view to
	// (WithHeld); never saved.
	held Held
}

// PersistentReleasesAllowed says whether the policy lets a persistent
// release that is not built into Agentry run as a persistent agent (unset →
// allowed).
func (p *Policy) PersistentReleasesAllowed() bool {
	return p == nil || p.AllowPersistentReleases == nil || *p.AllowPersistentReleases
}

// PersistentReleasesRefused is the refusal of a persistent release under a
// policy that sets allowPersistentReleases false.
const PersistentReleasesRefused = "the runner policy sets allowPersistentReleases: false, so only the persistent agents built into Agentry run on this computer"

// MessengerAllowed says whether the policy lets a persistent agent be
// reached on the messenger kind, and why not.
func (p *Policy) MessengerAllowed(kind string) (bool, string) {
	if r := p.refusedOrDefaulted(HeldMessengers, p != nil && p.AllowMessengers == nil); r != "" {
		return false, r
	}
	switch {
	case p == nil:
		return true, ""
	case p.AllowMessengers != nil && !*p.AllowMessengers:
		return false, "the runner policy sets allowMessengers: false, so no persistent agent is reached on a messenger on this computer"
	case len(p.MessengerKinds) > 0 && !slices.ContainsFunc(p.MessengerKinds, func(k string) bool { return strings.EqualFold(k, kind) }):
		return false, "the runner policy's messengerKinds (" + strings.Join(p.MessengerKinds, ", ") + ") does not allow " + kind
	}
	return true, ""
}

// MalwareCheckOn says whether the policy turns the whole malware check on
// for this computer's runs (unset → off, unless an organization's managed
// settings turn it on).
func (p *Policy) MalwareCheckOn() bool {
	if p == nil {
		return false
	}
	if p.held.MalwareCheck != "" {
		return true
	}
	if p.MalwareCheck == nil {
		return p.held.MalwareCheckDefault
	}
	return *p.MalwareCheck
}

// BrowserPolicy is the operator's say over a release's browser. Its own key
// beside allowWildcardEgress: an operator may let a site tester test any public
// site and still refuse "*" egress to the tools container's fetch, or the
// reverse.
type BrowserPolicy struct {
	// AllowPublicWeb lets a browser whose scope is public reach any public
	// site, on ports 80 and 443. Default false: such a release is refused
	// at compile time, as "*" egress is.
	AllowPublicWeb bool `yaml:"allowPublicWeb,omitempty"`
}

// DesktopPolicy is the operator's say over a release's use of the person's
// own computer through Agentry Desktop (capabilities.desktop). A release
// that declares the line is refused at compile time where the policy does
// not allow what it asks, as a public-scope browser is.
type DesktopPolicy struct {
	// Allow lets a release use an application on the person's computer
	// through its installed server. Unset is true; false refuses every
	// release that declares the line.
	Allow *bool `yaml:"allow,omitempty"`
	// AllowScreen lets a release's computer use see and act on the whole
	// screen (computerUse: screen). Default false: app scope only, the
	// windows of the applications the run uses.
	AllowScreen bool `yaml:"allowScreen,omitempty"`
	// AllowCustomServers lets a run use an application whose set-up is the
	// person's own in Agentry Desktop: one they added, or a library preset
	// they changed. Unset is true; false binds only the library's presets
	// as they are, unless Unsafe Mode is on.
	AllowCustomServers *bool `yaml:"allowCustomServers,omitempty"`
}

// Allowed says whether the policy lets a release use the person's computer
// at all.
func (d DesktopPolicy) Allowed() bool { return d.Allow == nil || *d.Allow }

// CustomServersAllowed says whether the policy lets a run use an
// application the person set up themself.
func (d DesktopPolicy) CustomServersAllowed() bool {
	return d.AllowCustomServers == nil || *d.AllowCustomServers
}

// CustomServersRefused is the refusal of a binding to an application the
// person set up themself, under a policy with desktop.allowCustomServers:
// false and no Unsafe Mode.
const CustomServersRefused = "is set up on your computer by you rather than from Agentry Desktop's library, and this machine's policy allows only the library's applications (desktop.allowCustomServers: false): set it to true, or turn Unsafe Mode on, to permit it"

// DesktopRefused is the refusal a policy with desktop.allow: false gives a
// release that declares capabilities.desktop.
const DesktopRefused = "the release uses an application on your computer through Agentry Desktop (capabilities.desktop), which this machine's policy does not allow: set desktop.allow: true to permit it"

// ExecPolicy is the exec catalog. The manifest keeps declaring bare command
// names; the operator, not the manifest, says which apk package provides each
// on this machine — the same stance as mcpRegistries. A declared command the
// catalog does not carry is a plan-time refusal, never a run-time "absent".
// Busybox applets the runner image already has (sh, sed, sort, …) are
// catalogued as `busybox`, and BaseExecCommands are catalogued on every machine
// without an entry. DockerPolicy is the daemon-facing part of the policy.
type DockerPolicy struct {
	// Runtime names the daemon's OCI runtime (`docker run --runtime`) for a
	// run's containers: gVisor's "runsc" on a host that has it registered. With
	// Resolvers named it also holds the llm-proxy, the MCP server install proxy
	// and the relays, save a host-run harness's proxy and, where the docker
	// filter does not run, the relays; without them those three stay on the
	// daemon's default, because they resolve hosts through docker's embedded
	// DNS, which a sandbox does not reach. The gateway takes GatewayRuntime.
	// The receipt's runtime line names each class. Empty means the daemon's
	// default. A set value is enforced, not preferred: a daemon without it
	// refuses the run at the ensure step (exit 13) rather than falling back, so
	// the receipt's runtime line is never a claim the run did not have.
	Runtime string `yaml:"runtime,omitempty"`
	// GatewayRuntime names the runtime the gateway is created with: a second
	// registration of gVisor with `--host-uds=open`, since the gateway reaches
	// the run's docker filter through a bind-mounted host Unix socket, which
	// runsc without that flag does not open. It needs Runtime: the gateway is
	// never sandboxed while the QuickAgent's code is not. Empty leaves the
	// gateway on the daemon's default. Enforced like Runtime (exit 13).
	GatewayRuntime string `yaml:"gatewayRuntime,omitempty"`
	// Resolvers are the name servers the built-in Drafter's web tools resolve
	// through, by address, and, under Runtime, the llm-proxy, the MCP server
	// install proxy and the relays too: at most three, as a resolv.conf reads
	// them. A sandboxed runtime's own network stack does not reach docker's
	// embedded DNS on a user-defined network (as under gVisor), and `--dns`
	// only sets that server's upstream, so the runner writes these into a
	// resolv.conf of the run's own that the tools server reads in place of
	// docker's. They are the host's to name: the host's upstream resolvers,
	// never a loopback stub. Empty keeps docker's DNS, which a run on the
	// daemon's default reaches; a run of the web tools under a runtime with
	// none is refused (exit 11) rather than left to read nothing.
	Resolvers []string `yaml:"resolvers,omitempty"`
	// Limits bound every container the runner starts for a run. The engine also
	// drops every capability and sets no-new-privileges on each. A zero field
	// takes its default (Limits.WithDefaults). The gateway passes memory and
	// CPUs on to the tool and server containers it launches.
	Limits Limits `yaml:"limits,omitempty"`
}

// Limits are the per-container resource bounds of a run: memory in docker's
// notation (`2g`), whole CPUs, and processes.
type Limits struct {
	Memory string `yaml:"memory,omitempty"`
	CPUs   int    `yaml:"cpus,omitempty"`
	Pids   int    `yaml:"pids,omitempty"`
}

// The defaults: enough for the docker-agent harness and a declared server's
// install; not a sizing for several runs on one host, which is the hosted
// plan's to choose. One CPU because docker refuses more than the host has, and
// because it is what the gateway already gave the containers it launches.
const (
	DefaultMemory = "2g"
	DefaultCPUs   = 1
	DefaultPids   = 512
)

// WithDefaults fills every zero field with its default.
func (l Limits) WithDefaults() Limits {
	if l.Memory == "" {
		l.Memory = DefaultMemory
	}
	if l.CPUs == 0 {
		l.CPUs = DefaultCPUs
	}
	if l.Pids == 0 {
		l.Pids = DefaultPids
	}
	return l
}

// memoryRE is a docker memory size with its unit, at least docker's own
// floor of 6m: 64m, 512m, 2g.
var memoryRE = regexp.MustCompile(`^([6-9]|[1-9][0-9]{1,5})m$|^[1-9][0-9]{0,3}g$`)

type ExecPolicy struct {
	// Packages maps a command name to the apk package that provides it,
	// optionally pinned: `git` or `git=2.49.1-r0`. Alpine's index drops a
	// version once a security update replaces it, so a pin can turn an
	// example's every run into a failed image build; the build records
	// the resolved versions into the receipt either way.
	Packages map[string]string `yaml:"packages,omitempty"`
	// APKMirror replaces the runner image's Alpine repositories at exec
	// image build time (`<mirror>/v<release>/main` and `/community`), for
	// an air-gapped machine. Empty: the image's own /etc/apk/repositories.
	// This is build-time egress of the image build only; a run's network
	// posture is unchanged.
	APKMirror string `yaml:"apkMirror,omitempty"`
}

// execCommandRE is a bare command name; apkPackageRE an apk package name
// with an optional exact version — the only shapes the exec image build
// interpolates into its Dockerfile.
var (
	execCommandRE = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)
	apkPackageRE  = regexp.MustCompile(`^[A-Za-z0-9._+-]+(=[A-Za-z0-9._+~-]+)?$`)
)

// baseExecCommands are the commands every machine provides to a QuickAgent that
// declares them, whatever its catalog says: busybox applets the runner image
// already carries, so nothing is installed for them, and none of them runs
// another program. They read and compare text, take checksums, and read
// archives. A declared command writes only beneath the scratch /tmp and a
// granted workspace, so the archive readers unpack there and nowhere else. Left
// out on purpose: sh, awk, sed, find, xargs and env, which run other programs.
// The Drafter is held to this list (pkg/drafter).
var baseExecCommands = []string{
	// reading and comparing text
	"cat", "head", "tail", "wc", "cut", "tr", "sort", "uniq", "grep", "comm", "diff", "cmp",
	"nl", "fold", "rev", "tac", "paste", "od", "hexdump", "strings",
	// files and paths
	"ls", "tree", "stat", "du", "basename", "dirname", "realpath",
	// checksums and encodings
	"base64", "md5sum", "sha1sum", "sha256sum", "sha512sum", "cksum",
	// archives: tar's .tar, .tar.gz, .tar.bz2 and .tar.xz; zip; one
	// compressed file
	"tar", "unzip", "gunzip", "bunzip2", "unxz", "zcat", "bzcat", "xzcat",
}

// BaseExecCommands returns the commands every machine provides, sorted.
func BaseExecCommands() []string {
	out := slices.Clone(baseExecCommands)
	slices.Sort(out)
	return out
}

// Package returns the apk package that provides a command: the catalog's
// entry, else busybox for a base command, else "" (not provided).
func (e ExecPolicy) Package(command string) string {
	if p := e.Packages[command]; p != "" {
		return p
	}
	if slices.Contains(baseExecCommands, command) {
		return "busybox"
	}
	return ""
}

// HarnessPolicy configures one host-run harness adapter — an adapter that
// drives the person's own installation of a harness rather than an image
// the runner pins.
type HarnessPolicy struct {
	// Path is the executable to run instead of looking the harness up — on
	// PATH, then in its usual install locations (the native installer's
	// directory, a desktop app's bundled build; the adapter's WellKnownPaths).
	// A path set here wins over both, and one that does not exist is a refusal,
	// not a fallback.
	Path string `yaml:"path,omitempty"`
	// Model is the model id this harness is asked for (empty: model.name).
	// A harness that speaks its own vendor's API needs a model named in
	// that vendor's terms, which is not always the one model.name holds
	// for the default adapter.
	Model string `yaml:"model,omitempty"`
	// BaseURL points the harness at an endpoint that speaks its own API
	// (for claude, ANTHROPIC_BASE_URL). Empty: the harness's default
	// endpoint. The host must also be in model.proxyAllow, or the run
	// cannot reach it.
	BaseURL string `yaml:"baseUrl,omitempty"`
	// APIKeyEnv names the host env var holding this harness's key (empty:
	// model.apiKeyEnv). The value is read at run time and never stored.
	APIKeyEnv string `yaml:"apiKeyEnv,omitempty"`
	// APIKeyKind is as model.apiKeyKind, for this harness's key (empty:
	// model.apiKeyKind).
	APIKeyKind string `yaml:"apiKeyKind,omitempty"`
	// APIKeySource is as model.apiKeySource, for this harness's key
	// (empty: model.apiKeySource); the keychain entry is the model
	// provider's.
	APIKeySource string `yaml:"apiKeySource,omitempty"`
	// SignInTokenRoute is how a harness that spends a token-file model sign-in
	// reads its access token: auth-command (the default) has the harness read
	// the token file itself whenever it needs a token, so a renewal reaches it
	// mid-turn; restart starts the harness on the token of the moment and,
	// between turns, starts it again on a renewed one and resumes the
	// conversation (OpenAI's documented route for Codex's app-server). Only the
	// codex adapters read it.
	SignInTokenRoute string `yaml:"signInTokenRoute,omitempty"`
}

// MCPServersPolicy is the operator's stance on declared servers the
// registry knows to be vulnerable.
type MCPServersPolicy struct {
	// AllowVulnerable lets a run proceed when the registry's gate rates an
	// advisory for a declared server version high or critical (the advisory's
	// own severity from a registry that serves no rating; ). Off by default:
	// such a run is refused (exit 11) unless --allow-vulnerable-mcp is given;
	// either override is recorded in the receipt.
	AllowVulnerable bool `yaml:"allowVulnerable,omitempty"`
}

// MCPRegistries names the trusted repositories for declared MCP servers.
// Empty fields resolve to the public defaults at load time, so a policy
// file written before this block existed keeps working unchanged. They
// must be https: the install builder reaches them only through the
// install proxy, which tunnels TLS, with the registry's host (and the
// artifact hosts its metadata names for the pin) as its whole allowlist.
type MCPRegistries struct {
	// NPM is the npm registry base URL (metadata + tarballs).
	NPM string `yaml:"npm,omitempty"`
	// PyPI is the PyPI base URL (JSON API at /pypi/, index at /simple).
	PyPI string `yaml:"pypi,omitempty"`
	// PyPIAllowSourceDists lets the builder fall back to source
	// distributions (which run the package's own build code inside the
	// runtime image at install time). Off by default: only wheels are
	// installed, for the declared server and its dependencies alike.
	// Turn on for a server that ships no wheel, knowing
	// what it costs.
	PyPIAllowSourceDists bool `yaml:"pypiAllowSourceDists,omitempty"`
}

// Profiles is the MCP-profile policy block.
type Profiles struct {
	// KeepByDefault is the default completion choice when neither the
	// run flag nor guided setup decided: keep (true) or remove. A
	// pointer so a policy file written before this field existed reads
	// as "unset" (→ true), not as false.
	KeepByDefault *bool `yaml:"keepByDefault,omitempty"`
}

// KeepProfilesByDefault resolves the default keep choice (unset → true:
// authenticated resources are the point of profiles; discarding is the
// explicit choice).
func (p *Policy) KeepProfilesByDefault() bool {
	if p.Profiles.KeepByDefault == nil {
		return true
	}
	return *p.Profiles.KeepByDefault
}

// Images pins the container images. Digest-pinned refs (repo@sha256:…) are
// recommended in the generated default file.
type Images struct {
	// Gateway is the docker/mcp-gateway image.
	Gateway string `yaml:"gateway"`
	// HarnessDockerAgent is the docker-agent harness image, as Load resolves
	// it. A policy file names it as harnessImages' docker-agent entry; the
	// older key harnessDockerAgent is still read, and naming both with
	// different images is refused. The default is pinned by digest. Former
	// generated defaults resolve to the current pin on load so an updated
	// adapter never runs the old default image. Other values are the
	// operator's and are kept.
	HarnessDockerAgent string `yaml:"harnessDockerAgent,omitempty"`
	// HarnessImages pins the harness image of each adapter that runs in a
	// container, by adapter name: by digest when published, by the vendor
	// artifact's hash when built on this machine, never by a tag (docker-agent
	// alone may be a tag, for a policy file written before its default was
	// pinned). Load moves the docker-agent entry to HarnessDockerAgent. Unset
	// entries take the CLI's defaults.
	HarnessImages map[string]HarnessImage `yaml:"harnessImages,omitempty"`
	// newest are the images setup built from a vendor's newest release,
	// as the record beside the policy file holds them (NewestFile): an
	// adapter HarnessImages does not name runs in its newest image, else in
	// the CLI's tested default. nil when nothing is recorded.
	newest map[string]Newest
	// GoBuilder builds the local runner image.
	GoBuilder string `yaml:"goBuilder"`
	// Runner overrides the local runner image tag ("" = derived from the
	// CLI version).
	Runner string `yaml:"runner,omitempty"`
	// NodeRuntime / PythonRuntime install and run declared npm/PyPI MCP
	// servers. Empty resolves to the pinned defaults.
	NodeRuntime   string `yaml:"nodeRuntime,omitempty"`
	PythonRuntime string `yaml:"pythonRuntime,omitempty"`
	// PythonFallbackRuntime runs a PyPI server whose requires_python excludes
	// the default PythonRuntime's Python but admits this one, pinned by digest
	// ("" = DefaultPythonFallbackRuntime; see PythonFallbackImage). A policy
	// that sets PythonRuntime to its own image never falls back. The image's
	// tag begins with its Python line (3.14-...), which the choice reads.
	PythonFallbackRuntime string `yaml:"pythonFallbackRuntime,omitempty"`
	// Unsafe is the base Unsafe Mode builds a QuickAgent's exec image on,
	// pinned by digest ("" = DefaultUnsafeImage; see UnsafeImage). It
	// names an image and turns nothing on: only a client that passes
	// compile.Inputs.Unsafe uses Unsafe Mode, and no policy key or
	// `agentry run` flag does.
	Unsafe string `yaml:"unsafe,omitempty"`
	// Files is the files image the decode step builds its image on,
	// pinned by digest ("" = DefaultFilesImage; see FilesImage).
	Files string `yaml:"files,omitempty"`
	// ClamAVSignatures is the signature bundle the decode step refreshes,
	// <registry>/<repository>:<tag> ("" = DefaultClamAVSignatures; see
	// ClamAVSignaturesRef). A mirror must carry the clamav-db workflow's
	// signature, which is checked whatever the repository.
	ClamAVSignatures string `yaml:"clamavSignatures,omitempty"`
	// Hostlink is the host link's base image, pinned by digest ("" =
	// DefaultHostlinkImage; see HostlinkImage).
	Hostlink string `yaml:"hostlink,omitempty"`
	// Browser is the browser server's image, pinned by digest ("" =
	// DefaultBrowserImage; see BrowserImage).
	Browser string `yaml:"browser,omitempty"`
	// Coder is the Coding agent's toolchain image, pinned by digest ("" =
	// DefaultCoderImage; see CoderImage).
	Coder string `yaml:"coder,omitempty"`
	// Gog is the Assistant's Google Workspace server's image, pinned by
	// digest ("" = DefaultGogImage; see GogImage).
	Gog string `yaml:"gog,omitempty"`
	// MS365 is the Assistant's Microsoft 365 server's image, pinned by
	// digest ("" = DefaultMS365Image; see MS365Image).
	MS365 string `yaml:"ms365,omitempty"`
	// SignalCLI is the Signal messenger's signal-cli image, pinned by
	// digest ("" = DefaultSignalCLIImage; see SignalCLIImage).
	SignalCLI string `yaml:"signalCli,omitempty"`
}

// SignalCLIImage is the signal-cli image this policy names: images.signalCli,
// else the CLI's pinned default.
func (i Images) SignalCLIImage() string {
	if i.SignalCLI != "" {
		return i.SignalCLI
	}
	return DefaultSignalCLIImage
}

// MS365Image is the Microsoft 365 server's image this policy names:
// images.ms365, else the CLI's pinned default.
func (i Images) MS365Image() string {
	if i.MS365 != "" {
		return i.MS365
	}
	return DefaultMS365Image
}

// GogImage is the Google Workspace server's image this policy names:
// images.gog, else the CLI's pinned default.
func (i Images) GogImage() string {
	if i.Gog != "" {
		return i.Gog
	}
	return DefaultGogImage
}

// CoderImage is the Coding agent's toolchain image this policy names:
// images.coder, else the CLI's pinned default, resolved at use as
// BrowserImage is.
func (i Images) CoderImage() string {
	if i.Coder != "" {
		return i.Coder
	}
	return DefaultCoderImage
}

// BrowserImage is the browser server's image this policy names:
// images.browser, else the CLI's pinned default, resolved at use as
// HostlinkImage is.
func (i Images) BrowserImage() string {
	if i.Browser != "" {
		return i.Browser
	}
	return DefaultBrowserImage
}

// HostlinkImage is the host link's base this policy names: images.hostlink,
// else the CLI's pinned default, resolved at use as FilesImage is.
func (i Images) HostlinkImage() string {
	if i.Hostlink != "" {
		return i.Hostlink
	}
	return DefaultHostlinkImage
}

// ClamAVSignaturesRef is the signature bundle this policy names:
// images.clamavSignatures, else the CLI's default.
func (i Images) ClamAVSignaturesRef() string {
	if i.ClamAVSignatures != "" {
		return i.ClamAVSignatures
	}
	return DefaultClamAVSignatures
}

// tagRefRE is <registry>/<repository>:<tag>, the shape a signature bundle is
// named by: a tag that moves, since the bundle is daily.
var tagRefRE = regexp.MustCompile(`^([a-z0-9.-]+(?::[0-9]+)?)/([a-z0-9]+(?:[._/-][a-z0-9]+)*):([A-Za-z0-9_][A-Za-z0-9_.-]{0,127})$`)

// SplitTagRef splits <registry>/<repository>:<tag>, the one shape
// images.clamavSignatures takes, answering ok false for any other.
func SplitTagRef(ref string) (registry, repository, tag string, ok bool) {
	m := tagRefRE.FindStringSubmatch(ref)
	if m == nil {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

// FilesImage is the files image this policy names: images.files, else the
// CLI's pinned default. Resolved at use, as UnsafeImage is, so a saved
// policy file never holds back a re-pin.
func (i Images) FilesImage() string {
	if i.Files != "" {
		return i.Files
	}
	return DefaultFilesImage
}

// pinnedRE is an image reference pinned by digest, anchored at both ends so
// no line can ride before the digest into a Dockerfile FROM: a lowercase
// name (registry, port and path), an optional tag, @sha256 and 64 lowercase
// hex. One grammar for every digest-pinned image a build names (images.files
// here; images.unsafe through unsafeexec.ValidBase).
var pinnedRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*(?::[A-Za-z0-9._-]+)?@sha256:[0-9a-f]{64}$`)

// PinnedByDigest says whether ref is an image reference pinned by digest,
// so a pull of it can only yield those bytes and it is safe to write after
// a FROM.
func PinnedByDigest(ref string) bool { return pinnedRE.MatchString(ref) }

// PythonFallbackImage is the fallback Python runtime this policy names:
// images.pythonFallbackRuntime, else the CLI's pinned default. Resolved at use
// rather than written into a generated policy file, so a saved file never
// holds back a re-pin.
func (i Images) PythonFallbackImage() string {
	if i.PythonFallbackRuntime != "" {
		return i.PythonFallbackRuntime
	}
	return DefaultPythonFallbackRuntime
}

// PythonPinned says the policy runs PyPI servers on an image of its own
// choosing: images.pythonRuntime is anything but the CLI's default. Such a
// policy gets exactly that image for every PyPI server, with no fallback.
func (i Images) PythonPinned() bool {
	return i.PythonRuntime != "" && i.PythonRuntime != DefaultPythonRuntime
}

// pythonLineRE is the Python line (major.minor, optionally a patch) a runtime
// image's tag begins with: "3.14-slim-trixie" runs 3.14, "3.14.10-alpine" 3.14.10.
var pythonLineRE = regexp.MustCompile(`^([0-9]+\.[0-9]+(?:\.[0-9]+)?)(?:[-_.].*)?$`)

// PythonVersionOf is the Python version a runtime image holds: for the
// CLI's own two defaults the exact version they were measured to run
// (DefaultPythonVersion, DefaultPythonFallbackVersion), for any other image
// the line its tag begins with ("3.14" for 3.14-slim-trixie, read as 3.14.0 by
// a range check), or "" when the tag names none.
func PythonVersionOf(ref string) string {
	switch ref {
	case DefaultPythonRuntime:
		return DefaultPythonVersion
	case DefaultPythonFallbackRuntime:
		return DefaultPythonFallbackVersion
	}
	name, _, _ := strings.Cut(ref, "@")
	i := strings.LastIndex(name, ":")
	if i < 0 || strings.Contains(name[i:], "/") {
		return ""
	}
	if m := pythonLineRE.FindStringSubmatch(name[i+1:]); m != nil {
		return m[1]
	}
	return ""
}

// UnsafeImage is the Unsafe Mode base this policy names: images.unsafe,
// else the CLI's pinned default. Resolved at use rather than written into
// a generated policy file, so a saved file never holds back a re-pin.
func (i Images) UnsafeImage() string {
	if i.Unsafe != "" {
		return i.Unsafe
	}
	return DefaultUnsafeImage
}

// Model configures the operator-owned model endpoint (the key
// is always the operator's; packages never carry or suggest credentials).
type Model struct {
	// Provider is the provider name: one of the setup table's
	// (anthropic, openai, google), "custom" for an OpenAI-compatible
	// endpoint of the operator's own (BaseURL required; the docker-agent
	// adapter renders it as the harness's openai client pointed at that
	// URL), or a provider name the harness itself knows.
	Provider string `yaml:"provider"`
	// Name is the model id.
	Name string `yaml:"name"`
	// APIKeyEnv names the host env var holding the API key. The value is
	// injected only into the agent container and disclosed in receipts.
	APIKeyEnv string `yaml:"apiKeyEnv"`
	// APIKeySource is where the key comes from when the variable is not
	// set: "" or "env" (the environment only) or "keyring" (the OS
	// keychain entry provider:<provider>, written by `agentry setup` or
	// the desktop). The variable wins whenever it is set;
	// the value is never in this file.
	APIKeySource string `yaml:"apiKeySource,omitempty"`
	// APIKeyKind is what the credential is, for the one provider whose keys
	// come in two kinds: "" or "api" (an API key, any harness) or
	// "subscription" (an Anthropic subscription OAuth token, which Anthropic
	// admits from Claude Code alone — the claude adapter passes it as
	// CLAUDE_CODE_OAUTH_TOKEN, the container harness refuses it). Written by
	// `agentry setup` or the desktop from the value's shape at store time; a
	// run checks the value it resolves against this and refuses a mismatch by
	// name.
	APIKeyKind string `yaml:"apiKeyKind,omitempty"`
	// BaseURL points provider-compatible adapters at a custom endpoint
	// (e.g. a local OpenAI-compatible server); empty = provider default.
	BaseURL string `yaml:"baseUrl,omitempty"`
	// ContextWindow is the model's context window in tokens, for a model the
	// harness cannot look up itself (an endpoint of the operator's own, or
	// any model outside the harness's catalogue). Without it such a harness
	// cannot compact a long conversation before the endpoint refuses it as
	// too long. 0 = the harness's own lookup.
	ContextWindow int64 `yaml:"contextWindow,omitempty"`
	// Sampling replaces, key by key, the sampling a model's family
	// recommends, for a model on an endpoint of the person's own. A key left
	// out keeps the family's value; a family with no recommendation keeps the
	// server's own.
	Sampling *Sampling `yaml:"sampling,omitempty"`
	// CompactAt is the size of the conversation, in tokens, at which the
	// Agentry harness summarises it when that comes before its share of the
	// window, on any provider: for a person who wants a long conversation
	// summarised sooner, for cost or speed. 0 = the share of the window alone.
	CompactAt int64 `yaml:"compactAt,omitempty"`
	// MaxOutputTokens replaces the cap on one answer for a model on an
	// endpoint of the person's own: by default the lesser of the family's
	// output length and a quarter of the window. 0 = that default.
	MaxOutputTokens int64 `yaml:"maxOutputTokens,omitempty"`
	// Effort is how hard a hosted model reasons before it answers, on the
	// runner's own harness: one of Efforts, from least to most. Empty is
	// DefaultEffort. A model that takes fewer levels is sent the highest it
	// takes that is not above this one; a model that takes none is sent
	// nothing.
	Effort string `yaml:"effort,omitempty"`
	// ProxyAllow is the llm-proxy CONNECT allowlist (host:port). This is
	// the ONLY egress the agent container has; it must cover the
	// model endpoint and nothing else.
	ProxyAllow []string `yaml:"proxyAllow"`
	// ProviderID is the saved model's provider when the model was read from
	// a saved model, whose keychain entry holds the key (KeyProvider); never
	// written.
	ProviderID string `yaml:"-" json:"-"`
}

// Sampling is the sampling a person sets for a model of their own. A nil
// field is not set.
type Sampling struct {
	Temperature       *float64 `yaml:"temperature,omitempty"`
	TopP              *float64 `yaml:"topP,omitempty"`
	TopK              *int64   `yaml:"topK,omitempty"`
	MinP              *float64 `yaml:"minP,omitempty"`
	PresencePenalty   *float64 `yaml:"presencePenalty,omitempty"`
	RepetitionPenalty *float64 `yaml:"repetitionPenalty,omitempty"`
}

// Efforts are the levels model.effort takes, from least reasoning to most.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// DefaultEffort is the effort of a model block that names none.
const DefaultEffort = "high"

// MaxOutputTokensLimit bounds model.maxOutputTokens: no answer is longer
// than a window, and a number past it is a mistake.
const MaxOutputTokensLimit = MaxContextWindow

// check holds the sampling to the ranges the servers accept.
func (s *Sampling) check() error {
	if s == nil {
		return nil
	}
	in := func(v *float64, name string, lo, hi float64) error {
		if v != nil && (*v < lo || *v > hi) {
			return fmt.Errorf("sampling.%s %v is outside %v to %v", name, *v, lo, hi)
		}
		return nil
	}
	for _, e := range []error{
		in(s.Temperature, "temperature", 0, 2),
		in(s.TopP, "topP", 0, 1),
		in(s.MinP, "minP", 0, 1),
		in(s.PresencePenalty, "presencePenalty", -2, 2),
		in(s.RepetitionPenalty, "repetitionPenalty", 0, 2),
	} {
		if e != nil {
			return e
		}
	}
	if s.TopK != nil && (*s.TopK < 0 || *s.TopK > 100000) {
		return fmt.Errorf("sampling.topK %d is outside 0 to 100000", *s.TopK)
	}
	return nil
}

// MinContextWindow and MaxContextWindow bound model.contextWindow: below the
// floor a harness's own summary request and output budget would not fit, and
// above the ceiling no model's window lies (a number that large is an
// endpoint's mistake, and would hold compaction back for good).
const (
	MinContextWindow = 1024
	MaxContextWindow = 1 << 30
)

// MinCompactAt is the smallest compactAt: the most output the Agentry
// harness asks a summary for, so a summary always fits under the size it
// was asked at and is not asked for again at once.
const MinCompactAt = 16_384

// CheckCompactAt refuses a summary size outside MinCompactAt and the
// largest window, or past window where the window is known; 0 is unset.
func CheckCompactAt(tokens, window int64) error {
	switch {
	case tokens == 0:
		return nil
	case tokens < MinCompactAt || tokens > MaxContextWindow:
		return fmt.Errorf("a summary size of %d tokens is outside %d to %d", tokens, MinCompactAt, MaxContextWindow)
	case window > 0 && tokens > window:
		return fmt.Errorf("a summary size of %d tokens is past the context window of %d", tokens, window)
	}
	return nil
}

// CheckContextWindow refuses a context window outside the bounds; 0 is
// unset and passes.
func CheckContextWindow(tokens int64) error {
	if tokens != 0 && (tokens < MinContextWindow || tokens > MaxContextWindow) {
		return fmt.Errorf("a context window of %d tokens is outside %d to %d", tokens, MinContextWindow, MaxContextWindow)
	}
	return nil
}

// OwnEndpoint reports whether m is an OpenAI-compatible endpoint of the
// person's own: custom, or openai pointed at a base URL. The harness's
// catalogue seldom holds such a model, so the policy's window is often the
// only one the harness has; where both are present, the policy's wins.
func (m Model) OwnEndpoint() bool {
	return m.Provider == "custom" || (m.Provider == ProviderOpenAI && strings.TrimSpace(m.BaseURL) != "")
}

// JudgeKey is where the person's own Jev key comes from. The value is
// never in this file: the variable, else, with apiKeySource keyring, the
// OS keychain entry provider:typesafe (which the desktop writes).
type JudgeKey struct {
	// APIKeyEnv names the variable; empty is DefaultJudgeKeyEnv.
	APIKeyEnv string `yaml:"apiKeyEnv,omitempty"`
	// APIKeySource is "" or "env" (the environment only) or "keyring".
	APIKeySource string `yaml:"apiKeySource,omitempty"`
}

// HybridAnalysisKey is where the Hybrid Analysis key comes from, as
// JudgeKey: the variable, else, with apiKeySource keyring, the OS keychain
// entry provider:hybrid-analysis (which the desktop writes).
type HybridAnalysisKey struct {
	// APIKeyEnv names the variable; empty is DefaultHybridKeyEnv.
	APIKeyEnv    string `yaml:"apiKeyEnv,omitempty"`
	APIKeySource string `yaml:"apiKeySource,omitempty"`
}

// KeyEnv is the variable the Hybrid Analysis key is read from.
func (h HybridAnalysisKey) KeyEnv() string {
	if h.APIKeyEnv != "" {
		return h.APIKeyEnv
	}
	return DefaultHybridKeyEnv
}

// WebSearchKey is the person's own search provider, and where its key
// comes from, as JudgeKey (keychain entry provider:<provider>).
type WebSearchKey struct {
	// Provider is "" or "none" (no search), or one of WebSearchProviders.
	Provider string `yaml:"provider,omitempty"`
	// APIKeyEnv names the variable; empty is the provider's own
	// (DefaultWebSearchKeyEnv for youcom, BraveSearchKeyEnv for brave, and
	// so on through webSearchProviders).
	APIKeyEnv    string `yaml:"apiKeyEnv,omitempty"`
	APIKeySource string `yaml:"apiKeySource,omitempty"`
}

// The default variables the person's own keys are read from, and the
// keychain provider name of the Jev key. DefaultWebSearchKeyEnv is
// You.com's, the first search provider.
const (
	DefaultJudgeKeyEnv     = "TYPESAFE_API_KEY"
	DefaultWebSearchKeyEnv = "YDC_API_KEY"
	BraveSearchKeyEnv      = "BRAVE_API_KEY"
	TavilySearchKeyEnv     = "TAVILY_API_KEY"
	ExaSearchKeyEnv        = "EXA_API_KEY"
	PerplexitySearchKeyEnv = "PERPLEXITY_API_KEY"
	JudgeKeyProvider       = "typesafe"
	// DefaultHybridKeyEnv is the Hybrid Analysis key's variable, the one a
	// sandbox host hands the CLI the platform's key in;
	// HybridKeyProvider its keychain entry's.
	DefaultHybridKeyEnv = "HYBRID_API_KEY"
	HybridKeyProvider   = "hybrid-analysis"
)

// webSearchProviders is each search provider a person may name: a name the
// runner image's copy of the core's pkg/websearch builds, the variable its
// key is read from by default (each provider's own, the name its own
// tools document), and its name as a person knows it. Brave's LLM Context
// API, Tavily, Exa and Perplexity are keyed by a person's own key; whether
// a provider's terms allow the use is the person's to weigh.
var webSearchProviders = map[string]struct{ keyEnv, name string }{
	websearch.YouComName:     {DefaultWebSearchKeyEnv, "You.com"},
	websearch.BraveName:      {BraveSearchKeyEnv, "Brave"},
	websearch.TavilyName:     {TavilySearchKeyEnv, "Tavily"},
	websearch.ExaName:        {ExaSearchKeyEnv, "Exa"},
	websearch.PerplexityName: {PerplexitySearchKeyEnv, "Perplexity"},
}

// WebSearchProviders is the names webSearch.provider admits besides none,
// sorted.
func WebSearchProviders() []string {
	names := make([]string, 0, len(webSearchProviders))
	for name := range webSearchProviders {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// KeyEnv is the variable the Jev key is read from.
func (j JudgeKey) KeyEnv() string {
	if j.APIKeyEnv != "" {
		return j.APIKeyEnv
	}
	return DefaultJudgeKeyEnv
}

// On reports whether a search provider is named.
func (w WebSearchKey) On() bool { return w.Provider != "" && w.Provider != "none" }

// KeyEnv is the variable the search key is read from: the one the policy
// names, else the provider's own, so a You.com key never serves Brave.
func (w WebSearchKey) KeyEnv() string {
	if w.APIKeyEnv != "" {
		return w.APIKeyEnv
	}
	if p, ok := webSearchProviders[w.Provider]; ok {
		return p.keyEnv
	}
	return DefaultWebSearchKeyEnv
}

// ProviderName is the provider as a person knows it ("Brave", "Tavily").
func (w WebSearchKey) ProviderName() string {
	if p, ok := webSearchProviders[w.Provider]; ok {
		return p.name
	}
	return w.Provider
}

// envVarRE is an environment variable name.
var envVarRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// SecretSource resolves declared secret names to values.
type SecretSource struct {
	// Mode is "env" (host environment) or "envFile".
	Mode string `yaml:"mode"`
	// EnvFile is the dotenv path for mode envFile.
	EnvFile string `yaml:"envFile,omitempty"`
}

// Sessions are the interactive-session caps. A manifest's
// interactive.idleTimeoutSeconds may ask for less idle time, never more.
type Sessions struct {
	// IdleTimeoutSeconds ends a session after this much silence from the
	// user (default 900).
	IdleTimeoutSeconds int `yaml:"idleTimeoutSeconds"`
	// MaxWallSeconds is the whole-session deadline (default 7200).
	MaxWallSeconds int `yaml:"maxWallSeconds"`
	// MaxUserTurns caps user messages per session (default 200; 0 = unlimited).
	MaxUserTurns int `yaml:"maxUserTurns"`
}

// Budgets are the policy-default hard stops.
type Budgets struct {
	// TimeoutSeconds is the whole-run deadline (default 1800).
	TimeoutSeconds int `yaml:"timeoutSeconds"`
	// MaxTurns caps tool-call events (default 0, unlimited).
	MaxTurns int `yaml:"maxTurns"`
	// MaxCostUSD kills the run once the harness's reported running cost
	// exceeds this many US dollars (exit 16); 0 = unlimited. Enforcement
	// is only as good as the harness's usage events.
	MaxCostUSD float64 `yaml:"maxCostUsd"`
}

// DefaultBudgets are a fresh policy's run budgets: half an hour and no turn
// limit.
var DefaultBudgets = Budgets{TimeoutSeconds: 1800}

// formerDefaultBudgets is the budgets block earlier CLIs wrote into every
// new policy file. A file that still holds exactly it never chose a limit,
// so it resolves to today's DefaultBudgets, as a former default image does.
var formerDefaultBudgets = Budgets{TimeoutSeconds: 900, MaxTurns: 100}

// Default returns the built-in policy.
// The model a fresh policy names: the provider the setup command offers
// first and that provider's newest release line, with the variable its
// key is read from and the one host the agent container may reach for it.
// The setup command's provider table reads these, so the two never
// disagree.
const (
	DefaultModelProvider  = "anthropic"
	DefaultModelName      = "claude-sonnet-5-5"
	DefaultModelAPIKeyEnv = "ANTHROPIC_API_KEY"
	DefaultModelHostPort  = "api.anthropic.com:443"
)

func Default() *Policy {
	return &Policy{
		PolicyVersion: Version1,
		Images: Images{
			Gateway:            DefaultGatewayImage,
			HarnessDockerAgent: DefaultHarnessImage,
			GoBuilder:          DefaultGoBuilder,
			NodeRuntime:        DefaultNodeRuntime,
			PythonRuntime:      DefaultPythonRuntime,
		},
		MCPRegistries: MCPRegistries{NPM: DefaultNPMRegistry, PyPI: DefaultPyPIRegistry},
		Model: Model{
			Provider:   DefaultModelProvider,
			Name:       DefaultModelName,
			APIKeyEnv:  DefaultModelAPIKeyEnv,
			ProxyAllow: []string{DefaultModelHostPort},
		},
		SecretSource: SecretSource{Mode: "env"},
		Budgets:      DefaultBudgets,
		Sessions:     Sessions{IdleTimeoutSeconds: 900, MaxWallSeconds: 7200, MaxUserTurns: 200},
		Profiles:     Profiles{KeepByDefault: boolPtr(true)},
	}
}

func boolPtr(b bool) *bool { return &b }

// Save writes the policy back to path as generated YAML. Used by
// `agentry setup`; hand-written comments in an existing file are
// not preserved, and the header says so.
func Save(path string, p *Policy) error {
	if p.runOn != nil {
		return errors.New("a run's view of the policy is never saved: save the policy as it was read")
	}
	if p.held.any() {
		return errors.New("a view of the policy held to managed settings is never saved: save the policy as it was read")
	}
	p.foldModel()
	if err := p.Validate(); err != nil {
		return err
	}
	file := p.fileForm()
	var buf bytes.Buffer
	buf.WriteString("# Agentry Runner operator policy.\n")
	buf.WriteString("# Written by `agentry setup` — regenerated as a whole; comments are not preserved.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(file); err != nil {
		return fmt.Errorf("marshal policy: %w", err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("marshal policy: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create policy dir: %w", err)
	}
	// Staged beside the file and renamed over it: a run loading the policy
	// while setup writes it reads the old file or the new one, never a
	// truncated one.
	if err := dirpublish.ReplaceFile(path, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write policy: %w", err)
	}
	return nil
}

// HomeEnv relocates the runner home — the policy, the install cache, the
// profiles, the image context — as one tree, for tests and odd deployments.
const HomeEnv = "AGENTRY_RUNNER_HOME"

// DefaultPath is the operator policy under the runner home:
// $AGENTRY_RUNNER_HOME/policy.yaml when the home is relocated, else
// ~/.agentry/runner/policy.yaml (see Home).
func DefaultPath() (string, error) {
	home, err := Home()
	if err != nil {
		return "", err
	}
	return PathIn(home), nil
}

// File is the operator policy file a run reads and how its path was chosen:
// what the receipt records beside the digest. Source is one of the receipt's
// values (receipt.PolicySource*).
type File struct {
	Path   string
	Source string
}

// Resolve is the operator policy a run reads: flag when --policy named
// one, else the runner home's policy.yaml — source "env" when
// AGENTRY_RUNNER_HOME relocated the home, "default" otherwise. The path
// is made absolute, so a record of it names one file.
func Resolve(flag string) (File, error) {
	path, source := flag, receipt.PolicySourceFlag
	if flag == "" {
		var err error
		if path, err = DefaultPath(); err != nil {
			return File{}, err
		}
		source = receipt.PolicySourceDefault
		if os.Getenv(HomeEnv) != "" {
			source = receipt.PolicySourceEnv
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return File{}, fmt.Errorf("locate the policy file %s: %w", path, err)
	}
	return File{Path: abs, Source: source}, nil
}

// PathIn is the operator policy's path under a given runner home.
func PathIn(home string) string { return filepath.Join(home, "policy.yaml") }

// Home is the runner home: $AGENTRY_RUNNER_HOME when set, else
// ~/.agentry/runner. Every path under the runner home derives from here,
// the policy's included: a caller that relocates the home relocates the
// policy with it.
func Home() (string, error) {
	if h := os.Getenv(HomeEnv); h != "" {
		return h, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate home directory (set %s): %w", HomeEnv, err)
	}
	return filepath.Join(home, ".agentry", "runner"), nil
}

// Load reads and validates a policy file, also returning the sha256 of the
// exact bytes read (the plan's policySha256). Strict decoding: unknown
// keys are errors.
func Load(path string) (*Policy, string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // operator-chosen policy path
	if err != nil {
		return nil, "", err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var p Policy
	if err := dec.Decode(&p); err != nil {
		return nil, "", explainParseError(path, err)
	}
	// Exactly one YAML document: a trailing document would silently not
	// apply, which for a policy file is a hole, not a convenience.
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, "", fmt.Errorf("parse %s: trailing YAML document", path)
	}
	if err := p.readModels(); err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	// Fields added after a policy file was written resolve to their defaults
	// rather than failing validation — additions must not brick existing
	// machines (the file's sha still changes only when the OPERATOR edits it,
	// so plan invalidation semantics are unchanged). A nodeRuntime that is a
	// former generated default resolves to today's (formerDefaultNodeRuntimes):
	// the file's sha stays the same while the image it means moves with the
	// CLI, as an absent key's always has. Plans still recompile, because a new
	// CLI build changes the plan's compiledBy. A goBuilder that is a former
	// generated default resolves the same way (formerDefaultGoBuilders). The
	// harness follows too: its config schema moves with the CLI, so keeping a
	// former default image would fail at config load. So does the gateway
	// (formerDefaultGatewayImages). So do the run budgets, when they are
	// exactly the block earlier CLIs wrote (formerDefaultBudgets).
	if err := p.Images.foldDockerAgent(); err != nil {
		return nil, "", fmt.Errorf("parse %s: %w", path, err)
	}
	if slices.Contains(formerDefaultHarnessImages, p.Images.HarnessDockerAgent) {
		p.Images.HarnessDockerAgent = DefaultHarnessImage
	}
	if slices.Contains(formerDefaultGatewayImages, p.Images.Gateway) {
		p.Images.Gateway = DefaultGatewayImage
	}
	if p.Images.NodeRuntime == "" || slices.Contains(formerDefaultNodeRuntimes, p.Images.NodeRuntime) {
		p.Images.NodeRuntime = DefaultNodeRuntime
	}
	if slices.Contains(formerDefaultGoBuilders, p.Images.GoBuilder) {
		p.Images.GoBuilder = DefaultGoBuilder
	}
	if p.Images.PythonRuntime == "" || slices.Contains(formerDefaultPythonRuntimes, p.Images.PythonRuntime) {
		p.Images.PythonRuntime = DefaultPythonRuntime
	}
	if p.Budgets == formerDefaultBudgets {
		p.Budgets = DefaultBudgets
	}
	if p.MCPRegistries.NPM == "" {
		p.MCPRegistries.NPM = DefaultNPMRegistry
	}
	if p.MCPRegistries.PyPI == "" {
		p.MCPRegistries.PyPI = DefaultPyPIRegistry
	}
	if err := p.Validate(); err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	p.loadNewest(path)
	sum := sha256.Sum256(b)
	return &p, hex.EncodeToString(sum[:]), nil
}

// EnsureDefault writes the commented default policy file if path does not
// exist, then loads it. First `agentry run` on a machine goes through
// here, so the file the operator later edits is the file that ran.
//
// Two first runs on a fresh runner home (a CLI run and a desktop run
// started together) both come here: the default is staged beside path and
// linked into place only if no file is there yet, so neither ever reads
// it half-written and a policy the operator wrote meanwhile is never
// replaced.
func EnsureDefault(path string) (*Policy, string, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, "", fmt.Errorf("create policy dir: %w", err)
		}
		if _, err := dirpublish.CreateFile(path, []byte(defaultFileText), 0o644); err != nil {
			return nil, "", fmt.Errorf("write default policy: %w", err)
		}
	}
	return Load(path)
}

// Validate enforces the closed vocabulary. It runs at load time and again
// (via Load) before every compile, so a hand-edited policy fails before a
// container starts, with the field named.
func (p *Policy) Validate() error {
	if p.PolicyVersion != Version1 && p.PolicyVersion != Version {
		return fmt.Errorf("policyVersion %q not supported (want %q or %q)", p.PolicyVersion, Version1, Version)
	}
	if p.Images.Gateway == "" || p.Images.HarnessDockerAgent == "" || p.Images.GoBuilder == "" {
		return errors.New("images.gateway, images.harnessImages.docker-agent, and images.goBuilder are all required")
	}
	for name, h := range p.Images.HarnessImages {
		if name == DockerAgentAdapter {
			return errors.New("images.harnessImages names docker-agent after load: Load resolves that entry")
		}
		if err := h.validate(name); err != nil {
			return err
		}
	}
	if f := p.Images.PythonFallbackRuntime; f != "" {
		if !PinnedByDigest(f) {
			return fmt.Errorf("images.pythonFallbackRuntime %q must be pinned by digest (<name>@sha256:<64 hex>): an install pulls a runtime only when the engine lacks the reference", f)
		}
		if PythonVersionOf(f) == "" {
			return fmt.Errorf("images.pythonFallbackRuntime %q must carry its Python line at the start of its tag (3.14-slim-trixie): the runner picks the runtime from it", f)
		}
	}
	if p.Images.Files != "" && !PinnedByDigest(p.Images.Files) {
		return fmt.Errorf("images.files %q must be pinned by digest (<name>@sha256:<64 hex>): the files image is pulled by digest only", p.Images.Files)
	}
	if p.Images.Browser != "" && !PinnedByDigest(p.Images.Browser) {
		return fmt.Errorf("images.browser %q must be pinned by digest (<name>@sha256:<64 hex>): the browser server's image is pulled by digest only", p.Images.Browser)
	}
	if p.Images.Gog != "" && !PinnedByDigest(p.Images.Gog) {
		return fmt.Errorf("images.gog %q must be pinned by digest (<name>@sha256:<64 hex>): the Google Workspace server's image is pulled by digest only", p.Images.Gog)
	}
	if p.Images.MS365 != "" && !PinnedByDigest(p.Images.MS365) {
		return fmt.Errorf("images.ms365 %q must be pinned by digest (<name>@sha256:<64 hex>): the Microsoft 365 server's image is pulled by digest only", p.Images.MS365)
	}
	if p.Images.SignalCLI != "" && !PinnedByDigest(p.Images.SignalCLI) {
		return fmt.Errorf("images.signalCli %q must be pinned by digest (<name>@sha256:<64 hex>): the Signal messenger's signal-cli image is pulled by digest only", p.Images.SignalCLI)
	}
	if p.Images.Coder != "" && !PinnedByDigest(p.Images.Coder) {
		return fmt.Errorf("images.coder %q must be pinned by digest (<name>@sha256:<64 hex>): the Coding agent's toolchain image is pulled by digest only", p.Images.Coder)
	}
	if p.Images.Hostlink != "" && !PinnedByDigest(p.Images.Hostlink) {
		return fmt.Errorf("images.hostlink %q must be pinned by digest (<name>@sha256:<64 hex>): the host link's image is pulled by digest only", p.Images.Hostlink)
	}
	if err := p.Hosts.validate(); err != nil {
		return err
	}
	for _, k := range p.MessengerKinds {
		if _, ok := messenger.Lookup(k); !ok {
			return fmt.Errorf("messengerKinds names %q, which is not a messenger this build knows (%s)", k, strings.Join(messenger.Names(), ", "))
		}
	}
	if c := p.Images.ClamAVSignatures; c != "" && !tagRefRE.MatchString(c) {
		return fmt.Errorf("images.clamavSignatures %q must be <registry>/<repository>:<tag>: the bundle moves daily and its signature is what is checked", c)
	}
	if p.HasSavedModels() || p.PolicyVersion == Version {
		if err := p.validateSavedModels(); err != nil {
			return err
		}
	}
	if err := checkModelBlock("model", p.Model); err != nil {
		return err
	}
	if p.Sessions.IdleTimeoutSeconds < 0 || p.Sessions.MaxWallSeconds < 0 || p.Sessions.MaxUserTurns < 0 {
		return errors.New("sessions.idleTimeoutSeconds, sessions.maxWallSeconds and sessions.maxUserTurns must not be negative")
	}
	// The harness blocks' kinds belong to their own provider, which need
	// not be the default's once there are several.
	harnessVendor := p.Model.Provider
	if id := p.harnessProvider(); id != "" {
		harnessVendor = ProviderVendor(id)
	}
	for name, hp := range p.Harness {
		if !validKeySource(hp.APIKeySource) {
			return fmt.Errorf("harness.%s.apiKeySource %q must be env or keyring", name, hp.APIKeySource)
		}
		if err := checkKind("harness."+name+".apiKeyKind", hp.APIKeyKind, harnessVendor); err != nil {
			return err
		}
		if hp.APIKeyKind == KeyKindSubscription && name != "claude" {
			return fmt.Errorf("harness.%s.apiKeyKind subscription: %s", name, SubscriptionTokenSentence)
		}
		switch hp.SignInTokenRoute {
		case "", TokenRouteAuthCommand, TokenRouteRestart:
		default:
			return fmt.Errorf("harness.%s.signInTokenRoute %q must be %s or %s", name, hp.SignInTokenRoute, TokenRouteAuthCommand, TokenRouteRestart)
		}
	}
	switch p.SecretSource.Mode {
	case "env":
		if p.SecretSource.EnvFile != "" {
			return errors.New("secretSource.envFile is only valid with mode: envFile")
		}
	case "envFile":
		if p.SecretSource.EnvFile == "" {
			return errors.New("secretSource.envFile is required with mode: envFile")
		}
	default:
		return fmt.Errorf("secretSource.mode %q must be env or envFile", p.SecretSource.Mode)
	}
	if err := CheckContainerHarness(p.ContainerHarness); err != nil {
		return err
	}
	if err := p.checkOverseer(); err != nil {
		return err
	}
	if p.Budgets.TimeoutSeconds <= 0 {
		return errors.New("budgets.timeoutSeconds must be positive")
	}
	if p.Budgets.MaxTurns < 0 {
		return errors.New("budgets.maxTurns must be >= 0 (0 = unlimited)")
	}
	if p.Budgets.MaxCostUSD > 0 {
		kinds := []string{p.Model.APIKeyKind}
		for _, hp := range p.Harness {
			kinds = append(kinds, hp.APIKeyKind)
		}
		for _, k := range kinds {
			if IsModelSignIn(k) {
				return fmt.Errorf("budgets.maxCostUsd cannot apply beside apiKeyKind %s: %s", k, MaxCostSignInSentence)
			}
		}
	}
	for name, u := range map[string]string{
		"mcpRegistries.npm": p.MCPRegistries.NPM, "mcpRegistries.pypi": p.MCPRegistries.PyPI,
	} {
		if u != "" && !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
			return fmt.Errorf("%s %q must be an http(s) URL", name, u)
		}
	}
	for cmd, pkg := range p.Exec.Packages {
		// Both reach a Dockerfile RUN line verbatim: the grammar is apk's,
		// nothing looser.
		if !execCommandRE.MatchString(cmd) {
			return fmt.Errorf("exec.packages: command %q must be a bare command name (%s)", cmd, execCommandRE)
		}
		if !apkPackageRE.MatchString(pkg) {
			return fmt.Errorf("exec.packages.%s: package %q must be an apk package name, optionally =version (%s)", cmd, pkg, apkPackageRE)
		}
	}
	for name, k := range map[string]struct{ env, src string }{
		"judge": {p.Judge.APIKeyEnv, p.Judge.APIKeySource}, "webSearch": {p.WebSearch.APIKeyEnv, p.WebSearch.APIKeySource},
		"hybridAnalysis": {p.HybridAnalysis.APIKeyEnv, p.HybridAnalysis.APIKeySource},
	} {
		if k.env != "" && !envVarRE.MatchString(k.env) {
			return fmt.Errorf("%s.apiKeyEnv %q must be an environment variable name", name, k.env)
		}
		if !validKeySource(k.src) {
			return fmt.Errorf("%s.apiKeySource %q must be env or keyring", name, k.src)
		}
	}
	if _, ok := webSearchProviders[p.WebSearch.Provider]; p.WebSearch.On() && !ok {
		names := WebSearchProviders()
		return fmt.Errorf("webSearch.provider %q must be none, %s or %s", p.WebSearch.Provider,
			strings.Join(names[:len(names)-1], ", "), names[len(names)-1])
	}
	if rt := p.Docker.Runtime; rt != "" && !runtimeNameRE.MatchString(rt) {
		return fmt.Errorf("docker.runtime %q must be a runtime name as the daemon registers it (%s)", rt, runtimeNameRE)
	}
	if rt := p.Docker.GatewayRuntime; rt != "" {
		if !runtimeNameRE.MatchString(rt) {
			return fmt.Errorf("docker.gatewayRuntime %q must be a runtime name as the daemon registers it (%s)", rt, runtimeNameRE)
		}
		if p.Docker.Runtime == "" {
			return fmt.Errorf("docker.gatewayRuntime %q needs docker.runtime: the gateway is sandboxed only where the QuickAgent's code is", rt)
		}
	}
	if err := validResolvers(p.Docker.Resolvers); err != nil {
		return err
	}
	if l := p.Docker.Limits; l.Memory != "" && !memoryRE.MatchString(l.Memory) {
		return fmt.Errorf("docker.limits.memory %q must be a size in m or g, such as 512m or 2g", l.Memory)
	}
	if c := p.Docker.Limits.CPUs; c < 0 || c > 64 {
		return fmt.Errorf("docker.limits.cpus must be 1–64 (0 takes the default), got %d", c)
	}
	if n := p.Docker.Limits.Pids; n < 0 || (n > 0 && n < 32) || n > 65536 {
		return fmt.Errorf("docker.limits.pids must be 32–65536 (0 takes the default), got %d", n)
	}
	if m := p.Exec.APKMirror; m != "" {
		u, err := url.Parse(m)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Fragment != "" || u.RawQuery != "" {
			return fmt.Errorf("exec.apkMirror %q must be an http(s) URL with no query or fragment", m)
		}
	}
	return nil
}

// RunnerImageTag returns the local runner image tag: the policy override,
// or a tag derived from version — which every client passes as
// runnerimage.ContentVersion(), so the CLI and the desktop
// app share one image for one embedded build context.
func (p *Policy) RunnerImageTag(version string) string {
	if p.Images.Runner != "" {
		return p.Images.Runner
	}
	v := version
	ok := v != ""
	for _, r := range v {
		safe := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_'
		if !safe {
			ok = false
			break
		}
	}
	if !ok {
		v = "dev"
	}
	return "agentry-runner:" + v
}

// foldDockerAgent resolves the docker-agent harness from harnessImages'
// docker-agent entry, the key a policy file names it by, or from the older
// harnessDockerAgent. The entry is a published image, named by ref alone; the
// two keys may both be present only when they name the same image.
func (i *Images) foldDockerAgent() error {
	h, ok := i.HarnessImages[DockerAgentAdapter]
	if !ok {
		return nil
	}
	if h.Artifact != "" {
		return errors.New("images.harnessImages.docker-agent is a published image: name it by ref, pinned by digest, with no artifact")
	}
	if h.Ref == "" {
		return errors.New("images.harnessImages.docker-agent has no ref")
	}
	if i.HarnessDockerAgent != "" && i.HarnessDockerAgent != h.Ref {
		return fmt.Errorf("images.harnessImages.docker-agent (%s) and the older images.harnessDockerAgent (%s) name different images: keep one", h.Ref, i.HarnessDockerAgent)
	}
	i.HarnessDockerAgent = h.Ref
	delete(i.HarnessImages, DockerAgentAdapter)
	if len(i.HarnessImages) == 0 {
		i.HarnessImages = nil
	}
	return nil
}

// formerDefaultHarnessImages are the exact values earlier CLIs generated.
// Resolving them at load follows the Node and Go builder rule below: the
// file and its hash stay unchanged, while a new CLI build recompiles plans.
// Other refs, including another digest under the same tag, are kept. When
// DefaultHarnessImage moves, add its previous value here with that change.
var formerDefaultHarnessImages = []string{
	"docker/docker-agent:v1.128.0",
	"docker/docker-agent:1.128.0",
	"ghcr.io/blaktron/agentry-docker-agent:1.128.0",
	"ghcr.io/blaktron/agentry-docker-agent:1.128.0@sha256:50bef17dfbc43c56f8c7c68eade9fc36cd4de5a2fc7ad0f28e34d0030002d5f1",
	"ghcr.io/blaktron/agentry-docker-agent:1.150.0@sha256:27b0accfc83a74b03f30ac695a23878f71383106c9dec4d7808c72a4f13d5ee1",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.150.0-2026.10.19.2@sha256:6c75cdeb1c060346190dc94112509919e554a9c1393d90cc3e99a637f3428e60",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.150.0-2026.10.21.3@sha256:e4cfd4d450ae22c6bd70e6b2fa0f98d3e399d206b238044498f9480304ea4e67",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.150.0-2026.10.22.4@sha256:8a5e058f2fb1284db5ae5a04fb79fd40bd531ad529d6b4f4e16fdb9f5c3b9a2d",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.152.0-2026.10.24.5@sha256:e8604adf8659b1b92b55b6442930cca1168db7c49ad79e17546e2c940a8d723c",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.152.0-2026.10.27.6@sha256:c6a3c74513b9ff274b3826bd0d673f14879c8ce589f5c7a8b5a9731b02cb56da",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.154.0-2026.10.30.8@sha256:7a31b6babe98ceb0556dabfb45ed83998d6a9549b99c2c0a0536fdf52af9f217",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.157.2-2026.11.05.9@sha256:cc321e773e6e24e3d61a5285f367ab2596a2e25601d1e93304d342b808465a2b",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.159.0-2026.11.10.10@sha256:bd587858a505fcb7f3f7eeab254d12fad99596c73a5ce89dcd91932584922128",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.159.0-2026.11.10.11@sha256:892427b8d19ef28f0e023a7cb5452c00418e2906ca6fa74bd43ab0e8ae5e71b8",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.160.0-2026.11.11.13@sha256:858b1d8178d7dfb1b49dc2ed764ff98a9c9c5fe763022a97b9b83b1711dd762c",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.160.0-2026.11.12.14@sha256:0840d850429bb6a3c7d1afb6a0c951cd0364e365f1fccb8a96a43adee77025c0",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.160.0-2026.11.12.15@sha256:261d215515496934c62246058be085bf23303bd5600c7f78caf5791a3e2cc023",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.160.0-2026.11.13.16@sha256:ac4b76f368ab8f49fe3077acf0a5bc5710cfff4336b0a61d513864cc4fa09c59",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.160.0-2026.11.16.17@sha256:18e70061b13c641aac2c79279ce9af773867fdbdbc3e548b3f149e12b7ae5447",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.160.0-2026.12.05.19@sha256:8a5e123b6eb51f813e289ffb91caeac360dc4b9bb6310a58883769cf7d00f3b6",
	"ghcr.io/blaktron/agentry-docker-agent-src:1.170.1-2026.12.06.20@sha256:20a71d22738852c2b62354482a60de4f1c4b3c7c264055371d1c70453b954ca5",
}

// formerDefaultGatewayImages are the gateway refs earlier CLIs wrote into every
// generated policy file as gateway. A file still naming one carries the
// default of the day it was written, so it loads as the current default (as
// for the harness): the gateway's flags and the line shapes the runner reads
// from its log move with the CLI. Any other value is the operator's and is
// kept. When DefaultGatewayImage moves, its old value joins this list.
var formerDefaultGatewayImages = []string{
	"docker/mcp-gateway:v0.43.3",
	"ghcr.io/blaktron/agentry-mcp-gateway:v0.43.3",
}

// formerDefaultNodeRuntimes are the values earlier CLIs wrote into every
// generated policy file as nodeRuntime: Docker Hub's node:22-alpine, then our
// 22-alpine mirror, then our 24-alpine mirror by tag and by digest. When
// DefaultNodeRuntime moves, its old value joins this list. A file still naming one carries the
// default of the day it was written, not an operator's choice, so it loads as
// the current default, or the move would reach no machine set up before it.
// Any other value is the operator's and is kept.
var formerDefaultNodeRuntimes = []string{
	"node:22-alpine",
	"ghcr.io/blaktron/agentry-node-alpine:22-alpine",
	"ghcr.io/blaktron/agentry-node-alpine:24-alpine",
	"ghcr.io/blaktron/agentry-node-alpine:24-alpine@sha256:06d7adf3e0ef61a13f1d28682726366f97a15aa1888c934d3ecec86c33918b53",
	"ghcr.io/blaktron/agentry-node-alpine:26-alpine@sha256:c6ad9e9c1d80f6eb607c26b4b0a132ff7a2344fad1c78ea3baa2a7d4c8de6d94",
	"ghcr.io/blaktron/agentry-node-alpine:26-alpine@sha256:454d0b047f8c94058fee4e5c4c05c6ff84eb61989321c334cbb6f343f295a9eb",
}

// formerDefaultPythonRuntimes are the values earlier CLIs wrote into every
// generated policy file as pythonRuntime: our python:3.12-alpine mirror, then
// our python:3.12-slim-trixie mirror by tag and by digest. When
// DefaultPythonRuntime moves, its old value joins this list. A file still
// naming it carries the default of the day it was written, so it loads as the
// current default (as for nodeRuntime), or the move to a glibc runtime would
// reach no machine set up before it. Any other value is the operator's and is
// kept.
var formerDefaultPythonRuntimes = []string{
	"ghcr.io/blaktron/agentry-python-alpine:3.12-alpine",
	"ghcr.io/blaktron/agentry-python-slim:3.12-slim-trixie",
	"ghcr.io/blaktron/agentry-python-slim:3.12-slim-trixie@sha256:cb33f7f771ecec2ef1225cf39b159591a040391bd73e4c01f00fdfc4c47611d2",
	"ghcr.io/blaktron/agentry-python-slim:3.15-slim-trixie@sha256:94d3426f1def7db4a106a232ac121bfd975393e5dfd40a619b955fae45fe7913",
	"ghcr.io/blaktron/agentry-python-slim:3.15-slim-trixie@sha256:08a4c22c92b79ec821a7ad49768480039ee5b7accac3955228e75366e30abc8e",
}

// formerDefaultGoBuilders are the values earlier CLIs wrote into every
// generated policy file as goBuilder: Docker Hub's golang:1.27-alpine, our
// 1.27-alpine mirror by tag, and that mirror pinned by digest at go1.27.1,
// at go1.27.2, at go1.27.3 on Alpine 3.22, at go1.27.3 on Alpine 3.24 and at
// go1.27.4 on Alpine 3.24, a build of the same Go and Alpine. A
// file still naming one carries
// the builder of the day it was written, not an operator's choice, so it loads
// as the current default (as for nodeRuntime), or a re-pinned builder would
// compile no runner image on a machine set up before it. Any other value,
// another digest of the same mirror included, is the operator's and is kept.
// When DefaultGoBuilder moves, its old value joins this list.
var formerDefaultGoBuilders = []string{
	"golang:1.27-alpine",
	"ghcr.io/blaktron/agentry-golang-alpine:1.27-alpine",
	"ghcr.io/blaktron/agentry-golang-alpine:1.27-alpine@sha256:8a5910f31396cd4d89662f56c68b3ae31d374308270a1c3bd96672ee5ed43414",
	"ghcr.io/blaktron/agentry-golang-alpine:1.27-alpine@sha256:738d1cf061836894ff6bb8c33881080ac66de8cf0586615012a0c8f592649cfa",
	"ghcr.io/blaktron/agentry-golang-alpine:1.27-alpine@sha256:f2c872bcee949b7be9c490efd02b48a8a2fbf947cdf533f1c58525ec9d8170fd",
	"ghcr.io/blaktron/agentry-golang-alpine:1.27-alpine@sha256:d530cf60723abf1ffae0cd16bb546b379ec0550d2f3815e5b16ed69dbc00fba4",
	"ghcr.io/blaktron/agentry-golang-alpine:1.27-alpine@sha256:d200d2dd76b03a99b52651fd1325aff7dcd35422c35c01bac56571b0507f3deb",
	"ghcr.io/blaktron/agentry-golang-alpine:1.27-alpine@sha256:eb61c3873c97416fff0116553fff65d67a3549f72e11d9758849a689cdd8b523",
	"ghcr.io/blaktron/agentry-golang-alpine:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280",
}

// defaultFileText is the generated first-use policy. It must parse to
// exactly Default() (a unit test holds it to that) and carry the warnings
// an operator needs at the moment they edit it.
const defaultFileText = `# Agentry Runner operator policy.
# This file is machine policy, not agent configuration: it pins the images
# the runner may pull or build, names the model endpoint (and the ONLY
# egress the agent container gets), and decides what declared capabilities
# this machine will honor. Changing it invalidates installed run plans;
# they recompile on next use.
policyVersion: "1"

images:
  # Agentry's own mirrors of the upstream images, published from
  # blaktron/agentry-dockerimages. Every digest is recorded there, and each was
  # verified equal to the upstream digest it mirrors when it was copied.
  # Each is pinned by digest: the @sha256 part fixes the bytes, and the tag
  # before it is only a label, so a tag pushed again cannot change what a run
  # pulls. Point these at any registry you prefer, a private one or your own
  # mirror, and pin the digest of what you serve.
  gateway: ghcr.io/blaktron/agentry-mcp-gateway:v0.44.3@sha256:bae58d801fd4b73f6ad91e609b8ce5ec8868713825f33a2bb20a98f956d0bd46
  # The harness image of each adapter that runs in a container, by adapter
  # name: pinned by digest (ref: <name>@sha256:...) or, for one built on this
  # machine from its vendor's artifact, by that artifact's hash
  # (artifact: sha256:<hex>, or an npm package's integrity, sha512-<base64>).
  # docker-agent is the default harness; the receipt names its digest. Claude
  # Code's is built here from the npm packages this CLI pins, and a pin naming
  # a release it does not carry is refused. An adapter left out takes the
  # CLI's pinned default. (Older files name docker-agent's image as
  # harnessDockerAgent; that key is still read.)
  harnessImages:
    docker-agent: { ref: ghcr.io/blaktron/agentry-docker-agent-src:1.174.0-2026.12.30.22@sha256:8a601563adf61e3b52d0958775edf6f1ced7cb10a2fec1bc05425d5aa3ea65ca }
    # codex-image: { ref: ghcr.io/blaktron/agentry-codex:<tag>@sha256:<digest> }
    # claude-image: { ref: agentry-claude-code:<version>, artifact: sha512-<integrity> }
  goBuilder: ghcr.io/blaktron/agentry-golang-alpine:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa
  # Runtimes for MCP servers a QuickAgent declares (capabilities.mcpServers).
  nodeRuntime: ghcr.io/blaktron/agentry-node-alpine:26-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33
  pythonRuntime: ghcr.io/blaktron/agentry-python-slim:3.15-slim-trixie@sha256:0f67aa500f18586fe4e9bb124c4431661e28e5254fddab76027fc8b8fc751b8a
  # A PyPI server whose requires_python excludes that Python but admits the
  # previous line runs on this image instead, pinned by digest. Unset, the
  # CLI's pinned default is used, and it moves with the CLI. A file that
  # changes pythonRuntime to an image of its own gets that image for every
  # PyPI server and never this one.
  # pythonFallbackRuntime: ghcr.io/blaktron/agentry-python-slim:3.14-slim-trixie@sha256:6d1ef73b35eb9aa9e2e268517bc82e2e8ec7a74dbac397b46c70b020331084d0
  # The base of the desktop's Unsafe Mode exec images: Kali Linux with a
  # command index and an extras list, pinned by digest. Unset, the CLI's
  # pinned default is used, and it moves with the CLI. This key names the
  # image and turns nothing on: only the desktop's Unsafe Mode switch uses
  # it, for runs on that computer, and nothing in this file enables it.
  # unsafe: ghcr.io/blaktron/agentry-unsafe-kali:<tag>@sha256:<digest>
  # The files image: the decoders a run's documents are turned into text
  # with, before any agent starts. It is pulled by digest, so it must be
  # pinned by one; unset, the CLI's pinned default is used, and it moves
  # with the CLI.
  # files: ghcr.io/blaktron/agentry-files:<tag>@sha256:<digest>
  # The ClamAV signatures every input is checked against before it is
  # decoded: a bundle refreshed daily, verified against the signature of
  # agentry-dockerimages' clamav-db workflow, whatever registry serves it.
  # Unset, the CLI's default is used.
  # clamavSignatures: ghcr.io/blaktron/agentry-clamav-db:latest
  # The host link's image: the SSH client a run reaches a target host
  # (a server the person names when the run starts) with. Pulled by
  # digest; unset, the CLI's pinned default is used.
  # hostlink: ghcr.io/blaktron/agentry-hostlink:<tag>@sha256:<digest>
  # The browser server's image: a headless Chromium and Microsoft's
  # Playwright MCP server, for a QuickAgent that declares a browser.
  # Pulled by digest; unset, the CLI's pinned default is used.
  # browser: ghcr.io/blaktron/agentry-browser:<tag>@sha256:<digest>
  # The Coding agent's toolchain image: build tools, Git, Python, Go and
  # Node, which its commands run in. Pulled by digest; unset, the CLI's
  # pinned default is used.
  # coder: ghcr.io/blaktron/agentry-coder:<tag>@sha256:<digest>

model:
  # anthropic | openai | google, or custom for an OpenAI-compatible
  # endpoint of your own (then baseUrl is required and proxyAllow names
  # its host:port; the harness reaches it through its openai client).
  provider: anthropic
  name: claude-sonnet-5-5
  # The env var holding YOUR api key. Keys are operator-owned; packages
  # never carry them. The run reads the value from this variable (or the
  # keychain, apiKeySource: keyring) and hands it to the harness under
  # the name its client expects for the provider.
  apiKeyEnv: ANTHROPIC_API_KEY
  # apiKeyKind: subscription   # an Anthropic subscription token (claude
  #   setup-token): Claude Code only, so anthropic only; written by setup
  #   from the key's shape (or harness.claude.apiKeyKind, beside an API
  #   key for the container harness here)
  # apiKeyKind: chatgpt-plan | claude-signin | copilot-signin
  #   # a model sign-in: your own ChatGPT plan (provider openai), Claude
  #   # subscription through Claude Code (anthropic) or Copilot plan
  #   # (copilot), kept by "agentry providers add", never in this file; no
  #   # apiKeyEnv; runs report tokens, not dollars; never used by a hosted
  #   # run. Only an adapter that can spend one runs it: for a ChatGPT
  #   # plan, codex-image (the default then) or your installed codex; for
  #   # a Claude subscription, claude-image (the default then, built on
  #   # this computer) or your installed claude, each signed in by
  #   # "agentry providers add anthropic --sign-in [--installed]".
  # baseUrl: https://llm.internal:8443/v1   # custom only
  # contextWindow: 262144   # the model's context window in tokens, for a
  #   model the harness cannot look up (custom endpoints): without it a
  #   long run cannot compact and fails when the endpoint refuses it as
  #   too long; setup fills it from the endpoint where the server says
  # effort: high   # how hard a hosted model reasons on the runner's own
  #   harness: low, medium, high (the default), xhigh or max; a model
  #   that takes fewer levels gets the nearest below, one that takes none
  #   gets nothing
  # The llm-proxy CONNECT allowlist: the agent container can reach these
  # host:port pairs and nothing else. Keep it to model endpoints.
  proxyAllow:
    - api.anthropic.com:443

# Manifest 'network.egress: "*"' is refused unless you set this true.
allowWildcardEgress: false

# A persistent QuickAgent, one that keeps its conversation and files
# between starts, runs as a persistent agent once you install it
# ("agentry agent install"). Set this false to allow only the persistent
# agents built into Agentry.
# allowPersistentReleases: true

# A persistent agent can be reached on a messenger the person adds to it
# ("agentry agent messenger add"): its messages become turns, and its
# answers go back there. Set this false to refuse every messenger, or list
# the ones allowed in messengerKinds (telegram).
# allowMessengers: true
# messengerKinds: [telegram]

# A QuickAgent's browser (capabilities.browser) reaches the site you name
# when the run starts and the hosts it declares. One whose scope is
# public, any public site, is refused unless you set this true.
# browser:
#   allowPublicWeb: false

secretSource:
  # env: declared secret names resolve from the invoking environment.
  # envFile: resolve from a dotenv file instead (mode: envFile + envFile: path).
  mode: env

budgets:
  timeoutSeconds: 1800
  # maxTurns: 0 = unlimited; a positive value stops the run after that
  # many tool calls.
  maxTurns: 0
  # maxCostUsd: 0 = unlimited; a positive value is a hard stop (exit 16)
  # on the harness's reported running cost. Must be 0 beside a model
  # sign-in, which spends your plan and has no dollars to measure.
  maxCostUsd: 0
# Interactive sessions: silence, wall clock and user-turn caps. A
# manifest may ask for a shorter idle timeout, never a longer one.
sessions:
  idleTimeoutSeconds: 900
  maxWallSeconds: 7200
  maxUserTurns: 200

# The container harness a run uses when it names none (--adapter) and its
# model is paid by a key, a connected account or your Agentry credits:
# docker-agent (Docker Agent, the default) or agentry-harness (the harness
# built into the runner). A model paid by a model sign-in runs on its
# vendor's harness whatever this says. agentry harness use <name> sets it.
# containerHarness: docker-agent

# The overseer of the Agentry harness: a second model, one of your saved
# models, that reads the whole run and writes its summaries, words the
# messages for a run going round in circles, reads a turn's end against the
# task and checks the run every few calls. Off when this block is absent.
# agentry harness overseer <saved-model>|off sets it.
# overseer:
#   model: <a saved model's name or id>
#   summary: true      # the overseer writes the run's summaries
#   rungs: true        # it words the loop messages
#   ending: true       # it reads the run against the task when a turn would end
#   checkEvery: 8      # the run's calls between its checks; 0 for none

# Adapters that drive YOUR installation of a harness (--adapter claude,
# and codex/goose as they land) rather than an image the runner pins.
# Everything here is optional: without it the harness is looked up on PATH,
# then in its usual install locations (agentry doctor --adapter <name>
# says which), and given model.name with model.apiKeyEnv.
# harness:
#   claude:
#     # path: /opt/claude/bin/claude
#     # An endpoint that speaks the Anthropic Messages API — Anthropic
#     # itself, or a compatible one. Its host must be in model.proxyAllow.
#     # baseUrl: https://api.anthropic.com
#     # model: claude-sonnet-5-5
#     # apiKeyEnv: ANTHROPIC_API_KEY
#   codex-image:            # (or codex) on a ChatGPT plan
#     # How Codex reads the plan's access token: auth-command (the default)
#     # reads the runner's token file whenever it needs one; restart reads
#     # it once at start and, in a session, starts Codex again on a renewed
#     # token and resumes the conversation.
#     # signInTokenRoute: auth-command

profiles:
  # A QuickAgent's MCP profile stores the keys/identities guided setup
  # collected, per exact release. keepByDefault: true retains it after a
  # run so the next run of the same version reuses the authenticated
  # resources; per-run --keep-profile overrides.
  keepByDefault: true

mcpRegistries:
  # Where capabilities.mcpServers resolve. Point these at
  # private mirrors to control the supply chain; the manifest pins exact
  # versions and the install records resolved artifact digests either way.
  npm: https://registry.npmjs.org
  pypi: https://pypi.org

# desktop:
#   # A release's use of applications on your own computer through Agentry
#   # Desktop (capabilities.desktop): unset, allowed. false refuses every
#   # such release at compile time.
#   allow: true
#   # Whether its computer use may see and act on the whole screen
#   # (computerUse: screen); default false, app scope only.
#   allowScreen: false
#   # Whether it may use an application whose set-up in Agentry Desktop is
#   # your own (one you added, or a library preset you changed); unset,
#   # allowed. false binds only the library's presets as they are, unless
#   # Unsafe Mode is on.
#   allowCustomServers: true

# docker:
#   # The OCI runtime a run's containers are created with (docker run
#   # --runtime): gVisor's runsc on a host that has it registered with the
#   # daemon. The llm-proxy, the install proxy and the relays take it only
#   # with resolvers below (never a host-run harness's proxy, and the relays
#   # only where the per-run docker filter runs, on Linux), and the gateway
#   # only with gatewayRuntime; each other stays on the daemon's default
#   # Unset, the daemon's default
#   # applies and the receipt says nothing about it. Set, it is enforced,
#   # not preferred: a daemon that does not have the runtime refuses the run
#   # at the ensure step (exit 13) and never falls back to runc; the receipt
#   # then names the runtime of each container class.
#   runtime: runsc
#   # The gateway's runtime: runsc registered again with --host-uds=open,
#   # since the gateway reaches the run's docker filter through a host
#   # Unix socket. Needs runtime.
#   gatewayRuntime: runsc-uds
#   # The host's upstream name servers (at most three IPv4 addresses): the
#   # run's own resolv.conf for the classes under the runtime that resolve
#   # host names, since a sandbox does not reach docker's embedded DNS.
#   resolvers: [192.0.2.53]
#   # The bounds of every container a run starts: memory
#   # (at least 6m, as 512m or 2g), whole CPUs (never more than this host
#   # has: docker refuses them), and processes. Unset fields take these
#   # defaults. The gateway passes memory and cpus on to the tool and server
#   # containers it launches. Every container also drops all capabilities
#   # and sets no-new-privileges; that is not configurable.
#   limits:
#     memory: 2g
#     cpus: 1
#     pids: 512

# hosts:
#   # The target hosts a run may reach: a QuickAgent that declares one
#   # asks for a server when it runs and works it over SSH. Any address
#   # the person names may be reached but loopback and link-local; these
#   # lists of IPv4 networks narrow that. With allow set, an address must
#   # be in one of its networks; one in deny is refused either way.
#   allow: [192.168.1.0/24, 100.64.0.0/10]
#   deny: [10.0.0.0/8]

# judge:
#   # Your own AI Review (TypeSafe Jev) key, for local work that needs a
#   # scan: agentry draft has AI Review read the description and every
#   # search result, page and registry answer before the Drafter's model
#   # does, and does not run without it. The value is never in this file:
#   # the variable (default TYPESAFE_API_KEY), else, with apiKeySource
#   # keyring, the OS keychain entry provider:typesafe.
#   apiKeyEnv: TYPESAFE_API_KEY
#   apiKeySource: env

# The malware check of this computer's runs: ClamAV against the daily
# signatures, and the Hybrid Analysis lookup below when a key is set.
# Unset or false (the default): only the executables among a run's inputs
# are checked, and only when the QuickAgent declares commands that could
# run them. true: every upload and an input source's executable and binary
# risky files are checked, as a hosted run's are. Either way a finding
# refuses the run only when the QuickAgent declares commands; one that
# runs none is given the flagged file as uploaded, never decoded, with no
# execute bit, and the receipt names it. Left unset, an organization's
# managed settings may turn it on as their default.
# malwareCheck: false

# hybridAnalysis:
#   # A Hybrid Analysis (CrowdStrike) key, with which the risky files among
#   # a run's inputs (executables, scripts, PDF, RTF, legacy and macro
#   # Office, disk images, CHM, archive members included) are looked up by
#   # their SHA-256 alone, never uploaded, when the malware check above
#   # checks them: a malicious verdict is a finding, a suspicious one is
#   # noted in the receipt. No key, no lookup. The
#   # key as for judge: the variable (default HYBRID_API_KEY), else, with
#   # apiKeySource keyring, the OS keychain entry provider:hybrid-analysis.
#   apiKeyEnv: HYBRID_API_KEY
#   apiKeySource: env

# webSearch:
#   # Your own web search, for agentry draft's web_search: none (the
#   # default: the Drafter reads the registry and the pages it knows),
#   # brave (Brave's LLM Context API), tavily, exa, perplexity (their
#   # search APIs) or youcom (You.com's Web Search API). Your searches go to
#   # the provider under its own terms. The key as for judge: the variable
#   # (default BRAVE_API_KEY, TAVILY_API_KEY, EXA_API_KEY,
#   # PERPLEXITY_API_KEY or YDC_API_KEY), else, with apiKeySource keyring,
#   # the OS keychain entry provider:<the provider>, e.g. provider:brave.
#   provider: brave
#   apiKeyEnv: BRAVE_API_KEY

# exec:
#   # The exec catalog: which binaries this machine provides to a QuickAgent
#   # that declares exec.commands, as command name → apk package (optionally
#   # =version). A declared command that is not catalogued is refused at plan
#   # time. Busybox applets the runner image already has (sh, sed, sort, …)
#   # are catalogued as busybox; the text, checksum and archive applets every
#   # machine provides (cat, grep, sha256sum, tar, unzip, …) need no entry.
#   # The exec image build installs the packages
#   # and records their resolved versions into the run's receipt.
#   packages:
#     git: git
#     openssl: openssl
#     sort: busybox
#   # Alpine mirror for the image build (build-time egress only); empty uses
#   # the runner image's own repositories.
#   apkMirror: https://dl-cdn.alpinelinux.org/alpine
`

// checkModelBlock holds a model block, or a provider read as one, to the
// closed vocabulary; field names it in the errors (model, providers.<id>).
func checkModelBlock(field string, m Model) error {
	if m.Provider == "" || m.Name == "" {
		return fmt.Errorf("%s.provider and %s.name are required", field, field)
	}
	if strings.ContainsAny(m.Provider, ": \t\n") {
		return fmt.Errorf("%s.provider %q must not contain ':' or whitespace (it names the keychain account provider:<provider>)", field, m.Provider)
	}
	if err := CheckContextWindow(m.ContextWindow); err != nil {
		return fmt.Errorf("%s.contextWindow: %w (or leave it out, for the harness's own lookup)", field, err)
	}
	if err := CheckCompactAt(m.CompactAt, m.ContextWindow); err != nil {
		return fmt.Errorf("%s.compactAt: %w (or leave it out, to summarise at the harness's share of the window)", field, err)
	}
	if err := m.Sampling.check(); err != nil {
		return fmt.Errorf("%s.%w", field, err)
	}
	if m.MaxOutputTokens < 0 || m.MaxOutputTokens > MaxOutputTokensLimit {
		return fmt.Errorf("%s.maxOutputTokens %d is outside 0 to %d", field, m.MaxOutputTokens, MaxOutputTokensLimit)
	}
	if m.Effort != "" && !slices.Contains(Efforts, m.Effort) {
		return fmt.Errorf("%s.effort %q is not one of %s (or leave it out, for %s)", field, m.Effort, strings.Join(Efforts, ", "), DefaultEffort)
	}
	if m.Provider == ProviderAgentry {
		if _, err := AgentryRegistry(m); err != nil {
			return err
		}
		if m.APIKeyEnv != "" || m.APIKeySource != "" || IsModelSignIn(m.APIKeyKind) {
			return fmt.Errorf("%s.provider agentry is paid with the signed-in account's credits: it takes no apiKeyEnv, apiKeySource or sign-in kind", field)
		}
	} else if m.APIKeyEnv == "" && !IsModelSignIn(m.APIKeyKind) {
		switch {
		case m.Provider != ProviderCustom:
			return fmt.Errorf("%s.apiKeyEnv is required (the runner never embeds keys; it names the env var to read)", field)
		case m.APIKeySource != "" && m.APIKeySource != "env":
			// An endpoint of the person's own that takes no key names no
			// variable; one whose key is in the keychain names the variable
			// read before it.
			return fmt.Errorf("%s.apiKeySource %s needs %s.apiKeyEnv, the variable read first (leave both out for an endpoint that takes no key)", field, m.APIKeySource, field)
		}
	}
	if !validKeySource(m.APIKeySource) {
		return fmt.Errorf("%s.apiKeySource %q must be env or keyring", field, m.APIKeySource)
	}
	if err := checkKind(field+".apiKeyKind", m.APIKeyKind, m.Provider); err != nil {
		return err
	}
	if m.APIKeyKind == KeyKindSubscription && m.Provider != ProviderAnthropic {
		return fmt.Errorf("%s.apiKeyKind subscription needs model.provider anthropic (it is %q): only Anthropic has such tokens, and only Claude Code may use one", field, m.Provider)
	}
	if len(m.ProxyAllow) == 0 {
		return fmt.Errorf("%s.proxyAllow must list the model endpoint host:port (it is the agent container's only egress)", field)
	}
	for _, hp := range m.ProxyAllow {
		if strings.TrimSpace(hp) == "" || strings.ContainsAny(hp, " /") {
			return fmt.Errorf("%s.proxyAllow entry %q must be host or host:port", field, hp)
		}
	}
	return nil
}

// validKeySource admits the apiKeySource values: unset, env, keyring.
func validKeySource(v string) bool { return v == "" || v == "env" || v == "keyring" }

// The apiKeyKind values: what an Anthropic credential is, read from its shape.
// ProviderAnthropic is the one provider whose keys come in two kinds.
const (
	KeyKindAPI          = "api"
	KeyKindSubscription = "subscription"
	ProviderAnthropic   = "anthropic"
)

// The Anthropic prefixes, as the Console and `claude setup-token` mint
// them.
const (
	anthropicAPIPrefix          = "sk-ant-api"
	anthropicSubscriptionPrefix = "sk-ant-oat"
)

// CredentialKindOf reads the kind of a credential from its shape: a
// subscription OAuth token for Anthropic by its prefix, an API key for
// everything else — a shape this build does not know included, the
// endpoint being the judge. Pure; records nothing. Setup and the desktop
// write its answer into apiKeyKind at store time, a form uses it to say
// what a credential can drive before anything is stored, the models
// listing to send an Anthropic token in the header shape it needs, and
// the engine to hold a resolved value against the plan's expectation.
func CredentialKindOf(provider, key string) string {
	if strings.ToLower(strings.TrimSpace(provider)) != ProviderAnthropic {
		return KeyKindAPI
	}
	if strings.HasPrefix(strings.TrimSpace(key), anthropicSubscriptionPrefix) {
		return KeyKindSubscription
	}
	return KeyKindAPI
}

// SubscriptionTokenSentence is the one sentence every surface says about
// an Anthropic subscription token: what it drives and what it does not.
// Anthropic admits one from Claude Code alone (its terms since February
// 2026, and the API), so a run through any other harness would fail at
// the first model call.
const SubscriptionTokenSentence = "an Anthropic subscription token works with Claude Code only (agentry run --adapter claude); runs in the container harness need a Console API key (sk-ant-api…)"

// validKeyKind admits the apiKeyKind values: unset, api, subscription,
// and the model sign-in kinds (signin.go).
func validKeyKind(v string) bool {
	return v == "" || v == KeyKindAPI || v == KeyKindSubscription || IsModelSignIn(v)
}

// KeyKind is what the credential a run resolves is expected to be: the
// harness block's apiKeyKind, else the model's; unset is api. One rule,
// beside KeyEnv and KeySource.
func KeyKind(hp HarnessPolicy, m Model) string {
	k := hp.APIKeyKind
	if k == "" {
		k = m.APIKeyKind
	}
	if k == "" {
		return KeyKindAPI
	}
	return k
}

// AgentryInferencePath is where a SecureAgentry registry serves its
// OpenAI-compatible model endpoint for credit-paid runs.
const AgentryInferencePath = "/api/v1/x/inference/v1"

// AgentryRegistry is the registry a provider-agentry model is paid
// through: model.baseUrl less AgentryInferencePath. The endpoint must be
// https, except on a loopback address, with no query or user info.
func AgentryRegistry(m Model) (string, error) {
	base := strings.TrimRight(m.BaseURL, "/")
	reg, ok := strings.CutSuffix(base, AgentryInferencePath)
	if !ok || reg == "" {
		return "", fmt.Errorf("model.baseUrl %q must be a registry's model endpoint, <registry>%s", m.BaseURL, AgentryInferencePath)
	}
	u, err := url.Parse(reg)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("model.baseUrl %q must be a registry's model endpoint, <registry>%s", m.BaseURL, AgentryInferencePath)
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Hostname())) {
		return "", fmt.Errorf("model.baseUrl %q must be https (http only on this computer)", m.BaseURL)
	}
	return reg, nil
}

// isLoopbackHost is localhost or a loopback address.
func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// KeyEnv is the variable a run reads the model key from for an adapter:
// the harness block's, else the model's.
func KeyEnv(hp HarnessPolicy, m Model) string {
	if hp.APIKeyEnv != "" {
		return hp.APIKeyEnv
	}
	return m.APIKeyEnv
}

// TakesNoKey reports whether a run on m with the harness block hp is
// given no key: an endpoint of the person's own whose provider names no
// variable. Every other credential names one, or is a sign-in or credits.
func TakesNoKey(hp HarnessPolicy, m Model) bool {
	return m.Provider == ProviderCustom && KeyEnv(hp, m) == "" && !IsModelSignIn(KeyKind(hp, m))
}

// KeySource is where that key comes from when the variable is unset: the
// harness block's apiKeySource, else the model's; "" and "env" both mean
// the environment only. One rule, so the adapters, the compiler's receipt
// line and doctor cannot disagree.
func KeySource(hp HarnessPolicy, m Model) string {
	src := hp.APIKeySource
	if src == "" {
		src = m.APIKeySource
	}
	if src == "env" {
		return ""
	}
	return src
}

// maxResolvers is how many name servers a resolv.conf reads.
const maxResolvers = 3

// ResolvConfTarget is where a container reads its name servers.
const ResolvConfTarget = "/etc/resolv.conf"

// ResolvConf is the resolv.conf naming rs, the policy's docker.resolvers:
// the one the runner binds over docker's wherever a container under a
// sandboxed runtime resolves host names.
func ResolvConf(rs []string) []byte {
	var b strings.Builder
	b.WriteString("# The runner policy's docker.resolvers.\n")
	for _, r := range rs {
		b.WriteString("nameserver " + r + "\n")
	}
	return []byte(b.String())
}

// SandboxesProxies says whether the proxies run under the policy's
// runtime: only where the host's name servers are named for them to read.
func (d DockerPolicy) SandboxesProxies() bool {
	return d.Runtime != "" && len(d.Resolvers) > 0
}

// validResolvers holds docker.resolvers to addresses a container can
// reach: IPv4 (the run's networks have no IPv6), not loopback (a host's stub, such as
// systemd-resolved's 127.0.0.53, is the container's own loopback inside
// it), unspecified or multicast, and at most maxResolvers, each once.
func validResolvers(rs []string) error {
	if len(rs) > maxResolvers {
		return fmt.Errorf("docker.resolvers names %d servers; a resolv.conf reads at most %d", len(rs), maxResolvers)
	}
	seen := map[netip.Addr]bool{}
	for _, r := range rs {
		a, err := netip.ParseAddr(r)
		switch {
		case err != nil || a.Zone() != "":
			return fmt.Errorf("docker.resolvers %q must be a name server's IP address", r)
		case a.IsLoopback() || a.IsUnspecified() || a.IsMulticast():
			return fmt.Errorf("docker.resolvers %q is not an address a container reaches: name the host's upstream resolvers, not a loopback stub", r)
		case !a.Is4():
			// The run's web network is docker's default IPv4 bridge
			// network, and gVisor's IPv6 is not what a draft should
			// depend on: an IPv6 server would validate and answer nothing.
			return fmt.Errorf("docker.resolvers %q: name IPv4 name servers; the run's networks have no IPv6", r)
		case seen[a]:
			return fmt.Errorf("docker.resolvers names %q twice", r)
		}
		seen[a] = true
	}
	return nil
}
