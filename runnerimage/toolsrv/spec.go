// Package toolsrv implements the Agentry companion tools server: one MCP
// stdio server whose tool surface is constructed from the manifest's
// capability contract. An undeclared capability means the tool is ABSENT
// from tools/list, not present-but-refusing: the model never sees a tool
// it was not granted.
//
// This package is part of the embedded runner-image build context and
// therefore MUST remain stdlib-only; a unit test in the parent package
// enforces that.
package toolsrv

// SpecVersion is the current tool-server spec schema version. "2" added
// the run-inputs channel; "3" the knowledge packs a
// run may search; "4" the built-in Drafter's web tools; "5" the review
// grant; "6" the decoded inputs and search_inputs; "7" the calls ledger
// and end_blocked; "8" the scratch folder; "9" export_pdf; "10" the report
// design, theme document version 2, and export_pdf's form; "11" the result
// budget (Limits.MaxResultBytes and MaxResultLines); "12" grep and glob
// (Search); "13" the deliverables ledger and write_report's and export_pdf's
// deliverable and title; "14" the rendered web_read (Web.Render); "15" the
// given-only web_read (Web.GivenOnly and Web.Given); "16" a persistent
// agent's folders (WorkspaceName) and the share's checks (ShareChecks); "17"
// the calendar feeds (Calendar); "18" the Report Designer's grant (Design)
// and a custom cover in the report design; "19" the Report Designer's
// document tools and their ledger (Design.DocumentLedger). The server
// refuses other versions, so a stale runner image meets a newer compiler
// loudly — and the image tag
// derives from the CLI version, so rebuilds happen on their own at upgrade
// time.
const SpecVersion = "19"

