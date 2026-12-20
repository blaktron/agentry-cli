// Package harness is the runner's own model loop: it sends a conversation to
// a model, runs the tool calls the model asks for through the run's one tool
// gateway, and repeats until the model answers.
//
// The harness has no tool of its own and reaches nothing but the model and
// the gateway. It reports what it does as events (package proto) and keeps
// the conversation in an append-only log (package convo), so a process that
// is started again on the same conversation carries on from what was
// recorded.
package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/mcp"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// ToolSource is where the tools come from. *mcp.Client is one.
type ToolSource interface {
	Initialize(ctx context.Context) error
	ListTools(ctx context.Context) ([]mcp.Tool, error)
	CallTool(ctx context.Context, name string, arguments json.RawMessage) (*mcp.Result, error)
}

// toolsChanger is a ToolSource that says when its tool list changed since
// it was last asked. *mcp.Client is one.
type toolsChanger interface {
	ToolsChanged() bool
}

// Texts the model is shown for a call the harness did not run.
const (
	// notRunCut answers a call in a reply that stopped at the output limit.
	notRunCut = "Not run: the reply reached the output limit, so this call's arguments may be incomplete. Make the call again with complete arguments."
	// notRunNoAsk answers a call in a reply that did not end by asking for
	// its calls.
	notRunNoAsk = "Not run: the reply did not end by asking for its tool calls to be run."
	// notRunWords answers a call in a reply that was asked for in words
	// only.
	notRunWords = "Not run: this reply was asked for in words only, with no tool calls."
	// notRunArguments answers a call whose arguments are not an object.
	notRunArguments = "Not run: the arguments were not a JSON object. Make the call again with arguments that match the tool's schema."
	// notRunDenied answers a call the runner did not permit.
	notRunDenied = "Not run: this call was not permitted."
	// notRunStopped answers a call the turn was stopped before.
	notRunStopped = "Not run: the turn was stopped before this call was made."
	// stoppedDuring answers a call the turn was stopped in the middle of.
	stoppedDuring = "The turn was stopped before this call returned. It may have run in part. It was not run again."
	// timedOutCall answers a call that gave no result within the limit for
	// one call, which it names.
	timedOutCall = "Timed out: the tool gave no result within %s, and the call was cancelled. It may have run in part. Check what it did before you make it again."
	// stoppedNote tells the model, after a stopped turn, what happened.
	stoppedNote = runtimeNote + "the turn was stopped at this point, before it was finished."
)

// errCallTimeout is the cause a tool call's wait ends with at its limit.
var errCallTimeout = errors.New("the call reached its time limit")

// Ending is the runner's answer to a turn about to end: Text to go on
// with, or "" to end it; with NoCalls the model answers Text in words only,
// and the turn ends on that answer.
type Ending struct {
	Text    string
	NoCalls bool
	// Reading says the runner would allow one more ask where the overseer
	// finds the task not yet met.
	Reading bool
}

// ErrStopped is the cause a turn's context is cancelled with to stop the
// turn: the turn then ends as interrupted, with every open call given a
// result, where any other cancellation ends it as a failure.
var ErrStopped = errors.New("the turn was stopped")

// Harness runs turns of one conversation.
type Harness struct {
	cfg   proto.Config
	model llm.Client
	src   ToolSource

	// shaped: a request for the answer in words only asks for it in the
	// shape of the configuration's answer schema; answerWhy says why not
	// when there is a schema the API cannot take.
	shaped    bool
	answerWhy string
	// plain: the server refused a request that carried the answer's shape
	// or strict tools, so none carries either from then on.
	plain bool

	outMu sync.Mutex
	out   io.Writer
	seq   int64

	log   *convo.Log
	conv  string
	tools []llm.Tool
	known map[string]bool
	// toolBytes is the size of the tools as a request carries them.
	toolBytes int
	// unchanged are the tools whose results are not scrubbed.
	unchanged map[string]bool

	// Gate, when set, is asked before a turn ends on the model's answer.
	// It is called before the turn_ending event is written, and what it
	// returns waits for the runner's answer: a message to go on with, or ""
	// to end the turn.
	Gate func() func(ctx context.Context) (Ending, error)
	// Permit, when set, is asked before a call is offered to the gateway.
	// It is called before the permission event is written, and what it
	// returns waits for the runner's answer: whether the call may run.
	Permit func(callID string) func(ctx context.Context) (bool, error)
	// OnTurnEnd, when set, is called just before a turn's turn_end event,
	// or the warning that ends a compaction the runner asked for, is
	// written: from then on the turn or the compaction does nothing more.
	OnTurnEnd func()
	// Now is the clock; time.Now unless a test sets another.
	Now func() time.Time
	// Rand is the source of chance, from 0 up to 1, that spreads the waits
	// between retries; the standard one unless a test sets another.
	Rand func() float64
	// pause lets a wait between retries pass; a timer unless a test sets
	// another.
	pause func(context.Context, time.Duration) error

	// bytesPerToken is what the counted requests have run at, zero before
	// the first. learnedWindow is the model's window as a server's refusal
	// stated or implied it, zero when none has. compactPast is the size the
	// conversation must pass before another summary is tried, after one
	// that could not be made.
	bytesPerToken float64
	learnedWindow int64
	compactPast   int64
	// loopStreak is the kind of streak a summary under way answers, named
	// in its compaction warning.
	loopStreak string
	// firstBytes watches how long each request of the conversation waits
	// for the first byte of its reply.
	firstBytes firstByteWatch

	// steers are the messages waiting for a place in the conversation.
	steerMu sync.Mutex
	steers  []steer
	// turn is the context of the turn under way. said is what the reply
	// being read has written of its answer so far, kept when the turn is
	// stopped in it.
	turn context.Context
	said strings.Builder
	// overlap are the tools whose calls may be sent beside others.
	overlap map[string]bool
	// over is the client the overseer's requests go to, nil without one.
	over llm.Client
	// check is the overseer's periodic check under way, and checkCalls the
	// calls made since the last was started.
	check      *check
	checkCalls int
	// relist says the source's tool list changed and was not read again
	// yet.
	relist bool
}

// New makes a harness that writes its events to out.
func New(cfg proto.Config, model llm.Client, src ToolSource, out io.Writer) *Harness {
	h := &Harness{cfg: cfg, model: model, src: src, out: out, Now: time.Now}
	if len(cfg.AnswerSchema) > 0 {
		if _, err := answerFor(cfg); err != nil {
			h.answerWhy = err.Error()
		} else {
			h.shaped = true
		}
	}
	return h
}

// answerFor is the configuration's answer schema made ready for its API's
// structured output, or why it cannot be.
func answerFor(cfg proto.Config) (*llm.Answer, error) {
	d := map[string]llm.Dialect{
		proto.APIAnthropic: llm.DialectAnthropic,
		proto.APIResponses: llm.DialectOpenAI,
		proto.APIGemini:    llm.DialectGemini,
		proto.APIChat:      llm.DialectChat,
	}[cfg.Model.API]
	return llm.PrepareAnswer(d, cfg.AnswerSchema)
}

