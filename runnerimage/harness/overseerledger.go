package harness

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// The overseer's progress ledger: a short record in a fixed shape of where
// the run stands, kept outside the acting model's context so the goal
// survives its summaries in words it did not write.

const (
	// ledgerShape is the shape the overseer writes a ledger in.
	ledgerShape = "Goal: <the goal in one line>\n" +
		"Done: <what is done>\n" +
		"Open: <what is open>\n" +
		"Progress: <yes or no: whether the agent is making progress>\n" +
		"Going round: <yes or no: whether the agent is repeating itself>\n" +
		"Next: <the next thing that matters>"
	// ledgerMarker is the line a summary's reply puts between the summary
	// and the ledger.
	ledgerMarker = "LEDGER"
	// summaryLedgerAsk asks a summary's reply for the ledger after it.
	summaryLedgerAsk = " After the summary, write a line holding only " + ledgerMarker + " and then the progress ledger, in this shape, each line short:\n" + ledgerShape
	// checkLedgerAsk asks for the ledger alone, checkGuidanceAsk for the
	// ledger and then guidance for the agent.
	checkLedgerAsk = runtimeNote + "this is a periodic check of the agent's progress. " +
		"Reply with the progress ledger alone, in this shape, each line short:\n" + ledgerShape
	checkGuidanceAsk = runtimeNote + "this is a periodic check of the agent's progress, and the agent may be stalled. " +
		"Reply with the progress ledger in this shape, each line short:\n" + ledgerShape + "\n" +
		"Then a line holding only GUIDANCE and, under it, guidance for the agent if it should change course: " +
		"name the goal, the gap and the strategy to try, in a few sentences, and write to the agent as \"you\". " +
		"Do not give the next call with its arguments, and do not say the run is finished or should be ended. " +
		"If the agent should go on as it is, write \"none\" under it."
	guidanceMarker = "GUIDANCE"
	// guidanceNote opens the overseer's guidance where the run's model
	// reads it; the runtime's mark is added by say.
	guidanceNote = "the overseer, which reads the whole run, has this to say about where it stands:\n\n"
)

// splitAt splits text at the first line that holds only marker, in any case
// and with markup around it, into what is before and after. After is empty
// when there is no such line.
func splitAt(text, marker string) (before, after string) {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.EqualFold(strings.Trim(strings.TrimSpace(l), "*#_:`> "), marker) {
			return strings.TrimSpace(strings.Join(lines[:i], "\n")), strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
		}
	}
	return strings.TrimSpace(text), ""
}

var (
	progressLine = regexp.MustCompile(`(?im)^\W*progress\W*:\s*\W*(yes|no)\b`)
	roundLine    = regexp.MustCompile(`(?im)^\W*going round\W*:\s*\W*(yes|no)\b`)
)

// ledgerState reads what a ledger says of the run: whether it is making
// progress and whether it is going round. A line it cannot read is unknown.
func ledgerState(ledger string) (progress, round, known bool) {
	p := progressLine.FindStringSubmatch(ledger)
	if p == nil {
		return false, false, false
	}
	progress = strings.EqualFold(p[1], "yes")
	if r := roundLine.FindStringSubmatch(ledger); r != nil {
		round = strings.EqualFold(r[1], "yes")
	}
	return progress, round, true
}

// stallCount is the stall count of the newest ledger, zero when there is
// none.
func (h *Harness) stallCount() int {
	entries := h.log.Entries()
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == convo.KindLedger {
			return entries[i].Stall
		}
	}
	return 0
}

// recordLedger keeps ledger as the newest, with the stall count it leaves:
// one more when it says there is no progress or that the run goes round,
// one fewer when it says there is progress.
func (h *Harness) recordLedger(ledger string) (stall int, err error) {
	stall = h.stallCount()
	if progress, round, known := ledgerState(ledger); known {
		if !progress || round {
			stall++
		} else {
			stall = max(stall-1, 0)
		}
	}
	return stall, h.log.Append(convo.Entry{Kind: convo.KindLedger, Text: ledger, Stall: stall, By: convo.ByOverseer})
}

// workingSize is the size in tokens at which the run's own model is
// summarised while an overseer is on: the configured one, else a quarter of
// the model's window; zero when there is no overseer or no window to take a
// share of.
func (h *Harness) workingSize() int64 {
	if !h.overseerOn() {
		return 0
	}
	if n := h.cfg.Overseer.WorkingTokens; n > 0 {
		return int64(n)
	}
	return h.window() / 4
}

