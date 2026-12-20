// Package adapter defines the harness adapter interface and its registry.
// The harness ecosystem moves fast; the runner's value is the
// contract-to-enforcement compiler, not the model loop, so harnesses sit
// behind the smallest interface that lets the engine stay harness-agnostic:
// compile definition files + describe the agent container, then normalize
// the event stream.
package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/blaktron/agentry-cli/pkg/runner/modelkey"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry/pkg/manifest"
)

// Input is everything an adapter may use to compile harness files. Note
// what is absent: secret values, host paths, run ids — adapters compile
// deterministic plan content only.
type Input struct {
	// Mode is the run mode the plan is compiled for (autonomous or
	// interactive); it selects the harness argv and the Session block and
	// changes nothing else.
	Mode manifest.Mode
	// Instruction is the fully rendered system instruction: the System
	// Prompt, then the package's instruction body.
	Instruction string
	// Summary is the manifest one-liner (harness description fields).
	Summary string
	// Model is the operator's model policy.
	Model policy.Model
	// HarnessImage is the pinned harness container image.
	HarnessImage string
	// GatewayURL is the MCP endpoint on the run network.
	GatewayURL string
	// SchemaJSON is the optional output.schema.json content.
	SchemaJSON []byte
	// Harness is the operator policy's block for THIS adapter
	// (harness.<name>), the configuration an adapter that drives the
	// person's own installation of a harness needs: which executable, and —
	// because such a harness speaks its own protocol to its own endpoint —
	// which model and credential variable it is given. Zero for a
	// containerised harness.
	Harness policy.HarnessPolicy
	// UnchangedTools are tools beyond the input tools whose results reach
	// the model unchanged, past a harness's own scrub of tool output: the
	// host link's, where the release declares a target host. Empty for
	// every other plan.
	UnchangedTools []string
	// BrowserTools are the browser server's tools when the plan has one: a
	// harness that keeps only the newest of their results reads them here.
	// Empty without a browser.
	BrowserTools []string
	// Persistent says the plan is a persistent agent's: its harness keeps
	// the conversation on the session store, where the agent's next
	// segment continues it. Mode is then interactive.
	Persistent bool
	// Endpoint is what the endpoint check found the model's server does,
	// for the adapters that follow it; nil for none.
	Endpoint *spec.EndpointSpec
	// Overseer is the model the Agentry harness runs beside the run's own to
	// read the whole conversation, nil for none. Only that adapter takes
	// one; the others ignore it.
	Overseer *policy.Model
	// OverseerPolicy is the overseer's settings: which occasions are on and
	// how often it checks. Nil takes them all on.
	OverseerPolicy *policy.OverseerPolicy
}

// Result is what an adapter compiles.
type Result struct {
	// Files are harness-native definition files, written by the compiler
	// under plan/harness/ and mounted read-only at spec.PlanMount.
	Files map[string][]byte
	// Session is the interactive drive (Input.Mode interactive); nil for
	// an autonomous plan.
	Session *spec.SessionSpec
	// Agent is the agent container to run.
	Agent spec.ContainerSpec
	// Host runs the harness on this machine from the person's own
	// installation instead of Agent.
	Host *spec.HostProcessSpec
	// Model is the provider/model string for receipts.
	Model string
	// ResultKind is "json" when SchemaJSON was wired, else "text".
	ResultKind string
	// OneTurn, on an autonomous plan, is the session protocol the run is
	// driven by as one turn (spec.HarnessSpec.OneTurn); the adapter's
	// Session is its driver. Nil when the harness prints its events.
	OneTurn *spec.SessionSpec
	// Resume, on an autonomous plan, is the harness's resumable conversation
	// (spec.HarnessSpec.Resume); the adapter mounts its store in Agent. Nil
	// for a harness that keeps none.
	Resume *spec.ResumeSpec
	// ModelSignIn is how the harness reads the model sign-in the policy
	// names (policy.IsModelSignIn of its key kind): its kind, its delivery
	// and the container path the harness reads it at. The compiler adds
	// the mount itself (invariant I4) and refuses the plan when the policy
	// names a sign-in and the adapter returned none. Nil for a key.
	ModelSignIn *spec.ModelSignInSpec
}

// EventKind classifies normalized harness events.
type EventKind string

