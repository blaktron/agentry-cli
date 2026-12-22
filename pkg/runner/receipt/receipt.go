// Package receipt defines the run result envelope — the
// runtime counterpart of the registry's public scan report. Every claim in
// it is either verified upstream (ref, digest, attestation), compiled
// (capabilities_enforced, run plan hash), or measured (usage); nothing in
// it is ever a secret value or a gateway token.
package receipt

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// EnvelopeVersion is the result envelope schema id.
const EnvelopeVersion = "run/v1"

// Envelope is the machine-readable result of one run. With
// --output-format json it IS stdout; in text mode it is written to
// <out>/result.json and stdout carries only the result text — either way
// the output folder keeps the full record.
type Envelope struct {
	// Agentry is EnvelopeVersion.
	Agentry string `json:"agentry"`
	// Status is "ok" or "error"; ExitCode is the class the process
	// exits with; Error carries the failure detail for status error.
	Status   string `json:"status"`
	ExitCode int    `json:"exitCode"`
	// ExitClass names ExitCode (ok, usage, verify, policy, compile, gateway,
	// harness, timeout, budget, outputSchema, blocked, cli): a client acts
	// on the name, never on the number. Set by Marshal.
	ExitClass string `json:"exitClass"`
	// ExitClassMeaning is the class's one-phrase meaning and RetryLikelyHelps
	// its retry hint, both from the exit-class table (ExitClasses), so a
	// reader shows the same words every client does. Set by Marshal.
	ExitClassMeaning string `json:"exitClassMeaning"`
	RetryLikelyHelps bool   `json:"retryLikelyHelps"`
	Error            string `json:"error,omitempty"`
	// Stage names the step a failed run stopped in, one word from a fixed list
	// (the Stage constants), so a driver that may not keep the error's text (a
	// hosted run's host keeps nothing the run could have written) can still say
	// where it failed. It says where; ExitClass says what: a policy refusal
	// while the declared MCP servers are checked is class policy in stage
	// mcp-servers. Empty on success.
	Stage string `json:"stage,omitempty"`
	// Reason says why, in fixed words, when the step that stopped the run
	// decided it: a code from a closed list and the release's own declared
	// names it concerns, never text (Reason). Absent on success and on a
	// failure no step named.
	Reason *Reason `json:"reason,omitempty"`
	// RefusedInputs names the inputs an input-refused run was refused for,
	// in typed fields (RefusedInput), at most MaxRefusedInputs of them;
	// RefusedInputsMore counts the rest. Absent on every other envelope.
	RefusedInputs     []RefusedInput `json:"refusedInputs,omitempty"`
	RefusedInputsMore int            `json:"refusedInputsMore,omitempty"`
	// RunID names the run (container labels, run dirs).
	RunID string `json:"runId"`
	// Ref and Digest identify the exact release that ran.
	Ref    string `json:"ref"`
	Digest string `json:"digest"`
	// Attestation reports the install-gate outcome the run inherited.
	Attestation Attestation `json:"attestation"`
	// CapabilitiesEnforced names each contract line's mechanism.
	CapabilitiesEnforced map[string]string `json:"capabilities_enforced"`
	// Harness identifies the adapter, image, and model that ran.
	Harness Harness `json:"harness"`
	// Policy names the operator policy file the run enforced: its path,
	// how that path was chosen, and the digest the plan was compiled
	// against. Absent in envelopes from clients that do
	// not say, and in those written before it existed.
	Policy *Policy `json:"policy,omitempty"`
	// Usage is measured from the harness event stream, best-effort where
	// the stream is.
	Usage Usage `json:"usage"`
	// Result is the agent's final output: parsed JSON when the package
	// declared an output schema and the output parsed, else plain text.
	Result json.RawMessage `json:"result"`
	// OutDir is the mounted output folder (reports/, receipts/).
	OutDir string `json:"outDir"`
	// ResultFile is <OutDir>/result.json, this envelope's own record on
	// disk, named so a client need not derive it. Set by Marshal.
	ResultFile string `json:"resultFile,omitempty"`
	// Receipts locates the audit trail.
	Receipts Receipts `json:"receipts"`
	// InstalledChanges names what changed in an installed release a run
	// refused because it no longer matches what was laid down (exit 10,
	// class verify), so a client can show the files and
	// offer the repair without parsing Error. Absent otherwise.
	InstalledChanges *InstalledChanges `json:"installedChanges,omitempty"`
	// Web counts what the built-in Drafter's web tools read and what AI Review
	// withheld, from the run's web ledger (receipts/web.ndjson, which names
	// each address and verdict). Absent for a run without the web tools.
	Web *Web `json:"web,omitempty"`
	// Review is AI Review's record of a run with the review grant: what of
	// the inputs it scanned before the model, and the rubric calls; absent
	// for any other run.
	Review *Review `json:"review,omitempty"`
	// Inference is the Agentry credits session a run paid for its model
	// with (model provider agentry): the registry's own count of the
	// session's requests and tokens and the credits it charged, as it
	// answered when the session ended. Absent for a run on any other
	// provider, and when the session's end was not answered.
	Inference *Inference `json:"inference,omitempty"`
	// PDFs is what export_pdf wrote: the report design every PDF of the run was
	// laid out with, and each PDF in reports/ whose bytes are the ones the
	// tools server recorded, with its form. A reader opens in place only a PDF
	// this names with a matching SHA-256; any other is download-only. Absent
	// for a run that exported none.
	PDFs *PDFs `json:"pdfs,omitempty"`
	// Previews is how many pages the Report Designer's render_preview
	// rendered in the run; absent for any other run.
	Previews int `json:"previews,omitempty"`
	// DocumentPages is how many images of the person's document the
	// Report Designer's document_pages showed the model in the run; absent
	// for any other run.
	DocumentPages int `json:"documentPages,omitempty"`
	// FetchSaves counts the response bodies fetch saved in the scratch folder:
	// those the agent asked for with saveTo and those larger than one tool
	// result. The folder is gone with the run; the ledger it names lists each
	// file, the declared host it came from, its size and its SHA-256. Absent
	// for a run that saved none.
	FetchSaves *FetchSaves `json:"fetchSaves,omitempty"`
	// Deliverables are the files the run was for: the ones the agent marked, or
	// else the runner's pick (Deliverables.Files' Marked says which), each by
	// path under reports/ with the SHA-256 the runner computed once the agent
	// had ended. Only this block names a deliverable; a client checks a file
	// against its digest before it copies, opens or sends it. Absent for a run
	// that failed and for one with nothing to list.
	Deliverables *Deliverables `json:"deliverables,omitempty"`
	// Deliveries records each copy of a deliverable the run itself made (a
	// folder given with --deliver-to), one entry a file. A delivery that failed
	// is recorded and never changes the run's outcome. Absent when the run
	// delivered nothing.
	Deliveries []Delivery `json:"deliveries,omitempty"`
	// Persistent is a persistent agent's segment: which agent and which of
	// its starts this was, whether the conversation continued from the
	// segment before, and the volumes that hold it between segments. Absent
	// for every other run.
	Persistent *Persistent `json:"persistent,omitempty"`
	// Runhost is the remote runhost the run ran on: its name and address as
	// this device knows them, the host key pinned when it was set up, which
	// every connection to it was held to, its CLI's version, and the job's
	// id there. The rest of the envelope is that CLI's own. Absent for a run
	// on this computer.
	Runhost *Runhost `json:"runhost,omitempty"`
	// Managed are the organizations' managed settings the run's plan was
	// compiled under, one entry a document: the organization, the version
	// and the ids of the settings that applied. A setting's value is never
	// recorded. Absent when none applied.
	Managed []Managed `json:"managed,omitempty"`
	// Checklist is a release's one-shot run's checklist as the agent kept
	// it, and the finish checks the runner made: each time the harness
	// answered with steps still open and was started again on its
	// conversation to ask about them. It records the agent's own list, not
	// a check of the work. Absent for a run that keeps no checklist.
	Checklist *Checklist `json:"checklist,omitempty"`
	// Restarts are the times the runner told an autonomous harness to go on
	// after its first tool call, in order, each with its reason and the
	// message the harness was given: a harness that asks before it ends a
	// turn was told on its running process, and any other was started again
	// on its stored conversation. The runner's own harness is asked at most
	// two times for each reason and four in all, and its answer is sent
	// back once more when it does not match the output schema; any other
	// harness at most two times, all reasons together. Absent when there
	// were none.
	Restarts []Restart `json:"restarts,omitempty"`
	// WindDown is how an autonomous run with a time limit was told its
	// time was running out: whether its harness could be told while it
	// worked, when it was told a fifth of the time was left, and when its
	// turn was stopped and it was asked for its answer with no tool call.
	// A run whose harness cannot be told runs to its limit and is stopped
	// there. Absent for a run with no time limit and for a session.
	WindDown *WindDown `json:"windDown,omitempty"`
}

