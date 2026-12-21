// Package localrun holds what a run needs besides the registry: the plan's
// reuse or compile for any run, a release's or not (EnsurePlan); the manifest
// and the tree digest a local package is read and keyed by; and the built-in
// run — a package this binary embeds, run with the attestation state builtin,
// no registry resolve and no consent prompt for a contract the application
// declares itself. The CLI's commands, the desktop and the enterprise build
// share it.
package localrun

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/blaktron/agentry-cli/pkg/drafter"
	"github.com/blaktron/agentry-cli/pkg/examiner"
	"github.com/blaktron/agentry-cli/pkg/knowledge/creator"
	"github.com/blaktron/agentry-cli/pkg/managed"
	"github.com/blaktron/agentry-cli/pkg/reportdesigner"
	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/compile"
	"github.com/blaktron/agentry-cli/pkg/runner/connection"
	"github.com/blaktron/agentry-cli/pkg/runner/decode"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/endpointcheck"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/gateway"
	"github.com/blaktron/agentry-cli/pkg/runner/inference"
	"github.com/blaktron/agentry-cli/pkg/runner/installdir"
	"github.com/blaktron/agentry-cli/pkg/runner/mcpinstall"
	"github.com/blaktron/agentry-cli/pkg/runner/modelsignin"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/pkg/runner/unsafeexec"
	"github.com/blaktron/agentry-cli/pkg/trust"
	"github.com/blaktron/agentry-cli/pkg/voice/writer"
	"github.com/blaktron/agentry-cli/runnerimage"
	pkgarchive "github.com/blaktron/agentry/pkg/archive"
	"github.com/blaktron/agentry/pkg/manifest"
)

// ManifestFrom parses agent.yaml at a package tree's root.
func ManifestFrom(dir string) (*manifest.Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, "agent.yaml")) //nolint:gosec // package root
	if err != nil {
		return nil, fmt.Errorf("read agent.yaml: %w", err)
	}
	m, err := manifest.Parse(b)
	if err != nil {
		return nil, fmt.Errorf("parse agent.yaml: %w", err)
	}
	return m, nil
}

// TreeDigest hashes a package directory deterministically (sorted relative
// paths, sizes and content, .git and agentry-out left out) so a local or a
// built-in package is cache-keyed and receipted like an archive, with
// "sha256:" kept for shape parity.
func TreeDigest(dir string) (string, error) {
	h := sha256.New()
	var files []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == ".git" || info.Name() == "agentry-out" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("hash local tree: %w", err)
	}
	sort.Strings(files)
	for _, rel := range files {
		b, rerr := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel))) //nolint:gosec // hashing the named tree
		if rerr != nil {
			return "", fmt.Errorf("hash local tree: %w", rerr)
		}
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00", rel, len(b))
		_, _ = h.Write(b)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// LocalMeta is the install record of a directory package run with --local:
// unsigned by definition, attestation state local. It is computed, never
// read from a cached install, so no record on disk can give a directory
// another state.
func LocalMeta(dir string) (*installdir.Meta, error) {
	m, err := ManifestFrom(dir)
	if err != nil {
		return nil, err
	}
	digest, err := TreeDigest(dir)
	if err != nil {
		return nil, err
	}
	return &installdir.Meta{
		Ref:       fmt.Sprintf("%s/%s@%s", m.Namespace, m.Name, m.Version),
		Namespace: m.Namespace, Name: m.Name, Version: m.Version,
		Digest: digest, Source: "local",
		Attestation: receipt.Attestation{State: "local", Consent: receipt.ConsentAllowUnsigned},
	}, nil
}

// Builtin is a package this binary embeds. Its fields are unexported, so a
// Builtin is only ever one of Builtins(): nothing else — a directory, a
// release, a record on disk — can run with the attestation state builtin,
// and nothing else can be granted the web tools, which ride on the Builtin
// value itself, as does the review grant.
type Builtin struct {
	namespace, name, version string
	fsys                     fs.FS
	// web grants the web tools, web_search and web_read: the Drafter's and
	// the Knowledge Creator's.
	web bool
	// registry adds registry_search to them: the Drafter's alone.
	registry bool
	// searchedOnly holds web_read to the addresses the run's searches
	// returned: the Knowledge Creator's, whose model reads documents no
	// one scanned.
	searchedOnly bool
	// givenOnly holds web_read to the addresses the person gave the run,
	// with no search: the Voice Writer's, reading a person's own pages.
	givenOnly bool
	// render lets web_read render a thin page in a one-shot headless
	// browser the engine runs: the Knowledge Creator's. Only with web.
	render bool
	// review grants ai_review and scanned reads of the inputs, with the
	// person's own TypeSafe key (compile.Inputs.Review): the Examiner's
	// alone.
	review bool
	// design grants render_preview, check_design and view_reference
	// (compile.Inputs.Design): the Report Designer's alone.
	design bool
	// localTimeoutFloor is the least time, in seconds, a run of the package
	// on this computer is given (LocalBudgets).
	localTimeoutFloor int
	// persistent runs the package as a persistent agent (Segment), never as
	// a run (Execute).
	persistent bool
	// checkShare reads a file of the persistent agent's share folder only
	// once ClamAV has checked it (spec.AgentFiles.CheckShare).
	checkShare bool
	// resetsInParts gives the persistent agent Reset history and Reset
	// agent beside its Reset: the first keeps every choice the person made,
	// the second keeps the secrets and sign-ins they gave it.
	resetsInParts bool
	// runnable says a persistent built-in runs as an agent; one that does
	// not is published for reading only.
	runnable bool
	// offers names the package whose MCP servers the persistent built-in
	// comes with and suggests (pkg/persistent/offer); none for "".
	offers offerSet
	// publisher gives the persistent built-in's app link the publisher
	// tools (applink.PartPublisher), through which it manages the person's
	// QuickAgents: the Assistant's alone, by name, never by a key a release
	// can declare.
	publisher bool
	// settings gives the persistent built-in's app link the settings tools
	// (applink.PartSettings), through which it reads Agentry's settings and
	// asks the person to change one: Agentry Helper's and the Assistant's,
	// by name, never by a key a release can declare.
	settings bool
}