// Event kinds. Parsed best-effort: harness NDJSON schemas are not stable
// contracts, so adapters map what they recognize and pass the rest through
// as Other; receipts keep every raw line regardless.
const (
	// EventToolCall counts against --max-turns (exit 16). Text and Tool
	// both name the tool; CallID is the harness's id for the call.
	EventToolCall EventKind = "tool_call"
	// EventToolResult is a tool's answer to a call: CallID names the call
	// it answers, Tool the tool where the harness says it, Failed whether
	// the tool reported an error, and Text the text it returned. It is an
	// observation, never a turn: it counts against no budget and is never
	// the run's result.
	EventToolResult EventKind = "tool_result"
	// EventAssistantText carries assistant output text; the engine keeps
	// the last one as the result.
	EventAssistantText EventKind = "assistant_text"
	// EventUsage carries token/cost accounting.
	EventUsage EventKind = "usage"
	// EventError carries a harness-reported error.
	EventError EventKind = "error"
	// EventPermissionGranted records an in-harness permission request the
	// runner allowed: the tool is one the gateway serves, so the policy
	// already bounds it (interactive sessions).
	EventPermissionGranted EventKind = "permission_granted"
	// EventPermissionDenied records an in-harness permission request the
	// runner refused: a tool outside the gateway's catalog, which should
	// never occur (interactive sessions).
	EventPermissionDenied EventKind = "permission_denied"
	// EventPlanLimit says the person's plan refused the run's model calls
	// for its usage limit (invariant I9): the engine ends the run with the
	// plan-limit outcome, never retries it and never reports it as success.
	// Text is the vendor's own words, ResetsAt when it said when the limit
	// lifts (zero otherwise: no reset time is invented).
	EventPlanLimit EventKind = "plan_limit"
	// EventOrgPolicy says a policy of the person's organization or
	// enterprise at the vendor refused the run: the engine ends the run
	// with that policy named, never retries it and never reports it as
	// success. Policy is which, a word of receipt's closed list
	// (receipt.OrgPolicy*); Text the vendor's words.
	EventOrgPolicy EventKind = "org_policy"
	// EventOutOfCredits says the model's provider refused the run's calls
	// because the account that pays has no credits left: an HTTP 402, or
	// the provider's own words for it. The engine ends the run with the
	// out-of-credits outcome and the provider's reason, never retried,
	// never a success. Text is the provider's words.
	EventOutOfCredits EventKind = "out_of_credits"
	// EventReasoning marks a chunk of the model's reasoning stream. It
	// carries no text: reasoning is never the result. What the model
	// reasoned is in the event's raw line, which the run's event receipt
	// keeps masked like every other line. The engine notes only that the
	// model's last output was reasoning, to name why a schema-checked run
	// has no answer.
	EventReasoning EventKind = "reasoning"
	// EventLoopNudge says the harness saw the model make the same tool call
	// with the same arguments several times in a row and told it to reach
	// its goal another way, instead of ending the run. The run goes on; the
	// engine counts these in the receipt's usage. Text is the harness's
	// words, which never quote the call's arguments.
	EventLoopNudge EventKind = "loop_nudge"
	// EventLengthRecovery says the harness took an answer the output limit
	// cut off out of the conversation, told the model why, and went on. The
	// cut text was already streamed as assistant text and is not the
	// result. Text is what was cut: "answer", "reasoning" or "tool call".
	EventLengthRecovery EventKind = "length_recovery"
	// EventAnswerCut says the harness's last answer ended at the output
	// limit, so the run has no complete answer. The engine ends the run on
	// it and does not start the harness again.
	EventAnswerCut EventKind = "answer_cut"
	// EventEmptyAnswer says the harness reported that the model's last
	// turn ended after its tool calls with no reply, or with reasoning
	// only. Text is the harness's words.
	EventEmptyAnswer EventKind = "empty_answer"
	// EventResultsCleared says the harness replaced old tool results in the
	// conversation with placeholders, to send the model less. Text is why.
	// The engine counts these in the receipt's usage.
	EventResultsCleared EventKind = "results_cleared"
	// EventCompaction says the harness replaced the conversation with a
	// summary of it. Text is why: "threshold" when it neared the model's
	// window, "overflow" when the model's server refused it as too long,
	// "request" when the runner asked for it. The engine counts these in
	// the receipt's usage, by reason.
	EventCompaction EventKind = "compaction"
	// EventCompactionFailed says the harness could not replace the
	// conversation with a summary and left it as it was. Text is why a
	// summary was wanted, one of the reasons EventCompaction gives.
	EventCompactionFailed EventKind = "compaction_failed"
	// EventOverseerFailed says the overseer could not be had for what it
	// was asked and the run's model did it. Text is why.
	EventOverseerFailed EventKind = "overseer_failed"
	// EventOverseerNote says the overseer checked the run: Text is what it
	// said to the run's model, or that it found the run on track. It counts
	// in the envelope with the overseer's requests.
	EventOverseerNote EventKind = "overseer_note"
	// EventCommandRefused says the harness did not take a command the
	// runner wrote to it, as things stood (a prompt during a turn, an
	// answer to nothing asked). Its session goes on. Text is the harness's
	// words.
	EventCommandRefused EventKind = "command_refused"
	// EventEmptyReply says a reply of the model held no text and no call,
	// and the harness asks the model again. It is not EventEmptyAnswer:
	// the turn goes on, and the engine has nothing to answer. Text is the
	// harness's words.
	EventEmptyReply EventKind = "empty_reply"
	// EventStopReason says the model's server ended a reply for a reason
	// the harness does not know. The turn's end that follows carries the
	// failure. Text is the harness's words, with the server's own.
	EventStopReason EventKind = "stop_reason"
	// EventFirstByteSlow says a model request waited far longer for the
	// first byte of its reply than the requests before it, though it began
	// as the one before it did: the server is likely reading the whole
	// conversation again. Nothing in the turn changes for it. Text is the
	// harness's words.
	EventFirstByteSlow EventKind = "first_byte_slow"
	// EventEffortNotSent says the model is not sent the reasoning effort
	// the run's policy named, because it takes no such level. Text says
	// what it is sent instead.
	EventEffortNotSent EventKind = "effort_not_sent"
	// EventAnswerShapeNotSent says the run's answer is not asked for in
	// its output schema's shape by the provider's structured output: the
	// provider cannot take the schema, or its server refused a request
	// that carried it or strict tools. The answer is still checked.
	EventAnswerShapeNotSent EventKind = "answer_shape_not_sent"
	// EventToolsChanged says the tool gateway's list of tools changed
	// during the run, and the model is offered the new list from its next
	// request. Text is the harness's words, naming the tools added and
	// removed.
	EventToolsChanged EventKind = "tools_changed"
	// EventModelFallback says the model declined a request and its
	// provider sent the request on to another model, which answered in its
	// place. Text is the harness's words, naming both models and what the
	// provider named for the decline.
	EventModelFallback EventKind = "model_fallback"
	// EventModelRefused says the model's provider refused the turn's
	// reply, which ends it. Text is the category the provider named, in the
	// envelope's closed list (receipt.RefusalCategories); empty when it
	// named none.
	EventModelRefused EventKind = "model_refused"
	// EventSteered says the harness put the messages it was handed during
	// a turn into the conversation, at this point of the turn.
	EventSteered EventKind = "steered"
	// EventModelRetry says a model request failed and the harness is
	// sending it again. Whatever the failed attempt streamed is part of no
	// message. Text is the harness's words.
	EventModelRetry EventKind = "model_retry"
	// EventTurnEnding says the model answered with no call left to run and
	// the harness asks, before the turn ends, whether the runner has more
	// for it (a Gated adapter). The harness waits for the answer.
	EventTurnEnding EventKind = "turn_ending"
	// EventTurnStopped says the runner stopped the turn under way (a
	// WindsDown adapter): what the model had written of it is no answer.
	EventTurnStopped EventKind = "turn_stopped"
	// EventOther is an unrecognized-but-valid harness event.
	EventOther EventKind = "other"
)

