package status

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

var update = flag.Bool("update", false, "rewrite the golden lines")

// clock is a clock a test moves by hand.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func tracker(allowed time.Duration) (*Tracker, *clock) {
	c := &clock{t: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)}
	t := New(allowed)
	t.Now = c.now
	return t, c
}

func TestTheLineSaysEachFieldTheRunReported(t *testing.T) {
	tr, c := tracker(30 * time.Minute)
	if s := tr.Snapshot(); s.Started || s.Line(0) != "" {
		t.Errorf("before any event: %+v %q", s, s.Line(0))
	}
	tr.Event(adapter.Event{Kind: adapter.EventOther})
	c.t = c.t.Add(3*time.Minute + 12*time.Second)
	if got := tr.Snapshot().Line(0); got != "3m12s of 30m" {
		t.Errorf("time alone: %q", got)
	}
	tr.Event(adapter.Event{Kind: adapter.EventToolCall, Tool: toolsrv.ToolChecklist, CallID: "1"})
	tr.Event(adapter.Event{Kind: adapter.EventToolResult, Tool: toolsrv.ToolChecklist, CallID: "1",
		Text: "Saved. 2 of 3 steps open; in progress: read the code\n\n- [x] plan\n- [>] read the code\n- [ ] write the report"})
	tr.Event(adapter.Event{Kind: adapter.EventUsage, ContextTokens: 41_200, ContextLimit: 200_000, CostUSD: 0.314})
	tr.Event(adapter.Event{Kind: adapter.EventToolCall, Tool: "fs_read", CallID: "2"})
	want := "step: read the code (2 of 3 open) · calling fs_read · 3m12s of 30m · context 41k of 200k (20%) · $0.31"
	if got := tr.Snapshot().Line(0); got != want {
		t.Errorf("every field:\n got %q\nwant %q", got, want)
	}
	tr.Event(adapter.Event{Kind: adapter.EventToolCall, Tool: "fs_list", CallID: "3"})
	if got := tr.Snapshot().Calling + fmt.Sprint(tr.Snapshot().More); got != "fs_list1" {
		t.Errorf("two calls open: %s", got)
	}
	tr.Event(adapter.Event{Kind: adapter.EventToolResult, Tool: "fs_list", CallID: "3"})
	tr.Event(adapter.Event{Kind: adapter.EventToolResult, Tool: "fs_read", CallID: "2"})
	// A cost the harness reports lower later is not the run's cost.
	tr.Event(adapter.Event{Kind: adapter.EventUsage, CostUSD: 0.1})
	want = "step: read the code (2 of 3 open) · 3m12s of 30m · context 41k of 200k (20%) · $0.31"
	if got := tr.Snapshot().Line(0); got != want {
		t.Errorf("every call answered:\n got %q\nwant %q", got, want)
	}
}

func TestAHarnessThatReportsLessIsShownWithLess(t *testing.T) {
	tr, c := tracker(0)
	tr.Event(adapter.Event{Kind: adapter.EventToolCall, Tool: "fs_read"})
	c.t = c.t.Add(90 * time.Minute)
	// No call id, no window, no cost, no time limit.
	tr.Event(adapter.Event{Kind: adapter.EventUsage, ContextTokens: 1_250_000})
	if got := tr.Snapshot().Line(0); got != "calling fs_read · 1h30m · context 1.2M" {
		t.Errorf("%q", got)
	}
	tr.Event(adapter.Event{Kind: adapter.EventToolResult, Tool: "fs_read"})
	if got := tr.Snapshot().Calling; got != "" {
		t.Errorf("a result naming no call closed none: %q is open", got)
	}
}

func TestTheChecklistsStatesAreEachSaid(t *testing.T) {
	cases := map[string]string{
		"No checklist yet. Start one with the steps of your task, in order.":                               "1s",
		"Saved. 2 of 3 steps open, none in progress.\n\n- [x] a\n- [ ] b\n- [ ] c":                         "checklist: 2 of 3 steps open · 1s",
		"All 3 steps are done or dropped; give the reason for each dropped one in your answer.\n\n- [x] a": "checklist: all 3 steps done · 1s",
		// A failed call says nothing of the list.
		"checklist: steps must be a list": "1s",
	}
	for answer, want := range cases {
		tr, c := tracker(0)
		tr.Event(adapter.Event{Kind: adapter.EventToolResult, Tool: toolsrv.ToolChecklist, Text: answer, Failed: strings.HasPrefix(answer, "checklist:")})
		c.t = c.t.Add(time.Second)
		if got := tr.Snapshot().Line(0); got != want {
			t.Errorf("%q: %q, want %q", answer, got, want)
		}
	}
}