// Start opens the conversation, creating it when it does not exist, reads
// the gateway's tools the first time it is called, and writes the ready
// event. Called again, between turns, it leaves the conversation it was in
// for the one named; when that one cannot be opened, it stays where it was.
func (h *Harness) Start(ctx context.Context, conversation string) error {
	log, existed, err := convo.Open(h.cfg.SessionDir, conversation)
	if err != nil {
		h.fail(proto.ClassHarness, err.Error())
		return err
	}
	if h.log != nil {
		_ = h.log.Close()
	}
	if h.conv != "" && h.conv != conversation {
		// A message that was waiting for the conversation left behind is
		// not said in another.
		h.steerMu.Lock()
		h.steers = nil
		h.steerMu.Unlock()
	}
	h.log, h.conv = log, conversation
	// What was learned of one conversation's size says nothing of another's.
	h.learnedWindow, h.compactPast = 0, 0
	// What an earlier process learned of the model's window.
	for _, e := range h.log.Entries() {
		if e.Kind == convo.KindCompaction && e.Window > 0 {
			h.learnedWindow = int64(e.Window)
		}
	}
	if h.known == nil {
		if err := h.connect(ctx); err != nil {
			h.fail(proto.ClassGateway, err.Error())
			return err
		}
	}
	// A conversation recorded under another model, system prompt or set of
	// tools is carried on, and the record says from where: the replies
	// before that point go back without their reasoning.
	if frame := h.frame(); h.log.Frame() != frame {
		if err := h.log.Append(convo.Entry{Kind: convo.KindFrame, Frame: frame}); err != nil {
			h.fail(proto.ClassHarness, err.Error())
			return err
		}
	}
	ready := proto.Event{Type: proto.TypeReady, Conversation: conversation, Tools: names(h.tools), Continued: existed}
	if existed {
		// What a process that carries the conversation on starts from.
		ready.Usage = &proto.Usage{ContextTokens: h.contextTokens(), ContextLimit: h.window(), CostUSD: h.cost()}
	}
	h.emit(ready)
	if m := h.cfg.Model; m.EffortAsked != "" && m.EffortAsked != m.Effort {
		text := fmt.Sprintf("The model takes no reasoning effort, so the effort %s was not sent.", m.EffortAsked)
		if m.Effort != "" {
			text = fmt.Sprintf("The model takes no effort %s, so it was asked for %s.", m.EffortAsked, m.Effort)
		}
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnEffort, Reason: m.EffortAsked, Text: text})
	}
	if h.answerWhy != "" {
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnAnswerFormat, Reason: proto.AnswerUnsupported,
			Text: "The answer's schema is not sent for the model to keep to, because the API's structured output cannot take it (" + h.answerWhy + "); the answer is asked for and checked as before."})
	}
	return nil
}

// frame is a digest of what every request of the conversation is sent with
// beside its messages: the model, the system prompt and the tools.
func (h *Harness) frame() string {
	sum := sha256.New()
	part := func(s string) {
		// Each part with its length, so no two lists of parts read alike.
		_, _ = fmt.Fprintf(sum, "%d:%s", len(s), s)
	}
	part(h.cfg.Model.API)
	part(h.cfg.Model.Name)
	part(h.cfg.System)
	for _, t := range h.tools {
		part(t.Name)
		part(t.Description)
		part(string(t.Schema))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// connect reads the gateway's tools.
func (h *Harness) connect(ctx context.Context) error {
	if err := h.src.Initialize(ctx); err != nil {
		return err
	}
	listed, err := h.src.ListTools(ctx)
	if err != nil {
		return err
	}
	h.unchanged = map[string]bool{}
	if h.cfg.Scrub != nil {
		for _, t := range h.cfg.Scrub.Unchanged {
			h.unchanged[t] = true
		}
	}
	h.setTools(listed)
	return nil
}

// setTools makes listed the tools every request carries from here on.
func (h *Harness) setTools(listed []mcp.Tool) {
	// The same tools in the same order on every request, whatever order
	// the gateway lists them in, so the model's server can reuse what it
	// has read.
	sort.SliceStable(listed, func(i, j int) bool { return listed[i].Name < listed[j].Name })
	h.known = map[string]bool{}
	h.tools, h.toolBytes = nil, 0
	for _, t := range listed {
		if h.known[t.Name] {
			continue
		}
		h.known[t.Name] = true
		h.tools = append(h.tools, llm.Tool{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
		h.toolBytes += len(t.Name) + len(t.Description) + len(t.InputSchema)
	}
	h.overlap = map[string]bool{}
	if c := h.cfg.Calls; c != nil {
		for _, t := range c.Overlap {
			h.overlap[t] = true
		}
		// A tool the configuration does not class may overlap when the
		// gateway's list marks it read-only. The mark is the server's
		// word, which may be wrong; a wrong one can only race that
		// server's own calls, which the model put in one reply.
		if c.Hinted {
			alone := map[string]bool{}
			for _, t := range c.Alone {
				alone[t] = true
			}
			// A name listed twice is the first listing's, as the tools the
			// model is offered are.
			seen := map[string]bool{}
			for _, t := range listed {
				if !seen[t.Name] && !alone[t.Name] && t.ReadOnly() {
					h.overlap[t.Name] = true
				}
				seen[t.Name] = true
			}
		}
	}
}

// refreshTools reads the source's tools again when it said they changed,
// so that the next request carries them. It is called only between
// requests: a request already made keeps the tools it was made with. A
// list that cannot be read now is read again before the next request, and
// the tools stay as they were meanwhile; a call to one the gateway no
// longer has is answered by the gateway.
func (h *Harness) refreshTools(ctx context.Context) error {
	if c, ok := h.src.(toolsChanger); ok && c.ToolsChanged() {
		h.relist = true
	}
	if !h.relist {
		return nil
	}
	listed, err := h.src.ListTools(ctx)
	if h.relist = err != nil; h.relist {
		return nil
	}
	before := h.known
	h.setTools(listed)
	frame := h.frame()
	if h.log.Frame() == frame {
		return nil
	}
	// The replies made before the change go back without their reasoning,
	// as across any other change of what the requests are sent with.
	if err := h.log.Append(convo.Entry{Kind: convo.KindFrame, Frame: frame}); err != nil {
		return err
	}
	var added, removed []string
	for _, t := range h.tools {
		if !before[t.Name] {
			added = append(added, t.Name)
		}
	}
	for name := range before {
		if !h.known[name] {
			removed = append(removed, name)
		}
	}
	sort.Strings(removed)
	text := "The gateway's tools changed"
	switch {
	case len(added) > 0 && len(removed) > 0:
		text += fmt.Sprintf(": %s added, %s removed", strings.Join(added, ", "), strings.Join(removed, ", "))
	case len(added) > 0:
		text += ": " + strings.Join(added, ", ") + " added"
	case len(removed) > 0:
		text += ": " + strings.Join(removed, ", ") + " removed"
	default:
		text += ": a tool's description or schema changed"
	}
	text += fmt.Sprintf("; the next request carries the %d tools listed now.", len(h.tools))
	h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnToolsChanged, Text: text, Count: len(h.tools), Tools: names(h.tools)})
	return nil
}

// names is the names of tools, in their order.
func names(tools []llm.Tool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name)
	}
	return out
}