// Event is one normalized harness event.
type Event struct {
	Kind EventKind
	// Text is the assistant text (EventAssistantText), the error message
	// (EventError), the tool's name (EventToolCall) or the text it
	// returned (EventToolResult).
	Text string
	// Tool is the tool's name on EventToolCall, and on EventToolResult
	// when the harness repeats it with the answer; a harness that does
	// not leaves the pairing to CallID.
	Tool string
	// CallID is the harness's id for a tool call, on EventToolCall and on
	// the EventToolResult that answers it; "" when the harness gives none.
	CallID string
	// Failed marks an EventToolResult whose tool reported an error.
	Failed bool
	// Redacted marks an EventToolResult whose content held an embedded
	// resource, which Text leaves out: the tool server answers with one
	// when the content is the person's own input. The receipts keep it.
	Redacted bool
	// Delta marks Text as one streamed chunk of the current assistant
	// message rather than a whole message: the engine concatenates deltas
	// until a tool call or usage event ends the message.
	Delta bool
	// Role is set on EventUsage when the request was not the run's model's:
	// "overseer" for the Agentry harness's second model. Such a request
	// counts in the run's tokens and cost and in the overseer's share of
	// them, and says nothing of the size of the run's conversation.
	// RoleCostUSD is then what that role's requests have cost so far, and
	// Text what it was asked for.
	Role        string
	RoleCostUSD float64
	// Verdict is, on EventOverseerNote, the overseer's reading of the run
	// against the task at the end of a turn (met, not_yet, cannot_be_met),
	// with Text its reason; empty for any other note.
	Verdict string
	// Guided is set on EventOverseerNote when the overseer sent the run's
	// model guidance.
	Guided bool
	// InputTokens/OutputTokens/CostUSD are set on EventUsage.
	InputTokens  int64
	OutputTokens int64
	CostUSD      float64
	// CachedInputTokens and CacheWriteInputTokens are set on EventUsage by
	// a harness that says how much of the request's input the model's
	// server read from its cache and wrote to it. Both are parts of
	// InputTokens. CacheReported says the harness gave the count read from
	// the cache, so zero is a count; without it nothing is known of the
	// cache, and the two are zero for that reason alone.
	CachedInputTokens     int64
	CacheWriteInputTokens int64
	CacheReported         bool
	// Model is set on EventUsage by a harness that names the model that
	// answered the request, as the model's server named it.
	Model string
	// Started, FirstByte and Ended are set on EventUsage by a harness that
	// times its model requests: when the request was sent, when the first
	// byte of its reply was read and when the reply was whole. A zero time
	// was not reported.
	Started, FirstByte, Ended time.Time
	// Duration is set on EventToolResult, with Timed, by a harness that
	// says how long the tool took to answer. Without Timed it was not
	// reported, and a Duration of zero says nothing.
	Duration time.Duration
	Timed    bool
	// TotalTokens is set on EventUsage by a harness that reports context
	// tokens without an input/output split: docker-agent's ACP
	// `usage_update` carries a cumulative `used`, and the driver emits the
	// delta since the previous update. Input and output stay zero then —
	// unknown, not guessed.
	TotalTokens int64
	// ContextTokens and ContextLimit are set on EventUsage by a harness
	// that says how large the conversation now is: the latest model
	// request's input, cached tokens included, and the model's window as
	// the harness knows it. Zero is unknown. A persistent agent compacts
	// its conversation by them.
	ContextTokens int64
	ContextLimit  int64
	// ContextCompacted is set on EventUsage when the harness has just
	// compacted the conversation itself: ContextTokens is then its size
	// after, and zero says the harness did not tell it, so the size known
	// before is no longer true either.
	ContextCompacted bool
	// ResetsAt is set on EventPlanLimit when the harness said when the
	// plan's limit lifts.
	ResetsAt time.Time
	// Policy is set on EventOrgPolicy: which policy refused the run.
	Policy string
	// Raw is the original line for receipts.
	Raw json.RawMessage
}