// WindDown is a run's wind-down as its envelope records it. The times are
// RFC 3339, absent for what did not happen.
type WindDown struct {
	Available bool   `json:"available"`
	NoticeAt  string `json:"noticeAt,omitempty"`
	AskedAt   string `json:"askedAt,omitempty"`
}

// The reasons a harness is started again on its conversation.
const (
	RestartFinishCheck   = "finish_check"
	RestartEmptyAnswer   = "empty_answer"
	RestartReasoningOnly = "reasoning_only_answer"
	RestartLoopDetected  = "loop_detected"
	// RestartOverseerReview: the overseer read the run against the task
	// and found it not yet met.
	RestartOverseerReview = "overseer_review"
	// RestartSchemaRepair: the answer did not match the package's output
	// schema, and was sent back once to be corrected.
	RestartSchemaRepair = "schema_repair"
)

// Restart is one time the harness was told to go on with a run it was about
// to end early: why, and the message it was given. A harness that asks
// before it ends a turn is told on the running process; any other is started
// again on its conversation.
type Restart struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// Checklist is the envelope's record of a run's checklist at its end.
type Checklist struct {
	// Ending is "all steps done" (every step the agent listed is marked done
	// or dropped), "no checklist" (the agent kept none), or "finished with N
	// open steps: …" naming them.
	Ending string `json:"ending"`
	// Steps counts the list's steps; Open names those still pending or in
	// progress.
	Steps int      `json:"steps"`
	Open  []string `json:"open,omitempty"`
	// FinishChecks are the runner's asks, in order, at most two.
	FinishChecks []FinishCheck `json:"finishChecks,omitempty"`
}

// FinishCheck is one start of the harness on its conversation to ask about
// open steps: how many were open, and the message it was given.
type FinishCheck struct {
	Open    int    `json:"open"`
	Message string `json:"message"`
}

// Managed is one organization's managed settings document as a receipt
// records it.
type Managed struct {
	Organization string   `json:"organization"`
	Version      int64    `json:"version"`
	Applied      []string `json:"applied,omitempty"`
}