// steer is a message waiting for a place in the conversation: the
// person's, or the runtime's own when runtime is set.
type steer struct {
	text    string
	runtime bool
}

// Steer hands the harness a message of the person's for the conversation.
// A turn under way takes it after the results of the calls it is running,
// or when the model next answers with no call; with no turn under way it
// goes ahead of the next prompt. It may be called at any time.
func (h *Harness) Steer(text string) { h.hold(steer{text: text}) }

// Notice hands the harness a message the runner sends in its own name,
// placed as Steer places the person's. It reaches the model as the
// runtime's, never as the person's words.
func (h *Harness) Notice(text string) { h.hold(steer{text: text, runtime: true}) }

func (h *Harness) hold(s steer) {
	if strings.TrimSpace(s.text) == "" {
		return
	}
	h.steerMu.Lock()
	h.steers = append(h.steers, s)
	h.steerMu.Unlock()
}

// say adds a message of the runtime's own to the conversation, of the kind
// note names. Its text opens with the runtime's mark, so that on every API
// the model can tell it from the person's words; a client that sends the
// runtime's messages apart reads the note, not the mark, which anyone can
// write.
func (h *Harness) say(note, text string) error {
	if !convo.Runtime(note) {
		return fmt.Errorf("a %q entry is not the runtime's message", note)
	}
	if !strings.HasPrefix(text, runtimeNote) {
		text = runtimeNote + text
	}
	return h.log.Append(convo.Entry{Kind: convo.KindUser, Note: note, Text: text})
}

// steered puts the messages that are waiting into the conversation, each an
// entry of its own, and reports how many there were.
func (h *Harness) steered() (int, error) {
	h.steerMu.Lock()
	waiting := h.steers
	h.steers = nil
	h.steerMu.Unlock()
	for _, s := range waiting {
		var err error
		if s.runtime {
			err = h.say(convo.NoteNotice, s.text)
		} else {
			err = h.log.Append(convo.Entry{Kind: convo.KindUser, Text: s.text, Note: convo.NoteSteer})
		}
		if err != nil {
			return 0, err
		}
	}
	if len(waiting) > 0 {
		h.emit(proto.Event{Type: proto.TypeSteered, Count: len(waiting)})
	}
	return len(waiting), nil
}

// Close closes the conversation's log.
func (h *Harness) Close() error {
	if h.log == nil {
		return nil
	}
	return h.log.Close()
}

// Prompt adds text to the conversation as the runner's message and runs the
// turn it starts. It returns why the turn ended, one of proto's End
// constants, having written the turn_end event. The error is non-nil only
// when the turn ended for a failure, which an error event has reported.
//
// A ctx cancelled with ErrStopped as its cause stops the turn: it ends as
// interrupted, which is no failure.
func (h *Harness) Prompt(ctx context.Context, text string) (string, error) {
	return h.prompt(ctx, text, "")
}

// Finish adds text to the conversation as the runner's last ask, marked as
// the runtime's, and runs a turn in which the model may answer in words
// only: no call it makes is run, and the runner is not asked whether the
// turn ends. It returns as Prompt does.
func (h *Harness) Finish(ctx context.Context, text string) (string, error) {
	return h.prompt(ctx, text, convo.NoteFinal)
}