// ToolExcerptMax is the most bytes of a tool's output a live run's driver
// is handed (engine.Params.OnEvent). The receipts keep the whole raw line;
// the live event is for following a run as it happens, where a tool that
// returns a whole file must not flood the reader.
const ToolExcerptMax = 2048

// toolExcerptCut marks an excerpt that was cut at ToolExcerptMax.
const toolExcerptCut = "\n[\u2026 cut]"

// ToolExcerpt is the first ToolExcerptMax bytes of a tool's output, cut at
// a character boundary and marked as cut when it is longer, with
// surrounding whitespace trimmed. Cut only text that is already masked:
// a secret the cut splits no longer matches the value it would be masked
// by.
func ToolExcerpt(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= ToolExcerptMax {
		return s
	}
	cut := ToolExcerptMax
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRightFunc(s[:cut], unicode.IsSpace) + toolExcerptCut
}

// textBlock is a content block that may carry text, in the shape MCP and
// the harnesses that follow it share.
type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// joinText is the text of a list of content blocks, one block per line,
// and whether one of them was an embedded resource, whose text is left
// out. Images and other blocks carry no text and are left to the receipts.
func joinText(blocks []textBlock) (text string, redacted bool) {
	var parts []string
	for _, b := range blocks {
		switch {
		case b.Type == "text" && b.Text != "":
			parts = append(parts, b.Text)
		case b.Type == "resource":
			redacted = true
		}
	}
	return strings.Join(parts, "\n"), redacted
}

