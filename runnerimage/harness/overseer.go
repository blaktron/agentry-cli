package harness

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// The overseer is a second model that reads the whole record of the
// conversation beside the run's own model, which this file calls the
// executor. It is sent no tool and answers in text; the executor never
// sees its replies as replies of its own, only what the harness makes of
// them.

// What the overseer is told and asked.
const (
	// overseerSystem opens the overseer's system prompt. The executor's
	// own system prompt and its tools follow it, as text.
	overseerSystem = "You are the overseer of an agent that works on a task by calling tools. " +
		"You call no tool and take no action yourself. You are shown the agent's whole conversation as text, " +
		"from the task to now, and each time you are asked for one thing; answer that and nothing else, in plain text.\n\n"
	overseerAgentHead = "The agent's own instructions:\n<<<\n"
	overseerAgentTail = "\n>>>\n\n"
	overseerToolsHead = "The tools the agent can call:\n"
	overseerNoTools   = "The agent has no tools.\n"
	// overseerSummaryAsk is the instruction a summary of the agent's
	// conversation is asked for with; its arguments are why one is wanted.
	// What follows the summary from the record (the task, the checklist and
	// the calls made) is not asked of it.
	overseerSummaryAsk = runtimeNote + "the agent's conversation is about to be replaced by a summary of it, %s. " +
		"Write that summary now as your whole reply, calling no tool, and write it to the agent that carries on, saying \"you\". " +
		"The agent gets only it, its tools and the runtime's record of the task, checklist and calls made, " +
		"so keep: problems met and how they were solved; options set aside and why; exact constraints and values; " +
		"the state now; what is open; details costly to find again; last, the next step, said exactly. " +
		"Carry over what still matters from an earlier summary. " +
		"The last reply's calls and their results may be kept beside the summary as they are: do not repeat them."
	// overseerOwnAsk asks for the summary the overseer's own view is replaced
	// by.
	overseerOwnAsk = runtimeNote + "your view of the conversation is about to be replaced by a summary of it, " +
		"because it is close to the most you can read at once. " +
		"Write it now as your whole reply, calling no tool: the task, what the agent has done and found, what is open, " +
		"what has been tried and failed, exact values and constraints, and where the agent is now. " +
		"Carry over what still matters from an earlier summary."
	// overseerWhy say why the agent's conversation is summarised, as
	// overseerSummaryAsk takes it.
	overseerWhySize = "because it is close to the most the agent's model can read at once"
	overseerWhyLoop = "because the agent kept repeating calls that return nothing new, and a fresh start from a summary is the way out. " +
		"Say in the summary which calls were repeated and what they showed, so they are not made again"
	overseerWhyQuiet = "because the agent made call after call without a word about what they showed, and a fresh start from a summary is the way out. " +
		"Say in the summary what the calls showed and what is still open"
	overseerWhyUnreasoned = "because the agent's recent replies made calls without reasoning about them, and a fresh start from a summary is the way out. " +
		"Say in the summary what is established, what is still open and which calls were made, so they are not made again"
	// overseerOwnOpen opens the summary of the overseer's own view.
	overseerOwnOpen = "Your view of the conversation up to this point was replaced by this summary of it:\n\n"
	// overseerToolLine is most of a tool's description the overseer is shown.
	overseerToolLine = 300
)

// UseOverseer sets the client the overseer's requests go to. Without it,
// or without an overseer in the configuration, there is none.
func (h *Harness) UseOverseer(c llm.Client) { h.over = c }

// overseerOn reports whether the run has an overseer.
func (h *Harness) overseerOn() bool { return h.over != nil && h.cfg.Overseer != nil }

// overseerSummarises reports whether the overseer writes the run's
// summaries.
func (h *Harness) overseerSummarises() bool { return h.overseerOn() && !h.cfg.Overseer.NoSummary }

// overseerWindow is the overseer's model's window in tokens, zero when
// unknown.
func (h *Harness) overseerWindow() int64 { return int64(h.cfg.Overseer.Model.ContextWindow) }