// prompt runs a turn that starts with text, recorded with note: a prompt
// when note is empty, the runner's last ask when it is NoteFinal.
func (h *Harness) prompt(ctx context.Context, text, note string) (string, error) {
	words := note == convo.NoteFinal
	// A check still under way when the turn ends is settled with it.
	defer h.settleCheck()
	h.turn = ctx
	h.said.Reset()
	// A turn's first request follows a wait for the person, long enough
	// for a server's cache to lapse, so it is compared with nothing.
	h.firstBytes.newTurn()
	// What the runner sent between turns goes ahead of the prompt.
	if _, err := h.steered(); err != nil {
		return h.endFailed(proto.ClassHarness, err)
	}
	// A prompt the conversation already ends with, which no reply followed,
	// is the same message sent again after a failure: it is there once.
	var err error
	switch {
	case note != "":
		err = h.say(note, text)
	case !h.unanswered(text):
		err = h.log.Append(convo.Entry{Kind: convo.KindUser, Text: text})
	}
	if err != nil {
		return h.endFailed(proto.ClassHarness, err)
	}
	if err := h.coldClear(); err != nil {
		return h.endFailed(proto.ClassHarness, err)
	}
	var watch loopWatch
	// told counts the streaks of repeated calls answered with a message
	// since the turn began or the last summary made for one, and
	// summaries the summaries made for one that the conversation rests on.
	told, summaries := 0, h.loopSummaries()
	// warned says the model has been told the next streak of repeated
	// calls ends the turn. No turn is ended for one before that.
	warned := false
	// quiet counts the calls made since the model last wrote a word of
	// reasoning or text, and spoke says it has written some this turn.
	quiet, spoke := 0, false
	// unreasoned counts the replies with calls and no reasoning since the
	// model last reasoned, and thought says it has reasoned this turn.
	unreasoned, thought := 0, false
	// empties counts the replies with no text and no call that have
	// followed one another.
	empties := 0
	// recoveries counts this turn's replies taken out as cut off.
	// shortened says the request about to be sent is the one a refusal as
	// too long was answered with a summary for: a second refusal ends the
	// turn.
	recoveries, shortened := 0, false
	for step := 1; ; step++ {
		if h.cfg.MaxSteps > 0 && step > h.cfg.MaxSteps {
			return h.end(proto.EndMaxSteps, ""), nil
		}
		if err := h.refreshTools(ctx); err != nil {
			return h.endFailed(proto.ClassHarness, err)
		}
		if err := h.takeCheck(ctx, step); err != nil {
			return h.endFailed(proto.ClassHarness, err)
		}
		if !shortened && h.nearWindow() {
			// A conversation already past the window would be refused
			// whole, so its summary is asked for of the bounded copy.
			size, first := h.contextTokens(), 0
			if size >= h.window() {
				first = 1
			}
			switch err := h.compact(ctx, reasonThreshold, first); {
			case errors.Is(err, errNoSummary):
				// The conversation goes on as it is, and is not
				// tried again until it has grown by a tenth.
				h.compactPast = size + size/10
			case err != nil:
				return h.endModelError(err)
			default:
				// The results of the calls made so far are gone.
				watch.forget()
			}
		}
		msgs := h.log.Messages()
		size := len(h.cfg.System) + h.toolBytes + messagesBytes(msgs)
		req := llm.Request{
			System:    h.cfg.System,
			Messages:  msgs,
			Tools:     h.tools,
			MaxTokens: h.cfg.Model.MaxOutputTokens,
			NoCalls:   words,
			Answer:    words && h.shaped,
		}
		reply, err := h.stream(ctx, req, h.delta)
		if err != nil {
			if !llm.IsError(err, llm.Overflow) || h.cfg.Compaction == nil || shortened {
				return h.endModelError(err)
			}
			// The server refused the conversation as too long: one
			// summary, made from a bounded copy of it, and the request
			// again. The refusal ends the turn when no summary can be had.
			h.learn(err, msgs)
			switch cerr := h.compact(ctx, reasonOverflow, 1); {
			case errors.Is(cerr, errNoSummary):
				return h.endModelError(err)
			case cerr != nil:
				return h.endModelError(cerr)
			}
			shortened = true
			watch.forget()
			step--
			continue
		}
		shortened = false
		h.calibrate(size, reply.Usage.Input+reply.Usage.CacheRead+reply.Usage.CacheWrite)
		if err := h.record(reply); err != nil {
			return h.endFailed(proto.ClassHarness, err)
		}
		h.watchFirstBytes(req, reply)
		// The reply is whole and recorded: nothing of it is left to keep
		// should the turn be stopped from here on.
		h.said.Reset()

		var calls []llm.Part
		var answer strings.Builder
		worded, reasoned := false, false
		for _, p := range reply.Parts {
			switch p.Kind {
			case llm.Call:
				calls = append(calls, p)
			case llm.Text:
				answer.WriteString(p.Text)
			}
			worded = worded || (p.Kind == llm.Text || p.Kind == llm.Reasoning) && strings.TrimSpace(p.Text) != ""
			reasoned = reasoned || p.Kind == llm.Reasoning && strings.TrimSpace(p.Text) != ""
		}
		// Any reply that reasons, with calls or without, ends a run of
		// replies without reasoning.
		if reasoned {
			unreasoned, thought = 0, true
		}

		// A reply the output limit cut off is taken out of what the model
		// is sent: a stub stands for it, the model is told what happened,
		// and the turn goes on. Its calls are not run.
		if reply.Finish == llm.FinishLength && recoveries < h.cfg.LengthRecoveries {
			recoveries++
			empties = 0
			if err := h.recoverCut(reply.Response, recoveries); err != nil {
				return h.endFailed(proto.ClassHarness, err)
			}
			continue
		}

		// A reply asked for in words is its text alone: a call its server
		// let through is answered as not run. A reply of calls alone is
		// then no answer, and a stub stands for it.
		if words && len(calls) > 0 {
			for i, c := range calls {
				if err := h.result(c, i+1, llm.Part{Failed: true, Text: notRunWords}); err != nil {
					return h.endFailed(proto.ClassHarness, err)
				}
			}
			calls = nil
		}

		// asked is how many calls the reply made, run or not.
		asked := len(calls)

		// A reply the model declined to give, or its server's filter
		// stopped, ends the turn as refused. The runner is not asked
		// whether the turn ends there.
		if reply.Finish == llm.FinishRefusal {
			if err := h.refused(reply.Response); err != nil {
				return h.endFailed(proto.ClassHarness, err)
			}
			return h.endWith(proto.Event{Reason: proto.EndRefused, Category: clip(reply.Category, stopWordLimit)}), nil
		}

		// Calls are run only when the reply ended by asking for them. A
		// reply that ended any other way is whole only up to its last
		// finished part, so its calls are answered and never run.
		if reply.Finish != llm.FinishToolCalls {
			why := notRunNoAsk
			if reply.Finish == llm.FinishLength {
				why = notRunCut
			}
			for i, c := range calls {
				if err := h.result(c, i+1, llm.Part{Failed: true, Text: why}); err != nil {
					return h.endFailed(proto.ClassHarness, err)
				}
			}
			if reply.Finish == llm.FinishLength {
				return h.end(proto.EndAnswerCut, answer.String()), nil
			}
			// A reply the server ended for a reason the harness does not
			// know is not taken for an answer: the turn ends with the
			// server's word for it.
			if reply.Finish == llm.FinishOther {
				return h.endUnknown(reply.Stop, answer.String()), nil
			}
			calls = nil
		}
		// A reply with no text and no call is no answer. The model is
		// asked once more, and a second such reply ends the turn: the
		// runner is not asked whether a turn with no answer ends.
		if asked == 0 && strings.TrimSpace(answer.String()) == "" {
			// A turn told to stop meanwhile ends as stopped, with no note
			// written for a reply the model will not be asked for again.
			if h.stopped() {
				return h.endStopped(), nil
			}
			empties++
			if err := h.emptyReply(empties, words); err != nil {
				return h.endFailed(proto.ClassHarness, err)
			}
			if empties > emptyReplies {
				return h.end(proto.EndEmpty, ""), nil
			}
			// What the runner sent meanwhile goes with the note.
			if _, err := h.steered(); err != nil {
				return h.endFailed(proto.ClassHarness, err)
			}
			continue
		}
		empties = 0
		if len(calls) == 0 && words {
			// The last ask is answered: nothing more is taken.
			return h.end(proto.EndAnswered, answer.String()), nil
		}
		if len(calls) == 0 {
			// The model answered. A message the runner sent while it did
			// is the conversation's next, and the turn goes on.
			if n, err := h.steered(); err != nil {
				return h.endFailed(proto.ClassHarness, err)
			} else if n > 0 {
				continue
			}
			// The runner may have more for it.
			more, err := h.ending(ctx)
			if err != nil {
				return h.endFailed(proto.ClassHarness, err)
			}
			if more.Text == "" {
				// One that arrived while the runner was asked.
				if n, err := h.steered(); err != nil {
					return h.endFailed(proto.ClassHarness, err)
				} else if n > 0 {
					continue
				}
				return h.end(proto.EndAnswered, answer.String()), nil
			}
			// The message is the runner's, and is said to be: the model
			// must not take it for the person's.
			if err := h.say(convo.NoteContinue, more.Text); err != nil {
				return h.endFailed(proto.ClassHarness, err)
			}
			// Asked for words only, the model's next answer ends the turn.
			words = words || more.NoCalls
			continue
		}
		results, err := h.runCalls(ctx, calls)
		if err != nil {
			if ctx.Err() != nil {
				return h.endFailed(proto.ClassHarness, ctx.Err())
			}
			return h.endFailed(proto.ClassHarness, err)
		}
		// The watch reads the calls in the order the model made them, whatever
		// order they returned in.
		var found streak
		for i, c := range calls {
			watch.add(h.cfg.Loop, h.display(c.Name), c.Arguments, results[i])
			// Looked for after every call, so a streak inside one reply's
			// calls is seen even when a later call of the reply ends it.
			if s := watch.repeating(h.cfg.Loop); s.found() {
				found = s
				watch.reset()
			}
		}
		// The calls of a reply that holds a word were made with it.
		if worded {
			quiet, spoke = 0, true
		} else {
			quiet += len(calls)
		}
		if l := h.cfg.Loop; !found.found() && l != nil && l.Quiet > 0 && spoke && quiet >= l.Quiet {
			found = streak{quiet: quiet}
		}
		if !reasoned {
			unreasoned++
		}
		if l := h.cfg.Loop; !found.found() && l != nil && l.Unreasoned > 0 && thought && unreasoned >= l.Unreasoned {
			found = streak{unreasoned: unreasoned}
		}
		// A streak is answered after the results of all the reply's calls:
		// with a message; after enough of those, with a summary in place of
		// the conversation; and, once that has been done, by ending the
		// turn.
		if found.found() {
			quiet, unreasoned = 0, 0
			escalate := h.cfg.Loop.EscalateAfter > 0 && told >= h.cfg.Loop.EscalateAfter
			spent := summaries >= h.cfg.Loop.Summaries
			switch {
			// Only calls that repeat end a turn, and only once the model
			// has been told they will: a model that works in silence may
			// still be working.
			case escalate && spent && found.repeats() && warned:
				return h.endLoop(found), nil
			case escalate && !spent:
				summaries++
				told, warned = 0, false
				switch err := h.summariseLoop(ctx, found); {
				case errors.Is(err, errNoSummary):
					// No summary could be had, so the model is told once
					// more in its place.
					if err := h.nudge(ctx, found, false); err != nil {
						return h.endFailed(proto.ClassHarness, err)
					}
				case err != nil:
					return h.endModelError(err)
				default:
					watch.forget()
				}
			default:
				told++
				last := found.repeats() && h.cfg.Loop.EscalateAfter > 0 && told >= h.cfg.Loop.EscalateAfter && spent
				warned = warned || last
				if err := h.nudge(ctx, found, last); err != nil {
					return h.endFailed(proto.ClassHarness, err)
				}
			}
		}
		// The overseer's periodic check, when it is due, runs beside the
		// request that follows.
		h.startCheck(ctx, step, len(calls))
		// So does what the runner sent while they ran.
		if _, err := h.steered(); err != nil {
			return h.endFailed(proto.ClassHarness, err)
		}
	}
}