// Runhost is the envelope's record of the remote runhost a run ran on.
type Runhost struct {
	Name               string `json:"name"`
	Host               string `json:"host"`
	HostKeyFingerprint string `json:"hostKeyFingerprint"`
	CLIVersion         string `json:"cliVersion"`
	Job                string `json:"job"`
	// Adapter is the adapter the run was sent with, empty for the policy's
	// default; AdapterAsked is the one the person asked for when a
	// runhost, which runs no host-process harness, ran this one in its
	// place (claude-image for claude).
	Adapter      string `json:"adapter,omitempty"`
	AdapterAsked string `json:"adapterAsked,omitempty"`
	// UnsafeMode says the runhost's own Unsafe Mode setting was on: a
	// release that declares commands ran in Unsafe Mode there.
	UnsafeMode bool `json:"unsafeMode,omitempty"`
}

// Persistent is the envelope's record of one segment of a persistent agent.
type Persistent struct {
	Agent   string `json:"agent"`
	Segment int    `json:"segment"`
	// Resumed says the harness continued the stored conversation; when it
	// did not, ResumeReason says why (a first segment, a store the harness
	// could not load, a harness that cannot continue one) and the runner
	// gave the new conversation the last exchange instead.
	Resumed      bool   `json:"resumed"`
	ResumeReason string `json:"resumeReason,omitempty"`
	// NewConversations are the conversations the segment's running harness
	// started after the one Resumed describes, in order, each with why.
	NewConversations []NewConversation `json:"newConversations,omitempty"`
	Volumes          PersistentVolumes `json:"volumes"`
	// Share is the share folder the segment mounted; empty when the agent
	// had it off.
	Share string `json:"share,omitempty"`
	// Roster is what the agent had for the segment, each entry with its
	// switch and its consent sentence, as every client shows it.
	Roster []RosterEntry `json:"roster,omitempty"`
}

// NewConversation is a conversation a persistent agent's segment started in
// its running harness.
type NewConversation struct {
	ID     string    `json:"id"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// RosterEntry is one entry of a persistent agent's roster as a segment's
// envelope records it.
type RosterEntry struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	GrantedBy string `json:"grantedBy"`
	On        bool   `json:"on"`
	Line      string `json:"line"`
	// State is set for an entry that is on and that the segment was not
	// given, and then overrides On: "installing" for a server the agent's
	// store does not hold yet, "failed" for one that could not be installed
	// or started, "needs-set-up" for an offered server that waits for a
	// stored secret or an account, "needs-sign-in" for a server that signs
	// in by OAuth and had no working connection. The plan's servers are what
	// the segment ran.
	State string `json:"state,omitempty"`
	// Share says a server's switch to see the agent's share folder is on.
	Share bool `json:"share,omitempty"`
	// Sites is the site list of an entry that takes one (a persistent
	// agent's browser), as the person set it; none with Sited set is any
	// public website.
	Sites []string `json:"sites,omitempty"`
	Sited bool     `json:"sited,omitempty"`
}

// PersistentVolumes names a persistent agent's two volumes: the harness's
// conversation store, mounted for every segment, and the one made for the
// agent's files.
type PersistentVolumes struct {
	Session string `json:"session"`
	Data    string `json:"data"`
	// Memory is the agent's memory volume, for an agent that keeps one.
	Memory string `json:"memory,omitempty"`
}

// MaxDeliverables is the most files Deliverables lists.
const MaxDeliverables = 200

// Deliverables is a run's deliverables.
type Deliverables struct {
	Files []Deliverable `json:"files"`
	// Truncated says the run had more than MaxDeliverables files to list and
	// the rest are not named.
	Truncated bool `json:"truncated,omitempty"`
}

// Deliverable is one file the run was for. Path is relative to the output
// folder (reports/…). Title is one line of plain text: the agent's, or the
// file's name. Type is the file name's extension in lower case, without its
// dot, empty when it has none; it says nothing of the bytes. Marked is false
// when the runner chose the file because the agent marked none.
type Deliverable struct {
	Path   string `json:"path"`
	Title  string `json:"title"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
	Type   string `json:"type"`
	Marked bool   `json:"marked"`
}

// The kinds of destination a Delivery names, and how a delivery ended.
const (
	DeliveryKindFolder  = "folder"
	DeliveryKindWebhook = "webhook"
	DeliveryKindS3      = "s3"

	DeliveryDelivered = "delivered"
	// DeliveryRefused: the file was not the one the envelope names, or not a
	// file a delivery may read or make (a changed file, a path outside
	// reports/, a link, a type the system acts on when a folder is viewed).
	// Nothing was left in the destination for it.
	DeliveryRefused = "refused"
	// DeliveryFailed: the file could not be written to the destination.
	DeliveryFailed = "failed"
)

