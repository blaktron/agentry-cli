package engine

// A model provider that answers that the model is at capacity refuses the
// moment, not the run: nothing in the package or the person's setup can
// prevent it, and it clears on its own. So the engine waits it out and
// sends the request again, the same way for every harness:
//
//   - a session's turn (an interactive session, a persistent agent, a run
//     driven as one turn) is sent again on the same session;
//   - an autonomous harness that is one process is started again.
//
// Either only when the turn or the run failed before its first tool call:
// one whose tools already acted could make them act twice.
//
// Every wait is announced, at most capacityTries of them for one turn or
// one run, and none that would end past the run's timeout. When the tries
// run out the run fails with the provider's words, as any harness failure.
//
// An autonomous harness that keeps its conversation in the run's session
// store is also resumed after its first tool call, when it ends on a passing
// model failure (resume.go): the waits are resumeWaits, announced, none ending
// past the run's timeout. A start before the first tool call is a fresh
// conversation with the task, as above.

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
)

// capacityWait is how long the engine waits after a capacity answer before
// it sends the request again; a variable so the tests need not wait.
var capacityWait = 60 * time.Second

// capacityTries is the most waits for one turn or one run.
const capacityTries = 10

// canWaitAtCapacity reports whether a wait of capacityWait can end before
// ctx does: a run whose timeout would pass during the wait fails now, with
// the provider's words, rather than later as a timeout.
func canWaitAtCapacity(ctx context.Context) bool { return canWaitFor(ctx, capacityWait) }

// canWaitFor reports whether a wait of wait can end before ctx does.
func canWaitFor(ctx context.Context, wait time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= wait {
		return false
	}
	return true
}

// capacityNotice is what the person is told of the nth wait.
func capacityNotice(n int) string {
	return fmt.Sprintf("the model's provider says the model is at capacity; trying again in %s (%d of %d)", capacityWait, n, capacityTries)
}

// noteCapacity tells an autonomous run's stderr of the nth wait.
func noteCapacity(w io.Writer, n int) {
	if w != nil {
		_, _ = fmt.Fprintf(w, "note: %s\n", capacityNotice(n))
	}
}

// promptAtCapacity sends text as a session's turn and sends it again, on
// the same session, after each capacity answer it can wait out under ctx
// that again allows: again(n) is asked before the nth wait, after the failed
// attempt's events are recorded, and announces the wait when it answers
// true. It answers false once the turn has called a tool, since sending the
// turn again could make its tools act twice.
func promptAtCapacity(ctx context.Context, drv adapter.SessionDriver, text string, again func(n int) bool) (*adapter.Turn, error) {
	res, err := drv.Prompt(ctx, text)
	for n := 1; err != nil && n <= capacityTries && adapter.AtCapacity(err.Error()) && canWaitAtCapacity(ctx) && again(n); n++ {
		if sleepCtx(ctx, capacityWait) != nil {
			break
		}
		res, err = drv.Prompt(ctx, text)
	}
	return res, err
}

// harnessContext is ctx bounded by the run's timeout. The timeout runs from
// the harness's first start, so a harness started again after a capacity
// answer has what is left of it, not a timeout of its own.
func (rd *runDirs) harnessContext(ctx context.Context, p Params) (context.Context, context.CancelFunc) {
	if p.Budgets.TimeoutSeconds <= 0 {
		return context.WithCancel(ctx)
	}
	if rd.harnessEnds.IsZero() {
		rd.harnessEnds = time.Now().Add(time.Duration(p.Budgets.TimeoutSeconds) * time.Second)
	}
	return context.WithDeadline(ctx, rd.harnessEnds)
}

// harnessReceipt opens one of the harness's receipts: made new for its
// first start, so a reused output folder's earlier run never stands for
// this one, and added to for a start after a capacity answer, so the
// receipts keep every attempt.
func (rd *runDirs) harnessReceipt(path string) (*os.File, error) {
	if rd.harnessStarts == 0 {
		return os.Create(path) //nolint:gosec // our receipts dir
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644) //nolint:gosec // our receipts dir
}