// unanswered reports whether the conversation's last message is the prompt
// text and nothing of the model's has followed it.
func (h *Harness) unanswered(text string) bool {
	entries := h.log.Entries()
	for i := len(entries) - 1; i >= 0; i-- {
		switch e := entries[i]; e.Kind {
		case convo.KindUser:
			return e.Note == "" && e.Text == text
		case convo.KindAssistant, convo.KindCall, convo.KindResult, convo.KindStub, convo.KindCompaction:
			return false
		}
	}
	return false
}

// nearWindow reports whether the conversation has reached the size at which
// it is summarised: the configured share of the model's window, or what
// leaves less of the window than a summary of it needs (a summary asked for
// later than that would have no room to be written in), or the configured
// size in tokens, whichever comes first.
func (h *Harness) nearWindow() bool {
	at := h.summariseAt()
	if at <= 0 {
		return false
	}
	now := h.contextTokens()
	return float64(now) >= at && now > h.compactPast
}

// summariseAt is the size in tokens at which the conversation is
// summarised, zero when it never is. It follows from the configuration and
// the window alone; how many bytes a token has run at moves the estimate of
// the conversation, never this.
func (h *Harness) summariseAt() float64 {
	c, w := h.cfg.Compaction, h.window()
	if c == nil {
		return 0
	}
	at := float64(c.MaxTokens)
	// With an overseer to hold the thread, the model is summarised at a
	// working size well inside its window.
	if work := float64(h.workingSize()); work > 0 && (at <= 0 || work < at) {
		at = work
	}
	if w > 0 {
		share := min(c.Threshold*float64(w), float64(w-int64(h.summaryBudget())-w/20))
		if at <= 0 || share < at {
			at = share
		}
	}
	return max(at, 0)
}

// ending asks the runner whether the turn ends on the model's answer. With
// no one to ask it does.
func (h *Harness) ending(ctx context.Context) (Ending, error) {
	if h.Gate == nil {
		return Ending{}, nil
	}
	// The wait is set up before the event is written, so an answer that
	// comes at once finds it.
	answer := h.Gate()
	h.emit(proto.Event{Type: proto.TypeTurnEnding})
	a, err := answer(ctx)
	if err != nil || a.Text != "" || !a.Reading || !h.overseerReads() {
		return a, err
	}
	return h.reading(ctx), nil
}

// display is a tool's name as the harness repeats it to the model: the name
// of a tool the gateway listed, and "a tool" for any other, which is the
// model's own text.
func (h *Harness) display(name string) string {
	if h.known[name] {
		return name
	}
	return "a tool"
}

// recoverCut takes a reply the output limit cut off out of what the model
// is sent, and tells the model. n is how many this turn has now had.
func (h *Harness) recoverCut(reply *llm.Response, n int) error {
	kind, calls, chars := cutKind(reply)
	for i := range calls {
		calls[i] = h.display(calls[i])
	}
	if err := h.log.Append(convo.Entry{Kind: convo.KindStub, Text: cutStub(kind, calls, chars), Reason: kind}); err != nil {
		return err
	}
	last := n >= h.cfg.LengthRecoveries
	if err := h.say(convo.NoteCut, cutInstruction(kind, calls, chars, last)); err != nil {
		return err
	}
	h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnLengthRecovery, Reason: kind, Count: n,
		Text: fmt.Sprintf("A reply cut off at the output limit (%s) was taken out of the conversation and the model was told why (%d of %d).", kind, n, h.cfg.LengthRecoveries)})
	return nil
}

// emptyReplies is how many replies with no text and no call may follow one
// another before the turn ends: the model is asked again after each but the
// last.
const emptyReplies = 1

const (
	// emptyStub is the assistant message kept in place of a reply that
	// held no text and no call.
	emptyStub = "[This answer held no text and no tool call.]"
	// emptyNote tells the model what its reply held and what to do now.
	emptyNote = runtimeNote + "your last answer held no text and no tool call, so there was nothing to act on. " +
		"Take the next step of the task with a tool call, or give your final answer. " +
		"Another answer with nothing in it ends the turn."
	// emptyWordsNote is emptyNote for a reply asked for in words only.
	emptyWordsNote = runtimeNote + "your last answer held no text, and no tool call is run now. " +
		"Give your final answer in words, from what you have."
)

// emptyReply puts a stub in place of a reply that held no text and no call,
// so the model is sent a message of its own where the reply was, and, when
// the model is to be asked again, tells it so. n is how many such replies
// have now followed one another.
func (h *Harness) emptyReply(n int, words bool) error {
	if err := h.log.Append(convo.Entry{Kind: convo.KindStub, Text: emptyStub, Reason: convo.NoteEmpty}); err != nil {
		return err
	}
	note := emptyNote
	if words {
		note = emptyWordsNote
	}
	text := "A reply of the model held no text and no tool call, and the model was asked again."
	if n > emptyReplies {
		text = "A reply of the model held no text and no tool call, as the one before it did, and the turn ended there."
	} else if err := h.say(convo.NoteEmpty, note); err != nil {
		return err
	}
	h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnEmptyReply, Count: n, Text: text})
	return nil
}

// refusedStub is the assistant message kept in place of a reply the model
// declined to give or its server's filter stopped.
const refusedStub = "[This answer was withheld by the model's provider. Nothing of it was kept in the conversation.]"

// refused takes a refused reply out of what the model is sent, so that
// neither what arrived of it nor the server's words go back to the model as
// its own answer, and reports the refusal as the turn's failure, with the
// server's words where it gave any.
func (h *Harness) refused(reply *llm.Response) error {
	if err := h.log.Append(convo.Entry{Kind: convo.KindStub, Text: refusedStub, Reason: string(llm.FinishRefusal)}); err != nil {
		return err
	}
	text := "the model's provider refused the reply"
	if word := clip(reply.Stop, stopWordLimit); word != "" {
		text += fmt.Sprintf(" (%q)", word)
	}
	category := clip(reply.Category, stopWordLimit)
	if category != "" {
		text += fmt.Sprintf(", category %q", category)
	}
	if words := clip(reply.Refusal, refusalLimit); words != "" {
		text += ": " + words
	}
	h.emit(proto.Event{Type: proto.TypeError, Class: proto.ClassRefusal, Category: category, Text: text})
	return nil
}

