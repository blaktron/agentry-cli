// Package status follows a run from its events and says what it is doing:
// the step of its checklist in progress, the tool being called, the time
// used of the time allowed, the conversation's size against the model's
// window, and the cost so far. It reads only the events every reader of a
// run is given, so a terminal and a window show the same.
package status

import (
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/termtext"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

// Tracker follows one run. Its methods may be called from any goroutine;
// Event never waits on anything but its own lock.
type Tracker struct {
	// Now is the clock; time.Now unless a test sets another before the
	// first event.
	Now func() time.Time

	mu      sync.Mutex
	allowed time.Duration
	started time.Time
	// open are the calls made and not yet answered, in the order made.
	open     []call
	lastTool string
	list     *toolsrv.ChecklistState
	context  int64
	window   int64
	cost     float64
}

type call struct{ id, tool string }

// New follows a run allowed the time given, zero when it has no limit.
func New(allowed time.Duration) *Tracker {
	return &Tracker{Now: time.Now, allowed: allowed}
}

// Event takes in one of the run's events.
func (t *Tracker) Event(ev adapter.Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// The run's time is counted from its harness's first word: what came
	// before, the image and the sandbox, is not the agent's time.
	if t.started.IsZero() {
		t.started = t.Now()
	}
	switch ev.Kind {
	case adapter.EventToolCall:
		t.open = append(t.open, call{id: ev.CallID, tool: ev.Tool})
		t.lastTool = ev.Tool
	case adapter.EventToolResult:
		t.answered(ev)
		if ev.Tool == toolsrv.ToolChecklist && !ev.Failed {
			if st, ok := toolsrv.ReadChecklistAnswer(ev.Text); ok {
				t.list = &st
			}
		}
	}
	if ev.ContextTokens > 0 {
		t.context = ev.ContextTokens
	}
	if ev.ContextLimit > 0 {
		t.window = ev.ContextLimit
	}
	// A harness reports the run's cost so far; the largest is the run's.
	t.cost = max(t.cost, ev.CostUSD)
}

// answered closes the call a result answers: the one of its id, or, for a
// harness that names none, the first open call of its tool.
func (t *Tracker) answered(ev adapter.Event) {
	for i, c := range t.open {
		if (ev.CallID != "" && c.id == ev.CallID) || (ev.CallID == "" && c.tool == ev.Tool) {
			t.open = append(t.open[:i], t.open[i+1:]...)
			return
		}
	}
}

// Snapshot is what a run is doing at one moment. A field its harness does
// not report is zero.
type Snapshot struct {
	// Started says the run's harness has said anything yet.
	Started bool
	// Elapsed is the time since then, Allowed the time the run is allowed.
	Elapsed, Allowed time.Duration
	// Calling is the tool of the latest call not yet answered, and More
	// how many others are open beside it.
	Calling string
	More    int
	// LastTool is the tool of the run's latest call.
	LastTool string
	// Checklist is the state of the agent's checklist as the checklist
	// tool last answered, nil before it answered.
	Checklist *toolsrv.ChecklistState
	// ContextTokens is the conversation's size, ContextLimit the model's
	// window, both in tokens.
	ContextTokens, ContextLimit int64
	// CostUSD is the run's cost so far.
	CostUSD float64
}

// Snapshot is what the run is doing now.
func (t *Tracker) Snapshot() Snapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := Snapshot{
		Started: !t.started.IsZero(), Allowed: t.allowed, LastTool: t.lastTool,
		ContextTokens: t.context, ContextLimit: t.window, CostUSD: t.cost,
	}
	if s.Started {
		s.Elapsed = max(t.Now().Sub(t.started), 0)
	}
	if n := len(t.open); n > 0 {
		s.Calling, s.More = t.open[n-1].tool, n-1
	}
	if t.list != nil {
		st := *t.list
		s.Checklist = &st
	}
	return s
}

// separator joins the line's fields.
const separator = " · "