// Spec is the compiled configuration the runner's capability compiler hands
// to the tools server (written to plan/gateway/toolspec.json, bind-mounted
// read-only into the tools container). It is the only channel by which the
// manifest's capability contract reaches the server, so the compiler and
// this package must agree on it exactly — both sides import this type.
//
// All filesystem grants are expressed as paths RELATIVE to WorkspaceDir;
// the server never receives, and never honors, absolute host paths.
type Spec struct {
	// SpecVersion pins the schema ("1"); the server refuses others so a
	// stale image and a newer compiler fail loudly, not subtly.
	SpecVersion string `json:"specVersion"`
	// WorkspaceDir is the container path of the agent workspace mount
	// (conventionally /workspace). The mount's ro/rw flag is enforced by
	// the gateway's volume spec; the server additionally refuses writes
	// when FSWrite is disabled, so the two layers agree.
	WorkspaceDir string `json:"workspaceDir"`
	// WorkspaceName is how the tools' descriptions name WorkspaceDir when
	// it is not the workspace (a persistent agent's folders); empty is
	// "the workspace".
	WorkspaceName string `json:"workspaceName,omitempty"`
	// ShareChecks, when set, holds reads of the person's share folder to
	// ClamAV's verdicts (sharecheck.go): a file beneath Folder is read only
	// when its bytes have a verdict that is not a finding in File, which
	// the runner rewrites before each turn. Set for a persistent agent
	// whose share is checked; unset, the share is read as it is.
	ShareChecks *ShareChecks `json:"shareChecks,omitempty"`
	// TurnFile holds the run's turn count, which the runner rewrites at
	// each turn's start and each compaction; a change starts a new read log
	// (reread.go). Empty: the run is one turn.
	TurnFile string `json:"turnFile,omitempty"`
	// OutDir is the container path of the run's output folder mount
	// (conventionally /out). write_report is rooted at OutDir/reports.
	OutDir string `json:"outDir"`
	// InputsDir is the container path of the read-only run-inputs mount
	// (conventionally /inputs). Inputs are
	// operator-provided task material — a channel like stdin, not a
	// manifest capability — so list_inputs/read_input are granted
	// whenever the dir is configured, and the mount's :ro flag plus the
	// absence of any write tool keep the channel one-way. Empty means the
	// channel is not configured and its tools are absent.
	InputsDir string `json:"inputsDir,omitempty"`
	// InputsTextDir is the container path of the read-only decoded-inputs
	// mount (conventionally /inputs-text): the engine's decode step writes
	// the index of every input there and the text decoded from each
	// (inputs.go). search_inputs is granted with it beside the inputs
	// channel, except under the review grant, where every text reaches the
	// model only through read_input's scan.
	InputsTextDir string `json:"inputsTextDir,omitempty"`
	// KnowledgeDir is the container path of the read-only knowledge mount
	// (conventionally /knowledge), one directory
	// per attached pack. Knowledge names those packs. Like the inputs, a
	// pack the person attaches is task material and not a manifest
	// capability, so the compiled plan never carries either field: the
	// engine stamps both into the run's own copy of this file when packs
	// are attached, and the three knowledge tools exist only then.
	KnowledgeDir string          `json:"knowledgeDir,omitempty"`
	Knowledge    []KnowledgePack `json:"knowledge,omitempty"`
	// Voice is the person's Writing Voice when one is attached: its
	// VOICE.md's container path, under the knowledge mount, and its digest.
	// Like a pack it is chosen at run time and never in the compiled plan:
	// the engine stamps it into the run's own copy of this file, and
	// voice_read exists only then.
	Voice *VoiceFile `json:"voice,omitempty"`
	// ScratchDir is the container path of the run's scratch folder
	// (conventionally /scratch): an empty tmpfs the docker filter mounts,
	// private to the run and gone with the container. scratch_read,
	// scratch_list, scratch_write and scratch_search are granted whenever it
	// is set; the compiler sets it for every package but a built-in. It is a
	// grant of the runner, not a line of the contract, and never aliases the
	// workspace, which FSRead and FSWrite govern.
	ScratchDir string `json:"scratchDir,omitempty"`
	// Checklist is the container path of the file the checklist tool keeps
	// the run's steps in: checklist.md in the scratch folder, or in a
	// persistent agent's data folder, since its scratch folder lasts one
	// segment. The checklist tool is granted whenever it is set. Like the
	// scratch folder it is a grant of the runner, never a line of the
	// contract.
	Checklist string `json:"checklist,omitempty"`
	// Skills are the skills the release ships (its manifest's
	// capabilities.skills), read-only in the tools container; skill_read is
	// granted with them. Nil for a release that ships none.
	Skills *Skills `json:"skills,omitempty"`
	// ChecklistCopy is the container path, under OutDir, where the checklist
	// tool copies each list it saves or reads back: stamped by the engine
	// into a release's one-shot run alone, never into the compiled plan. The
	// runner reads the run's steps there once the harness has ended, since
	// the scratch folder is gone with the tools container.
	ChecklistCopy string `json:"checklistCopy,omitempty"`
	// TmpfsBytes, when set, is the size the run's docker filter caps the
	// tools container's /tmp and ScratchDir at, each a tmpfs (Linux; the
	// filter runs nowhere else). The engine stamps it into the run's own
	// copy of this file, never into the compiled plan, and the tools role
	// then refuses to serve unless both are tmpfs no larger than it
	// (PrepareMounts).
	TmpfsBytes int64 `json:"tmpfsBytes,omitempty"`
	// FSRead gates fs_read and fs_list.
	FSRead Access `json:"fsRead"`
	// FSWrite gates fs_write.
	FSWrite Access `json:"fsWrite"`
	// Fetch gates the fetch tool.
	Fetch Fetch `json:"fetch"`
	// Exec gates the run_command tool.
	Exec Exec `json:"exec"`
	// Web gates the built-in Drafter's web tools (web.go). The compiler
	// sets Enabled for the Drafter alone; the engine stamps the rest into
	// the run's own copy of this file.
	Web Web `json:"web,omitzero"`
	// Review gates the review grant (review.go): ai_review, and read_input
	// answering only what AI Review passed. The compiler sets Enabled for a
	// built-in granted it; the engine stamps the ledger.
	Review Review `json:"review,omitzero"`
	// Calls is the calls ledger (calls.go): stamped by the engine into a
	// release's one-shot run alone, with end_blocked granted beside it.
	Calls Calls `json:"calls,omitzero"`
	// PDF is export_pdf's grant (pdf.go): Enabled by the compiler with the
	// scratch folder, the report design, the author line and the ledger
	// stamped by the engine.
	PDF PDF `json:"pdf,omitzero"`
	// Design is the Report Designer's grant: render_preview, check_design
	// and view_reference, that built-in's alone.
	Design Design `json:"design,omitzero"`
	// Search is grep and glob's grant (search.go): Enabled by the compiler
	// with the scratch folder; the tools exist only while the run has an
	// area to search.
	Search Search `json:"search,omitzero"`
	// Calendar grants a persistent Assistant's calendar feeds and their
	// tools (calendar.go): each feed's address is a variable of this
	// server's environment, masked in every result, and the gateway lets
	// the container reach the feeds' hosts alone.
	Calendar Calendar `json:"calendar,omitzero"`
	// BrowserHub is a persistent agent's browser whose results AI Review
	// reads: the browser server runs in a container of the engine's, and
	// the browser tools below are this server's, each answered from that
	// server and read by AI Review before the agent sees it (browserhub.go).
	BrowserHub *BrowserHub `json:"browserHub,omitempty"`
	// Deliverables is the ledger write_report and export_pdf record the files
	// the agent marked in (deliverables.go): stamped by the engine.
	Deliverables Deliverables `json:"deliverables,omitzero"`
	// Limits bounds tool I/O; zero values take the package defaults.
	Limits Limits `json:"limits"`
	// Owner, when set, is the host user who ran the command: every file
	// and directory write_report and fs_write create is chowned to it.
	// The tools container runs as root (see runnerimage/Dockerfile) and
	// writes into bind mounts the host user owns, so without this the
	// reports come out root-owned and the user cannot delete their own
	// output folder. The engine stamps it into the
	// per-run copy of this file, never into the compiled plan; absent on
	// hosts without POSIX ids.
	Owner *Owner `json:"owner,omitempty"`
	// WorkspaceOwnership, where the kernel has no Landlock (gVisor), holds a
	// command that may write its workspace by file ownership instead: it
	// runs as nobody, who owns the workspace and HOME alone. The engine
	// stamps it into the per-run copy of this file on a remote runhost,
	// where every container runs under gVisor.
	WorkspaceOwnership bool `json:"workspaceOwnership,omitempty"`
}