// The closed reasons a Delivery's Error gives, never a system's own text: a
// path or a message could name the person's folders or the agent's words.
const (
	DeliveryErrChanged     = "changed"
	DeliveryErrMissing     = "missing"
	DeliveryErrOutside     = "outside-reports"
	DeliveryErrLink        = "link"
	DeliveryErrUnreadable  = "unreadable"
	DeliveryErrType        = "type"
	DeliveryErrDestination = "destination"
	DeliveryErrWrite       = "write"
	// DeliveryErrNotMarked says a file was written but the system's flag for a
	// download (Mark-of-the-Web, the quarantine attribute) could not be set on
	// it, so a client must not open it in one click.
	DeliveryErrNotMarked = "not-marked"
	// The words a send to a destination adds. TooLarge: a file the webhook's
	// body had no room for, listed in it with its digest and no content, or a
	// file past what a bucket takes as one object.
	// Credential: the destination's secret or header value was missing or not
	// one a request may carry. Address: the destination's host, or the address
	// it resolves to, is not one the step may reach (private, loopback or
	// link-local without "On my network", or a name no proxy admits). TLS: the
	// receiver's certificate was not trusted. Unreachable: nothing answered.
	// Timeout: the receiver did not finish in time. Redirect: the receiver
	// answered with a redirect, which is never followed. Status: the receiver
	// answered with an error status. Step: the delivery step itself failed and
	// left no report.
	DeliveryErrTooLarge    = "too-large"
	DeliveryErrCredential  = "credential"
	DeliveryErrAddress     = "address"
	DeliveryErrTLS         = "tls"
	DeliveryErrUnreachable = "unreachable"
	DeliveryErrTimeout     = "timeout"
	DeliveryErrRedirect    = "redirect"
	DeliveryErrStatus      = "status"
	DeliveryErrStep        = "step"
)

// DeliveryErrors is every word a Delivery's Error may be.
var DeliveryErrors = []string{
	DeliveryErrChanged, DeliveryErrMissing, DeliveryErrOutside, DeliveryErrLink, DeliveryErrUnreadable, DeliveryErrType,
	DeliveryErrDestination, DeliveryErrWrite, DeliveryErrNotMarked, DeliveryErrTooLarge, DeliveryErrCredential,
	DeliveryErrAddress, DeliveryErrTLS, DeliveryErrUnreachable, DeliveryErrTimeout, DeliveryErrRedirect, DeliveryErrStatus,
	DeliveryErrStep,
}

// Delivery is one file's copy or send to a destination, as
// receipts/deliveries.ndjson holds it and the envelope repeats it. For a
// folder, Destination is the folder's absolute path, Object the copy's
// absolute path and Host empty. For a webhook, Destination is the name the
// person saved it under, Host the host and port reached, and Object the
// deliverable's path (or "result" for a run that left no file and sent its
// result alone, whose SHA256 is that of the result as sent, or empty when
// there was none). For a bucket, Host is the service's host and port, and
// Object the object written, <bucket>/<key>. OnMyNetwork says the destination
// was saved with "On my network", so the step was allowed to reach a
// private-network address.
type Delivery struct {
	Destination string `json:"destination"`
	Kind        string `json:"kind"`
	Host        string `json:"host,omitempty"`
	Object      string `json:"object,omitempty"`
	SHA256      string `json:"sha256"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	OnMyNetwork bool   `json:"onMyNetwork,omitempty"`
}

// FetchSaves is a run's count of the bodies fetch saved.
type FetchSaves struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
	// Asked is how many of Files the agent named a path for (saveTo).
	Asked int `json:"asked"`
	// Ledger is the ledger's path in the output folder.
	Ledger string `json:"ledger"`
}

// PDFs is a run's exported PDFs. The block keeps its key "theme" for the
// design, which the site's and the desktop's readers know by that name.
type PDFs struct {
	Theme PDFTheme  `json:"theme"`
	Files []PDFFile `json:"files"`
}

// PDFTheme names a report design (theme document version 3): its name, the
// built-in theme it is based on, its version, the SHA-256 of its canonical
// document (pkg/reportdesign's SHA256, images included), and what chose it.
type PDFTheme struct {
	Name    string `json:"name"`
	BasedOn string `json:"basedOn,omitempty"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	From    string `json:"from,omitempty"`
}

// PDFFile is one exported PDF. Path is relative to the output folder
// (reports/…). Form is the form the agent chose: report, letter or memo.
type PDFFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Pages  int    `json:"pages"`
	Bytes  int64  `json:"bytes"`
	Form   string `json:"form,omitempty"`
	// Logo says the person's logo was drawn in the PDF's title block;
	// the design's SHA-256 covers the logo's bytes.
	Logo bool `json:"logo,omitempty"`
	// Cover is the style of the cover page drawn before the report (band,
	// split, geometric, largeType, framed, plate or custom), or empty when
	// the PDF has none.
	Cover string `json:"cover,omitempty"`
	// CustomCover says what became of the design's custom cover, when it
	// asked for one: "drawn", or "passedOver" when it failed and Cover
	// names the built-in style drawn in its place.
	CustomCover string `json:"customCover,omitempty"`
	// CoverFailure is the kind of failure a passed-over custom cover had
	// (compile, import, altText, pages, title, time, memory or image),
	// never the compiler's text.
	CoverFailure string `json:"coverFailure,omitempty"`
}

