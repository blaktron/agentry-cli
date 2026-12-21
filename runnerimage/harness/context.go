package harness

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// How large a conversation is. The server's own count of a request is the
// truth; only what has been added since that request is estimated, from its
// bytes.
const (
	// bytesPerToken is the estimate until a request has been counted: text
	// in most languages and most code runs to between three and four bytes
	// a token.
	bytesPerToken = 3.5
	// imageBytes stands for one image, whose cost in tokens does not follow
	// its size in bytes.
	imageBytes = 7000
	// partBytes stands for what a part costs beside its text.
	partBytes = 16
)

// messagesBytes is the size of what msgs carry.
func messagesBytes(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		for _, p := range m.Parts {
			n += partSize(p)
		}
	}
	return n
}

func partSize(p llm.Part) int {
	return partBytes + len(p.Text) + len(p.Name) + len(p.Arguments) + len(p.Images)*imageBytes
}

// entrySize is the size of what one entry adds to the messages.
func entrySize(e convo.Entry) int {
	switch e.Kind {
	case convo.KindUser:
		return partBytes + len(e.Text)
	case convo.KindResult:
		if e.Result != nil {
			return partSize(*e.Result)
		}
	case convo.KindAssistant:
		n := 0
		for _, p := range e.Parts {
			n += partSize(p)
		}
		return n
	}
	return 0
}

// contextTokens estimates the size, in tokens, of the request the
// conversation would now make: the last counted request and its reply, plus
// what has been added since at the rate the counted requests have run at.
// With no counted request since the last summary, the whole of it is
// estimated.
func (h *Harness) contextTokens() int64 {
	entries := h.log.Entries()
	// The last counted request, unless a summary has replaced the
	// conversation it measured.
	last := -1
	for i := len(entries) - 1; i >= 0 && entries[i].Kind != convo.KindCompaction; i-- {
		// A summary request measures the conversation and the summary
		// both, so it is no measure of the conversation; and a server that
		// reported no count measured nothing.
		if u := entries[i].Usage; entries[i].Kind == convo.KindUsage && entries[i].By == "" && u != nil && entries[i].Reason == "" && u.Input+u.CacheRead+u.CacheWrite > 0 {
			last = i
			break
		}
	}
	if last < 0 {
		size := len(h.cfg.System) + h.toolBytes + messagesBytes(convo.Project(entries))
		return int64(float64(size) / h.rate())
	}
	// A reply is recorded before its count, so the count's output is the
	// reply before it, and every reply after it is one no count measured.
	u := entries[last].Usage
	tail := 0
	for _, e := range entries[last+1:] {
		tail += entrySize(e)
	}
	return u.Input + u.CacheRead + u.CacheWrite + u.Output + int64(float64(tail)/h.rate())
}

// rate is bytes a token, as the counted requests have run at, held between
// two and six so one odd count cannot throw every later estimate.
func (h *Harness) rate() float64 {
	if h.bytesPerToken <= 0 {
		return bytesPerToken
	}
	return min(max(h.bytesPerToken, 2), 6)
}

// calibrate notes that a request of size bytes was counted as tokens.
func (h *Harness) calibrate(bytes int, tokens int64) {
	if bytes > 4096 && tokens > 0 {
		h.bytesPerToken = float64(bytes) / float64(tokens)
	}
}

// window is the model's window in tokens: the configuration's, or the one a
// server's refusal has taught the harness when the configuration gives none
// or a larger one (the server is the one that refuses); zero when neither
// is known.
func (h *Harness) window() int64 {
	w := int64(h.cfg.Model.ContextWindow)
	if h.learnedWindow > 0 && (w <= 0 || h.learnedWindow < w) {
		return h.learnedWindow
	}
	return w
}

// Why a compaction is made (convo.Entry.Reason).
const (
	reasonThreshold = proto.CompactionThreshold
	reasonOverflow  = proto.CompactionOverflow
	reasonRequest   = proto.CompactionRequest
	reasonLoop      = proto.CompactionLoop
)