// endUnknown ends a turn whose reply the model's server ended for a reason
// the harness does not know. word is the server's word for it, and text
// what the model had written.
func (h *Harness) endUnknown(word, text string) string {
	word = clip(word, stopWordLimit)
	said := "a reason it did not name"
	if word != "" {
		said = fmt.Sprintf("a reason the harness does not know (%q)", word)
	}
	h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnStopReason, StopReason: word,
		Text: "The model's server ended a reply for " + said + ", so the reply was not taken for an answer and the turn ended there."})
	return h.endWith(proto.Event{Reason: proto.EndStopReason, StopReason: word, Text: text})
}

// What is passed on of a server's word for why a reply ended, and of the
// words it gave with a refusal, in characters at most. Both are the
// server's, and neither is trusted to be short: each goes out in one event,
// which its reader takes as one line.
const (
	stopWordLimit = 80
	refusalLimit  = 4000
)

// clip is s without the space around it, cut to limit characters.
func clip(s string, limit int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit])
	}
	return s
}

// nudge tells the model, after the results of a streak of repeated calls, to
// reach its goal another way. The turn goes on. last says the next streak
// ends the turn.
func (h *Harness) nudge(ctx context.Context, s streak, last bool) error {
	earlier := 0
	for _, e := range h.log.Entries() {
		if e.Kind == convo.KindUser && e.Note == convo.NoteNudge {
			earlier++
		}
	}
	said := h.overseerRung(ctx, s, nudgeText(s, earlier, last), last)
	if err := h.say(convo.NoteNudge, said); err != nil {
		return err
	}
	switch {
	case s.unreasoned > 0:
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnLoopNudge, Count: s.unreasoned, Reason: proto.NudgeUnreasoned,
			Text: fmt.Sprintf("%d replies in a row made calls with no reasoning, from a model that had reasoned; the model was told to think before its next call.", s.unreasoned)})
		return nil
	case !s.repeats():
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnLoopNudge, Count: s.quiet, Reason: proto.NudgeQuiet,
			Text: fmt.Sprintf("%d calls in a row with no word of reasoning or text; the model was told to take stock.", s.quiet)})
		return nil
	}
	names := s.names()
	text := fmt.Sprintf("%d identical rounds of calls (%s) in a row; the model was told to reach its goal another way.", s.times, joinNames(names))
	if len(s.round) == 0 {
		text = fmt.Sprintf("%d of the last %d calls (%s) repeated earlier calls with the same results; the model was told to reach its goal another way.", s.times, s.window, joinNames(names))
	}
	h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnLoopNudge, Tool: names[0], Count: s.times, Text: text})
	return nil
}

// loopSummaries is how many summaries made for repeated calls the
// conversation, as the model is sent it, rests on: one when it opens with
// such a summary, which a turn or a process that carries the conversation on
// counts as its own.
func (h *Harness) loopSummaries() int {
	entries := h.log.Entries()
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == convo.KindCompaction {
			if entries[i].Reason == reasonLoop {
				return 1
			}
			break
		}
	}
	return 0
}

// summariseLoop replaces the conversation with a summary of it because the
// model kept repeating calls after it was told, and tells the model why
// after the summary. errNoSummary says none could be had and the
// conversation is as it was.
func (h *Harness) summariseLoop(ctx context.Context, s streak) error {
	if h.cfg.Compaction == nil {
		return errNoSummary
	}
	h.loopStreak = s.kind()
	err := h.compact(ctx, reasonLoop, 0)
	h.loopStreak = ""
	if err != nil {
		return err
	}
	return h.say(convo.NoteNudge, h.overseerRung(ctx, s, loopSummaryNote(s), false))
}

// endLoop ends a turn in which the model went on repeating calls after it
// was told and after the conversation was summarised.
func (h *Harness) endLoop(s streak) string {
	h.fail(proto.ClassLoop, "loop detected: the model kept repeating calls ("+joinNames(s.names())+
		") that returned nothing new, after it was told and after the conversation was replaced by a summary")
	return h.end(proto.EndLoop, "")
}

// delta passes a piece of a streaming reply on as an event.
func (h *Harness) delta(d llm.Delta) {
	switch d.Kind {
	case llm.Text:
		h.said.WriteString(d.Text)
		h.emit(proto.Event{Type: proto.TypeText, Text: d.Text})
	case llm.Reasoning:
		h.emit(proto.Event{Type: proto.TypeReasoning, Text: d.Text})
	}
}

// record writes a whole reply, its token count and its times to the log
// and reports the count.
func (h *Harness) record(reply *answered) error {
	if err := h.log.Append(convo.Entry{Kind: convo.KindAssistant, Parts: reply.Parts, Finish: string(reply.Finish)}); err != nil {
		return err
	}
	return h.usage(reply, "")
}

// usage records one answered model request (its token count, the model
// that answered and its times) and reports it. what is "" for a request of
// the conversation, and says what else the request was.
func (h *Harness) usage(reply *answered, what string) error {
	if err := h.declined(reply); err != nil {
		return err
	}
	u := reply.Usage
	model := modelName(reply.Model)
	started, first, ended := stamp(reply.started), stamp(reply.firstByte), stamp(reply.ended)
	if err := h.log.Append(convo.Entry{
		Kind: convo.KindUsage, Usage: &u, Reason: what,
		Model: model, Started: started, FirstByte: first, Ended: ended,
	}); err != nil {
		return err
	}
	h.emit(proto.Event{Type: proto.TypeUsage, Usage: &proto.Usage{
		Input: u.Input, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output,
		CacheReported: u.CacheReported,
		ContextTokens: u.Input + u.CacheRead + u.CacheWrite,
		ContextLimit:  h.window(),
		CostUSD:       h.cost(),
		Model:         model,
		Request:       what,
		Started:       started, FirstByte: first, Ended: ended,
	}})
	return nil
}

// declined records and reports each attempt at a request that its model
// declined before the provider's fallback model answered it: the decline,
// as a fallback warning naming both models, and the attempt's token count,
// as the usage of a declined request.
func (h *Harness) declined(reply *answered) error {
	for i, d := range reply.Declined {
		to := reply.Model
		if i+1 < len(reply.Declined) {
			to = reply.Declined[i+1].Model
		}
		from, to, category := modelName(d.Model), modelName(to), clip(d.Category, stopWordLimit)
		u := d.Usage
		if err := h.log.Append(convo.Entry{Kind: convo.KindUsage, Usage: &u, Reason: proto.RequestDeclined, Model: from}); err != nil {
			return err
		}
		text := "The model declined the request"
		if from != "" {
			text = "The model " + from + " declined the request"
		}
		if category != "" {
			text += fmt.Sprintf(" (category %q)", category)
		}
		text += ", and its provider sent it on to"
		if to != "" {
			text += " " + to
		} else {
			text += " another model"
		}
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnFallback, From: from, To: to, Category: category, Text: text + "."})
		h.emit(proto.Event{Type: proto.TypeUsage, Usage: &proto.Usage{
			Input: u.Input, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output,
			CacheReported: u.CacheReported,
			ContextTokens: u.Input + u.CacheRead + u.CacheWrite,
			ContextLimit:  h.window(),
			CostUSD:       h.cost(),
			Model:         from,
			Request:       proto.RequestDeclined,
		}})
	}
	return nil
}