// Web is a run's count of the web tools' reads and AI Review's verdicts.
type Web struct {
	// Scan is where the texts were scanned: "registry" (the registry's
	// route, with a hosted job's credential or the token of an operation
	// paid with credits), "jev" (the person's own key) or "unreviewed" (no
	// scan: a persistent agent whose person switched AI Review off).
	Scan string `json:"scan"`
	// Search is where web_search went ("registry", a provider, or "" when
	// it was not granted).
	Search string `json:"search,omitempty"`
	// Pages, SearchResults and RegistryCalls are the texts the tools
	// brought back of each kind; Searches the searches that answered.
	Pages         int `json:"pages"`
	Searches      int `json:"searches"`
	SearchResults int `json:"searchResults"`
	RegistryCalls int `json:"registryCalls"`
	// Read is every text the tools brought back: Pages + SearchResults +
	// RegistryCalls. Each was sent to AI Review before the model.
	Read int `json:"read"`
	// Passed reached the model. Withheld were flagged; NotScanned could not
	// be scanned and were withheld as well.
	Passed     int `json:"passed"`
	Withheld   int `json:"withheld"`
	NotScanned int `json:"notScanned"`
	// Unreviewed are the passed texts AI Review never read, because the
	// person switched it off for the agent.
	Unreviewed int `json:"unreviewed,omitempty"`
	// Refused are calls the tools refused before reading anything: an
	// address that is not public, a spent budget, a type that is not text.
	Refused int `json:"refused"`
	// ScanRequests and ScanInputTokens are what the scans cost the judge,
	// for the record; AI Review is 1 credit an operation.
	ScanRequests    int   `json:"scanRequests"`
	ScanInputTokens int64 `json:"scanInputTokens"`
	// Model and QuestionSet name the judge and what it was asked, when a
	// scan answered.
	Model       string `json:"model,omitempty"`
	QuestionSet string `json:"questionSet,omitempty"`
}