// The summary request, and the message a summary reaches the model in.
const (
	// summaryAsk is the instruction a summary request ends with.
	// What follows the summary from the record (the task, the checklist
	// and the calls made) is not asked of it.
	summaryAsk = runtimeNote + "this conversation is about to be replaced by a summary of it, " +
		"%s. " +
		"Write it now as your whole reply, calling no tool. " +
		"Whoever carries on gets only it, the tools and the runtime's record of the task, checklist and calls made, " +
		"so keep: problems met and how they were solved; options set aside and why; exact constraints and values; " +
		"the state now; what is open; details costly to find again; last, the next step, said exactly. " +
		"Carry over what still matters from an earlier summary."
	// summaryWhySize and summaryWhyLoop are why, as summaryAsk says it.
	// The second also asks the summary to name what was repeated, so
	// whoever carries on does not make those calls again.
	summaryWhySize = "because it is close to the most the model can read at once"
	summaryWhyLoop = "because you have kept repeating calls that return nothing new, and a fresh start from a summary is the way out. " +
		"Say in the summary which calls you were repeating and what they showed, so they are not made again"
	// summaryWhyQuiet and summaryWhyUnreasoned are why for a streak of
	// calls made without a word, and of calls made without reasoning.
	summaryWhyQuiet = "because you have made call after call without a word about what they showed, and a fresh start from a summary is the way out. " +
		"Say in the summary what the calls showed and what is still open, so whoever carries on knows where things stand"
	summaryWhyUnreasoned = "because your recent replies made calls without reasoning about them, and a fresh start from a summary is the way out. " +
		"Say in the summary what you have established, what is still open and which calls you made, so they are not made again"
	// summaryLength says how long the summary may be; its argument is a
	// number of words.
	summaryLength = " Make it as short as it can be while it holds all of that, at most about %d words."
	// summaryShort is added when an earlier attempt ran to the output limit.
	summaryShort = " Keep it short: the last summary was cut off at the output limit and could not be used."
	// summaryHead opens every stored summary; summaryOpen and summaryClose
	// stand before and after one.
	summaryHead = runtimeNote + "the conversation up to this point was replaced by this summary of it, "
	summaryOpen = summaryHead + "to stay inside what the model can read at once.\n\n"
	// summaryOpenLoop stands before one made for repeated calls.
	summaryOpenLoop = summaryHead + "to make a fresh start after calls were repeated to no effect.\n\n"
	// summaryOpenQuiet and summaryOpenUnreasoned stand before one made for
	// calls made without a word, and for calls made without reasoning.
	summaryOpenQuiet      = summaryHead + "to make a fresh start after calls made without a word about what they showed.\n\n"
	summaryOpenUnreasoned = summaryHead + "to make a fresh start after calls made without reasoning about them.\n\n"
	summaryClose          = "\n\nCarry on with the task from where the summary says you are."
	// omitted opens a summary request that leaves out the oldest part of
	// the conversation.
	omitted = "[The earlier part of the conversation is left out of this request.]"
	// summaryResultBytes is how much of each tool result a bounded summary
	// request keeps.
	summaryResultBytes = 2048
	// summaryLevels is how many times a summary request is made smaller
	// before the harness gives up.
	summaryLevels = 3
	// summaryOutputMost is the most output a summary request asks for. A
	// summary longer than this has stopped summarising, and on a slow
	// server every token asked for is time the summary may take.
	summaryOutputMost = 16384
	// summaryWordsMost is the longest summary asked for, in words.
	summaryWordsMost = 2000
)