// cost is what the conversation's recorded requests have cost at the
// configuration's prices, zero when it gave none: a request another model
// answered in the configured one's place at that model's prices where the
// configuration gives them. It is counted from the record, so it is the
// same after the harness is started again.
func (h *Harness) cost() float64 {
	var total float64
	for _, e := range h.log.Entries() {
		if e.Kind != convo.KindUsage || e.Usage == nil {
			continue
		}
		// A request of the overseer's is costed at its model's prices, and
		// counts toward the one cost of the run.
		if e.By == convo.ByOverseer {
			if h.cfg.Overseer != nil {
				total += requestCost(h.cfg.Overseer.Model, e)
			}
			continue
		}
		total += requestCost(h.cfg.Model, e)
	}
	return total / 1e6
}

// prepare readies one call to be sent: it reports the call, answers it
// without sending it when it cannot or may not be sent, and asks the
// runner's permission. The error is non-nil only when the log could not be
// written or the turn was cancelled.
func (h *Harness) prepare(ctx context.Context, p *pending) error {
	c := p.call
	args := json.RawMessage(c.Arguments)
	if strings.TrimSpace(c.Arguments) == "" {
		args = json.RawMessage(`{}`)
	}
	if h.cfg.Scrub != nil {
		// What the tool is given, and what the event shows, holds no
		// secret-shaped value. The model's own message keeps its words.
		args = scrubArguments(args)
	}
	p.args = args
	h.emit(proto.Event{Type: proto.TypeToolCall, CallID: c.CallID, Tool: c.Name, Arguments: validJSON(args)})

	var obj map[string]json.RawMessage
	switch {
	case !h.known[c.Name]:
		return h.answer(p, llm.Part{Failed: true, Text: fmt.Sprintf("Not run: there is no tool named %q.", c.Name)})
	case json.Unmarshal(args, &obj) != nil || obj == nil:
		return h.answer(p, llm.Part{Failed: true, Text: notRunArguments})
	}

	if h.Permit != nil {
		answer := h.Permit(c.CallID)
		h.emit(proto.Event{Type: proto.TypePermission, CallID: c.CallID, Tool: c.Name})
		switch ok, err := answer(ctx); {
		case err != nil && h.stopped():
			if rerr := h.answer(p, llm.Part{Failed: true, Text: notRunStopped}); rerr != nil {
				return rerr
			}
			return err
		case err != nil:
			return err
		case !ok:
			// The denial is the call's result: the model reads it and the
			// turn goes on.
			return h.answer(p, llm.Part{Failed: true, Text: notRunDenied})
		}
	}
	return nil
}

// answer gives a call that is not sent its result.
func (h *Harness) answer(p *pending, r llm.Part) error {
	p.answered = true
	text, err := h.resultEvent(p.call, p.place, r, p.limit, false, untimed)
	p.result = text
	return err
}

// send runs one prepared call through the gateway. The call is recorded
// before it is sent and its result after, so a call is never sent twice.
// The error is non-nil only when the log could not be written or the turn
// was cancelled.
func (h *Harness) send(ctx context.Context, p *pending) error {
	c := p.call
	if err := h.log.Append(convo.Entry{Kind: convo.KindCall, CallID: c.CallID, Place: p.place}); err != nil {
		return err
	}
	// The call's own limit ends the wait for its answer and nothing else:
	// the model reads that the call timed out, and the turn goes on.
	waited, release := ctx, context.CancelFunc(func() {})
	limit := time.Duration(h.cfg.CallTimeoutSeconds) * time.Second
	if limit > 0 {
		waited, release = context.WithTimeoutCause(ctx, limit, errCallTimeout)
	}
	sent := h.Now()
	res, err := h.src.CallTool(waited, c.Name, p.args)
	// An answer the gateway gave as the limit passed is its answer still.
	timedOut := errors.Is(err, context.DeadlineExceeded) && errors.Is(context.Cause(waited), errCallTimeout)
	release()
	took := max(h.Now().Sub(sent), 0)
	var r llm.Part
	unchanged, ended := false, false
	switch {
	case err != nil && ctx.Err() != nil:
		if !h.stopped() {
			return ctx.Err()
		}
		// The call was sent and its answer never read.
		r, took, ended = llm.Part{Failed: true, Text: stoppedDuring}, untimed, true
	case timedOut:
		r = llm.Part{Failed: true, Text: fmt.Sprintf(timedOutCall, spell(limit))}
	case err != nil:
		// The gateway's refusal, or a failure to reach it, is the call's
		// result: the model can read why and choose what to do.
		r = llm.Part{Failed: true, Text: err.Error()}
	default:
		r, unchanged = resultPart(res)
	}
	text, rerr := h.resultEvent(c, p.place, r, p.limit, unchanged, took)
	p.result = text
	if rerr != nil {
		return rerr
	}
	if ended {
		return ctx.Err()
	}
	return nil
}