// ShareChecks is Spec.ShareChecks: the folder beneath WorkspaceDir whose
// files are checked, and the container path of the verdicts file.
type ShareChecks struct {
	Folder string `json:"folder"`
	File   string `json:"file"`
}

// KnowledgePack is one pack mounted under KnowledgeDir/<Name>. The name is
// what the tools take as their pack argument; the digest is the one the
// receipt records, so the run's own tool spec names what was attached in
// the same terms as the receipt.
type KnowledgePack struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

// VoiceFile is an attached Writing Voice: the file voice_read returns, and
// the digest the receipt records for it.
type VoiceFile struct {
	File   string `json:"file"`
	Digest string `json:"digest"`
}

// Owner is a POSIX uid/gid pair.
type Owner struct {
	UID int `json:"uid"`
	GID int `json:"gid"`
}

// Access is one direction of filesystem access inside the workspace.
type Access struct {
	// Enabled is false when the capability was not declared (mode none or
	// undeclared): the corresponding tools are not registered at all.
	Enabled bool `json:"enabled"`
	// Paths, when non-empty, restricts access to exactly these
	// workspace-relative paths (manifest filesystem {paths: [...]} mode).
	// An entry grants the file itself and, if it names a directory,
	// everything under it. Empty with Enabled=true means the whole
	// workspace (manifest "workspace" mode).
	Paths []string `json:"paths,omitempty"`
}