// summaryBudget is the most output a summary request asks for: the model's
// output limit, at most summaryOutputMost, and at most a quarter of the
// window. With no window known it is the output limit alone, held to
// summaryOutputMost, or zero, which leaves the limit to the server, when
// the configuration gives none: a server that is not told the window may
// refuse a request whose input and output together pass it.
func (h *Harness) summaryBudget() int {
	n := h.cfg.Model.MaxOutputTokens
	w := h.window()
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

// summaryOutput is the output a summary request of msgs asks for, and
// whether that leaves the summary room enough to be of use. A request
// whose input and output together pass the window is refused by most
// servers and cut by some, so the output is held to the room the input
// leaves, less a twentieth of the input for the estimate's error. Room
// below a quarter of the budget does not fit: the summary would be cut
// before it was of use.
func (h *Harness) summaryOutput(msgs []llm.Message) (maxTokens int, fits bool) {
	budget := h.summaryBudget()
	w := h.window()
	if w <= 0 || budget <= 0 {
		return budget, true
	}
	input := int64(float64(len(h.cfg.System)+h.toolBytes+messagesBytes(msgs)) / h.rate())
	room := w - input - input/20
	least := max(budget/4, 1)
	switch {
	case room >= int64(budget):
		return budget, true
	case room >= int64(least):
		return int(room), true
	}
	return least, false
}

// summaryWords is how long a summary is asked to be at most, in words:
// half its output budget, which leaves the rest to the words a token
// holds fewer of and to reasoning, and at most summaryWordsMost.
func summaryWords(budget int) int {
	if budget <= 0 {
		return summaryWordsMost
	}
	return max(min(budget/2, summaryWordsMost), 1)
}

// usageSummary marks the token count of a summary request in the record
// and in the event that reports it.
const usageSummary = proto.RequestSummary

// errNoSummary says no usable summary could be had.
var errNoSummary = errors.New("no summary of the conversation could be made")

// errNothingToSummarise is errNoSummary for a conversation that holds no
// reply a summary would stand for. Nothing was asked of the model.
var errNothingToSummarise = fmt.Errorf("%w: it holds no reply for a summary to replace", errNoSummary)

// Compact replaces the conversation with a summary of it because the runner
// asked, between turns. It writes exactly one warning that says how it went,
// compaction or compaction_failed, with the reason request. On an error the
// conversation is as it was.
func (h *Harness) Compact(ctx context.Context) error {
	h.turn = ctx
	err := h.compact(ctx, reasonRequest, 0)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errNothingToSummarise):
		// Nothing was asked of the model and no warning written: the one
		// below is this command's answer.
	case errors.Is(err, errNoSummary):
		// compact wrote the warning when the summary came to nothing.
		return err
	}
	text := err.Error()
	var me *llm.Error
	switch {
	case h.stopped():
		text = "the summary was given up when the runner stopped it"
	case errors.As(err, &me):
		text = me.Message
	}
	h.warnCompaction(proto.WarnCompactionFailed, reasonRequest, "The conversation was not summarised and is as it was: "+text+".", "")
	return err
}

// warnCompaction writes the warning that says how a compaction went. For
// one the runner asked for it is the command's answer, after which the
// compaction does nothing more.
func (h *Harness) warnCompaction(code, reason, text, summary string) {
	if reason == reasonRequest && h.OnTurnEnd != nil {
		h.OnTurnEnd()
	}
	ev := proto.Event{Type: proto.TypeWarning, Code: code, Reason: reason, Text: text, Summary: summary}
	if reason == reasonLoop {
		ev.Streak = h.loopStreak
	}
	h.emit(ev)
}