// check is a periodic check of the overseer's that is under way beside the
// run's own requests.
type check struct {
	call   overseerCall
	cancel context.CancelFunc
	done   chan checkResult
	// step is the model request of the turn it was started after.
	step int
}

type checkResult struct {
	reply *answered
	err   error
}

// startCheck asks the overseer for a periodic check beside the run's next
// request, after step, when it is due: every CheckEvery calls, and with none
// under way. Its answer is taken by takeCheck.
func (h *Harness) startCheck(ctx context.Context, step, calls int) {
	o := h.cfg.Overseer
	if !h.overseerOn() || o.CheckEvery <= 0 {
		return
	}
	h.checkCalls += calls
	if h.checkCalls < o.CheckEvery || h.check != nil {
		return
	}
	ask := checkLedgerAsk
	if h.stallCount() > 0 {
		ask = checkGuidanceAsk
	}
	budget := o.GuidanceTokens
	if budget <= 0 {
		budget = proto.OverseerGuidanceTokens
	}
	c := h.prepareAsk(ask, budget)
	// A view past the overseer's own point is summarised by an occasion
	// the run waits for, never by a check it does not.
	if at := h.overseerPoint(); at > 0 && float64(c.estimate) >= at {
		return
	}
	h.checkCalls = 0
	cctx, cancel := context.WithCancel(ctx)
	h.check = &check{call: c, cancel: cancel, done: make(chan checkResult, 1), step: step}
	go func(chk *check) {
		reply, err := h.sendAsk(cctx, chk.call)
		chk.done <- checkResult{reply, err}
	}(h.check)
}

// takeCheck takes the answer of a check started before the request now
// about to be made: it waits for it when it is not in, which it rarely is,
// the run's own request after the one it was started with having been
// under way beside it. A check started after the previous request is left
// for the next.
func (h *Harness) takeCheck(ctx context.Context, step int) error {
	c := h.check
	if c == nil || step <= c.step+1 {
		return nil
	}
	var r checkResult
	select {
	case r = <-c.done:
	case <-ctx.Done():
		h.check = nil
		c.cancel()
		return nil
	}
	h.check = nil
	c.cancel()
	return h.applyCheck(c, r, true)
}

// settleCheck ends a check at the end of a turn, a stop or a failure: one
// still being answered is given up, and one answered has its count and its
// ledger recorded and its guidance dropped, as a call whose turn ended is
// settled.
func (h *Harness) settleCheck() {
	c := h.check
	if c == nil {
		return
	}
	h.check = nil
	select {
	case r := <-c.done:
		_ = h.applyCheck(c, r, false)
	default:
		c.cancel()
		return
	}
	c.cancel()
}

// applyCheck records a check's answer: its count, its ledger with the stall
// count it leaves, and, when say, its guidance as the runtime's note.
func (h *Harness) applyCheck(c *check, r checkResult, say bool) error {
	err := r.err
	var text string
	if err == nil {
		text, err = h.finishAsk(r.reply, c.call, proto.OccasionCheck, false)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		msg := err.Error()
		var me *llm.Error
		if errors.As(err, &me) {
			msg = me.Message
		}
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnOverseerFailed, Reason: proto.OccasionCheck,
			Text: "The overseer could not check the run: " + clip(msg, 300) + "."})
		return nil
	}
	ledger, guidance := splitAt(text, guidanceMarker)
	if ledger == "" {
		return nil
	}
	stall, err := h.recordLedger(ledger)
	if err != nil {
		return err
	}
	said, reason := "The overseer checked the run and found it on track.", proto.OccasionCheck
	if g := strings.TrimSpace(guidance); say && g != "" && !strings.EqualFold(strings.Trim(g, ".\"' "), "none") {
		if err := h.log.Append(convo.Entry{Kind: convo.KindOverseer, Text: g, Reason: "guidance"}); err != nil {
			return err
		}
		if err := h.say(convo.NoteOverseer, guidanceNote+g); err != nil {
			return err
		}
		said, reason = "The overseer checked the run and sent guidance: "+clip(g, 300), proto.ReasonGuidance
	} else if stall > 0 {
		said = fmt.Sprintf("The overseer checked the run: it is stalled (stall count %d).", stall)
	}
	h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnOverseer, Reason: reason, Count: stall, Text: said})
	return nil
}