// Fetch configures the HTTP tool. The gateway enforces the same host list
// at the container level (allowHosts + --block-network); this server-side
// check is the belt to that braces, and the only place redirects are
// re-validated hop by hop.
type Fetch struct {
	// Enabled is true only when the manifest declared an egress host list
	// (or the policy-gated wildcard).
	Enabled bool `json:"enabled"`
	// Hosts are the exact DNS names requests may target.
	Hosts []string `json:"hosts,omitempty"`
	// AllowAll is the policy-gated "*" egress; the receipt discloses it.
	AllowAll bool `json:"allowAll"`
	// Public is a persistent agent's fetch: it dials public addresses alone
	// on ports 80 and 443, checked at every connection and every redirect
	// hop, sends no credential, and is held to Hosts (exact names, or "*."
	// suffixes) when there are any, to any public host otherwise.
	Public bool `json:"public,omitempty"`
	// Review says a Public fetch's responses are read by AI Review (the
	// run's Web.Scan) before the agent sees them: a text response only, and
	// one that is flagged, not scanned or too large for one result is
	// withheld. Without it they pass unread.
	Review bool `json:"review,omitempty"`
	// SecretEnv lists the environment variable NAMES (manifest secrets:)
	// the fetch tool may inject as auth headers. The gateway injects the
	// values into this container only; the tool never returns them to the
	// model.
	SecretEnv []string `json:"secretEnv,omitempty"`
	// Ledger is the container path each body fetch saves in the scratch
	// folder is recorded in, one JSON line a file (SaveEntry), under OutDir:
	// a body saved because the agent asked (saveTo) or because it was larger
	// than one result. The engine stamps it into the run's own copy of this
	// file, never into the compiled plan, and the receipt counts it.
	Ledger string `json:"ledger,omitempty"`
}

// Exec configures run_command.
type Exec struct {
	// Commands is the manifest exec allowlist; empty disables the tool.
	// Enforcement is argv[0] membership plus a shim PATH containing only
	// these commands.
	Commands []string `json:"commands,omitempty"`
	// ImagePath is Unsafe Mode's: a declared
	// command runs with the image's own PATH after the shim directory,
	// so a declared script finds its interpreter and the programs it
	// calls (Ghidra's analyzeHeadless is a `#!/usr/bin/env bash` script
	// that runs java). The argv[0] allowlist is unchanged: only a declared
	// command can be called. Off, the PATH is the shim directory alone.
	ImagePath bool `json:"imagePath,omitempty"`
	// Any is the Coding agent's run_command: any program the image holds,
	// named on its PATH or by a path, with no allowlist and no shims, run in
	// a folder beneath the workspace the call names, as Owner where the spec
	// names one, held by the same confinement as a declared command. Only a
	// tools server in the Coding agent's own exec image is given it.
	Any bool `json:"any,omitempty"`
	// Home is HOME under Any: a folder beneath the workspace, made when the
	// server starts, so a command's caches and settings last as long as the
	// workspace does.
	Home string `json:"home,omitempty"`
	// Ports under Any are the server's ports the person's computer
	// publishes, each at its 127.0.0.1 and the same number: run_command's
	// description names them, so the agent serves where the person looks.
	Ports []Port `json:"ports,omitempty"`
	// SecretEnv under Any names variables of this server's environment, the
	// person's stored secrets, that a program is given as they are. Each
	// whole value is masked wherever it appears in a result of this
	// server's tools, and a file a tool writes may not hold one.
	SecretEnv []string `json:"secretEnv,omitempty"`
	// Accounts under Any are the person's git host accounts: a program is
	// given each one's token as git's credential for that host alone and in
	// the variables its host's CLI reads, and the commit identity in a
	// repository whose remote is on that host. Each token's variable is
	// also in SecretEnv, so it is masked as a stored secret is.
	Accounts []GitAccount `json:"accounts,omitempty"`
	// DependencyScan under Any grants dependency_scan, over OSV's
	// databases mounted at its DBDir.
	DependencyScan *DependencyScan `json:"dependencyScan,omitempty"`
}