// compact replaces the conversation with a summary of it. The summary is
// asked for with the conversation as it stands and the instruction last, so
// the server reads what it has already cached; a request the server refuses
// as too long, or whose reply is cut off or empty, is made again smaller, at
// most summaryLevels times. first is the level to start at: 0 the whole
// conversation, 1 with every tool result bounded.
//
// It returns errNoSummary when no level gave a summary or there is nothing
// for one to replace, and the model's own error when a request failed
// otherwise.
func (h *Harness) compact(ctx context.Context, reason string, first int) error {
	entries := h.log.Entries()
	live := convo.Project(entries)
	keep := keepFrom(entries, h.keepBudget())
	before := h.contextTokens()
	// A summary stands for the replies it replaces. With none before what
	// is kept there is nothing for one to stand for, and asking would only
	// add to the conversation.
	replaces := false
	end := keep
	if end == 0 {
		end = len(entries)
	}
	for _, e := range entries[convo.Live(entries):end] {
		replaces = replaces || e.Kind == convo.KindAssistant
	}
	if !replaces {
		return errNothingToSummarise
	}

	var summary string
	short := false
	// The overseer, when the run has one, writes the summary from its whole
	// view of the record. The model writes it, as it would without one,
	// when the overseer cannot.
	writtenBy := ""
	if h.overseerSummarises() {
		if text, ok := h.overseerSummary(ctx, reason); ok {
			summary, writtenBy = text, convo.ByOverseer
		}
	}
	for level := first; level <= summaryLevels && summary == ""; level++ {
		why := summaryWhySize
		if reason == reasonLoop {
			why = map[string]string{proto.NudgeQuiet: summaryWhyQuiet, proto.NudgeUnreasoned: summaryWhyUnreasoned}[h.loopStreak]
			if why == "" {
				why = summaryWhyLoop
			}
		}
		ask := fmt.Sprintf(summaryAsk, why) + fmt.Sprintf(summaryLength, summaryWords(h.summaryBudget()))
		if c := h.cfg.Compaction; c != nil && c.Checkpoint != "" {
			ask += " " + c.Checkpoint
		}
		if short {
			ask += summaryShort
		}
		// A summary made for a loop sees each repeat once. Any other is
		// asked for of the conversation as it stands, which the server has
		// read already: reading a long one again costs a server of the
		// person's own more than the repeats would save.
		input := live
		if reason == reasonLoop {
			input = foldRepeats(live)
		}
		msgs := summaryInput(input, level)
		msgs = appendUser(msgs, llm.Part{Kind: llm.Text, Text: ask})
		// A request that would leave the summary no room is not sent: the
		// next level is smaller. The last level is sent whatever room it
		// leaves, since it is the last chance of a summary.
		maxTokens, fits := h.summaryOutput(msgs)
		if !fits && level < summaryLevels {
			continue
		}
		reply, err := h.stream(ctx, llm.Request{
			System: h.cfg.System, Messages: msgs, Tools: h.tools, MaxTokens: maxTokens,
		}, func(llm.Delta) {})
		if err != nil {
			if llm.IsError(err, llm.Overflow) {
				h.learn(err, msgs)
				continue
			}
			return err
		}
		// A summary request is a request like any other: counted and paid.
		if err := h.usage(reply, usageSummary); err != nil {
			return err
		}
		var text strings.Builder
		for _, p := range reply.Parts {
			if p.Kind == llm.Text {
				text.WriteString(p.Text)
			}
		}
		// A summary that ran to the output limit stops mid-thought, and
		// the conversation it stands for would be lost with it.
		if reply.Finish == llm.FinishLength {
			short = true
			continue
		}
		// So does one the model's provider refused or ended early: what
		// arrived of it is not a summary of the conversation.
		if reply.Finish == llm.FinishRefusal || reply.Finish == llm.FinishOther {
			continue
		}
		summary = strings.TrimSpace(text.String())
	}
	if summary == "" {
		h.warnCompaction(proto.WarnCompactionFailed, reason, "The conversation could not be summarised, so it was left as it was.", "")
		return errNoSummary
	}

	stored := summaryOpen + summary
	if reason == reasonLoop {
		open := map[string]string{proto.NudgeQuiet: summaryOpenQuiet, proto.NudgeUnreasoned: summaryOpenUnreasoned}[h.loopStreak]
		if open == "" {
			open = summaryOpenLoop
		}
		stored = open + summary
	}
	// What the model could lose in a summary follows it, from the record.
	if back := putBack(entries, keep, h.cfg.Scrub != nil); back != "" {
		stored += "\n\n" + back
	}
	if c := h.cfg.Compaction; c != nil && c.Notes != "" {
		stored += "\n\nYour notes are in " + c.Notes + ": read that file before anything else, then go on from where it says you are, and keep it up to date."
	}
	stored += summaryClose
	if err := h.log.Append(convo.Entry{Kind: convo.KindCompaction, Text: stored, KeepFrom: keep, Reason: reason, Window: int(h.learnedWindow), By: writtenBy}); err != nil {
		return err
	}
	after := h.contextTokens()
	// What a summary leaves may itself be near the window. Another summary
	// of it would gain nothing, so none is made until it has grown.
	h.compactPast = after + after/10
	h.emit(proto.Event{Type: proto.TypeUsage, Usage: &proto.Usage{
		ContextTokens: after, ContextLimit: h.window(), Compacted: true, CostUSD: h.cost(),
	}})
	h.warnCompaction(proto.WarnCompaction, reason,
		fmt.Sprintf("The conversation was replaced by a summary of it (about %d tokens before, about %d after).", before, after), stored)
	return nil
}