// Adapter compiles a run plan's harness half and interprets its output.
type Adapter interface {
	// Name is the registry key (--adapter flag value).
	Name() string
	// Compile renders harness definition files and the agent container.
	Compile(in Input) (Result, error)
	// Events parses one harness stdout line into normalized events. A
	// non-JSON or unrecognized line yields a single EventOther/EventAssistantText
	// per the adapter's judgment; never an error — parsing must not kill
	// a run the harness thinks is fine.
	Events(line []byte) []Event
	// Session returns the driver for an interactive session over the
	// harness container's attached stdio. Adapters without an interactive
	// transport return ErrNotSupported.
	Session(ctx context.Context, rw io.ReadWriteCloser, opts SessionOptions) (SessionDriver, error)
}

// SessionOptions is what the engine tells a driver about the run it will
// drive.
type SessionOptions struct {
	// GatewayTools are the tool names the run's gateway serves — the run's
	// own grant: the plan's `tools`, bounded by policy at compile, plus the
	// knowledge and voice tools a run-time attachment adds, plus every tool
	// the gateway lists to the session's probe, which is how a declared MCP
	// server's tools are known. A harness permission request for one of
	// them is granted; anything else is denied (under ACP the client is the
	// permission authority for every tool call, and a denial does not reach
	// the model as a refused tool result — docker-agent fails the whole
	// turn).
	GatewayTools []string
	// ModelSignIn says the run is paid by a model sign-in: a 429 from the
	// model is then the plan's limit (EventPlanLimit), not a rate limit to
	// wait out (invariant I9).
	ModelSignIn bool
	// Resumable asks for a conversation the driver can carry over to a new
	// harness process (spec.SessionSpec.RestartOnRenewal): the engine may
	// end the harness between turns and hand the driver a new one (Resumer).
	Resumable bool
	// SignInToken is the run's model sign-in for a harness that asks its
	// driver for a token (spec.ModelSignInCallback): the token to hand it,
	// renewed first when refresh is set or the one held is near its end.
	// Nil when the run hands its sign-in no such way.
	SignInToken func(ctx context.Context, refresh bool) (SignInToken, error)
	// GatewayToken is the run's bearer for its gateway, for a driver that
	// tells its harness the gateway's MCP server over the session itself
	// rather than through a plan file that names the variable.
	GatewayToken string
	// HarnessFile reads one of the plan's harness files as the run
	// rendered it, for a driver that hands its harness the instruction
	// over the session rather than by path.
	HarnessFile func(name string) ([]byte, error)
	// ContinueID names a conversation the harness stored in an earlier
	// process, on the session store the run mounts again: a driver that can
	// continue one (Continuing) loads it at Start instead of opening a new
	// one. Empty opens a new conversation.
	ContinueID string
	// ConversationID is the id the engine told the harness to open a new
	// conversation under, on its command line
	// (spec.SessionSpec.ConversationArgs); empty when the harness or its
	// driver chooses the id.
	ConversationID string
	// Persistent says the session is a persistent agent's segment: the
	// conversation is kept on the session store for the agent's next
	// segment, whether or not this one continued an earlier one.
	Persistent bool
}

// NotContinuedError is a driver's Start refused because the harness could
// not load the conversation it was asked to continue, and ended: the engine
// starts the harness again on a new conversation. A harness that can open a
// new conversation itself does so instead and says why (Continuing).
type NotContinuedError struct {
	// Reason is the harness's account of why, for the segment's envelope.
	Reason string
}

func (e *NotContinuedError) Error() string {
	return "the harness could not continue the stored conversation: " + e.Reason
}