// GitAccount is one of the Coding agent's git host accounts.
type GitAccount struct {
	// Host is host[:port], in lower case.
	Host string `json:"host"`
	// Kind is github, gitlab, gitea or git.
	Kind string `json:"kind"`
	// Own says it is the agent's own account rather than the person's.
	Own   bool   `json:"own,omitempty"`
	User  string `json:"user"`
	Name  string `json:"name"`
	Email string `json:"email"`
	// TokenEnv is the variable of this server's environment holding the
	// token.
	TokenEnv string `json:"tokenEnv"`
}

// Port is one published port.
type Port struct {
	Name string `json:"name"`
	Port int    `json:"port"`
}

// Limits bounds tool I/O sizes and exec time.
type Limits struct {
	// MaxReadBytes caps fs_read (default DefaultMaxReadBytes).
	MaxReadBytes int64 `json:"maxReadBytes,omitempty"`
	// MaxWriteBytes caps fs_write and write_report content (default
	// DefaultMaxWriteBytes).
	MaxWriteBytes int64 `json:"maxWriteBytes,omitempty"`
	// MaxFetchBytes caps a fetch response body (default
	// DefaultMaxFetchBytes).
	MaxFetchBytes int64 `json:"maxFetchBytes,omitempty"`
	// MaxExecOutputBytes caps run_command combined output (default
	// DefaultMaxExecOutputBytes).
	MaxExecOutputBytes int64 `json:"maxExecOutputBytes,omitempty"`
	// ExecTimeoutSeconds caps one run_command invocation (default
	// DefaultExecTimeoutSeconds).
	ExecTimeoutSeconds int `json:"execTimeoutSeconds,omitempty"`
	// MaxResultBytes and MaxResultLines are the result budget: the most
	// one tool result may hold, so that the harness never cuts it (page.go).
	// The compiler stamps them
	// from the run's harness adapter, its measured limit less a margin
	// (adapter.ResultBudget); zero takes docker-agent's
	// (DefaultMaxResultBytes, DefaultMaxResultLines). The read tools page
	// within it, and the caps above still apply beneath it.
	MaxResultBytes int64 `json:"maxResultBytes,omitempty"`
	MaxResultLines int   `json:"maxResultLines,omitempty"`
}

// Defaults for Limits zero values.
const (
	DefaultMaxReadBytes       = 256 << 10
	DefaultMaxWriteBytes      = 1 << 20
	DefaultMaxFetchBytes      = 512 << 10
	DefaultMaxExecOutputBytes = 256 << 10
	DefaultExecTimeoutSeconds = 120
)