// learn takes what a refusal says of the model's window: the window it
// states, else, where none is known at all, the size of the request it
// refused, which the window is no larger than.
func (h *Harness) learn(err error, refused []llm.Message) {
	var me *llm.Error
	if !errors.As(err, &me) {
		return
	}
	if me.Window > 0 {
		h.learnedWindow = me.Window
		return
	}
	// A refusal that states no window still says the request was past it.
	size := len(h.cfg.System) + h.toolBytes + messagesBytes(refused)
	if implied := max(int64(float64(size)/h.rate()), 1); h.window() == 0 || implied < h.window() {
		h.learnedWindow = implied
	}
}

// keepBudget is the most, in bytes, a compaction keeps of the conversation
// beside its summary: an eighth of the window, or a small fixed size when
// the window is not known.
func (h *Harness) keepBudget() int {
	w := h.window()
	// A conversation summarised at a size of its own is held to that size,
	// so what is kept is a share of it and not of a far larger window.
	if c := h.cfg.Compaction; c != nil && c.MaxTokens > 0 && (w <= 0 || int64(c.MaxTokens) < w) {
		w = int64(c.MaxTokens)
	}
	if work := h.workingSize(); work > 0 && (w <= 0 || work < w) {
		w = work
	}
	if w > 0 {
		return int(float64(w) * h.rate() / 8)
	}
	return 16 << 10
}

// keepFrom is the index of the first entry a compaction keeps: what the
// model has not answered yet. That is the messages to it that close the
// conversation (a prompt, a note of the runtime's), and before them the
// last reply's calls with their results, when those fit in budget bytes.
// Zero keeps nothing.
func keepFrom(entries []convo.Entry, budget int) int {
	live := convo.Live(entries)
	first := len(entries)
	i := len(entries) - 1
closing:
	for ; i >= live; i-- {
		switch entries[i].Kind {
		case convo.KindUser:
			first = i
		case convo.KindAssistant, convo.KindResult, convo.KindCall:
			break closing
		}
	}
	// The last reply, when it made calls and was not taken out as cut off.
	for j := i; j >= live; j-- {
		if entries[j].Kind != convo.KindAssistant {
			continue
		}
		calls, size := false, 0
		for _, p := range entries[j].Parts {
			calls = calls || p.Kind == llm.Call
		}
		for _, e := range entries[j:first] {
			size += entrySize(e)
			calls = calls && e.Kind != convo.KindStub
		}
		if calls && size <= budget {
			first = j
		}
		break
	}
	if first >= len(entries) {
		return 0
	}
	return first
}