// KnowledgeCreator is the Knowledge Creator (pkg/knowledge/creator),
// granted web_search and web_read, whose web_read renders a thin page: a
// build that does not search the web runs it WithoutWebTools.
func KnowledgeCreator() Builtin {
	return Builtin{namespace: creator.Namespace, name: creator.Name, version: creator.Version, fsys: creator.FS(), web: true, searchedOnly: true, render: true,
		localTimeoutFloor: creator.LocalTimeoutFloorSeconds}
}

// Drafter is the Drafter (pkg/drafter), the second built-in package, granted
// the web tools and registry_search, which is its alone.
func Drafter() Builtin {
	return Builtin{namespace: drafter.Namespace, name: drafter.Name, version: drafter.Version, fsys: drafter.FS(), web: true, registry: true,
		localTimeoutFloor: drafter.LocalTimeoutFloorSeconds}
}

// VoiceWriter is the Voice Writer (pkg/voice/writer), the third built-in
// package, granted web_read alone, held to the addresses the person gave
// and rendering a thin page: a build given no address to read runs it
// WithoutWebTools.
func VoiceWriter() Builtin {
	return Builtin{namespace: writer.Namespace, name: writer.Name, version: writer.Version, fsys: writer.FS(), web: true, givenOnly: true, render: true,
		localTimeoutFloor: writer.LocalTimeoutFloorSeconds}
}

// Examiner is the Examiner (pkg/examiner), the fourth built-in package, and the
// one granted the review grant.
func Examiner() Builtin {
	return Builtin{namespace: examiner.Namespace, name: examiner.Name, version: examiner.Version, fsys: examiner.FS(), review: true,
		localTimeoutFloor: examiner.LocalTimeoutFloorSeconds}
}

// ReportDesigner is the Report Designer (pkg/reportdesigner), the fifth
// built-in QuickAgent, granted the design tools, and web_read held to the
// addresses the person gave and rendering a thin page: a run given no
// address to read runs it WithoutWebTools.
func ReportDesigner() Builtin {
	return Builtin{namespace: reportdesigner.Namespace, name: reportdesigner.Name, version: reportdesigner.Version, fsys: reportdesigner.FS(), design: true,
		web: true, givenOnly: true, render: true, localTimeoutFloor: reportdesigner.LocalTimeoutFloorSeconds}
}

// WithoutWebTools is the same package with no web tools: the Drafter's repair
// turn, which reads nothing from the web, and a knowledge build that does not
// search the web. A grant can only be taken away here, never given.
func (b Builtin) WithoutWebTools() Builtin {
	b.web, b.registry, b.searchedOnly, b.givenOnly, b.render = false, false, false, false, false
	return b
}

// WithoutRender is the same package whose web_read never renders a page:
// a build on a sandbox host, whose slots count no browser beside it. A
// grant can only be taken away here, never given.
func (b Builtin) WithoutRender() Builtin {
	b.render = false
	return b
}

// LocalBudgets are the budgets a run of the package on this computer starts
// from: the runner policy's, with a timeout no shorter than the package's own
// floor. This is the one place a run is given longer than the policy's run
// timeout without the person naming it: that timeout is sized for an agent
// answering a task, and a draft or a pack build outruns it. A caller lays
// whatever was named for this run over them. The floor is on the timeout alone:
// the tool-call and cost caps are the policy's, and no budget of a run on this
// computer counts tokens. It is exported so that the desktop can start a draft
// or a build from the same budgets.
func (b Builtin) LocalBudgets(p policy.Budgets) spec.Budgets {
	return spec.Budgets{TimeoutSeconds: max(p.TimeoutSeconds, b.localTimeoutFloor), MaxTurns: p.MaxTurns, MaxCostUSD: p.MaxCostUSD}
}

// Builtins is every package that may run as builtin.
func Builtins() []Builtin {
	return []Builtin{KnowledgeCreator(), Drafter(), VoiceWriter(), Examiner(), ReportDesigner(), Assistant(), Main(), Coder()}
}

// Ref is the package's ns/name@version.
func (b Builtin) Ref() string { return fmt.Sprintf("%s/%s@%s", b.namespace, b.name, b.version) }

// Namespace is the package's namespace, as its manifest declares it.
func (b Builtin) Namespace() string { return b.namespace }

// Name is the package's name.
func (b Builtin) Name() string { return b.name }

// Version is the package's version.
func (b Builtin) Version() string { return b.version }

// Stage copies the embedded tree into dir, which must not hold any of its
// files: the workspace `agentry builtins publish` uploads.
func (b Builtin) Stage(dir string) error {
	if b.fsys == nil {
		return errors.New("not a built-in package")
	}
	if err := os.CopyFS(dir, b.fsys); err != nil {
		return fmt.Errorf("stage %s: %w", b.Ref(), err)
	}
	return nil
}

