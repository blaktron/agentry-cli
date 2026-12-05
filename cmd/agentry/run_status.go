package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/status"
)

// statusEvery is how often the status line is drawn again, when it
// changed.
var statusEvery = 200 * time.Millisecond

// isTTY says f is a terminal. A test sets another.
var isTTY = func(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// statusTerminal is where a run's status line is drawn: stderr, when the
// run's output is text, narration is on, and stderr is a terminal that can
// move its cursor; nil otherwise. JSON output, a pipe, a file and a CI
// job's log get no line and no control characters.
func statusTerminal(stderr io.Writer, outputFormat string, quiet bool) io.Writer {
	if outputFormat != "text" || quiet || os.Getenv("TERM") == "dumb" || os.Getenv("CI") != "" {
		return nil
	}
	f, ok := stderr.(*os.File)
	if !ok || !isTTY(f) {
		return nil
	}
	return f
}

// statusWidth is the terminal's width in characters, 80 when it cannot be
// read. A test sets another.
var statusWidth = func(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if width, _, err := term.GetSize(int(f.Fd())); err == nil && width > 0 {
			return width
		}
	}
	return 80
}

// liveStatus draws a run's status line on its terminal and keeps it the
// last line there: whatever else the run writes to the terminal is written
// through it, which takes the line away first and draws it again after.
type liveStatus struct {
	tracker *status.Tracker
	w       io.Writer

	mu sync.Mutex
	// shown is the line on the screen, "" when none is; partial says the
	// last write ended mid-line, so no line is drawn until it ends.
	shown   string
	partial bool
	stop    chan struct{}
	done    chan struct{}
}

// erase takes a line drawn on a terminal away: back to the line's start,
// and clear it.
const erase = "\r\x1b[2K"

// startStatus starts drawing tracker's line on w.
func startStatus(w io.Writer, tracker *status.Tracker) *liveStatus {
	l := &liveStatus{tracker: tracker, w: w, stop: make(chan struct{}), done: make(chan struct{})}
	go l.loop()
	return l
}

func (l *liveStatus) loop() {
	defer close(l.done)
	tick := time.NewTicker(statusEvery)
	defer tick.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-tick.C:
			l.draw()
		}
	}
}

// draw puts the line on the screen when it changed.
func (l *liveStatus) draw() {
	line := l.tracker.Snapshot().Line(statusWidth(l.w) - 1)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.partial || line == l.shown {
		return
	}
	_, _ = io.WriteString(l.w, erase+line)
	l.shown = line
}

// Write writes p to the terminal below the line: the line is taken away
// first and drawn again at the next tick.
func (l *liveStatus) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.shown != "" && !l.partial {
		_, _ = io.WriteString(l.w, erase)
		l.shown = ""
	}
	if len(p) > 0 {
		l.partial = !bytes.HasSuffix(p, []byte("\n"))
	}
	return l.w.Write(p)
}

// Stop stops drawing and takes the line away. It is safe to call twice.
func (l *liveStatus) Stop() {
	if l == nil {
		return
	}
	select {
	case <-l.stop:
	default:
		close(l.stop)
	}
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.shown != "" && !l.partial {
		_, _ = io.WriteString(l.w, erase)
		l.shown = ""
	}
}

// limitAdvice is what a failure report says of the limit a run stopped at:
// the setting that raises it, or that only the managed settings' holder
// can.
func limitAdvice(lim *engine.LimitReached) string {
	if lim.Managed {
		setting := map[string]string{engine.LimitTime: "run.timeout", engine.LimitTurns: "run.maxTurns", engine.LimitCost: "run.maxCost"}[lim.Limit]
		return "this computer's managed settings hold the run to this limit (" + setting + "); only their administrator can raise it"
	}
	switch lim.Limit {
	case engine.LimitTime:
		return "to allow more time, run it with --timeout SECONDS, or raise budgets.timeoutSeconds in the policy"
	case engine.LimitTurns:
		return "to allow more tool calls, run it with --max-turns N (0 for no limit), or raise budgets.maxTurns in the policy"
	case engine.LimitCost:
		return "to allow more spending, run it with --max-cost USD (0 for no limit), or raise budgets.maxCostUsd in the policy"
	}
	return ""
}

// whereLines indents a status's failure lines for the report.
func whereLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		out = append(out, "  "+strings.TrimSpace(l))
	}
	return out
}