// summaryInput is the conversation as a summary request at level carries
// it. Level 0 is all of it. From level 1 every tool result is held to
// summaryResultBytes and carries no image, and no reply carries its
// reasoning: the conversation it was written in is no longer the one sent.
// Level 2 keeps the newest half of the messages and level 3 the newest
// quarter, after the summary the conversation opens with, if it opens with
// one.
func summaryInput(msgs []llm.Message, level int) []llm.Message {
	if level <= 0 {
		return msgs
	}
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		parts := make([]llm.Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			if p.Kind == llm.Reasoning {
				continue
			}
			if p.Kind == llm.Result {
				p.Images = nil
				if len(p.Text) > summaryResultBytes {
					cut := summaryResultBytes
					for cut > 0 && !utf8.RuneStart(p.Text[cut]) {
						cut--
					}
					p.Text = p.Text[:cut] + "\n[The rest of this result is left out of this request.]"
				}
			}
			parts = append(parts, p)
		}
		if len(parts) > 0 {
			out = append(out, llm.Message{Role: m.Role, Parts: parts})
		}
	}
	if level == 1 {
		return out
	}
	from := len(out) - len(out)/(1<<(level-1))
	// A message of results answers the reply before it, so the part that is
	// kept starts at a reply.
	for from < len(out) && out[from].Role != llm.Assistant {
		from++
	}
	if from <= 1 || from >= len(out) {
		return out
	}
	head := llm.Message{Role: llm.User, Parts: []llm.Part{{Kind: llm.Text, Text: omitted}}}
	if first := out[0]; first.Role == llm.User && len(first.Parts) > 0 && strings.HasPrefix(first.Parts[0].Text, summaryHead) {
		head.Parts = []llm.Part{first.Parts[0], head.Parts[0]}
	}
	return append([]llm.Message{head}, out[from:]...)
}

// appendUser adds part to msgs as the user's, in the last message when that
// is the user's already.
func appendUser(msgs []llm.Message, part llm.Part) []llm.Message {
	out := append([]llm.Message(nil), msgs...)
	if n := len(out); n > 0 && out[n-1].Role == llm.User {
		out[n-1] = llm.Message{Role: llm.User, Parts: append(append([]llm.Part(nil), out[n-1].Parts...), part)}
		return out
	}
	return append(out, llm.Message{Role: llm.User, Parts: []llm.Part{part}})
}

// clearedText is the placeholder a cleared result gives way to. It names the
// tool and the size and repeats nothing of the call or its result. It says
// that the result was read when it arrived: a placeholder that reads as a
// call that returned nothing leaves the replies written with the result
// looking as if they rest on nothing.
func clearedText(tool string, bytes int) string {
	return fmt.Sprintf("[Note from the agent runtime: %s returned %d bytes here. You read them in full at the time, "+
		"and your later replies were written with them. They were then set aside to save space. "+
		"Call the tool again if you need the text.]", tool, bytes)
}

// coldClear replaces old tool results with placeholders when the server's
// cache of the conversation has expired: the last reply is older than the
// configuration's lifetime, so the next request is read afresh whatever it
// holds. It is called before a turn's first request and never inside a
// turn, where it would throw away a cache that is still warm.
//
// The results of the newest KeepTurns turns before this one stay, and so do
// the newest KeepBrowser results of the browser's tools; every other result
// of a browser tool goes, wherever it falls. An older result shorter than
// MinBytes stays too, unless it is a browser tool's or carries an image.
func (h *Harness) coldClear() error {
	cfg := h.cfg.ColdClear
	if cfg == nil {
		return nil
	}
	entries := h.log.Entries()
	live := convo.Live(entries)

	// When the last reply ended.
	var last time.Time
	for i := len(entries) - 1; i >= 0 && last.IsZero(); i-- {
		if entries[i].Kind == convo.KindUsage && entries[i].By == "" {
			last, _ = time.Parse(time.RFC3339Nano, entries[i].At)
		}
	}
	idle := h.Now().Sub(last)
	if last.IsZero() || idle <= time.Duration(cfg.AfterSeconds)*time.Second {
		return nil
	}

	browser := map[string]bool{}
	for _, t := range cfg.BrowserTools {
		browser[t] = true
	}
	// gone holds the result entries a clear has replaced already.
	gone := convo.Placeholders(entries)
	// Newest first, counting the prompts passed on the way back: a result
	// with one prompt after it belongs to the turn before the current one,
	// which that prompt opened.
	var cleared []convo.Cleared
	prompts, browserSeen := 0, 0
	for i := len(entries) - 1; i >= live; i-- {
		e := entries[i]
		if e.Kind == convo.KindUser && e.Note == "" {
			prompts++
		}
		_, done := gone[i]
		if e.Kind != convo.KindResult || e.Result == nil || done {
			continue
		}
		r := e.Result
		old := prompts > cfg.KeepTurns
		// small is a result too short to be worth clearing.
		small := len(r.Text) < cfg.MinBytes
		if browser[r.Name] {
			browserSeen++
			old = browserSeen > cfg.KeepBrowser
			small = false
		}
		// A result no longer than its placeholder is left alone too.
		text := clearedText(h.display(r.Name), len(r.Text))
		if !old || ((small || len(r.Text) <= len(text)) && len(r.Images) == 0) {
			continue
		}
		cleared = append(cleared, convo.Cleared{CallID: e.CallID, Text: text, Entry: i})
	}
	if len(cleared) == 0 {
		return nil
	}
	// Oldest first, as the conversation has them.
	for i, j := 0, len(cleared)-1; i < j; i, j = i+1, j-1 {
		cleared[i], cleared[j] = cleared[j], cleared[i]
	}
	if err := h.log.Append(convo.Entry{Kind: convo.KindClear, Cleared: cleared, Reason: "cold cache"}); err != nil {
		return err
	}
	what := fmt.Sprintf("%d old tool results were replaced by placeholders", len(cleared))
	if len(cleared) == 1 {
		what = "1 old tool result was replaced by a placeholder"
	}
	h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnColdClear, Count: len(cleared), Reason: "cold cache",
		Text: fmt.Sprintf("%s: the last reply was %s ago, past the %s the model's server keeps a conversation cached.",
			what, idle.Round(time.Second), time.Duration(cfg.AfterSeconds)*time.Second)})
	return nil
}