// Gated is an Adapter whose container harness reads the runner's commands
// on its stdin, one a line, instead of the task alone, and asks before a
// turn ends on the model's answer (EventTurnEnding). The engine writes the
// task as PromptCommand frames it and answers each ask with EndingAnswer;
// a stdin that ends is taken by the harness as "the turn ends".
type Gated interface {
	// PromptCommand frames text as the command that starts a turn.
	PromptCommand(text []byte) []byte
	// EndingAnswer frames the answer to EventTurnEnding: message is what
	// the model is told to go on with, and "" lets the turn end.
	EndingAnswer(message string) []byte
	// WordsAnswer frames an answer to EventTurnEnding that has the model
	// answer message in words only, with no tool call, and ends the turn on
	// that answer.
	WordsAnswer(message string) []byte
}

// Reading is a Gated adapter whose harness can ask an overseer to read a run
// against its task before a turn ends.
type Reading interface {
	Gated
	// ReadingAnswer frames the answer that lets the turn end, unless the
	// overseer finds the task not yet met, in which case it goes on once.
	ReadingAnswer() []byte
}

// WindsDown is a Gated adapter whose harness takes a message while a turn
// is under way, and can be stopped and asked once more for an answer in
// words only. The engine uses it when a run's time is running out.
type WindsDown interface {
	Gated
	// SteerCommand frames message as one the harness adds to the
	// conversation while its turn goes on.
	SteerCommand(message string) []byte
	// LastAskCommands frame the stop of the turn under way and message as
	// the run's last ask, which the model answers with no tool call.
	LastAskCommands(message string) []byte
}

// Continuing is a SessionDriver that can continue a conversation an earlier
// harness process stored (SessionOptions.ContinueID). After Start it names
// the conversation it is in, and says whether that is the one it was asked
// to continue and, when it is not, why: a harness that could not load it
// opens a new conversation rather than failing the start.
type Continuing interface {
	// ConversationID is the harness's own id for the conversation the
	// session is in, set by Start.
	ConversationID() string
	// Continued reports whether Start continued ContinueID's conversation,
	// and why not when it did not ("" when none was asked for).
	Continued() (bool, string)
}

// Renewing is a Continuing driver that can start a new conversation in the
// running harness, between turns, without the harness or its servers
// starting again. NewConversation returns the new conversation's id; the
// session is in it from then on, and the one it leaves stays stored. On an
// error the session is still in the conversation it was in.
type Renewing interface {
	NewConversation(ctx context.Context) (string, error)
}

// Compacting is a Continuing driver whose harness can compact the
// conversation it is in, between turns, without a turn of the agent's:
// CompactConversation asks the harness to summarise the history in place and
// returns when it has. On an error the conversation is as it was, or the
// harness's own compaction state says otherwise in the events.
type Compacting interface {
	CompactConversation(ctx context.Context) error
}

// SignInToken is a model sign-in's access token as a driver hands it to
// its harness, and when it expires. Never a refresh token (I3).
type SignInToken struct {
	AccessToken string
	ExpiresAt   time.Time
}

// Resumer is a SessionDriver that carries its conversation over to a new
// harness process: after the engine has ended the old one between turns
// (its stdin closed, the process gone), Resume performs the handshake on rw
// and resumes the conversation, on the same event stream (the restart token
// route).
type Resumer interface {
	Resume(ctx context.Context, rw io.ReadWriteCloser) error
}

// ModelSignInAdapter is implemented by an adapter that can spend a model
// sign-in: it names the kinds it can, and for those its Compile returns
// Result.ModelSignIn. The compiler refuses a policy naming a sign-in kind
// for any other adapter by policy, before the adapter compiles, so no
// adapter renders a key for a sign-in.
type ModelSignInAdapter interface {
	ModelSignIns() []string
}

// SpendsModelSignIn reports whether a can spend a model sign-in of kind.
func SpendsModelSignIn(a Adapter, kind string) bool {
	s, ok := a.(ModelSignInAdapter)
	return ok && slices.Contains(s.ModelSignIns(), kind)
}