// ArchiveDigest is the digest of the archive PackWorkspace makes of the
// embedded tree: the release identity the registry holds for this package,
// since the registry publishes every built-in from these bytes and its own
// build must equal the digest the upload claims. It is not
// the tree digest Materialize keys the runner home and the receipt by.
func (b Builtin) ArchiveDigest() (string, error) {
	stage, err := os.MkdirTemp("", "agentry-builtin-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err := b.Stage(stage); err != nil {
		return "", err
	}
	m, err := ManifestFrom(stage)
	if err != nil {
		return "", err
	}
	info, err := PackWorkspace(stage, m, io.Discard)
	if err != nil {
		return "", fmt.Errorf("pack %s: %w", b.Ref(), err)
	}
	return info.Digest, nil
}

// PackWorkspace writes the deterministic archive of a package directory to w,
// filtered by the manifest's publish.include, and returns its identity.
// `agentry publish` uploads exactly this, and a built-in's ArchiveDigest is
// this over its embedded tree, so the two cannot pack differently.
func PackWorkspace(dir string, m *manifest.Manifest, w io.Writer) (pkgarchive.ArchiveInfo, error) {
	files, err := pkgarchive.WalkWorkspace(dir)
	if err != nil {
		return pkgarchive.ArchiveInfo{}, fmt.Errorf("walk workspace %s: %w", dir, err)
	}
	include := manifest.ResolveInclude(m.Publish.Include, files)
	if len(include) == 0 {
		return pkgarchive.ArchiveInfo{}, fmt.Errorf("publish.include matches no files in %s (V4)", dir)
	}
	info, err := pkgarchive.BuildArchive(dir, include, w)
	if err != nil {
		return pkgarchive.ArchiveInfo{}, fmt.Errorf("build archive: %w", err)
	}
	return info, nil
}

// Materialize lays the embedded tree down in the runner home's release
// directory, keyed by its digest, and returns the record of it with the
// attestation state builtin and the build that carries it. The record is
// made in memory on every call and never read back; an installed copy whose
// tree is not the embedded one is replaced.
func (b Builtin) Materialize(home, build string) (*installdir.Meta, string, error) {
	if b.fsys == nil {
		return nil, "", errors.New("not a built-in package")
	}
	stage, err := os.MkdirTemp("", "agentry-builtin-*")
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err := b.Stage(stage); err != nil {
		return nil, "", err
	}
	digest, err := TreeDigest(stage)
	if err != nil {
		return nil, "", err
	}
	dir := installdir.ReleaseDir(home, b.namespace, b.name, b.version, digest)
	meta := &installdir.Meta{
		Ref:       b.Ref(),
		Namespace: b.namespace, Name: b.name, Version: b.version,
		Digest: digest, Source: "builtin",
		Attestation: receipt.Attestation{State: trust.StateBuiltin, Build: build},
	}
	if _, ok := installdir.Load(dir, digest); ok {
		if got, err := TreeDigest(filepath.Join(dir, "workspace")); err == nil && got == digest {
			return meta, dir, nil
		}
		if err := os.RemoveAll(dir); err != nil {
			return nil, "", fmt.Errorf("replace the changed copy of %s: %w", b.Ref(), err)
		}
	}
	// The embedded tree is the truth, so a copy that changed is replaced,
	// not refused (installdir.Replace).
	if err := installdir.Replace(dir, stage, meta); err != nil {
		return nil, "", err
	}
	return meta, dir, nil
}