// spell writes a time limit of whole seconds as a person says it.
func spell(d time.Duration) string {
	unit, n := "second", int(d/time.Second)
	if d >= time.Minute && d%time.Minute == 0 {
		unit, n = "minute", int(d/time.Minute)
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", n, unit)
}

// resultPart turns a tool's result into what the model is sent. Text items
// are joined; an embedded resource's text is passed on whole after them;
// images stay images. unchanged reports that a resource was passed on.
func resultPart(res *mcp.Result) (part llm.Part, unchanged bool) {
	var text []string
	said := false
	for _, c := range res.Content {
		switch {
		case c.Type == "text":
			text = append(text, c.Text)
			said = said || strings.TrimSpace(c.Text) != ""
		case c.Type == "image" && c.Data != "":
			part.Images = append(part.Images, llm.Image{MediaType: c.MimeType, Data: c.Data})
		case c.Type == "image" || c.Type == "audio":
			text = append(text, fmt.Sprintf("The tool returned %s%s, which is not passed on.", kindOf(c.Type), typed(c.MimeType)))
		case c.Type == "resource_link":
			link := "A linked resource: " + strings.TrimSpace(c.Name+" <"+c.URI+">") + typed(c.MimeType)
			if d := strings.TrimSpace(c.Description); d != "" {
				link += ": " + d
			}
			text = append(text, link)
		case c.Type == "resource" && c.Resource != nil && c.Resource.Text != "":
			text = append(text, c.Resource.Text)
			said = said || strings.TrimSpace(c.Resource.Text) != ""
			unchanged = true
		case c.Type == "resource" && c.Resource != nil && c.Resource.Blob != "":
			text = append(text, fmt.Sprintf("The tool returned the bytes of %s%s, which are not passed on.", c.Resource.URI, typed(c.Resource.MimeType)))
		case c.Type == "resource":
			text = append(text, "The tool returned a resource with nothing in it the harness reads.")
		default:
			text = append(text, fmt.Sprintf("The tool returned content of a kind the harness does not read (%q).", c.Type))
		}
	}
	// A tool that declares its output's shape may answer with that alone;
	// with no text beside it, the structured result is the text. A text
	// beside it is, by the protocol, its serialised form or what the tool
	// chose to say of it, so it is not repeated.
	if !said && len(bytes.TrimSpace(res.StructuredContent)) > 0 && string(bytes.TrimSpace(res.StructuredContent)) != "null" {
		text = append([]string{string(bytes.TrimSpace(res.StructuredContent))}, text...)
	}
	part.Text = strings.Join(text, "\n")
	part.Failed = res.IsError
	return part, unchanged
}

// kindOf names a kind of content as the model is told of it.
func kindOf(typ string) string {
	if typ == "audio" {
		return "audio"
	}
	return "an image"
}

// typed is a media type in brackets after what it types, or nothing.
func typed(mimeType string) string {
	if mimeType = strings.TrimSpace(mimeType); mimeType == "" {
		return ""
	}
	return " (" + mimeType + ")"
}

// shape is a result as the model is sent it: scrubbed, but for a tool whose
// results are passed on as they are, and held to limit bytes (none when
// limit is not above zero).
func (h *Harness) shape(c llm.Part, r llm.Part, limit int) llm.Part {
	r.Kind, r.CallID, r.Name = llm.Result, c.CallID, c.Name
	if h.cfg.Scrub != nil && !h.unchanged[c.Name] {
		r.Text = scrubText(r.Text)
	}
	r.Text, _ = cutResult(r.Text, limit)
	return r
}

// resultLimit is the result policy's size, or zero with none.
func (h *Harness) resultLimit() int {
	if h.cfg.Results == nil {
		return 0
	}
	return h.cfg.Results.MaxBytes
}

// result records a call's result without reporting it as an event: the
// result of a call that was never offered to the gateway. The record holds
// what the model is sent.
func (h *Harness) result(c llm.Part, place int, r llm.Part) error {
	r = h.shape(c, r, h.resultLimit())
	return h.log.Append(convo.Entry{Kind: convo.KindResult, CallID: c.CallID, Place: place, Result: &r})
}

// untimed is the time taken by a call that has none: one the harness did
// not send, or whose answer it did not wait for.
const untimed = time.Duration(-1)

// resultEvent records a call's result and reports it, and returns the
// result as the model is sent it. place is the call's place in its reply,
// limit the most bytes the result may hold (shape), and took how long the
// tool took to answer, or untimed.
func (h *Harness) resultEvent(c llm.Part, place int, r llm.Part, limit int, unchanged bool, took time.Duration) (string, error) {
	r = h.shape(c, r, limit)
	var ms *int64
	if took >= 0 {
		n := took.Milliseconds()
		ms = &n
	}
	if err := h.log.Append(convo.Entry{Kind: convo.KindResult, CallID: c.CallID, Place: place, Result: &r, DurationMS: ms}); err != nil {
		return r.Text, err
	}
	ev := proto.Event{Type: proto.TypeToolResult, CallID: c.CallID, Tool: c.Name, Failed: r.Failed, Unchanged: unchanged, DurationMS: ms}
	if !unchanged {
		ev.Text = r.Text
	}
	h.emit(ev)
	return r.Text, nil
}

func (h *Harness) end(reason, text string) string {
	return h.endWith(proto.Event{Reason: reason, Text: text})
}

// endWith closes the turn with ev as its turn_end, and returns ev's reason.
func (h *Harness) endWith(ev proto.Event) string {
	if h.OnTurnEnd != nil {
		h.OnTurnEnd()
	}
	ev.Type, ev.Conversation = proto.TypeTurnEnd, h.conv
	h.emit(ev)
	return ev.Reason
}

func (h *Harness) fail(class, text string) {
	h.emit(proto.Event{Type: proto.TypeError, Class: class, Text: text})
}

func (h *Harness) endFailed(class string, err error) (string, error) {
	if h.stopped() {
		return h.endStopped(), nil
	}
	h.fail(class, err.Error())
	return h.end(proto.EndError, ""), err
}

// stopped reports whether the turn under way was told to stop.
func (h *Harness) stopped() bool {
	return h.turn != nil && errors.Is(context.Cause(h.turn), ErrStopped)
}

// endStopped ends a turn the runner stopped. What the model had written of
// the reply it was stopped in is kept as its message, every call still open
// is given a result, and the model is told where the turn was stopped, so
// the conversation can go on from a whole record. Nothing here can undo
// the stop, so a record that cannot be written is left as it is: a call
// with no result is shown to the model as not run all the same.
func (h *Harness) endStopped() string {
	said := h.said.String()
	h.said.Reset()
	if strings.TrimSpace(said) != "" {
		_ = h.log.Append(convo.Entry{Kind: convo.KindAssistant, Parts: []llm.Part{{Kind: llm.Text, Text: said}}, Finish: string(llm.FinishOther)})
	}
	entries := h.log.Entries()
	last := -1
	for i, e := range entries {
		if e.Kind == convo.KindAssistant {
			last = i
		}
	}
	if last >= 0 {
		// The places of the calls that have a result, and, for results
		// recorded without a place, how many each call id has: a reply may
		// use an id for more than one call.
		placed, answered := map[int]bool{}, map[string]int{}
		for _, e := range entries[last+1:] {
			switch {
			case e.Kind != convo.KindResult:
			case e.Place > 0:
				placed[e.Place] = true
			default:
				answered[e.CallID]++
			}
		}
		place := 0
		for _, p := range entries[last].Parts {
			if p.Kind != llm.Call {
				continue
			}
			place++
			switch {
			case placed[place]:
				continue
			case answered[p.CallID] > 0:
				answered[p.CallID]--
				continue
			}
			_ = h.result(p, place, llm.Part{Failed: true, Text: notRunStopped})
		}
	}
	_ = h.say(convo.NoteStopped, stoppedNote)
	return h.end(proto.EndInterrupted, said)
}

// endModelError reports a failed model request with the class its client
// gave it and the server's own words.
func (h *Harness) endModelError(err error) (string, error) {
	if h.stopped() {
		return h.endStopped(), nil
	}
	var me *llm.Error
	if !errors.As(err, &me) {
		return h.endFailed(proto.ClassHarness, err)
	}
	h.emit(proto.Event{
		Type: proto.TypeError, Class: string(me.Class), Status: me.Status, Text: me.Message,
		RetryAfterSeconds: wholeSeconds(me.RetryAfter),
	})
	return h.end(proto.EndError, ""), err
}

// emit writes one event as a line.
func (h *Harness) emit(ev proto.Event) {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	h.seq++
	ev.V, ev.Seq = proto.Version, h.seq
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	_, _ = h.out.Write(append(line, '\n'))
}

// validJSON is raw when it is JSON, and raw as a JSON string otherwise, so
// an event always carries arguments a reader can parse.
func validJSON(raw json.RawMessage) json.RawMessage {
	if json.Valid(raw) {
		return raw
	}
	s, _ := json.Marshal(string(raw))
	return s
}