// HostHarness is implemented by adapters that drive the person's own
// installation of a harness instead of a container, so `agentry doctor
// --adapter <name>` can report what is actually installed before a
// scheduled run finds out.
type HostHarness interface {
	// Executable is the program name looked up on PATH, then in
	// WellKnownPaths; the operator policy's harness.<name>.path
	// overrides both.
	Executable() string
	// ProbeVersion is the harness release this adapter was written
	// against. A different one is a warning, never a refusal: the
	// adapters read event shapes best-effort by design.
	ProbeVersion() string
	// VersionArgv prints the harness's version.
	VersionArgv() []string
	// InstallURL is where a person gets the harness when it is not on
	// this machine — the vendor's own page, for a client to show.
	InstallURL() string
	// DisplayName is the product's name for a person ("Claude Code"),
	// where Name is the adapter's ("claude").
	DisplayName() string
	// MCPCommand is the one line that registers the agentry-mcp server with
	// this host, verbatim from agentry-mcp's README ("Install"; the README
	// also shows an AGENTRY_BIN variant these strings leave out); the path
	// is the person's own build of the server. A client shows it; nothing
	// runs it.
	MCPCommand() string
	// WellKnownPaths are the places the harness's executable is usually
	// installed on goos ("linux", "darwin", "windows"), tried in order
	// after PATH: a GUI launched from the dock or the Start Menu carries
	// the login session's PATH, not the shell's, and the desktop apps that
	// bundle a harness put it nowhere on PATH at all. Each is a path
	// template, and this is the whole rule (harnessprobe applies it and
	// defines nothing of its own):
	//
	//   - "~" as the whole first element is the home directory ("~user"
	//     is left alone); it is substituted after the variables, so a
	//     "$" in the home path is a character, not an expansion;
	//   - "${VAR}", braces required, is an environment variable; a bare
	//     "$VAR" is literal; a template whose variable is unset or empty
	//     is skipped, never resolved against an empty prefix;
	//   - a final "*" is a directory of version-named builds, of which
	//     the newest by dotted version is taken (a prerelease suffix does
	//     not demote a build; on a tie between "2.1.275" and
	//     "2.1.275.exe" the executable wins).
	//
	// Only the executable's existence is read from them — a regular file,
	// through a link; nothing is run but the version flag.
	WellKnownPaths(goos string) []string
}

// ErrNotSupported is returned by Session for adapters without an
// interactive transport.
var ErrNotSupported = errors.New("adapter does not support interactive sessions")

// SessionDriver drives one interactive harness session. Turns go in through
// Prompt; everything the harness says comes out of Events as the same
// normalized kinds an autonomous run produces, so receipts have one shape.
// A permission request from the harness is answered by the driver — granted
// for a gateway tool (EventPermissionGranted), denied for anything else
// (EventPermissionDenied) — and surfaced either way, so the transcript
// shows every approval. Every event a turn produces is on Events before its
// Prompt returns: the engine records them ahead of the turn's end on that
// promise, so none is lost to an End that follows the turn.
type SessionDriver interface {
	// Start performs the protocol handshake and opens the session.
	Start(ctx context.Context) error
	// Prompt sends one user turn and returns when the harness ends it.
	Prompt(ctx context.Context, text string) (*Turn, error)
	// Events streams the session's events; closed after Close.
	Events() <-chan Event
	// Close ends the protocol; the harness exits on stdin EOF.
	Close() error
}

// Interrupter is a SessionDriver that can tell its harness to stop the turn
// in flight. Interrupt asks and returns; the Prompt in flight then returns
// with what the turn had produced, its StopReason the protocol's word for a
// stopped turn. With no turn in flight it does nothing.
type Interrupter interface {
	Interrupt(ctx context.Context) error
}

// Steerer is a SessionDriver whose harness takes a message while a turn is
// in flight: Steer hands it over and returns, and the harness adds it to the
// conversation after the results of the calls it is running, or when the
// model next answers with no call, so the turn goes on with it. With no
// turn in flight the harness keeps the message for the next Prompt, ahead
// of its text.
type Steerer interface {
	Steer(ctx context.Context, text string) error
}

// StopInterrupted and StopCancelled are the stop reasons of a turn its
// harness was told to stop: codex's and Claude Code's word, and the Agent
// Client Protocol's and Copilot's.
const (
	StopInterrupted = "interrupted"
	StopCancelled   = "cancelled"
)

// Stopped says a turn ended because its harness was told to stop it.
func (t *Turn) Stopped() bool {
	return t != nil && (t.StopReason == StopInterrupted || t.StopReason == StopCancelled)
}