// PlanInputs are what EnsurePlan compiles from.
type PlanInputs struct {
	Home         string
	Manifest     *manifest.Manifest
	Meta         *installdir.Meta
	InstallDir   string
	WorkspaceDir string
	Policy       *policy.Policy
	PolicySHA    string
	Adapter      string
	Servers      []spec.MCPServerSpec
	Mode         manifest.Mode
	// Unsafe compiles the plan in Unsafe Mode (compile.Inputs.Unsafe), and
	// never reuses an installed plan: a remote runhost whose own setting is
	// on, the one client of this path that sets it. Nil is the default.
	Unsafe *unsafeexec.Data
	// Sender is the managed settings of the device that sent a remote
	// runhost's job (compile.Inputs.Sender); nil for a run started here.
	Sender *managed.Narrowing
	// AllowScreen is the run's --allow-screen (compile.Inputs.AllowScreen):
	// a plan whose screen scope only the flag allowed is reused only with it.
	AllowScreen bool
	// CompiledBy is the build identity of the client compiling: a plan
	// another build compiled is recompiled.
	CompiledBy string
	// Web grants the web tools (compile.Inputs.Web), and RegistrySearch
	// registry_search with them: set from a Builtin that carries them,
	// never from anything a caller passes in.
	Web, RegistrySearch bool
	// WebSearchedOnly holds web_read to the run's search results
	// (compile.Inputs.WebSearchedOnly), likewise.
	WebSearchedOnly bool
	// WebGivenOnly holds web_read to the addresses the person gave
	// (compile.Inputs.WebGivenOnly), likewise.
	WebGivenOnly bool
	// WebRender lets web_read render a thin page (compile.Inputs.WebRender).
	WebRender bool
	// WebUnreviewed runs the web tools without AI Review
	// (compile.Inputs.WebUnreviewed): a persistent agent's alone.
	WebUnreviewed bool
	// Review grants the review grant (compile.Inputs.Review), likewise.
	Review bool
	// Browser grants a persistent agent the browser its person switched on
	// (compile.Inputs.Browser): set by a Segment alone.
	Browser *spec.BrowserCap
	// Fetch grants a persistent agent the fetch its person switched on
	// (compile.Inputs.Fetch): set by a Segment alone.
	Fetch *spec.PublicFetch
	// Design grants the Report Designer's tools (compile.Inputs.Design),
	// likewise.
	Design bool
	// AgentFiles grants a persistent built-in its folders
	// (compile.Inputs.AgentFiles), and AppLink its app link
	// (compile.Inputs.AppLink): set by a Segment alone.
	AgentFiles *spec.AgentFiles
	AppLink    string
	// Subagents lets the app link list the subagent tools
	// (compile.Inputs.Subagents): set by a Segment alone.
	Subagents bool
	// Messengers lets the app link list messenger_send
	// (compile.Inputs.Messengers): set by a Segment alone.
	Messengers bool
	// Publisher lets the app link list the publisher tools
	// (compile.Inputs.Publisher): set by a Segment of a built-in that
	// carries them alone.
	Publisher bool
	// Settings lets the app link list the settings tools
	// (compile.Inputs.Settings): set by a Segment of the built-ins that
	// carry them alone.
	Settings bool
	// Coder grants the Coding agent what its roster has on
	// (compile.Inputs.Coder): set by a Segment of the Coding agent alone.
	Coder *spec.CoderGrant
	// Calendar grants the Assistant its calendar feeds
	// (compile.Inputs.Calendar): set by a Segment of the Assistant alone.
	Calendar *spec.CalendarGrant
	// ShareServers are the declared servers, by source id, that see the
	// agent's share folder (compile.Inputs.ShareServers): set by a Segment
	// alone.
	ShareServers []string
	// ContextWindowSource is where Policy.Model.ContextWindow came from when
	// a run asked the endpoint for it (compile.Inputs.ContextWindowSource); a
	// plan compiled for another window, or one from another source, is
	// compiled again.
	ContextWindowSource string
	// Endpoint is what the endpoint check found the model's server does
	// (compile.Inputs.Endpoint); a plan compiled with other findings is not
	// reused.
	Endpoint *spec.EndpointSpec
	Log      io.Writer
}

// KeptEndpoint is what the endpoint check last found the model's server
// does, as far as the harness follows it, for a plan compiled without
// asking the server (a built-in's run, a persistent agent's segment): the
// findings kept for the server and model, whatever its build. Nil off the
// Agentry harness, for a hosted model, or when nothing is kept.
func KeptEndpoint(home string, pol *policy.Policy, adapterName string) *spec.EndpointSpec {
	if adapterName != adapter.AgentryHarnessAdapterName || pol == nil || !pol.Model.OwnEndpoint() {
		return nil
	}
	f, ok := endpointcheck.StoreIn(home).Latest(pol.Model.BaseURL, pol.Model.Name)
	if !ok {
		return nil
	}
	return endpointcheck.ForHarness(f)
}

// sameServers says a plan's servers are the ones given, each seeing the
// share exactly when shares names it: the compiler marks how it sees it.
func sameServers(planned, given []spec.MCPServerSpec, shares []string) bool {
	if len(planned) != len(given) {
		return false
	}
	seen := 0
	for i := range planned {
		p := planned[i]
		if p.Share != "" {
			if !slices.Contains(shares, p.SourceID()) {
				return false
			}
			seen++
		}
		p.Share = ""
		if !reflect.DeepEqual(p, given[i]) {
			return false
		}
	}
	return seen == len(shares)
}

// screenStillAllowed says a plan's screen scope is allowed for this run: a
// plan whose screen scope only --allow-screen allowed is not reused by a
// run without the flag, and one Unsafe Mode allowed is never reused here,
// since this path does not compile Unsafe Mode; either compiles again and
// is refused.
func screenStillAllowed(plan *spec.Plan, allowScreen bool) bool {
	d := plan.Capabilities.Desktop
	switch {
	case d == nil:
		return true
	case d.ScreenAllowedBy == spec.ScreenByUnsafe:
		return false
	case d.ScreenAllowedBy == spec.ScreenByFlag:
		return allowScreen
	}
	return true
}

// sameDesktop says a plan's desktop line is the one the compiler's inputs
// make now. A persistent agent's segment writes its manifest's line from the
// switches the person has on, so the line is not part of the release's
// digest: a plan compiled under other switches is not reused. A line that
// no longer compiles (a policy that refuses it) is never the plan's, so the
// run compiles again and is refused.
func sameDesktop(plan *spec.Plan, in compile.Inputs) bool {
	want, err := compile.DesktopCapOf(in)
	return err == nil && reflect.DeepEqual(plan.Capabilities.Desktop, want)
}