// Inference is a credits session as the registry reported it at its end.
// The tokens are the registry's, taken from the provider's own usage
// figures, so they stand where the harness reported none.
type Inference struct {
	// Session is the registry's id of the session.
	Session string `json:"session"`
	// Model is the model the registry forwarded the run's requests to.
	Model        string `json:"model,omitempty"`
	Requests     int64  `json:"requests"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	// Credits is what the session charged, all settlements together.
	Credits int64 `json:"credits"`
}

// Review counts a review-grant run's ledger (receipts/review.ndjson).
type Review struct {
	// Read is every input file read_input scanned before the model; Passed
	// reached the model, Withheld were flagged and NotScanned could not be
	// scanned (too large, the judge failed), withheld as well.
	Read       int `json:"read"`
	Passed     int `json:"passed"`
	Withheld   int `json:"withheld"`
	NotScanned int `json:"notScanned"`
	// Refused are reads and calls refused before anything was scanned: a
	// file that is not text, a spent budget, no key.
	Refused int `json:"refused"`
	// Reviews are the ai_review calls that answered; Failed those that did
	// not finish, and Findings the rubric questions that scored 2 or more
	// over all of them.
	Reviews  int `json:"reviews"`
	Failed   int `json:"failed"`
	Findings int `json:"findings"`
	// ScanRequests and ScanInputTokens are what the scans and the rubric
	// cost the judge, for the record; AI Review is 1 credit an operation.
	ScanRequests    int   `json:"scanRequests"`
	ScanInputTokens int64 `json:"scanInputTokens"`
	// Model, QuestionSet and RubricHash name the judge and what it was
	// asked, when it answered.
	Model       string `json:"model,omitempty"`
	QuestionSet string `json:"questionSet,omitempty"`
	RubricHash  string `json:"rubricHash,omitempty"`
}

// InstalledChanges is an installed release's difference from what was laid
// down. Paths are relative to the release's own files, as its archive
// carries them.
type InstalledChanges struct {
	Changed []string `json:"changed,omitempty"`
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	// Record is set when install.json or the integrity record itself is
	// what failed.
	Record string `json:"record,omitempty"`
	// Repair is the command that lays the release down again.
	Repair string `json:"repair"`
}

// Attestation is the verify-gate outcome.
type Attestation struct {
	// State is verified | unsigned | local | unscanned | builtin.
	State string `json:"state"`
	// KeyID is the pinned signing key that verified (state verified).
	KeyID string `json:"keyId,omitempty"`
	// Verified is the boolean shorthand clients gate on.
	Verified bool `json:"verified"`
	// Consent names the flag that admitted a release the gate would have
	// refused — `--allow-unsigned` for unsigned and local, `--allow-unscanned`
	// for a version the registry admitted without a scan — so the receipt
	// says not only what the verdict was but who accepted it. Empty for a
	// verified release, which needed none.
	Consent string `json:"consent,omitempty"`
	// Build is, for state builtin, the build of the application that carried
	// the package: a built-in has no registry digest to name its provenance, so
	// the receipt names the binary.
	Build string `json:"build,omitempty"`
}

// Policy is the operator policy a run enforced. Path is the file whose
// bytes SHA256 fingerprints — the digest the run plan records as
// policySha256 — so a reader can tell which file a run obeyed without
// knowing the digest to expect.
type Policy struct {
	Path string `json:"path"`
	// Source is how Path was chosen: PolicySourceDefault (the runner
	// home's policy.yaml), PolicySourceFlag (--policy) or PolicySourceEnv
	// (the runner home relocated by AGENTRY_RUNNER_HOME). An environment
	// variable is inherited silently, where a flag shows in the command,
	// so the receipt says which it was.
	Source string `json:"source"`
	SHA256 string `json:"sha256"`
}

// The policy sources a receipt records (policy.Resolve chooses one).
const (
	PolicySourceDefault = "default"
	PolicySourceFlag    = "flag"
	PolicySourceEnv     = "env"
)

// The consents a receipt records.
const (
	ConsentAllowUnsigned  = "--allow-unsigned"
	ConsentAllowUnscanned = "--allow-unscanned"
)

// Harness identifies what looped the model.
type Harness struct {
	Adapter string `json:"adapter"`
	Image   string `json:"image"`
	// Host is the executable (and version, when known) a host-run
	// harness adapter ran; empty for a container harness.
	Host string `json:"host,omitempty"`
	// ImagePin is how Image was pinned: "digest sha256:…" for a published
	// image, "artifact sha256:…" for one built on the machine from its
	// vendor's artifact, or "tag (not pinned: …)". Empty for a host harness.
	ImagePin string `json:"imagePin,omitempty"`
	// CredentialKind is the kind of credential that paid for the model:
	// api, subscription, or a model sign-in's kind (chatgpt-plan,
	// claude-signin, copilot-signin). A word of that closed list, never an
	// account or a token.
	CredentialKind string `json:"credentialKind,omitempty"`
	Model          string `json:"model"`
	// SavedModel is the saved model the run was on: its id and the
	// person's name for it, beside the provider and model id Model names.
	// Empty in envelopes of runs on a policy with no saved model.
	SavedModel *SavedModel `json:"savedModel,omitempty"`
	// Mode is the run mode (autonomous or interactive); empty in
	// envelopes written before run modes existed.
	Mode string `json:"mode,omitempty"`
}

// SavedModel names the saved model a run was on. Never a credential.
type SavedModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Usage is the measured cost of the run.
type Usage struct {
	// InputTokens is the input the model's server processed over the run's
	// requests, whether it read it fresh, read it from its cache or wrote
	// it to its cache: Docker Agent, Codex and the Agentry harness count
	// all three. The adapters that drive Claude Code are the exception:
	// their figure is the fresh input alone, without what was read from or
	// written to the cache. Any other harness's figure is what that
	// harness reports as its input.
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
	// CachedInputTokens is the part of InputTokens the model's server read
	// from its cache, so the cached share of the input is this over
	// InputTokens. It is present, zero included, once the harness has
	// reported the count for a request, and absent when the harness or the
	// model's server says nothing of the cache: absent is not zero. It
	// adds up what was stated: a request whose server said nothing of its
	// cache adds to InputTokens and nothing here, so the share is then the
	// least that was read from the cache.
	CachedInputTokens *int64 `json:"cachedInputTokens,omitempty"`
	// CacheWriteInputTokens is the part of InputTokens the model's server
	// wrote to its cache. Absent when none was reported.
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens,omitempty"`
	// TotalTokens is set when the harness reports context tokens without an
	// input/output split (docker-agent's ACP usage_update); input and output
	// are then zero, not estimates.
	TotalTokens int64   `json:"totalTokens,omitempty"`
	CostUSD     float64 `json:"costUsd"`
	WallMS      int64   `json:"wallMs"`
	// Turns counts tool-call events (the --max-turns meter).
	Turns int `json:"turns"`
	// CallsByTool is Turns by the name the model called a tool by, whether
	// or not the run had such a tool: a call to none is a turn, and its
	// result one of ToolErrors. A name that is not shaped like a tool's or
	// is longer than MaxToolNameLen, and any past MaxToolNames different
	// ones, is counted under OtherTools. Absent when no call named its
	// tool.
	CallsByTool map[string]int `json:"callsByTool,omitempty"`
	// ToolErrors counts the tool results that were errors: a tool's own
	// failure, a refusal, a call that was not run. It is present, zero
	// included, once the harness has reported a tool's result, and absent
	// when it reported none: absent is not zero.
	ToolErrors *int `json:"toolErrors,omitempty"`
	// PeakContextTokens is the largest the conversation was, in tokens, as
	// a model request's input. Absent when the harness does not say how
	// large the conversation is.
	PeakContextTokens int64 `json:"peakContextTokens,omitempty"`
	// UserTurns counts the user's messages in an interactive session.
	UserTurns int `json:"userTurns,omitempty"`
	// The four counts below say what the harness did to carry the
	// conversation on, in a one-shot run, an interactive session and a
	// persistent agent's segment alike. Each is counted from the harness's
	// own events, so a harness that does not report one leaves it out.

	// LoopNudges counts the times the harness told the model to stop
	// repeating the same tool call and reach its goal another way. Each is
	// a streak of identical calls the run went on from. Absent when none.
	LoopNudges int `json:"loopNudges,omitempty"`
	// LengthRecoveries counts the answers the harness took out of the
	// conversation because the model's output limit cut them off, by what
	// was cut. The run went on from each. Absent when none.
	LengthRecoveries LengthRecoveries `json:"lengthRecoveries,omitzero"`
	// ResultClears counts the times the harness replaced old tool results
	// in the conversation with placeholders, after the model server's cache
	// of it had expired. One clear may replace several results. Absent
	// when none.
	ResultClears int `json:"resultClears,omitempty"`
	// Compactions counts the times the harness replaced the conversation
	// with a summary of it, by why. Absent when none.
	Compactions Compactions `json:"compactions,omitzero"`
	// Overseer is the second model's share of the run: its requests, tokens
	// and cost, which the run's own totals include, and how many times it
	// was asked for each thing. Absent when the run had no overseer, or it
	// was never asked.
	Overseer OverseerUsage `json:"overseer,omitzero"`
}