// Turn is the harness's answer to one Prompt.
type Turn struct {
	// StopReason is the protocol's reason (end_turn, cancelled, ...).
	StopReason string
	// Text is the assistant text of the turn.
	Text string
	// Usage is the turn's token usage when the harness reports it.
	Usage *TurnUsage
}

// TurnUsage is the token usage of one turn.
type TurnUsage struct {
	InputTokens  int
	OutputTokens int
	TotalTokens  int
}

// registry maps adapter names to constructors.
var registry = map[string]Adapter{}

// planned names error with a "planned" message instead of "unknown".
var planned = map[string]bool{"goose": true}

// Register installs an adapter; duplicate names are a programmer error.
func Register(a Adapter) {
	if _, dup := registry[a.Name()]; dup {
		panic("adapter registered twice: " + a.Name())
	}
	registry[a.Name()] = a
}

// Get resolves an adapter name.
func Get(name string) (Adapter, error) {
	if a, ok := registry[name]; ok {
		return a, nil
	}
	if planned[name] {
		return nil, fmt.Errorf("adapter %q is planned but not implemented; available: %v", name, Names())
	}
	return nil, fmt.Errorf("unknown adapter %q; available: %v", name, Names())
}

// Names lists registered adapters, sorted.
func Names() []string {
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// DefaultName is the default adapter.
const DefaultName = "docker-agent"

// HarnessTitle is the harness an adapter runs, as a person knows it: a host
// harness's DisplayName, for its image counterpart too, and the Copilot CLI
// image's; "" for the default harness, which a person never chooses, and
// for a name this build does not know.
func HarnessTitle(name string) string {
	switch name {
	case ClaudeImageAdapterName:
		name = ClaudeAdapterName
	case CodexImageAdapterName:
		name = CodexAdapterName
	case CopilotImageAdapterName:
		return "Copilot CLI"
	}
	if a, err := Get(name); err == nil {
		if h, ok := a.(HostHarness); ok {
			return h.DisplayName()
		}
	}
	return ""
}

// DefaultFor is the adapter a run uses when none is named. A model sign-in
// docker-agent cannot spend runs on its vendor's image: the Codex image for
// a ChatGPT plan, the Claude Code image for a Claude subscription, the
// Copilot CLI image for a Copilot plan. Every other model runs on the
// container harness the policy chooses, docker-agent unless it names the
// runner's own.
func DefaultFor(pol *policy.Policy) string {
	if pol == nil {
		return DefaultName
	}
	switch policy.KeyKind(pol.Harness[DefaultName], pol.Model) {
	case policy.KeyKindChatGPTPlan:
		return CodexImageAdapterName
	case policy.KeyKindClaudeSignIn:
		return ClaudeImageAdapterName
	case policy.KeyKindCopilotSignIn:
		return CopilotImageAdapterName
	}
	return pol.RunContainerHarness()
}

// keyringAccount is the OS keychain account a run falls back to for the
// model key when the named variable is unset (policy.KeySource says
// keyring): the model provider's; "" when the environment is the only
// source.
func keyringAccount(in Input) string {
	if policy.KeySource(in.Harness, in.Model) != modelkey.SourceKeyring {
		return ""
	}
	return modelkey.Account(in.Model.KeyProvider())
}

// anthropicKeyExpectation is the credential kind the plan is rendered for,
// for the engine to hold the resolved value against. Only an
// Anthropic-shaped credential has two kinds: the claude adapter attaches it
// always (its credential is Anthropic's shape whatever endpoint the policy
// names), the docker-agent adapter when its client is the anthropic one.
func anthropicKeyExpectation(in Input) *spec.CredentialKind {
	return &spec.CredentialKind{Provider: policy.ProviderAnthropic, Kind: policy.KeyKind(in.Harness, in.Model)}
}

// OrgPolicyRefusal is a driver's Start refused by a policy of the person's
// organization at the vendor: the engine ends the run with that outcome, as
// it does for an EventOrgPolicy mid-run.
type OrgPolicyRefusal struct {
	// Policy is which, a word of receipt's closed list; Text the vendor's
	// words.
	Policy, Text string
}

func (r *OrgPolicyRefusal) Error() string { return "refused by an organization's policy: " + r.Text }

// Refusal is an adapter's policy-shaped refusal at compile time: the
// compiler reports it as a refusal by policy (exit 11), not a compile
// failure, because the policy is what has to change.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return r.Reason }
