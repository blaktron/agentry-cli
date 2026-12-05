package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/status"
)

// The line is drawn only for text output on a terminal that moves its
// cursor, with narration on: JSON output, a pipe, a file, a CI job's log
// and --quiet get none.
func TestTheStatusLineIsDrawnOnlyOnATerminalForText(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	t.Setenv("CI", "")
	t.Setenv("TERM", "xterm-256color")
	if got := statusTerminal(w, "text", false); got != nil {
		t.Error("a pipe was drawn on")
	}
	if got := statusTerminal(&bytes.Buffer{}, "text", false); got != nil {
		t.Error("a writer that is no file was drawn on")
	}

	was := isTTY
	isTTY = func(*os.File) bool { return true }
	t.Cleanup(func() { isTTY = was })
	if got := statusTerminal(w, "text", false); got != w {
		t.Error("a terminal with text output was not drawn on")
	}
	for name, off := range map[string]func() io.Writer{
		"json":  func() io.Writer { return statusTerminal(w, "json", false) },
		"quiet": func() io.Writer { return statusTerminal(w, "text", true) },
		"ci": func() io.Writer {
			t.Setenv("CI", "true")
			defer t.Setenv("CI", "")
			return statusTerminal(w, "text", false)
		},
		"dumb": func() io.Writer {
			t.Setenv("TERM", "dumb")
			defer t.Setenv("TERM", "xterm-256color")
			return statusTerminal(w, "text", false)
		},
	} {
		if off() != nil {
			t.Errorf("%s: the line was drawn", name)
		}
	}
}

// lockedBuffer is a buffer written from more than one goroutine.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *lockedBuffer) waitFor(t *testing.T, s string) {
	t.Helper()
	for range 400 {
		if strings.Contains(l.String(), s) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%q never appeared in %q", s, l.String())
}

// The line stays the last line: a note the run writes takes it away first
// and it is drawn again below; stopping takes it away for good.
func TestTheStatusLineStaysBelowWhatTheRunWrites(t *testing.T) {
	wasEvery, wasWidth := statusEvery, statusWidth
	statusEvery = 5 * time.Millisecond
	statusWidth = func(io.Writer) int { return 41 }
	t.Cleanup(func() { statusEvery, statusWidth = wasEvery, wasWidth })

	tracker := status.New(0)
	tracker.Event(adapter.Event{Kind: adapter.EventToolCall, Tool: "fs_read", CallID: "1"})
	var out lockedBuffer
	live := startStatus(&out, tracker)
	t.Cleanup(live.Stop)
	out.waitFor(t, erase+"calling fs_read · 0s")

	_, _ = live.Write([]byte("note: a fifth of the run's time is left\n"))
	tracker.Event(adapter.Event{Kind: adapter.EventToolResult, Tool: "fs_read", CallID: "1"})
	tracker.Event(adapter.Event{Kind: adapter.EventToolCall, Tool: strings.Repeat("x", 60), CallID: "2"})
	out.waitFor(t, erase+"calling xxx")
	live.Stop()
	live.Stop()

	got := out.String()
	if !strings.Contains(got, "calling fs_read · 0s"+erase+"note: a fifth of the run's time is left\n"+erase) {
		t.Errorf("the note was not written on a cleared line with the line drawn again below it: %q", got)
	}
	if !strings.HasSuffix(got, erase) {
		t.Errorf("the line was left on the screen: %q", got)
	}
	for _, line := range strings.Split(got, erase) {
		if n := len([]rune(strings.TrimSuffix(line, "\n"))); n > 40 && !strings.Contains(line, "note:") {
			t.Errorf("a line of %d characters on a terminal 41 wide: %q", n, line)
		}
	}
}

// A note written in pieces is not cut by the line.
func TestTheStatusLineWaitsForALineWrittenInPieces(t *testing.T) {
	wasEvery := statusEvery
	statusEvery = 2 * time.Millisecond
	t.Cleanup(func() { statusEvery = wasEvery })
	tracker := status.New(0)
	tracker.Event(adapter.Event{Kind: adapter.EventOther})
	var out lockedBuffer
	live := startStatus(&out, tracker)
	t.Cleanup(live.Stop)
	out.waitFor(t, erase+"0s")
	_, _ = live.Write([]byte("note: half"))
	time.Sleep(30 * time.Millisecond)
	_, _ = live.Write([]byte(" and the rest\n"))
	live.Stop()
	if got := out.String(); !strings.Contains(got, "note: half and the rest\n") {
		t.Errorf("the note was cut: %q", got)
	}
}

// A run stopped at a limit is told the setting that raises it, or that the
// managed settings hold it there, and where the run had got to.
func TestAFailureAtALimitNamesTheSettingAndWhereTheRunWas(t *testing.T) {
	where := status.Snapshot{LastTool: "fs_write"}.Failure()
	cases := []struct {
		code int
		err  error
		want string
	}{
		{engine.ExitTimeout, &engine.LimitReached{Limit: engine.LimitTime}, "to allow more time, run it with --timeout SECONDS, or raise budgets.timeoutSeconds in the policy"},
		{engine.ExitBudget, &engine.LimitReached{Limit: engine.LimitTurns}, "to allow more tool calls, run it with --max-turns N (0 for no limit), or raise budgets.maxTurns in the policy"},
		{engine.ExitBudget, &engine.LimitReached{Limit: engine.LimitCost}, "to allow more spending, run it with --max-cost USD (0 for no limit), or raise budgets.maxCostUsd in the policy"},
		{engine.ExitTimeout, &engine.LimitReached{Limit: engine.LimitTime, Managed: true}, "this computer's managed settings hold the run to this limit (run.timeout); only their administrator can raise it"},
		{engine.ExitBudget, &engine.LimitReached{Limit: engine.LimitCost, Managed: true}, "this computer's managed settings hold the run to this limit (run.maxCost); only their administrator can raise it"},
	}
	for _, c := range cases {
		report := strings.Join(failureReport(engine.Classify(c.code, c.err), "", where...), "\n")
		if !strings.Contains(report, "\n  "+c.want+"\n  last tool called: fs_write\n") {
			t.Errorf("%+v:\n%s", c.err, report)
		}
	}
	if report := strings.Join(failureReport(engine.Classify(engine.ExitHarness, errors.New("agent exited 1")), ""), "\n"); strings.Contains(report, "to allow") {
		t.Errorf("a failure at no limit was told to raise one:\n%s", report)
	}
}