// EnsurePlan reuses the installed plan when nothing it depends on changed,
// otherwise recompiles. A reused plan.json is first checked against the
// integrity record its compile wrote under the runner home's key: a plan with
// no record this home can check is recompiled, and one that does not match its
// record — changed after it was compiled — refuses the run (exit 10).
func EnsurePlan(in PlanInputs) (*spec.Plan, string, error) {
	errOut := in.Log
	if errOut == nil {
		errOut = io.Discard
	}
	key, err := compile.IntegrityKey(in.Home)
	if err != nil {
		return nil, "", engine.Classify(engine.ExitCLI, err)
	}
	// One plan per run mode (plan/<mode>/); a plan/plan.json from the
	// single-plan layout is a stale install and is cleared.
	if _, err := os.Stat(filepath.Join(in.InstallDir, "plan", "plan.json")); err == nil {
		_ = os.RemoveAll(filepath.Join(in.InstallDir, "plan"))
	}
	// A plan with the web tools has a directory of its own, so the
	// Drafter's two plans (with them, and without for its repair turn) do
	// not recompile each other.
	planDir := filepath.Join(in.InstallDir, "plan", string(in.Mode))
	if in.Web {
		planDir += "-web"
	}
	if in.Review {
		planDir += "-review"
	}
	if in.Design {
		planDir += "-design"
	}
	runnerImage := in.Policy.RunnerImageTag(runnerimage.ContentVersion())
	cin := compileInputs(in, runnerImage, key)
	b, rerr := compile.ReadInstalledPlan(key, planDir)
	var tampered *compile.TamperedPlanError
	switch {
	case errors.As(rerr, &tampered):
		return nil, "", engine.Classify(engine.ExitVerify, rerr)
	case errors.Is(rerr, compile.ErrNoIntegrityRecord):
		// Read again for the notice only, never for use: a plan from an
		// older CLI has no record and says which CLI it was.
		raw, _ := os.ReadFile(filepath.Join(planDir, "plan.json")) //nolint:gosec // our install layout
		if v := PlanVersionOf(raw); v != "" && v != spec.PlanVersion {
			_, _ = fmt.Fprintf(errOut, "installed plan was compiled by an older CLI (plan version %s, want %s) — recompiling\n", v, spec.PlanVersion)
		} else {
			_, _ = fmt.Fprintln(errOut, "installed plan has no integrity record from this runner home — recompiling")
		}
	}
	if rerr == nil && in.Unsafe == nil {
		// A plan from an older CLI is recompiled in place, and says so, so
		// a cached install does not stay stale after an upgrade.
		if v := PlanVersionOf(b); v != "" && v != spec.PlanVersion {
			_, _ = fmt.Fprintf(errOut, "installed plan was compiled by an older CLI (plan version %s, want %s) — recompiling\n", v, spec.PlanVersion)
		}
		if plan, perr := spec.ParsePlan(b); perr == nil &&
			plan.PlanVersion == spec.PlanVersion &&
			plan.Mode == string(in.Mode) &&
			plan.Digest == in.Meta.Digest &&
			plan.PolicySHA256 == in.PolicySHA &&
			plan.Harness.Adapter == in.Adapter &&
			reflect.DeepEqual(plan.Harness.SavedModel, compile.SavedModelOf(in.Policy)) &&
			reflect.DeepEqual(plan.Harness.Overseer, compile.OverseerOf(in.Policy)) &&
			plan.Capabilities.WebTools == in.Web &&
			plan.Capabilities.RegistrySearch == in.RegistrySearch &&
			plan.Capabilities.WebSearchedOnly == in.WebSearchedOnly &&
			plan.Capabilities.WebGivenOnly == in.WebGivenOnly &&
			plan.Capabilities.WebRender == in.WebRender &&
			plan.Capabilities.WebUnreviewed == in.WebUnreviewed &&
			plan.Capabilities.ReviewTools == in.Review &&
			plan.Capabilities.DesignTools == in.Design &&
			reflect.DeepEqual(plan.Capabilities.AgentFiles, in.AgentFiles) &&
			plan.Capabilities.AppLink == in.AppLink &&
			reflect.DeepEqual(plan.Capabilities.Coder, in.Coder) &&
			reflect.DeepEqual(persistentBrowserOf(plan.Capabilities.Browser), in.Browser) &&
			reflect.DeepEqual(plan.Capabilities.PublicFetch, in.Fetch) &&
			reflect.DeepEqual(plan.Capabilities.Calendar, in.Calendar) &&
			screenStillAllowed(plan, in.AllowScreen) &&
			sameDesktop(plan, cin) &&
			reflect.DeepEqual(plan.Managed, compile.CurrentManagedSpecs(in.Sender)) &&
			reflect.DeepEqual(plan.Harness.ContextWindow, spec.ContextWindowOf(in.Policy.Model.ContextWindow, in.ContextWindowSource)) &&
			reflect.DeepEqual(plan.Harness.Endpoint, in.Endpoint) &&
			sameServers(plan.MCPServers, in.Servers, in.ShareServers) {
			switch {
			case plan.CompiledBy != in.CompiledBy:
				// Same schema, another build: the compiler's output may
				// differ (a change to what a server's catalog entry carries
				// need not touch the schema). An unstamped
				// build is told apart by its binary.
				_, _ = fmt.Fprintf(errOut, "installed plan was compiled by another CLI build (%s, this is %s) — recompiling\n", cmp.Or(plan.CompiledBy, "unknown"), in.CompiledBy)
			case plan.Proxy.Image != runnerImage:
				_, _ = fmt.Fprintf(errOut, "installed plan names runner image %s, this CLI builds %s — recompiling\n", plan.Proxy.Image, runnerImage)
			case plan.ExecImage != nil && plan.ExecImage.Unsafe != nil:
				// This path never compiles Unsafe Mode: a plan the desktop
				// compiled with it on, sharing the runner home, is not
				// reused here.
				_, _ = fmt.Fprintln(errOut, "installed plan was compiled in Unsafe Mode — recompiling without it")
			default:
				if verr := compile.VerifyFiles(plan, planDir); verr == nil {
					return plan, planDir, nil
				}
				_, _ = fmt.Fprintln(errOut, "installed plan failed integrity check — recompiling")
			}
		}
	}
	// Compile replaces planDir whole, in one rename, so it is not cleared
	// first: a removal here could run into another process's compile of
	// the same plan.
	plan, err := compile.Compile(cin, planDir)
	if err != nil {
		var refusal *compile.PolicyRefusal
		if errors.As(err, &refusal) {
			return nil, "", engine.Classify(engine.ExitPolicy, err)
		}
		return nil, "", engine.Classify(engine.ExitCompile, err)
	}
	return plan, planDir, nil
}