// OverseerUsage is what the overseer, the second model of the Agentry
// harness, was asked and what that cost. The run's usage totals count its
// tokens and cost too: this is the part of them that was its.
type OverseerUsage struct {
	// Requests counts its model requests.
	Requests int `json:"requests"`
	// InputTokens and OutputTokens are its requests' tokens, the input
	// cached or not. CachedInputTokens is the part of InputTokens its
	// model's server read from its cache and CacheWriteInputTokens the
	// part it wrote to it, as Usage's are of the whole run's; a request
	// whose server said nothing of its cache adds to InputTokens and to
	// neither. The run's own figures hold these too.
	InputTokens           int64 `json:"inputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	CachedInputTokens     int64 `json:"cachedInputTokens,omitempty"`
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens,omitempty"`
	// CostUSD is what its requests cost at its model's prices; absent when
	// the policy gave none.
	CostUSD float64 `json:"costUsd,omitempty"`
	// Summaries counts the summaries it wrote for the run's model to
	// carry on from, and Views the summaries it made of its own view.
	Summaries int `json:"summaries,omitempty"`
	Views     int `json:"views,omitempty"`
	// Checks counts its periodic checks of the run, and Guidance the times
	// it sent the run's model guidance.
	Checks   int `json:"checks,omitempty"`
	Guidance int `json:"guidance,omitempty"`
	// Rungs counts the loop messages it worded, and Readings the times it
	// read the run against the task at the end of a turn: NotYet the ones
	// that sent the run on, Unmet the ones that found the task cannot be
	// met, UnmetReason being its words for the latest.
	Rungs       int    `json:"rungs,omitempty"`
	Readings    int    `json:"readings,omitempty"`
	NotYet      int    `json:"notYet,omitempty"`
	Unmet       int    `json:"unmet,omitempty"`
	UnmetReason string `json:"unmetReason,omitempty"`
	// Failed counts the times it could not be had for what it was asked,
	// and the run's model did the work.
	Failed int `json:"failed,omitempty"`
}

// Add counts one request of the overseer's, asked for what: "summary" or
// "own", the harness's words for it. cached and written are what its server
// read from and wrote to its cache, counted when cacheReported.
func (o *OverseerUsage) Add(what string, in, out, cached, written int64, cacheReported bool, cost float64) {
	o.Requests++
	o.InputTokens += in
	o.OutputTokens += out
	if cacheReported {
		o.CachedInputTokens += cached
		o.CacheWriteInputTokens += written
	}
	o.CostUSD = max(o.CostUSD, cost)
	switch what {
	case "summary":
		o.Summaries++
	case "own":
		o.Views++
	case "check":
		o.Checks++
	case "rung":
		o.Rungs++
	case "ending":
		o.Readings++
	}
}

// Plus is the two shares together.
func (o OverseerUsage) Plus(p OverseerUsage) OverseerUsage {
	return OverseerUsage{Requests: o.Requests + p.Requests, InputTokens: o.InputTokens + p.InputTokens, OutputTokens: o.OutputTokens + p.OutputTokens,
		CachedInputTokens: o.CachedInputTokens + p.CachedInputTokens, CacheWriteInputTokens: o.CacheWriteInputTokens + p.CacheWriteInputTokens,
		CostUSD: o.CostUSD + p.CostUSD, Summaries: o.Summaries + p.Summaries, Views: o.Views + p.Views, Checks: o.Checks + p.Checks, Guidance: o.Guidance + p.Guidance,
		Rungs: o.Rungs + p.Rungs, Readings: o.Readings + p.Readings, NotYet: o.NotYet + p.NotYet, Unmet: o.Unmet + p.Unmet,
		UnmetReason: cmpOr(p.UnmetReason, o.UnmetReason), Failed: o.Failed + p.Failed}
}

// MaxToolNames is the most different tools CallsByTool counts by name. The
// key OtherTools is one more.
const MaxToolNames = 128

// MaxToolNameLen is the longest name, in bytes, CallsByTool counts a tool
// under.
const MaxToolNameLen = 128

// OtherTools is the key CallsByTool counts every other call under.
const OtherTools = "(other)"

// ToolKey is the key CallsByTool counts a call to name under, given the
// keys it already holds: the name itself when it is shaped like a tool's
// and there is room for it, OtherTools otherwise. A model can ask for a
// tool by any text at all, and the envelope keeps none of that.
func ToolKey(name string, have map[string]int) string {
	if _, ok := have[name]; ok && name != "" {
		return name
	}
	named := len(have)
	if _, ok := have[OtherTools]; ok {
		named--
	}
	if len(name) == 0 || len(name) > MaxToolNameLen || named >= MaxToolNames {
		return OtherTools
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !letter && (i == 0 || c != '_' && c != '-' && c != '.' && c != ':' && c != '/') {
			return OtherTools
		}
	}
	return name
}

// AddFigures is u with o's counts of tools, of the conversation's size and
// of the model server's cache added to its own, for two parts of one run:
// the counts add up, the conversation's largest size is the larger of the
// two, and a figure neither part reported stays unreported. Nothing else of
// u changes, and what is returned shares no map with u or o.
func (u Usage) AddFigures(o Usage) Usage {
	if len(u.CallsByTool)+len(o.CallsByTool) > 0 {
		calls := make(map[string]int, len(u.CallsByTool)+len(o.CallsByTool))
		for _, part := range []map[string]int{u.CallsByTool, o.CallsByTool} {
			// In the names' order, so that which of them are kept past
			// MaxToolNames is the same every time.
			for _, name := range slices.Sorted(maps.Keys(part)) {
				calls[ToolKey(name, calls)] += part[name]
			}
		}
		u.CallsByTool = calls
	}
	u.ToolErrors = addReported(u.ToolErrors, o.ToolErrors)
	u.PeakContextTokens = max(u.PeakContextTokens, o.PeakContextTokens)
	u.CachedInputTokens = addReported(u.CachedInputTokens, o.CachedInputTokens)
	u.CacheWriteInputTokens += o.CacheWriteInputTokens
	return u
}

// addReported adds two counts of which either may be unreported: nil when
// both are, and otherwise a new count of what was reported.
func addReported[N int | int64](a, b *N) *N {
	if a == nil && b == nil {
		return nil
	}
	var n N
	if a != nil {
		n += *a
	}
	if b != nil {
		n += *b
	}
	return &n
}

