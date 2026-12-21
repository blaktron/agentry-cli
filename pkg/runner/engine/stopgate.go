package engine

// The stop gate. A harness that asks before it ends a turn
// (adapter.Gated) is answered on its running process where any other
// harness is started again on its conversation: when the model answers with
// no reply, or with reasoning only, after a tool call, and when it answers
// with steps of its checklist still open, the engine tells it to go on with
// the same message a restart would carry (restart.go, finishcheck.go). The
// counts are asks.go's, each reason apart; none is asked with less than
// finishCheckMargin of the harness's time left, or of a run that ended
// blocked. A run that returns JSON and answers with output its schema
// refuses is sent the validator's words once, to answer in words only. Each
// ask is recorded in the receipt as a restart is.
//
// The harness's stdin is an OS pipe, not one of the process's own: the
// engine client hands a file straight to the container's process, so a
// harness that exits while the pipe is still open ends its run, where a
// pipe copied by a goroutine would be waited on for as long as it stayed
// open.

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

// stopGate is the engine's end of a gated harness's stdin.
type stopGate struct {
	adapter adapter.Gated
	r, w    *os.File
	// prompt is done once the task has been written, or could not be.
	prompt chan struct{}
	once   sync.Once
	// mu keeps the commands whole: the wind-down's timer writes as the
	// collector's goroutine answers.
	mu sync.Mutex
}

// openStopGate opens the harness's stdin and writes the task to it as the
// prompt, on a goroutine of its own: a task larger than the pipe holds is
// taken only once the harness reads.
func openStopGate(a adapter.Gated, task []byte) (*stopGate, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open the harness's stdin: %w", err)
	}
	g := &stopGate{adapter: a, r: r, w: w, prompt: make(chan struct{})}
	go func() {
		defer close(g.prompt)
		_, _ = w.Write(a.PromptCommand(task))
	}()
	return g, nil
}

// stdin is what the harness reads.
func (g *stopGate) stdin() io.Reader { return g.r }

// answer tells the harness to go on with message, or, when message is "",
// that its turn ends. A harness that has gone is not told; its exit is the
// run's outcome.
func (g *stopGate) answer(message string) {
	g.write(g.adapter.EndingAnswer(message))
}

// write writes commands to the harness once the task has been written.
func (g *stopGate) write(commands []byte) {
	<-g.prompt
	g.mu.Lock()
	defer g.mu.Unlock()
	_, _ = g.w.Write(commands)
}

// close ends the harness's stdin once its process has ended. A nil gate is
// a run that has none.
func (g *stopGate) close() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		// The reading end first: a prompt still being written to a
		// harness that never read it then fails instead of waiting.
		_ = g.r.Close()
		_ = g.w.Close()
	})
}

// endingAnswer is the engine's answer to a harness about to end its turn on
// the model's answer: the message to go on with, or "" to let it end, and
// whether the model is to answer it in words only. c is the running start's
// collector, read and reset on the goroutine that records its events.
func (rd *runDirs) endingAnswer(ctx context.Context, p Params, c *eventCollector) (message string, words, reading bool) {
	// A run told its time is running out is asked nothing more: it has
	// been told to finish.
	if rd.wind.noticed() || !rd.canRestartAfter(ctx, finishCheckMargin) ||
		(rd.callsLedger != "" && blockedOf(rd.callsLedger) != nil) {
		return "", false, false
	}
	c.flushLiveText()
	reason, what := c.emptyEnd(), ""
	switch {
	case reason != "":
		if !rd.mayAsk(p, reason) {
			return "", false, false
		}
		message, what = emptyAnswerMessage, "ended its turn with "+restartWhat(reason)
	default:
		var open []toolsrv.Step
		if rd.checklistCopy != "" {
			steps, _ := readChecklistCopy(rd.checklistCopy)
			open = toolsrv.OpenSteps(steps)
		}
		if len(open) > 0 && rd.mayAsk(p, receipt.RestartFinishCheck) {
			reason = receipt.RestartFinishCheck
			message = finishCheckMessage(open, rd.lastAsk(p, reason))
			what = fmt.Sprintf("finished with %d checklist step(s) open", len(open))
			rd.finishChecks = append(rd.finishChecks, receipt.FinishCheck{Open: len(open), Message: rd.redact.String(message)})
			break
		}
		if message = rd.schemaRepair(p, c.lastText); message == "" {
			// The answer stands unless an overseer, which the harness may
			// have, reads the run against the task and finds it not yet
			// met, and this run's asks allow one more.
			return "", false, p.Plan.Harness.Agent.Overseer && countsApart(p) && rd.mayAsk(p, receipt.RestartOverseerReview)
		}
		reason, words, what = receipt.RestartSchemaRepair, true, "answered with output that does not match the output schema"
	}
	rd.restarts = append(rd.restarts, receipt.Restart{Reason: reason, Message: rd.redact.String(message)})
	n, of := rd.askNumber(p, reason)
	noteAsked(p.Stderr, what, n, of)
	// The turn goes on: what the model wrote so far is not its answer.
	c.discardText()
	return message, words, false
}

// schemaRepair is the message an answer is sent back with when the run
// returns JSON and text does not match its output schema, or "" when it
// matches, the run has no schema to read, or its repair is spent.
func (rd *runDirs) schemaRepair(p Params, text string) string {
	if !countsApart(p) || !rd.mayAsk(p, receipt.RestartSchemaRepair) {
		return ""
	}
	schema, err := outputSchema(p)
	if err != nil {
		return ""
	}
	if _, err := finalResult(p.Plan.Harness.ResultKind, text, schema); err != nil {
		return schemaRepairMessage(err)
	}
	return ""
}

// noteAsked tells an autonomous run's stderr that its harness was told to
// go on, for the nth time of the most there can be.
func noteAsked(w io.Writer, what string, n, of int) {
	if w != nil {
		_, _ = fmt.Fprintf(w, "note: the agent %s; it was told to go on (%d of %d)\n", what, n, of)
	}
}

// overseerReading records an overseer's reading of the run against the task
// at the end of a turn. A "not yet" is one of the run's asks, as any other
// reason for going on is.
func (rd *runDirs) overseerReading(p Params, ev adapter.Event) {
	if ev.Verdict != "not_yet" {
		return
	}
	rd.restarts = append(rd.restarts, receipt.Restart{Reason: receipt.RestartOverseerReview, Message: rd.redact.String(ev.Text)})
	n, of := rd.askNumber(p, receipt.RestartOverseerReview)
	noteAsked(p.Stderr, "was found by the overseer not to have met the task yet", n, of)
}