// Tool names, the closed surface of the server. The compiler writes
// these into the plan's tool-grant list and the gateway tools.yaml
// allowlist; the server registers exactly the granted subset.
const (
	ToolFSRead     = "fs_read"
	ToolFSList     = "fs_list"
	ToolFSWrite    = "fs_write"
	ToolFetch      = "fetch"
	ToolRunCommand = "run_command"
	ToolListInputs = "list_inputs"
	ToolReadInput  = "read_input"
	// ToolSearchInputs searches the inputs' text, granted with
	// InputsTextDir.
	ToolSearchInputs = "search_inputs"
	ToolWriteReport  = "write_report"
	// The scratch folder's tools, granted with ScratchDir.
	ToolScratchList   = "scratch_list"
	ToolScratchRead   = "scratch_read"
	ToolScratchWrite  = "scratch_write"
	ToolScratchSearch = "scratch_search"
	// ToolChecklist keeps the run's checklist, granted with Checklist.
	ToolChecklist = "checklist"
	// ToolSkillRead reads a skill the release ships, granted with Skills.
	ToolSkillRead = "skill_read"
	// The knowledge tools, granted only while a
	// pack is attached.
	ToolKnowledgeList   = "knowledge_list"
	ToolKnowledgeSearch = "knowledge_search"
	ToolKnowledgeRead   = "knowledge_read"
	// The Writing Voice's one tool, granted
	// only while a voice is attached.
	ToolVoiceRead = "voice_read"
	// The web tools, the built-in Drafter's
	// alone: web_search only when the run has a search to use.
	ToolWebSearch      = "web_search"
	ToolWebRead        = "web_read"
	ToolRegistrySearch = "registry_search"
	// The review grant's tool: a built-in granted review alone.
	ToolAIReview = "ai_review"
)

// GrantedTools returns the tool names this spec exposes, in the fixed
// registration order. Both the compiler (tools.yaml, plan tool grants) and
// the server (tools/list) derive from this one function so they cannot
// disagree.
func (s *Spec) GrantedTools() []string {
	var names []string
	if s.FSRead.Enabled {
		names = append(names, ToolFSRead, ToolFSList)
	}
	if s.FSWrite.Enabled {
		names = append(names, ToolFSWrite)
	}
	if s.Fetch.Enabled {
		names = append(names, ToolFetch)
	}
	if len(s.Exec.Commands) > 0 || s.Exec.Any {
		names = append(names, ToolRunCommand)
	}
	if s.Exec.Any {
		names = append(names, ToolBackgroundOutput, ToolStopBackground)
		if s.Exec.DependencyScan != nil && s.Exec.DependencyScan.DBDir != "" {
			names = append(names, ToolDependencyScan)
		}
	}
	if s.InputsDir != "" {
		names = append(names, ToolListInputs, ToolReadInput)
		if s.Review.Enabled {
			names = append(names, ToolAIReview)
		} else if s.InputsTextDir != "" {
			names = append(names, ToolSearchInputs)
		}
	}
	if s.ScratchDir != "" {
		names = append(names, ToolScratchList, ToolScratchRead, ToolScratchWrite, ToolScratchSearch)
	}
	if s.Checklist != "" {
		names = append(names, ToolChecklist)
	}
	if s.Skills != nil && len(s.Skills.Names) > 0 {
		names = append(names, ToolSkillRead)
	}
	if s.Search.Enabled && s.searchAreas() {
		names = append(names, ToolGrep, ToolGlob)
	}
	if s.KnowledgeDir != "" && len(s.Knowledge) > 0 {
		names = append(names, ToolKnowledgeList, ToolKnowledgeSearch, ToolKnowledgeRead)
	}
	if s.Voice != nil && s.Voice.File != "" {
		names = append(names, ToolVoiceRead)
	}
	if s.BrowserHub != nil {
		names = append(names, BrowserHubTools...)
	}
	if s.Web.Enabled {
		if s.Web.Search != "" {
			names = append(names, ToolWebSearch)
		}
		names = append(names, ToolWebRead)
		if s.Web.RegistrySearch && s.Web.Registry != "" {
			names = append(names, ToolRegistrySearch)
		}
	}
	if s.Calendar.enabled() {
		names = append(names, ToolCalendarFeeds, ToolCalendarEvents, ToolCalendarFreeTime)
	}
	names = append(names, ToolWriteReport)
	if s.PDF.Enabled {
		names = append(names, ToolExportPDF)
	}
	if s.Design.Enabled {
		names = append(names, ToolRenderPreview, ToolCheckDesign, ToolViewReference, ToolDocumentPages, ToolCropLogo, ToolTakePicture)
	}
	if s.Calls.Ledger != "" {
		names = append(names, ToolEndBlocked)
	}
	return names
}