// A line too long for the terminal gives up the step's words first, and
// is never longer than the width.
func TestALineTooLongGivesUpTheStepsWordsFirst(t *testing.T) {
	s := Snapshot{Started: true, Elapsed: time.Minute, Allowed: time.Hour, Calling: "fs_read", CostUSD: 1.5,
		Checklist: &toolsrv.ChecklistState{Steps: 4, Open: 3, InProgress: strings.Repeat("read every file of the repository ", 5)}}
	for _, width := range []int{120, 80, 60, 40, 10, 1} {
		got := s.Line(width)
		if n := utf8.RuneCountInString(got); n > width {
			t.Errorf("width %d: %d characters: %q", width, n, got)
		}
		if width >= 80 && !strings.Contains(got, "(3 of 4 open) · calling fs_read · 1m of 1h · $1.50") {
			t.Errorf("width %d lost more than the step's words: %q", width, got)
		}
	}
}

// What a harness writes reaches the line as one line of printable text.
func TestNothingAHarnessWritesMovesTheCursor(t *testing.T) {
	tr, _ := tracker(0)
	tr.Event(adapter.Event{Kind: adapter.EventToolCall, Tool: "fs_\x1b[2Jread\r\n", CallID: "1"})
	tr.Event(adapter.Event{Kind: adapter.EventToolResult, Tool: toolsrv.ToolChecklist,
		Text: "1 of 1 steps open; in progress: clear\x1b[2J the\u202e screen\r\tnow"})
	s := tr.Snapshot()
	for _, line := range append([]string{s.Line(0)}, s.Failure()...) {
		if strings.ContainsFunc(line, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
			t.Errorf("a control character reached the line: %q", line)
		}
	}
}

func TestAFailureSaysWhereTheRunHadGot(t *testing.T) {
	s := Snapshot{LastTool: "fs_write", Checklist: &toolsrv.ChecklistState{Steps: 5, Open: 2, InProgress: "write the report"}}
	want := []string{"checklist: 2 of 5 steps open; the last step in progress: write the report", "last tool called: fs_write"}
	if got := s.Failure(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%q", got)
	}
	if got := (Snapshot{}).Failure(); len(got) != 0 {
		t.Errorf("a run that reported nothing: %q", got)
	}
}

// The line over a recorded run of each harness, written each time more
// than its time changes, with the run's clock moved five seconds a line of
// the harness's output.
func TestTheLineOverRecordedRuns(t *testing.T) {
	for _, name := range []string{"agentry-harness", "docker-agent", "docker-agent-compaction"} {
		t.Run(name, func(t *testing.T) {
			ad, err := adapter.Get(strings.TrimSuffix(name, "-compaction"))
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join("..", "adapter", "testdata", "conformance", name, "events.ndjson")) //nolint:gosec // a fixture of this repository
			if err != nil {
				t.Fatal(err)
			}
			tr, c := tracker(30 * time.Minute)
			var got bytes.Buffer
			last := ""
			sc := bufio.NewScanner(bytes.NewReader(raw))
			sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
			for sc.Scan() {
				c.t = c.t.Add(5 * time.Second)
				for _, ev := range ad.Events(sc.Bytes()) {
					tr.Event(ev)
					// A line is written when more than the time moved.
					snap := tr.Snapshot()
					timeless := snap
					timeless.Elapsed = 0
					if key := timeless.Line(100); key != last {
						fmt.Fprintln(&got, snap.Line(100))
						last = key
					}
				}
			}
			golden := filepath.Join("testdata", name+".golden")
			if *update {
				if err := os.WriteFile(golden, got.Bytes(), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden) //nolint:gosec // a fixture of this repository
			if err != nil {
				t.Fatal(err)
			}
			if got.String() != string(want) {
				t.Errorf("the lines differ from %s (go test -update to rewrite):\n%s", golden, got.String())
			}
		})
	}
}
