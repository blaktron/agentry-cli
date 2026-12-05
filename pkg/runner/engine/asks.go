package engine

// The engine's asks: the times it tells an autonomous harness to go on
// rather than let the run end. There are three reasons (open checklist
// steps, an empty answer, a loop) and, for a harness the engine answers on
// its running process, a fourth: an answer that does not match the
// package's output schema, which is sent back once to be corrected.
//
// A harness the engine answers on its running process (adapter.Gated, the
// runner's own harness) counts each reason apart: at most finishChecks
// finish checks, emptyAnswerAsks asks after an empty answer and loopAsks
// after a loop, and at most asksAtMost of the three together, so a run
// cannot be kept going by alternating reasons. The schema repair is one
// more, outside that total. Any other harness is started again for each
// ask, and keeps one count of finishChecks for the three reasons together.

import (
	"fmt"
	"strings"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
)

const (
	// emptyAnswerAsks is the most asks after an empty answer, or an answer
	// of reasoning only, for a harness that counts each reason apart.
	emptyAnswerAsks = 2
	// loopAsks is the most asks after a loop, likewise.
	loopAsks = 2
	// asksAtMost is the most asks of the three reasons together, likewise.
	asksAtMost = 4
	// schemaRepairs is the most times an answer that does not match the
	// output schema is sent back.
	schemaRepairs = 1
	// maxSchemaMessage bounds the validator's message a repair carries.
	maxSchemaMessage = 2 << 10
	// rawOutputKept ends a schema failure's text for the person, and is
	// left out of what the model is told.
	rawOutputKept = " (raw output preserved in receipts)"
)

// countsApart reports whether p's harness counts each reason apart: one the
// engine answers on its running process.
func countsApart(p Params) bool {
	_, ok := p.Adapter.(adapter.Gated)
	h := p.Plan.Harness
	return ok && h.Host == nil && h.OneTurn == nil && h.Agent.StdinTask
}

// askKind is the count a restart reason draws on.
func askKind(reason string) string {
	switch reason {
	case receipt.RestartEmptyAnswer, receipt.RestartReasoningOnly:
		return receipt.RestartEmptyAnswer
	}
	return reason
}

// askLimit is the most asks of reason's kind for a harness that counts each
// reason apart.
func askLimit(reason string) int {
	switch askKind(reason) {
	case receipt.RestartEmptyAnswer:
		return emptyAnswerAsks
	case receipt.RestartLoopDetected:
		return loopAsks
	case receipt.RestartSchemaRepair:
		return schemaRepairs
	}
	return finishChecks
}

// asksOf counts the run's asks of reason's kind.
func (rd *runDirs) asksOf(reason string) int {
	n := 0
	for _, r := range rd.restarts {
		if askKind(r.Reason) == askKind(reason) {
			n++
		}
	}
	return n
}

// asksInTotal counts the run's asks that draw on the total: all but the
// schema repairs.
func (rd *runDirs) asksInTotal() int {
	n := 0
	for _, r := range rd.restarts {
		if r.Reason != receipt.RestartSchemaRepair {
			n++
		}
	}
	return n
}

// mayAsk reports whether the run's counts allow one more ask for reason.
func (rd *runDirs) mayAsk(p Params, reason string) bool {
	if !countsApart(p) {
		return len(rd.restarts) < finishChecks
	}
	if reason != receipt.RestartSchemaRepair && rd.asksInTotal() >= asksAtMost {
		return false
	}
	return rd.asksOf(reason) < askLimit(reason)
}

// lastAsk reports whether an ask for reason made now is the last the run's
// counts allow of its kind.
func (rd *runDirs) lastAsk(p Params, reason string) bool {
	if !countsApart(p) {
		return len(rd.restarts)+1 >= finishChecks
	}
	return rd.asksOf(reason)+1 >= askLimit(reason) || rd.asksInTotal()+1 >= asksAtMost
}

// askNumber is, for an ask for reason just recorded, its number and the
// most there can be, as the notes say them.
func (rd *runDirs) askNumber(p Params, reason string) (n, of int) {
	if !countsApart(p) {
		if reason == receipt.RestartFinishCheck {
			return len(rd.finishChecks), finishChecks
		}
		return len(rd.restarts), finishChecks
	}
	return rd.asksOf(reason), askLimit(reason)
}

// schemaRepairMessage is the message an answer that does not match the
// output schema is sent back with: the validator's words, and what to do.
func schemaRepairMessage(err error) string {
	why := strings.TrimSuffix(err.Error(), rawOutputKept)
	if len(why) > maxSchemaMessage {
		why = strings.ToValidUTF8(why[:maxSchemaMessage], "") + " …"
	}
	return fmt.Sprintf("Your final answer is not the output this run must return: %s\nAnswer again with the corrected output alone, as JSON that matches the schema, and nothing else.", why)
}