// overseerPrompt is the overseer's system prompt: its own, and after it
// the executor's system prompt and tools as text. It is built from the
// configuration and the tools the gateway lists, so it is the same on every
// request until they change.
func (h *Harness) overseerPrompt() string {
	var b strings.Builder
	b.WriteString(overseerSystem)
	if strings.TrimSpace(h.cfg.System) != "" {
		b.WriteString(overseerAgentHead + h.cfg.System + overseerAgentTail)
	}
	if len(h.tools) == 0 {
		b.WriteString(overseerNoTools)
		return b.String()
	}
	b.WriteString(overseerToolsHead)
	for _, t := range h.tools {
		line := strings.TrimSpace(strings.SplitN(t.Description, "\n", 2)[0])
		if len(line) > overseerToolLine {
			cut := overseerToolLine
			for cut > 0 && !utf8Start(line[cut]) {
				cut--
			}
			line = line[:cut] + "..."
		}
		b.WriteString("- " + t.Name)
		if line != "" {
			b.WriteString(": " + line)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// overseerBudget is the most output an overseer request that writes a
// summary asks for: the model's output limit, at most summaryOutputMost,
// and at most a quarter of its window.
func (h *Harness) overseerBudget() int {
	n := h.cfg.Overseer.Model.MaxOutputTokens
	w := h.overseerWindow()
	if n <= 0 {
		if w <= 0 {
			return 0
		}
		n = summaryOutputMost
	}
	n = min(n, summaryOutputMost)
	if w > 0 {
		n = min(n, int(max(w/4, 1)))
	}
	return n
}

// overseerView is the messages an overseer request carries: its view of the
// record, and the ask as the view's last text.
func (h *Harness) overseerView(ask string) []llm.Message {
	view := convo.ProjectOverseer(h.log.Entries())
	return appendUser(view, llm.Part{Kind: llm.Text, Text: ask})
}

// overseerSize estimates the tokens of an overseer request of msgs.
func (h *Harness) overseerSize(system string, msgs []llm.Message) int64 {
	return int64(float64(len(system)+messagesBytes(msgs)) / h.rate())
}

// overseerPoint is the size in tokens at which the overseer's own view is
// summarised, zero when it never is.
func (h *Harness) overseerPoint() float64 {
	o, w := h.cfg.Overseer, h.overseerWindow()
	at := float64(o.CompactAt)
	if w > 0 {
		share := o.Threshold
		if share <= 0 {
			share = proto.OverseerThreshold
		}
		held := min(share*float64(w), float64(w-int64(h.overseerBudget())-w/20))
		if at <= 0 || held < at {
			at = held
		}
	}
	return max(at, 0)
}

// overseerCall is one request to the overseer, built from the record as it
// stands, so it can be sent while the record goes on growing.
type overseerCall struct {
	system    string
	msgs      []llm.Message
	maxTokens int
	// retryTokens is the limit of one more request when the reply runs to
	// maxTokens, zero for none.
	retryTokens int
	estimate    int64
}

// guidanceLimit is the output limit of a request whose answer is answer
// tokens at most: room for the model's reasoning beyond it, kept within the
// overseer's model's own output limit and a quarter of its window.
func (h *Harness) guidanceLimit(answer int) int {
	return h.clipLimit(answer + proto.OverseerReasoningTokens)
}

// clipLimit is n kept within the overseer's model's own output limit and a
// quarter of its window.
func (h *Harness) clipLimit(n int) int {
	if m := h.cfg.Overseer.Model.MaxOutputTokens; m > 0 {
		n = min(n, m)
	}
	if w := h.overseerWindow(); w > 0 {
		n = min(n, int(max(w/4, 1)))
	}
	return n
}

// guidanceCall builds a request for an answer of the configured size, with
// the room for reasoning and one more request, of twice the limit, should
// the reply still run to it.
func (h *Harness) guidanceCall(ask string) overseerCall {
	answer := h.cfg.Overseer.GuidanceTokens
	if answer <= 0 {
		answer = proto.OverseerGuidanceTokens
	}
	limit := h.guidanceLimit(answer)
	c := h.prepareAsk(ask, limit)
	if again := h.clipLimit(2 * (answer + proto.OverseerReasoningTokens)); again > limit {
		c.retryTokens = again
	}
	return c
}

// prepareAsk builds a request: the overseer's view of the record with ask
// last.
func (h *Harness) prepareAsk(ask string, maxTokens int) overseerCall {
	system := h.overseerPrompt()
	msgs := h.overseerView(ask)
	return overseerCall{system: system, msgs: msgs, maxTokens: maxTokens, estimate: h.overseerSize(system, msgs)}
}

// send sends the request. It reads nothing of the harness that changes, so
// it may run beside the run's own requests.
func (h *Harness) sendAsk(ctx context.Context, c overseerCall) (*answered, error) {
	reply, err := h.streamTo(ctx, h.over, false, llm.Request{System: c.system, Messages: c.msgs, MaxTokens: c.maxTokens}, func(llm.Delta) {})
	if err != nil || reply.Finish != llm.FinishLength || c.retryTokens <= c.maxTokens {
		return reply, err
	}
	// The reply ran to the limit, which a model's reasoning counts toward:
	// one more request with more room, and no more. The first one cost its
	// tokens and is counted with it.
	again, err := h.streamTo(ctx, h.over, false, llm.Request{System: c.system, Messages: c.msgs, MaxTokens: c.retryTokens}, func(llm.Delta) {})
	if err != nil {
		return nil, err
	}
	again.earlier = append([]*answered{reply}, again.earlier...)
	return again, nil
}

// finishAsk records an answered request's count and returns its text. With
// keep the text is recorded as the overseer's reply under occasion.
func (h *Harness) finishAsk(reply *answered, c overseerCall, occasion string, keep bool) (string, error) {
	for _, e := range reply.earlier {
		if err := h.overseerUsage(e, occasion, c.estimate); err != nil {
			return "", err
		}
	}
	if err := h.overseerUsage(reply, occasion, c.estimate); err != nil {
		return "", err
	}
	var text strings.Builder
	for _, p := range reply.Parts {
		if p.Kind == llm.Text {
			text.WriteString(p.Text)
		}
	}
	switch reply.Finish {
	case llm.FinishLength:
		return "", errors.New("the overseer's reply ran to its output limit")
	case llm.FinishRefusal, llm.FinishOther:
		return "", errors.New("the overseer's model refused or ended its reply early")
	}
	out := strings.TrimSpace(text.String())
	if out == "" {
		return "", errors.New("the overseer's reply was empty")
	}
	if keep {
		if err := h.log.Append(convo.Entry{Kind: convo.KindOverseer, Text: out, Reason: occasion}); err != nil {
			return "", err
		}
	}
	return out, nil
}

// ask sends the overseer one request: its view of the record with ask last.
// It records the reply's count and, when keep, the reply itself under
// occasion. It returns the reply's text.
func (h *Harness) ask(ctx context.Context, occasion string, c overseerCall, keep bool) (string, error) {
	reply, err := h.sendAsk(ctx, c)
	if err != nil {
		return "", err
	}
	return h.finishAsk(reply, c, occasion, keep)
}

// overseerUsage records one answered overseer request and reports it. The
// size is the request's own count when the server gave one, else the
// estimate.
func (h *Harness) overseerUsage(reply *answered, what string, estimate int64) error {
	u := reply.Usage
	model := modelName(reply.Model)
	started, first, ended := stamp(reply.started), stamp(reply.firstByte), stamp(reply.ended)
	if err := h.log.Append(convo.Entry{
		Kind: convo.KindUsage, Usage: &u, Reason: what, By: convo.ByOverseer,
		Model: model, Started: started, FirstByte: first, Ended: ended,
	}); err != nil {
		return err
	}
	size := u.Input + u.CacheRead + u.CacheWrite
	if size == 0 {
		size = estimate
	}
	h.emit(proto.Event{Type: proto.TypeUsage, Usage: &proto.Usage{
		Input: u.Input, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output,
		CacheReported: u.CacheReported,
		ContextTokens: size,
		ContextLimit:  h.overseerWindow(),
		CostUSD:       h.cost(),
		Role:          proto.RoleOverseer,
		RoleCostUSD:   h.overseerCost(),
		Model:         model,
		Request:       what,
		Started:       started, FirstByte: first, Ended: ended,
	}})
	return nil
}

// overseerCost is what the overseer's recorded requests have cost at its
// model's prices, zero when the configuration gave none.
func (h *Harness) overseerCost() float64 {
	if !h.overseerOn() {
		return 0
	}
	var total float64
	for _, e := range h.log.Entries() {
		if e.Kind == convo.KindUsage && e.Usage != nil && e.By == convo.ByOverseer {
			total += requestCost(h.cfg.Overseer.Model, e)
		}
	}
	return total / 1e6
}

// requestCost is what the usage entry e cost, in millionths of a dollar, at
// m's prices; a request another model answered in m's place is costed at
// that model's prices where m gives them.
func requestCost(m proto.Model, e convo.Entry) float64 {
	if m.Prices == nil {
		return 0
	}
	p := *m.Prices
	if other, ok := m.OtherPrices[e.Model]; ok {
		p = other
	}
	u := e.Usage
	return float64(u.Input)*p.Input + float64(u.CacheRead)*p.CacheRead + float64(u.CacheWrite)*p.CacheWrite + float64(u.Output)*p.Output
}

// overseerFitView makes room in the overseer's view for a request of the
// size ask adds, replacing the view with a summary of it, written by the
// overseer, once it has reached its own point.
func (h *Harness) overseerFitView(ctx context.Context, ask string) error {
	at := h.overseerPoint()
	if at <= 0 {
		return nil
	}
	if float64(h.overseerSize(h.overseerPrompt(), h.overseerView(ask))) < at {
		return nil
	}
	entries := h.log.Entries()
	// A view that holds no reply of the agent's has nothing to summarise.
	replies := false
	for _, e := range entries[convo.OverseerLive(entries):] {
		replies = replies || e.Kind == convo.KindAssistant
	}
	if !replies {
		return nil
	}
	budget := h.overseerBudget()
	text, err := h.ask(ctx, proto.OccasionOwn, h.prepareAsk(overseerOwnAsk+fmt.Sprintf(summaryLength, summaryWords(budget)), budget), false)
	if err != nil {
		return err
	}
	return h.log.Append(convo.Entry{Kind: convo.KindOverseerCompaction, Text: overseerOwnOpen + text, By: convo.ByOverseer})
}

// overseerSummary asks the overseer for the summary the agent's
// conversation is about to be replaced by, because of reason. When it
// cannot be had a warning says so and ok is false: the executor writes the
// summary as it would without an overseer.
func (h *Harness) overseerSummary(ctx context.Context, reason string) (summary string, ok bool) {
	why := overseerWhySize
	if reason == reasonLoop {
		why = map[string]string{proto.NudgeQuiet: overseerWhyQuiet, proto.NudgeUnreasoned: overseerWhyUnreasoned}[h.loopStreak]
		if why == "" {
			why = overseerWhyLoop
		}
	}
	budget := h.overseerBudget()
	ask := fmt.Sprintf(overseerSummaryAsk, why) + fmt.Sprintf(summaryLength, summaryWords(budget))
	if c := h.cfg.Compaction; c != nil && c.Checkpoint != "" {
		ask += " " + c.Checkpoint
	}
	ask += summaryLedgerAsk
	err := h.overseerFitView(ctx, ask)
	if err == nil {
		var text string
		if text, err = h.ask(ctx, proto.OccasionSummary, h.prepareAsk(ask, budget), false); err == nil {
			var ledger string
			summary, ledger = splitAt(text, ledgerMarker)
			if summary == "" {
				err = errors.New("the overseer's reply held no summary")
			} else if err = h.log.Append(convo.Entry{Kind: convo.KindOverseer, Text: summary, Reason: proto.OccasionSummary}); err == nil && ledger != "" {
				// The ledger is recorded before the summary, so the
				// summary is followed by it.
				_, err = h.recordLedger(ledger)
			}
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", false
		}
		text := err.Error()
		var me *llm.Error
		if errors.As(err, &me) {
			text = me.Message
		}
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnOverseerFailed, Reason: proto.OccasionSummary,
			Text: "The overseer could not write the summary, so the model wrote it: " + clip(text, 300) + "."})
		return "", false
	}
	return summary, true
}

// overseerReads reports whether the overseer reads a turn's end.
func (h *Harness) overseerReads() bool { return h.overseerOn() && !h.cfg.Overseer.NoEnding }

// overseerRungs reports whether the overseer words the loop ladder's
// messages.
func (h *Harness) overseerRungs() bool { return h.overseerOn() && !h.cfg.Overseer.NoRungs }