// compileInputs are the compiler's inputs for in, with the runner image the
// plan names and the runner home's integrity key.
func compileInputs(in PlanInputs, runnerImage string, key []byte) compile.Inputs {
	// The overseer the policy names; a policy that names one that is not a
	// saved model is refused when it is read, so none here is none set.
	var overseer *policy.Model
	if m, _, ok, err := in.Policy.Overseer(); err == nil && ok {
		overseer = &m
	}
	return compile.Inputs{
		Overseer:            overseer,
		Manifest:            in.Manifest,
		Mode:                in.Mode,
		Digest:              in.Meta.Digest,
		Source:              in.Meta.Source,
		WorkspaceDir:        in.WorkspaceDir,
		Policy:              in.Policy,
		PolicySHA:           in.PolicySHA,
		ContextWindowSource: in.ContextWindowSource,
		Endpoint:            in.Endpoint,
		AdapterName:         in.Adapter,
		RunnerImage:         runnerImage,
		CompiledBy:          in.CompiledBy,
		MCPServers:          in.Servers,
		Web:                 in.Web,
		RegistrySearch:      in.RegistrySearch,
		WebSearchedOnly:     in.WebSearchedOnly, WebGivenOnly: in.WebGivenOnly, WebRender: in.WebRender, WebUnreviewed: in.WebUnreviewed,
		Review:       in.Review,
		Design:       in.Design,
		AgentFiles:   in.AgentFiles,
		AppLink:      in.AppLink,
		Subagents:    in.Subagents,
		Messengers:   in.Messengers,
		Publisher:    in.Publisher,
		Settings:     in.Settings,
		Coder:        in.Coder,
		Browser:      in.Browser,
		Fetch:        in.Fetch,
		Calendar:     in.Calendar,
		ShareServers: in.ShareServers,
		Unsafe:       in.Unsafe,
		Sender:       in.Sender,
		AllowScreen:  in.AllowScreen,
		IntegrityKey: key,
	}
}

// installedSpecs are the plan's servers as the store holds them after an
// install: the package servers' specs from their resolution, then a
// persistent built-in's image servers as the plan had them, since they are
// no package and nothing installs them.
func installedSpecs(resolved []mcpinstall.Resolved, in PlanInputs) []spec.MCPServerSpec {
	return append(mcpinstall.Specs(resolved, in.Manifest.Capabilities.MCPServers, in.Policy.Images), spec.ImageServers(in.Servers)...)
}

// InstallServers installs the resolved package servers into storeDir and
// returns the plan to run, compiled from in. A PyPI server's console script
// is known only once its distribution is installed (the registry's metadata
// does not name it), so a plan compiled before a server's first install names
// the resolution's guess at its command. When the install changed what a
// server launches, the plan is compiled again from the servers as the store
// now holds them, which is also what the next run resolves from the store, so
// that run reuses the plan; otherwise plan and planDir themselves are
// returned, so a caller tells a recompile by the pointer. A failed install is classified as the gateway's (exit 13), a failed
// compile as EnsurePlan classifies it.
func InstallServers(ctx context.Context, d dockerx.Client, in PlanInputs, plan *spec.Plan, planDir string,
	resolved []mcpinstall.Resolved, storeDir string,
) (*spec.Plan, string, error) {
	if len(resolved) == 0 {
		return plan, planDir, nil
	}
	logw := in.Log
	if logw == nil {
		logw = io.Discard
	}
	if err := mcpinstall.EnsureInstalled(ctx, d, resolved, storeDir, in.Policy.MCPRegistries, in.Policy.Images, in.Policy.Docker, logw); err != nil {
		return nil, "", engine.Classify(engine.ExitGateway, err)
	}
	installed := installedSpecs(resolved, in)
	if reflect.DeepEqual(installed, in.Servers) {
		return plan, planDir, nil
	}
	if changed := launchChanges(in.Servers, installed); changed != "" {
		_, _ = fmt.Fprintf(logw, "the install found the command an MCP server launches (%s) — compiling the plan again\n", changed)
	} else {
		_, _ = fmt.Fprintln(logw, "the installed MCP servers differ from the plan's — compiling the plan again")
	}
	in.Servers = installed
	return EnsurePlan(in)
}

// launchChanges names each server whose command differs between the plan's
// specs and the installed ones, with the command it launches now; "" when
// no command differs.
func launchChanges(compiled, installed []spec.MCPServerSpec) string {
	was := make(map[string][]string, len(compiled))
	for _, s := range compiled {
		was[s.Name] = s.Command
	}
	var out []string
	for _, s := range installed {
		if !slices.Equal(was[s.Name], s.Command) {
			out = append(out, fmt.Sprintf("%s@%s runs %s", s.Package, s.Version, strings.Join(s.Command, " ")))
		}
	}
	return strings.Join(out, ", ")
}