// Compactions counts the summaries that replaced a conversation, by reason:
// the conversation neared the model's window or the size it is held to
// (Threshold), the model's server refused it as too long (Overflow), the
// runner asked the harness for one (Request), as it does for a persistent
// agent's conversation, or the model kept repeating calls after it was told
// (Loop). All but Request are the harness's own.
type Compactions struct {
	Threshold int `json:"threshold,omitempty"`
	Overflow  int `json:"overflow,omitempty"`
	Request   int `json:"request,omitempty"`
	Loop      int `json:"loop,omitempty"`
}

// Add counts one compaction made for reason: "overflow", "request", "loop",
// or the threshold for anything else.
func (c *Compactions) Add(reason string) {
	switch reason {
	case "overflow":
		c.Overflow++
	case "request":
		c.Request++
	case "loop":
		c.Loop++
	default:
		c.Threshold++
	}
}

// Plus is the two counts together.
func (c Compactions) Plus(o Compactions) Compactions {
	return Compactions{Threshold: c.Threshold + o.Threshold, Overflow: c.Overflow + o.Overflow, Request: c.Request + o.Request, Loop: c.Loop + o.Loop}
}

// Total is how many compactions there were.
func (c Compactions) Total() int { return c.Threshold + c.Overflow + c.Request + c.Loop }

// LengthRecoveries counts cut-off answers by what the output limit cut: an
// answer's text, reasoning with no reply yet, or a tool call, which was not
// run.
type LengthRecoveries struct {
	Answer    int `json:"answer,omitempty"`
	Reasoning int `json:"reasoning,omitempty"`
	ToolCall  int `json:"toolCall,omitempty"`
}

// Add counts one recovery of what was cut: "reasoning", "tool call", or an
// answer for anything else.
func (l *LengthRecoveries) Add(what string) {
	switch what {
	case "reasoning":
		l.Reasoning++
	case "tool call":
		l.ToolCall++
	default:
		l.Answer++
	}
}

// Plus is the two counts together.
func (l LengthRecoveries) Plus(o LengthRecoveries) LengthRecoveries {
	return LengthRecoveries{Answer: l.Answer + o.Answer, Reasoning: l.Reasoning + o.Reasoning, ToolCall: l.ToolCall + o.ToolCall}
}

// Total is how many recoveries there were.
func (l LengthRecoveries) Total() int { return l.Answer + l.Reasoning + l.ToolCall }

// Total is the run's token count as a meter should read it: the harness's
// own total where it reports one, otherwise input plus output. The two
// shapes are exclusive — a harness that splits input and output leaves
// TotalTokens zero, and one that reports only context tokens leaves the
// split zero — so this is the single rule for anything counting a run's
// tokens, live or at settlement.
func (u Usage) Total() int64 {
	if u.TotalTokens > 0 {
		return u.TotalTokens
	}
	return u.InputTokens + u.OutputTokens
}

// Receipts locates the audit artifacts.
type Receipts struct {
	// Dir is <out>/receipts.
	Dir string `json:"dir"`
	// RunPlanSHA256 is the plan hash — the receipt's link back to
	// exactly what was compiled and enforced.
	RunPlanSHA256 string `json:"runPlanSha256"`
}

// TextResult wraps plain text as the Result field's JSON.
func TextResult(s string) json.RawMessage {
	b, err := json.Marshal(s)
	if err != nil {
		// Marshaling a string cannot fail; keep the signature honest.
		return json.RawMessage(`""`)
	}
	return b
}

// The steps of a run as Stage names them, in about the order a run meets them:
// the policy read; the release verified and installed; its manifest read, the
// adapter chosen and the plan compiled (compile); its capabilities consented
// to; the declared MCP servers checked, resolved and installed (mcp-servers, on
// both sides of the compile); the images installed; the profile loaded; the
// intake answered; the run's directories and secrets prepared; the proxy,
// gateway and probe started; the agent run; and its output checked. A draft
// adds one step after the policy: its description read by AI Review, which
// stops the Drafter before anything else runs when it does not pass.
const (
	StagePolicy      = "policy"
	StageDescription = "description"
	StageVerify      = "verify"
	StageConsent     = "consent"
	StageMCPServers  = "mcp-servers"
	StageCompile     = "compile"
	StageImages      = "images"
	StageProfile     = "profile"
	StageIntake      = "intake"
	StagePrepare     = "prepare"
	StageInfra       = "infra"
	StageAgent       = "agent"
	StageOutput      = "output"
)

// Marshal renders the envelope for stdout and result.json, deriving the
// exit class name and the result file's path from what is already set.
func (e *Envelope) Marshal() ([]byte, error) {
	class := ExitClassOf(e.ExitCode)
	e.ExitClass, e.ExitClassMeaning, e.RetryLikelyHelps = class.Name, class.Meaning, class.RetryLikelyHelps
	if e.OutDir != "" {
		e.ResultFile = filepath.Join(e.OutDir, "result.json")
	}
	b, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal envelope: %w", err)
	}
	return append(b, '\n'), nil
}

// Write stores the envelope as <outDir>/result.json.
func (e *Envelope) Write(outDir string) error {
	b, err := e.Marshal()
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "result.json"), b, 0o644); err != nil { //nolint:gosec // the run's own output folder
		return fmt.Errorf("write result.json: %w", err)
	}
	return nil
}

// cmpOr is a, or b when a is empty.
func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