// restartHarness starts an autonomous harness with run and the task, and
// starts it again: after each capacity answer it can wait out while it has
// called no tool, on a fresh conversation with the task; and, for a harness
// that can be resumed, after each passing model failure once it has called
// one, on the same conversation with resumeMessage; and, for such a harness
// that answered with its checklist's steps still open, on the same
// conversation with a finish check's message; and, for such a harness that
// ended with no reply or on its loop detector, with restart.go's message. Each start's collector begins
// from the usage of the starts before it, so the run's usage, its live meter
// and its turn and cost budgets count every attempt.
func restartHarness(ctx context.Context, p Params, rd *runDirs, task []byte, run func(message []byte) agentOutcome) agentOutcome {
	rd.conversation = 1
	out := run(task)
	for capacity, resumes := 0, 0; ; {
		switch {
		case out.atCapacity && out.usage.Turns == 0 && capacity < capacityTries && rd.canRestartAfter(ctx, capacityWait):
			capacity++
			noteCapacity(p.Stderr, capacity)
			if sleepCtx(ctx, capacityWait) != nil {
				return out
			}
			rd.harnessUsage = out.usage
			rd.carriedCost = 0
			rd.conversation++
			out = run(task)
		case resumable(p, out) && resumes < len(resumeWaits) && rd.canRestartAfter(ctx, resumeWaits[resumes]):
			wait := resumeWaits[resumes]
			resumes++
			noteResume(p.Stderr, out.transient, wait, resumes)
			if sleepCtx(ctx, wait) != nil {
				return out
			}
			rd.harnessUsage = out.usage
			rd.carriedCost = out.conversationCost
			rd.resumedAfter = out.transient
			out = run([]byte(resumeMessage))
		default:
			if reason, msg := rd.earlyEndAsk(ctx, p, out); reason != "" {
				rd.restarts = append(rd.restarts, receipt.Restart{Reason: reason, Message: msg})
				n, of := rd.askNumber(p, reason)
				noteEarlyEnd(p.Stderr, reason, n, of)
				rd.harnessUsage = out.usage
				rd.carriedCost = out.conversationCost
				rd.finishCheck, rd.restartReason = msg, reason
				out = run([]byte(msg))
				continue
			}
			open := rd.finishCheckDue(ctx, p, out)
			if len(open) == 0 {
				return out
			}
			msg := finishCheckMessage(open, rd.lastAsk(p, receipt.RestartFinishCheck))
			rd.finishChecks = append(rd.finishChecks, receipt.FinishCheck{Open: len(open), Message: rd.redact.String(msg)})
			rd.restarts = append(rd.restarts, receipt.Restart{Reason: receipt.RestartFinishCheck, Message: rd.redact.String(msg)})
			n, of := rd.askNumber(p, receipt.RestartFinishCheck)
			noteFinishCheck(p.Stderr, len(open), n, of)
			rd.harnessUsage = out.usage
			rd.carriedCost = out.conversationCost
			rd.finishCheck, rd.restartReason = msg, receipt.RestartFinishCheck
			out = run([]byte(msg))
		}
	}
}

// canRestartAfter is canWaitFor for a harness started again after wait: ctx
// carries no timeout of its own, the run's harness deadline does, and a wait
// that would end past it is not begun.
func (rd *runDirs) canRestartAfter(ctx context.Context, wait time.Duration) bool {
	if !canWaitFor(ctx, wait) {
		return false
	}
	return rd.harnessEnds.IsZero() || time.Until(rd.harnessEnds) > wait
}

// exitedAtCapacity reports whether an autonomous harness that exited
// failing did so on a capacity answer: the error it reported on its event
// stream, or the last lines of its stderr, where a harness that has spent
// its own quick retries prints its fatal error (docker-agent's "Error:
// model failed: … HTTP 503: …"), say the model is at capacity. A run driven
// as one session turn has already waited in its session (oneTurn) and is
// never started again.
func exitedAtCapacity(p Params, reported, stderrPath string) bool {
	if p.Plan.Harness.OneTurn != nil {
		return false
	}
	return adapter.AtCapacity(reported) || adapter.AtCapacity(lastLines(stderrPath, capacityStderrLines))
}

// exitedOutOfCredits is the provider's refusal when a harness that exited
// failing did so because the account that pays has no credits left: the
// error it reported on its event stream, or the one among the last lines of
// its stderr, where a harness prints its fatal error (docker-agent's "Error:
// model failed: … Your credit balance is too low …"). "" for any other exit.
func exitedOutOfCredits(reported, stderrPath string) string {
	if adapter.OutOfCredits(reported) {
		return reported
	}
	for _, l := range strings.Split(lastLines(stderrPath, capacityStderrLines), "\n") {
		if adapter.OutOfCredits(l) {
			return strings.TrimSpace(l)
		}
	}
	return ""
}

// capacityStderrLines is how many of a harness's last stderr lines are read
// for its fatal error: the harness's own last words, not its earlier log.
const capacityStderrLines = 3

// lastLines is the last n non-empty lines of the file at path.
func lastLines(path string, n int) string {
	b, err := os.ReadFile(path) //nolint:gosec // our receipts file
	if err != nil {
		return ""
	}
	var lines []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// withBase adds the usage of the harness's earlier starts.
func withBase(u, base receipt.Usage) receipt.Usage {
	u.InputTokens += base.InputTokens
	u.OutputTokens += base.OutputTokens
	u.TotalTokens += base.TotalTokens
	u.CostUSD += base.CostUSD
	u.Turns += base.Turns
	u.LoopNudges += base.LoopNudges
	u.LengthRecoveries = u.LengthRecoveries.Plus(base.LengthRecoveries)
	u.ResultClears += base.ResultClears
	u.Compactions = u.Compactions.Plus(base.Compactions)
	u.Overseer = u.Overseer.Plus(base.Overseer)
	return u.AddFigures(base)
}