// PlanVersionOf reads just the planVersion of a stored plan.json, so a
// plan the current schema cannot parse still names the version it has.
func PlanVersionOf(b []byte) string {
	var v struct {
		PlanVersion string `json:"planVersion"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return ""
	}
	return v.PlanVersion
}

// Run is one run of a built-in package.
type Run struct {
	Builtin    Builtin
	Home       string
	Policy     *policy.Policy
	PolicySHA  string
	PolicyFile *policy.File
	// Build is the client's build identity, recorded in the receipt's
	// attestation and the plan.
	Build string
	Task  io.Reader
	// Inputs are paths staged read-only under /inputs.
	Inputs    []string
	Knowledge []engine.AttachedPack
	// Decoded is the decode step the caller ran on the inputs, for the
	// receipt.
	Decoded *decode.Result
	// Enforced are receipt lines the caller adds beside the decode's: a
	// knowledge build's sources.
	Enforced map[string]string
	OutDir   string
	// Budgets, when set, replace the plan's.
	Budgets *spec.Budgets
	// Adapter names the harness adapter; empty takes the default.
	Adapter    string
	RunID      string
	KeepRunDir bool
	Stderr     io.Writer
	OnUsage    func(receipt.Usage)
	// Web is the web tools' configuration and keys, for a Builtin granted
	// them (the Drafter); the engine refuses to run one without it.
	Web *engine.WebRun
	// Review is the person's own TypeSafe key, for a Builtin granted the
	// review grant; Execute refuses to start one without it.
	Review *engine.ReviewRun
	// Hosted is a sandbox host's run (a hosted draft, build or review): it
	// never spends a model sign-in, and a plan that names one is
	// refused.
	Hosted bool
	// HostedRender lets a hosted run render pages: its host dispatched it
	// as a browser job (engine.Params.HostedRender).
	HostedRender bool
	// Credits is the credits-session client of the registry this computer
	// is signed in to, for a policy that pays with Agentry credits (model
	// provider agentry): the run opens its session with it. Nil refuses
	// such a run as signed out.
	Credits *inference.Client
}

// RepairRun is the Drafter's one repair turn after first (drafter.PostStep):
// the same package without its web tools and with no web configuration, so it
// holds no key and reads nothing from the web, given the turn's task, folder,
// budgets, run id and usage reporter. It pays for its model as the first run
// does: the same credits client, for a policy that pays with Agentry credits.
// It is given none of the person's packs;
// the pack the Drafter ships reaches it as it reaches every run of the package
// (withShippedPacks). Both clients run the turn this way.
func RepairRun(first Run, t drafter.RepairTurn) Run {
	budgets := t.Budgets
	return Run{
		Builtin: first.Builtin.WithoutWebTools(), Home: first.Home, Policy: first.Policy, PolicySHA: first.PolicySHA,
		PolicyFile: first.PolicyFile, Build: first.Build, Task: strings.NewReader(t.Task), OutDir: t.OutDir, Budgets: &budgets,
		Adapter: first.Adapter, RunID: t.RunID, Stderr: first.Stderr, OnUsage: t.OnUsage, Credits: first.Credits,
	}
}

// withShippedPacks is the run's knowledge: the packs the built-in ships in
// its own embedded tree, loaded from the copy Materialize just held to the
// tree's digest, before the caller's. Because it is read here, from the
// package's own manifest, every run of the package carries them, the
// Drafter's repair turn (RepairRun) included, whatever the caller passed.
// The caller's packs stay the caller's: a shipped pack does not count
// against a draft's caps, and one of the caller's that takes a shipped
// pack's name is refused.
func (r Run) withShippedPacks(workspace string, m *manifest.Manifest, meta *installdir.Meta) ([]engine.AttachedPack, error) {
	shipped, err := engine.ShippedPacks(workspace, m, "built-in package tree "+meta.Digest)
	if err != nil {
		return nil, err
	}
	packs, err := engine.WithShipped(shipped, r.Knowledge)
	if name, taken := engine.IsPackNameTaken(err); taken {
		return nil, engine.Classify(engine.ExitCLI, fmt.Errorf("the knowledge pack %s: %s ships a knowledge pack of that name, mounted at %s/%s; attach a pack with another name", name, r.Builtin.Ref(), spec.KnowledgeMount, name))
	}
	return packs, err
}

// builtinCopyCheck holds the run's copy of a built-in's workspace to the
// tree digest Materialize computed from the embedded bytes, before anything
// reads it: the copy the engine stages a shipped pack and the instruction
// from is then the embedded tree, as the receipt says, and not whatever the
// runner home held between Materialize and the run.
func builtinCopyCheck(digest string) func(string) error {
	return func(copyDir string) error {
		got, err := TreeDigest(copyDir)
		if err != nil {
			return err
		}
		if got != digest {
			return fmt.Errorf("the run's copy of the built-in package is %s, not its embedded tree %s", got, digest)
		}
		return nil
	}
}

// Execute runs it: materialize, validate, plan, ensure the images, run.
// There is no consent prompt: the application declares the contract of
// its own package, and the person's choice was to use the feature.
func (r Run) Execute(ctx context.Context, d dockerx.Client) (*receipt.Envelope, error) {
	logw := r.Stderr
	if logw == nil {
		logw = io.Discard
	}
	if r.Builtin.persistent {
		return nil, engine.Classify(engine.ExitPolicy, fmt.Errorf("%s is a persistent agent: start it with agentry agent start", r.Builtin.Ref()))
	}
	// A review runs only with the person's key, as a draft does:
	// refused before anything is laid down, compiled or built.
	if r.Builtin.review && (r.Review == nil || r.Review.JevKey == "") {
		return nil, engine.Classify(engine.ExitPolicy, engine.ErrNoReviewKey)
	}
	meta, installDir, err := r.Builtin.Materialize(r.Home, r.Build)
	if err != nil {
		return nil, engine.Classify(engine.ExitCLI, err)
	}
	workspace := filepath.Join(installDir, "workspace")
	m, err := ManifestFrom(workspace)
	if err != nil {
		return nil, engine.Classify(engine.ExitCompile, err)
	}
	if blocking := manifest.Blocking(manifest.Validate(m)); len(blocking) > 0 {
		msgs := make([]string, 0, len(blocking))
		for _, e := range blocking {
			msgs = append(msgs, e.Error())
		}
		return nil, engine.Classify(engine.ExitCompile, fmt.Errorf("%s manifest invalid:\n  %s", meta.Ref, strings.Join(msgs, "\n  ")))
	}
	knowledgePacks, err := r.withShippedPacks(workspace, m, meta)
	if err != nil {
		return nil, err
	}
	adapterName := cmp.Or(r.Adapter, adapter.DefaultFor(r.Policy))
	ad, err := adapter.Get(adapterName)
	if err != nil {
		return nil, engine.Classify(engine.ExitCLI, err)
	}
	plan, planDir, err := EnsurePlan(PlanInputs{
		Home: r.Home, Manifest: m, Meta: meta, InstallDir: installDir, WorkspaceDir: workspace,
		Policy: r.Policy, PolicySHA: r.PolicySHA, Adapter: adapterName, Mode: manifest.ModeAutonomous,
		CompiledBy: r.Build, Web: r.Builtin.web, RegistrySearch: r.Builtin.registry,
		WebSearchedOnly: r.Builtin.searchedOnly, WebGivenOnly: r.Builtin.givenOnly, WebRender: r.Builtin.render, Review: r.Builtin.review, Design: r.Builtin.design, Log: logw,
		Endpoint: KeptEndpoint(r.Home, r.Policy, adapterName),
	})
	if err != nil {
		return nil, err
	}
	// A connected account's key is readied in the keychain the run reads
	// (Hugging Face's token renewed).
	signIns := modelsignin.Open(r.Home, connection.OSKeychain{})
	if err := signIns.ReadyForRun(ctx, plan); err != nil {
		return nil, engine.Classify(engine.ExitPolicy, err)
	}
	// A built-in compiled onto a model sign-in's harness (adapter.DefaultFor)
	// is handed the sign-in as `agentry run` hands it, or the engine refuses
	// it as signed out; a hosted run is refused.
	signIn, renewSignIn, err := engine.ModelSignInFor(ctx, signIns, plan, r.Hosted)
	if err != nil {
		return nil, err
	}
	runnerTag := r.Policy.RunnerImageTag(runnerimage.ContentVersion())
	ctxDir := filepath.Join(r.Home, "image")
	if err := gateway.EnsureInstalledFor(ctx, d, r.Policy, runnerTag, ctxDir, logw, plan); err != nil {
		return nil, engine.Classify(engine.ExitGateway, err)
	}
	var execPackages []string
	if plan.ExecImage != nil {
		if execPackages, err = gateway.EnsureExecImage(ctx, d, runnerTag, *plan.ExecImage, ctxDir, logw); err != nil {
			return nil, engine.Classify(engine.ExitGateway, err)
		}
	}
	budgets := plan.Budgets
	if r.Budgets != nil {
		budgets = *r.Budgets
	}
	credits, err := engine.InferenceFor(ctx, r.Credits, plan, r.Hosted, inference.PurposeRun, logw)
	if err != nil {
		return nil, err
	}
	return engine.Run(ctx, d, engine.Params{
		Plan: plan, PlanDir: planDir, WorkspaceSrc: workspace, RunRoot: installDir, RunnerHome: r.Home,
		OutDir: r.OutDir, Task: r.Task, InputPaths: r.Inputs, Knowledge: knowledgePacks, Decoded: r.Decoded, Enforced: r.Enforced,
		// A built-in's inputs are staged by its own client: a package to
		// review or revise, documents it decoded, a voice's texts. None is
		// a person's file as given, so the run does not decode them again.
		TextInputs: true,
		Adapter:    ad, Policy: r.Policy, PolicyFile: r.PolicyFile, Budgets: budgets,
		Attestation: meta.Attestation, ExecPackages: execPackages, KeepRunDir: r.KeepRunDir,
		CheckWorkspace: builtinCopyCheck(meta.Digest),
		RunID:          r.RunID, Stderr: logw, OnUsage: r.OnUsage, Web: r.Web, Review: r.Review,
		ModelSignIn: signIn, RenewModelSignIn: renewSignIn, Hosted: r.Hosted, HostedRender: r.HostedRender,
		Inference: credits,
	})
}

// persistentBrowserOf is the browser of a plan's capabilities when it is a
// persistent agent's own, nil for a manifest's or the Coding agent's.
func persistentBrowserOf(b *spec.BrowserCap) *spec.BrowserCap {
	if b == nil || !b.Persistent {
		return nil
	}
	return b
}