// What stands in for a reply the output limit cut off, and what the model is
// told after it. Both name the tools and the length, never the text that
// was cut.

// cutKind is what the output limit cut: a call, an answer's text, or
// reasoning with no reply yet.
func cutKind(reply *llm.Response) (kind string, calls []string, chars int) {
	for _, p := range reply.Parts {
		switch p.Kind {
		case llm.Call:
			calls = append(calls, p.Name)
		case llm.Text:
			chars += utf8.RuneCountInString(p.Text)
		}
	}
	switch {
	case len(calls) > 0:
		return proto.CutToolCall, calls, chars
	case chars > 0:
		return proto.CutAnswer, nil, chars
	}
	return proto.CutReasoning, nil, 0
}

// cutStub is the assistant message kept in place of the cut-off reply.
func cutStub(kind string, calls []string, chars int) string {
	switch kind {
	case proto.CutToolCall:
		return fmt.Sprintf("[This answer reached the output limit while calling %s. "+
			"The call was not run, and its arguments were not kept.]", joinNames(calls))
	case proto.CutAnswer:
		return fmt.Sprintf("[This answer was cut off at the output limit after %d characters. "+
			"It was taken out of the conversation.]", chars)
	}
	return "[This answer reached the output limit while still reasoning, before any reply. " +
		"Its reasoning was taken out of the conversation.]"
}

// cutInstruction is the message the model gets after the stub. last says no
// further cut-off reply will be recovered from.
func cutInstruction(kind string, calls []string, chars int, last bool) string {
	var text string
	switch kind {
	case proto.CutToolCall:
		text = fmt.Sprintf(runtimeNote+"your last answer reached the output limit "+
			"while calling %s, so the arguments may be cut and the call was not run. "+
			"Call it again with complete arguments. If they are long, split the work into smaller calls.", joinNames(calls))
	case proto.CutAnswer:
		text = fmt.Sprintf(runtimeNote+"your last answer ran past the output limit "+
			"and was cut off after %d characters, so it was taken out of the conversation. "+
			"It may have been repeating itself; do not write it again. "+
			"Take one concrete step now with a tool call, or give a short final answer.", chars)
	default:
		text = runtimeNote + "your last answer spent the whole output limit " +
			"reasoning and gave no reply, so its reasoning was taken out of the conversation. " +
			"Do not reason it all through again. " +
			"Take one concrete step now with a tool call, or give a short final answer."
	}
	if last {
		text += " Another answer cut off at the output limit will end the run."
	}
	return text
}