// Line is the snapshot in one line of at most width characters, none when
// width is zero or less: the step in progress, the tool being called, the
// time, the conversation's size and the cost, each left out when the run
// has not reported it. A line too long gives up the step's words first.
// The line is safe to write to a terminal: it holds no control
// characters.
func (s Snapshot) Line(width int) string {
	var rest []string
	if s.Calling != "" {
		c := "calling " + oneLine(s.Calling)
		if s.More > 0 {
			c += fmt.Sprintf(" (+%d)", s.More)
		}
		rest = append(rest, c)
	}
	if s.Started {
		t := duration(s.Elapsed)
		if s.Allowed > 0 {
			t += " of " + duration(s.Allowed)
		}
		rest = append(rest, t)
	}
	switch {
	case s.ContextTokens > 0 && s.ContextLimit > 0:
		rest = append(rest, fmt.Sprintf("context %s of %s (%d%%)", tokens(s.ContextTokens), tokens(s.ContextLimit), s.ContextTokens*100/s.ContextLimit))
	case s.ContextTokens > 0:
		rest = append(rest, "context "+tokens(s.ContextTokens))
	}
	if s.CostUSD > 0 {
		rest = append(rest, fmt.Sprintf("$%.2f", s.CostUSD))
	}
	tail := strings.Join(rest, separator)
	head, words, counts := s.step()
	if head == "" {
		return cut(tail, width)
	}
	if tail != "" {
		tail = separator + tail
	}
	// The step's words take what room the rest leaves, and at least a few
	// characters of it.
	if room := utf8.RuneCountInString(head + counts + tail); width > 0 && words != "" {
		words = cut(words, max(width-room, 8))
	}
	return cut(head+words+counts+tail, width)
}

// step is the checklist's part of the line: its head, the words of the
// step in progress, if one is, and the count of open steps after them.
func (s Snapshot) step() (head, words, counts string) {
	c := s.Checklist
	switch {
	case c == nil || c.Steps == 0:
		return "", "", ""
	case c.Open == 0:
		return fmt.Sprintf("checklist: all %d steps done", c.Steps), "", ""
	case c.InProgress == "":
		return fmt.Sprintf("checklist: %d of %d steps open", c.Open, c.Steps), "", ""
	}
	return "step: ", oneLine(c.InProgress), fmt.Sprintf(" (%d of %d open)", c.Open, c.Steps)
}

// Failure is what a failure report says of where the run had got to: the
// step in progress and the checklist's state, and the last tool called.
// Each line is safe to write to a terminal; there are none when the run
// reported neither.
func (s Snapshot) Failure() []string {
	var lines []string
	if c := s.Checklist; c != nil && c.Steps > 0 {
		switch {
		case c.Open == 0:
			lines = append(lines, fmt.Sprintf("checklist: all %d steps done or dropped", c.Steps))
		case c.InProgress == "":
			lines = append(lines, fmt.Sprintf("checklist: %d of %d steps open, none in progress", c.Open, c.Steps))
		default:
			lines = append(lines, fmt.Sprintf("checklist: %d of %d steps open; the last step in progress: %s", c.Open, c.Steps, oneLine(c.InProgress)))
		}
	}
	if s.LastTool != "" {
		lines = append(lines, "last tool called: "+oneLine(s.LastTool))
	}
	return lines
}

// oneLine is text made safe for a terminal and put on one line.
func oneLine(text string) string {
	return strings.Join(strings.Fields(termtext.Safe(text)), " ")
}

// cut shortens s to width characters, ending it with an ellipsis when it
// was longer; width zero or less leaves it whole.
func cut(s string, width int) string {
	if width <= 0 || utf8.RuneCountInString(s) <= width {
		return s
	}
	r := []rune(s)
	if width == 1 {
		return "…"
	}
	return strings.TrimRight(string(r[:width-1]), " ") + "…"
}

// duration writes d to the second, in hours, minutes and seconds.
func duration(d time.Duration) string {
	d = d.Round(time.Second)
	h, m, sec := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	switch {
	case h > 0 && m == 0 && sec == 0:
		return fmt.Sprintf("%dh", h)
	case h > 0:
		return fmt.Sprintf("%dh%02dm", h, m)
	case m > 0 && sec == 0:
		return fmt.Sprintf("%dm", m)
	case m > 0:
		return fmt.Sprintf("%dm%02ds", m, sec)
	}
	return fmt.Sprintf("%ds", sec)
}

// tokens writes a count of tokens in thousands or millions.
func tokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
	case n >= 1000:
		return fmt.Sprintf("%dk", (n+500)/1000)
	}
	return fmt.Sprintf("%d", n)
}
