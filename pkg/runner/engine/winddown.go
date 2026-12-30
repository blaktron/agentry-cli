package engine

// The wind-down. An autonomous run with a time limit is told its limits
// once, in the System Prompt (spec.PHRunLimits), and, when its harness takes
// a message while it works (adapter.WindsDown), twice more as its time runs
// out: when a fifth of the time is left, one message to finish the step in
// hand, write what it has into the report and answer; and just before the
// limit, a stop of the turn under way and one last ask for the answer, which
// the model gives with no tool call. The last ask has its own short
// allowance before the limit, so a model that does not answer is still
// stopped at the limit. A run that answered the last ask with steps of its
// checklist still open ends in the timeout class, with its answer and its
// report. A harness that cannot be told runs to its limit as before, and the
// envelope says so.

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

const (
	// windNotice is the message the model is sent when a fifth of the
	// run's time is left.
	windNotice = "Note from the agent runtime, not the user: a fifth of this run's time is left. Finish the step in hand, write what you have into the report, and give your answer."
	// lastAsk is the run's last ask, after its turn is stopped. The harness
	// marks it as the runtime's.
	lastAsk = "This run's time is up, and no tool can be called now. Give your answer from what you have: what you found, what is done and what is not."
	// limitsSentence is the System Prompt's sentence on the run's limits
	// when the run is not told its figures.
	limitsSentence = "The run is stopped at its limits of turns, time and cost."
	// lastAskMost is the longest the last ask is given before the limit.
	lastAskMost = 2 * time.Minute
)

// windTimes are when a run whose harness started for the first time at
// ends-total is told a fifth of its time is left, and when it is asked for
// its answer: a tenth of its time before the limit, and never more than
// lastAskMost.
func windTimes(ends time.Time, total time.Duration) (notice, ask time.Time) {
	return ends.Add(-total / 5), ends.Add(-min(total/10, lastAskMost))
}

// windDue is windTimes, a variable so a test can have each message fall due
// when the test needs it and not when a clock says.
var windDue = windTimes

// windDown is a run's wind-down: whether its harness can be told, and what
// it was told when. The timer writes it while the harness runs; the
// collector's goroutine and the run read it.
type windDown struct {
	mu  sync.Mutex
	rec receipt.WindDown
}

// windsDown reports whether p's harness can be told its time is running out
// while it works: a harness that reads the runner's commands on its stdin
// and takes a message mid-turn.
func windsDown(p Params) bool {
	_, ok := p.Adapter.(adapter.WindsDown)
	return ok && p.Plan.Harness.Host == nil && p.Plan.Harness.OneTurn == nil && p.Plan.Harness.Agent.StdinTask
}

// newWindDown is the wind-down of a run under p: nil for a run with no time
// limit.
func newWindDown(p Params) *windDown {
	if p.Budgets.TimeoutSeconds <= 0 {
		return nil
	}
	return &windDown{rec: receipt.WindDown{Available: windsDown(p)}}
}

func (w *windDown) available() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rec.Available
}

// noticed reports whether the model has been told a fifth of the time is
// left.
func (w *windDown) noticed() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rec.NoticeAt != ""
}

// asked reports whether the model has been asked for its answer.
func (w *windDown) asked() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rec.AskedAt != ""
}

func (w *windDown) mark(at *string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	*at = time.Now().UTC().Format(time.RFC3339)
}

// record is the wind-down as the envelope records it: nil for a run with
// no time limit.
func (w *windDown) record() *receipt.WindDown {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	rec := w.rec
	return &rec
}

// limitsForPrompt is spec.PHRunLimits's value: the run's limits in figures
// for an autonomous run that winds down, and the sentence that names none
// for any other, a session's included (it has no wind-down).
func (rd *runDirs) limitsForPrompt() string {
	if !rd.wind.available() {
		return limitsSentence
	}
	return limitsText(rd.budgets)
}