const (
	// rungAsk asks the overseer for the loop ladder's message.
	rungAsk = runtimeNote + "the agent has repeated itself (%s) after being told, and you are asked to word what it is told next. " +
		"Reply with that message alone, written to the agent as \"you\", in a few sentences: say what it is going round, and what to do instead, " +
		"such as the one thing it has not tried or the question it has left open. " +
		"Do not give the next call with its arguments, and do not say the run is finished or should be ended."
	// endingAsk asks the overseer to read the run against the task.
	endingAsk = runtimeNote + "the agent has answered and its turn is about to end. Read the whole run against the task. " +
		"Reply with one line holding only one of MET, NOT YET or CANNOT BE MET, and then, on the lines after it, the reason in a few sentences. " +
		"MET: the task is done as asked. NOT YET: something the task asks for is missing or wrong and the agent can still do it; " +
		"say what, written to the agent as \"you\". CANNOT BE MET: the task cannot be done with what the agent has; say why, in a sentence the person can read."
)

// overseerRung is the loop ladder's message in the overseer's words: its
// reply, with the runtime's mark, and what comes after it in fallback when
// last. It is fallback itself when the overseer is off, is not asked to
// word the ladder, or does not answer.
func (h *Harness) overseerRung(ctx context.Context, s streak, fallback string, last bool) string {
	if !h.overseerRungs() {
		return fallback
	}
	budget := h.cfg.Overseer.GuidanceTokens
	if budget <= 0 {
		budget = proto.OverseerGuidanceTokens
	}
	what := "the same calls to " + joinNames(s.names())
	switch {
	case s.unreasoned > 0:
		what = "calls made without reasoning"
	case !s.repeats():
		what = "calls made with no word of what they showed"
	}
	text, err := h.ask(ctx, proto.OccasionRung, fmt.Sprintf(rungAsk, what), budget, true)
	if err != nil {
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnOverseerFailed, Reason: proto.OccasionRung,
			Text: "The overseer could not word the message for a loop: " + clip(err.Error(), 300) + "; the harness's own was sent."})
		return fallback
	}
	text = runtimeNote + text
	if last {
		text += " This is the last time you are told: if the repeating goes on, the turn is ended as it stands."
	}
	return text
}

// verdictOf reads the overseer's reply to endingAsk: its verdict and the
// reason after it. ok is false for a reply that holds neither.
func verdictOf(text string) (verdict, reason string, ok bool) {
	first, rest, _ := strings.Cut(strings.TrimSpace(text), "\n")
	line := strings.ToUpper(strings.Trim(strings.TrimSpace(first), "*#_:`>. "))
	// A verdict and its reason on one line.
	for _, v := range []struct{ word, verdict string }{
		{"CANNOT BE MET", proto.VerdictCannot}, {"NOT YET", proto.VerdictNotYet}, {"MET", proto.VerdictMet},
	} {
		if line == v.word {
			return v.verdict, strings.TrimSpace(rest), true
		}
		if strings.HasPrefix(line, v.word+":") || strings.HasPrefix(line, v.word+" -") || strings.HasPrefix(line, v.word+" —") {
			after := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(first)[len(v.word):], "*:- —"))
			return v.verdict, strings.TrimSpace(after + "\n" + rest), true
		}
	}
	return "", "", false
}

// reading reads the run against the task for a turn about to end. The
// overseer only ever advises: "not yet" is a message to go on with, which
// the runner counted among its asks; the other verdicts end the turn as it
// would have ended, and "cannot be met" is reported for the person to read.
func (h *Harness) reading(ctx context.Context) Ending {
	budget := h.cfg.Overseer.GuidanceTokens
	if budget <= 0 {
		budget = proto.OverseerGuidanceTokens
	}
	text, err := h.ask(ctx, proto.OccasionEnding, endingAsk, budget, true)
	if err != nil {
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnOverseerFailed, Reason: proto.OccasionEnding,
			Text: "The overseer could not read the run against the task: " + clip(err.Error(), 300) + "; the turn ended as it was."})
		return Ending{}
	}
	verdict, reason, ok := verdictOf(text)
	if !ok {
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnOverseerFailed, Reason: proto.OccasionEnding,
			Text: "The overseer's reading of the run held no verdict; the turn ended as it was."})
		return Ending{}
	}
	reason = clip(reason, 1500)
	switch verdict {
	case proto.VerdictNotYet:
		if reason == "" {
			return Ending{}
		}
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnOverseer, Reason: verdict, Text: "The overseer read the run against the task and finds it not yet done: " + clip(reason, 300)})
		return Ending{Text: runtimeNote + "the overseer, which reads the whole run, has read it against the task and finds it not yet done: " + reason +
			" Finish what is missing, then answer again."}
	case proto.VerdictCannot:
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnOverseer, Reason: verdict, Text: reason})
	default:
		h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnOverseer, Reason: verdict, Text: "The overseer read the run against the task and finds it met."})
	}
	return Ending{}
}