// limitsText says a run's limits in one sentence, time first.
func limitsText(b spec.Budgets) string {
	var parts []string
	if b.TimeoutSeconds > 0 {
		d := (time.Duration(b.TimeoutSeconds) * time.Second).String()
		if strings.HasSuffix(d, "m0s") {
			d = strings.TrimSuffix(d, "0s")
		}
		if strings.HasSuffix(d, "h0m") {
			d = strings.TrimSuffix(d, "0m")
		}
		parts = append(parts, d)
	}
	if b.MaxTurns > 0 {
		parts = append(parts, plural(b.MaxTurns, "tool call"))
	}
	if b.MaxCostUSD > 0 {
		parts = append(parts, "$"+strconv.FormatFloat(b.MaxCostUSD, 'f', -1, 64))
	}
	switch len(parts) {
	case 0:
		return limitsSentence
	case 1:
		return "The run is stopped after " + parts[0] + "."
	}
	return "The run is stopped after " + strings.Join(parts[:len(parts)-1], ", ") + " or " + parts[len(parts)-1] + "."
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// startWindDown starts the wind-down's timer for a harness started on gate,
// under ctx, which ends at the run's limit. The function it returns stops
// the timer and waits for it; it is called once the harness has ended, and
// before the gate is closed. A run that has been told what the timer would
// tell it, in an earlier start of its harness, is not told again. Each
// message is on record before it is sent: a harness can read the notice and
// ask to end its turn at once, and a run told to finish is not then sent
// back to its open steps.
func (rd *runDirs) startWindDown(ctx context.Context, g *stopGate, a adapter.WindsDown, p Params) func() {
	w := rd.wind
	if !w.available() || rd.harnessEnds.IsZero() || w.asked() {
		return func() {}
	}
	notice, ask := windDue(rd.harnessEnds, time.Duration(p.Budgets.TimeoutSeconds)*time.Second)
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		if !w.noticed() {
			if !waitUntil(ctx, done, notice) {
				return
			}
			w.mark(&w.rec.NoticeAt)
			g.write(a.SteerCommand(windNotice))
			noteWind(p.Stderr, "a fifth of the run's time is left; the agent was told to finish")
		}
		if !waitUntil(ctx, done, ask) {
			return
		}
		w.mark(&w.rec.AskedAt)
		g.write(a.LastAskCommands(lastAsk))
		noteWind(p.Stderr, "the run's time is up; the agent's turn was stopped and it was asked for its answer")
	}()
	return func() {
		close(done)
		<-finished
	}
}

// waitUntil waits for at, and reports false when ctx or done ended the
// wait first.
func waitUntil(ctx context.Context, done <-chan struct{}, at time.Time) bool {
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-done:
		return false
	case <-t.C:
		return true
	}
}

func noteWind(w io.Writer, what string) {
	if w != nil {
		_, _ = fmt.Fprintf(w, "note: %s\n", what)
	}
}

// woundDownOutcome is out for a run that was asked for its answer, and
// whose harness stopped its turn for the ask (stopped): one that answered
// with steps of its checklist still open ends in the timeout class, keeping
// its answer; any other ends as it did. A harness that ended before it read
// the ask ended on its own.
func (rd *runDirs) woundDownOutcome(out agentOutcome, p Params, stopped bool) agentOutcome {
	if !rd.wind.asked() || !stopped {
		return out
	}
	out.woundDown = true
	if out.err != nil {
		return out
	}
	var open []toolsrv.Step
	if rd.checklistCopy != "" {
		steps, _ := readChecklistCopy(rd.checklistCopy)
		open = toolsrv.OpenSteps(steps)
	}
	if len(open) > 0 {
		out.err = Classify(ExitTimeout, limitReached(&p, LimitTime, fmt.Errorf("run timed out after %ds: the agent was asked for its answer at the limit and answered with %s of its checklist open", p.Budgets.TimeoutSeconds, plural(len(open), "step"))))
	}
	return out
}
