package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// windFixture is gatedFixture with a limit an hour off, which no test
// reaches, and the run's messages due when the test says: the notice from
// the start, which the harness reads when it comes to it, and the last ask
// from the harness's askedFrom-th start, or never when that is 0. What the
// harness is sent and in what order is then the same on any machine.
func windFixture(t *testing.T, g *gatedHarness, askedFrom int) (Params, *dockerx.Fake) {
	t.Helper()
	p, f := gatedFixture(t, g)
	p.Budgets.TimeoutSeconds = 3600
	p.Stderr = io.Discard
	starts := 0
	windDue = func(ends time.Time, total time.Duration) (notice, ask time.Time) {
		if starts++; askedFrom > 0 && starts >= askedFrom {
			return time.Now(), time.Now()
		}
		return time.Now(), ends
	}
	t.Cleanup(func() { windDue = windTimes })
	return p, f
}

// writeReport writes a report as the tools server's write_report would.
func (io *gatedIO) writeReport(outDir string) {
	dir := filepath.Join(outDir, "reports")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "findings.md"), []byte("# Findings\n\nOne package is out of date.\n"), 0o644)
}

// A run that reaches its limit with its checklist open is told once that a
// fifth of its time is left, then stopped and asked for its answer, which it
// gives with no call: the run ends in the timeout class with that answer,
// its report and the times it was told.
func TestARunOutOfTimeIsToldOnceAndAskedForItsAnswer(t *testing.T) {
	var outDir string
	g := &gatedHarness{script: func(h *gatedIO) int {
		h.read()
		h.tool("read_input")
		h.checklist(1)
		h.writeReport(outDir)
		if c, ok := h.read(); !ok || c.Type != proto.CmdSteer {
			return 2
		}
		h.emit(proto.Event{Type: proto.TypeSteered, Count: 1})
		h.tool("fs_read")
		h.emit(proto.Event{Type: proto.TypeText, Text: "Half a sen"})
		if c, ok := h.read(); !ok || c.Type != proto.CmdInterrupt {
			return 2
		}
		h.emit(proto.Event{Type: proto.TypeTurnEnd, Reason: proto.EndInterrupted, Text: "Half a sen"})
		if c, ok := h.read(); !ok || c.Type != proto.CmdPrompt || !c.NoCalls {
			return 2
		}
		h.answer("One package is out of date; the other two were not checked.")
		return h.end("One package is out of date; the other two were not checked.")
	}}
	p, f := windFixture(t, g, 1)
	outDir = p.OutDir
	var stderr bytes.Buffer
	p.Stderr = &stderr
	env, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitTimeout || env.ExitCode != ExitTimeout {
		t.Fatalf("the run ended %v, exit %d", err, env.ExitCode)
	}
	if !strings.Contains(err.Error(), "answered with 2 steps of its checklist open") {
		t.Errorf("the failure: %v", err)
	}
	if string(env.Result) != `"One package is out of date; the other two were not checked."` {
		t.Errorf("result %s", env.Result)
	}
	_, commands := g.snapshot()
	want := []proto.Command{
		{Type: proto.CmdPrompt, Text: "work the three steps"},
		{Type: proto.CmdSteer, Text: windNotice, Runtime: true},
		{Type: proto.CmdInterrupt},
		{Type: proto.CmdPrompt, Text: lastAsk, NoCalls: true},
	}
	if len(commands) != len(want) {
		t.Fatalf("the harness was sent %+v", commands)
	}
	for i := range want {
		if commands[i] != want[i] {
			t.Errorf("command %d: %+v, want %+v", i+1, commands[i], want[i])
		}
	}
	if w := env.WindDown; w == nil || !w.Available || w.NoticeAt == "" || w.AskedAt == "" {
		t.Errorf("wind-down record %+v", w)
	}
	if d := env.Deliverables; d == nil || len(d.Files) != 1 || d.Files[0].Path != "reports/findings.md" {
		t.Errorf("deliverables %+v", d)
	}
	if len(env.Deliveries) != 0 {
		t.Errorf("a timed-out run delivered %+v", env.Deliveries)
	}
	if c := env.Checklist; c == nil || len(c.Open) != 2 {
		t.Errorf("checklist %+v", c)
	}
	if !strings.Contains(stderr.String(), "note: a fifth of the run's time is left") || !strings.Contains(stderr.String(), "note: the run's time is up") {
		t.Errorf("stderr %q", stderr.String())
	}
}

// A run that finishes its checklist after the notice ends as any finished
// run does, and is not asked for its answer.
func TestARunThatFinishesAfterTheNoticeSucceeds(t *testing.T) {
	g := &gatedHarness{script: func(h *gatedIO) int {
		h.read()
		h.tool("read_input")
		h.checklist(1)
		if c, ok := h.read(); !ok || c.Type != proto.CmdSteer {
			return 2
		}
		h.emit(proto.Event{Type: proto.TypeSteered, Count: 1})
		h.tool("write_report")
		h.checklist(3)
		h.answer("All three steps are done.")
		if h.ending() != "" {
			return 2
		}
		return h.end("All three steps are done.")
	}}
	p, f := windFixture(t, g, 0)
	env, err := Run(context.Background(), f, p)
	if err != nil || env.Status != "ok" || string(env.Result) != `"All three steps are done."` {
		t.Fatalf("run: %v, result %s", err, env.Result)
	}
	if w := env.WindDown; w == nil || !w.Available || w.NoticeAt == "" || w.AskedAt != "" {
		t.Errorf("wind-down record %+v", w)
	}
	if _, commands := g.snapshot(); len(commands) != 3 || commands[2].Type != proto.CmdAccept {
		t.Errorf("the harness was sent %+v", commands)
	}
}

// A model that does not answer the last ask is stopped at the run's limit,
// as a run with no wind-down is, and what it had written stands. The limit
// counts from the harness's start and the last ask moves it no further.
func TestALastAskWithNoAnswerEndsAtTheLimit(t *testing.T) {
	began := time.Now()
	g := &gatedHarness{script: func(h *gatedIO) int {
		ends, ok := h.ctx.Deadline()
		if left := time.Until(ends); !ok || left > 2*time.Second || ends.Sub(began) < 2*time.Second {
			t.Errorf("the harness has %s until it is stopped (%v), want the run's two seconds", left, ok)
		}
		h.read()
		h.tool("read_input")
		h.checklist(1)
		h.read()
		h.emit(proto.Event{Type: proto.TypeText, Text: "What I have so far."})
		h.read()
		h.emit(proto.Event{Type: proto.TypeTurnEnd, Reason: proto.EndInterrupted, Text: "What I have so far."})
		h.read()
		// It never answers, and is stopped at the limit.
		<-h.ctx.Done()
		return 137
	}}
	p, f := windFixture(t, g, 1)
	p.Budgets.TimeoutSeconds = 2
	env, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitTimeout || !strings.Contains(err.Error(), "run timed out after 2s") {
		t.Fatalf("the run ended %v", err)
	}
	if string(env.Result) != `"What I have so far."` {
		t.Errorf("result %s", env.Result)
	}
	if w := env.WindDown; w == nil || w.AskedAt == "" {
		t.Errorf("wind-down record %+v", w)
	}
}

// A run with no time limit is told nothing and records no wind-down, and
// its System Prompt names its limits as before.
func TestARunWithNoTimeLimitIsToldNothing(t *testing.T) {
	g := &gatedHarness{script: func(h *gatedIO) int {
		h.read()
		h.tool("read_input")
		h.answer("Done.")
		h.ending()
		return h.end("Done.")
	}}
	p, f := gatedFixture(t, g)
	p.Budgets.TimeoutSeconds = 0
	p.Stderr = io.Discard
	p.KeepRunDir = true
	env, err := Run(context.Background(), f, p)
	if err != nil || env.WindDown != nil {
		t.Fatalf("run: %v, wind-down %+v", err, env.WindDown)
	}
	if _, commands := g.snapshot(); len(commands) != 2 {
		t.Errorf("the harness was sent %+v", commands)
	}
	if rendered := renderedText(t, filepath.Join(p.RunRoot, "runs", "cafe0000", "cfg", "harness")); !strings.Contains(rendered, limitsSentence) {
		t.Errorf("the System Prompt does not name the limits:\n%s", rendered)
	}
}

// A run that winds down is told its figures in its System Prompt.
func TestARunThatWindsDownIsToldItsLimits(t *testing.T) {
	g := &gatedHarness{script: func(h *gatedIO) int {
		h.read()
		h.answer("Done.")
		h.ending()
		return h.end("Done.")
	}}
	p, f := gatedFixture(t, g)
	p.Stderr = io.Discard
	p.KeepRunDir = true
	p.Budgets = spec.Budgets{TimeoutSeconds: 5400, MaxTurns: 200, MaxCostUSD: 2.5}
	env, err := Run(context.Background(), f, p)
	if err != nil || env.WindDown == nil || !env.WindDown.Available || env.WindDown.NoticeAt != "" {
		t.Fatalf("run: %v, wind-down %+v", err, env.WindDown)
	}
	rendered := renderedText(t, filepath.Join(p.RunRoot, "runs", "cafe0000", "cfg", "harness"))
	if !strings.Contains(rendered, "The run is stopped after 1h30m, 200 tool calls or $2.5. Keep each call purposeful") || strings.Contains(rendered, spec.PHRunLimits) {
		t.Errorf("the System Prompt does not carry the run's limits:\n%s", rendered)
	}
}

func TestTheLimitsAreSaidInOneSentence(t *testing.T) {
	for _, c := range []struct {
		b    spec.Budgets
		want string
	}{
		{spec.Budgets{TimeoutSeconds: 1800}, "The run is stopped after 30m."},
		{spec.Budgets{TimeoutSeconds: 3600, MaxTurns: 1}, "The run is stopped after 1h or 1 tool call."},
		{spec.Budgets{TimeoutSeconds: 90, MaxTurns: 50, MaxCostUSD: 2}, "The run is stopped after 1m30s, 50 tool calls or $2."},
		{spec.Budgets{MaxCostUSD: 0.25}, "The run is stopped after $0.25."},
		{spec.Budgets{}, limitsSentence},
	} {
		if got := limitsText(c.b); got != c.want {
			t.Errorf("%+v: %q, want %q", c.b, got, c.want)
		}
	}
	// The sentence is no longer than the one it replaces, for the limits a
	// run commonly has.
	if got := limitsText(spec.Budgets{TimeoutSeconds: 86399, MaxTurns: 9999, MaxCostUSD: 999.99}); len(got) > len(limitsSentence)+8 {
		t.Errorf("%q is %d bytes", got, len(got))
	}
}

func TestTheLastAskComesBeforeTheLimitWithItsOwnAllowance(t *testing.T) {
	ends := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		total, notice, ask time.Duration
	}{
		{10 * time.Second, 2 * time.Second, time.Second},
		{time.Hour, 12 * time.Minute, 2 * time.Minute},
		{10 * time.Minute, 2 * time.Minute, time.Minute},
	} {
		notice, ask := windTimes(ends, c.total)
		if ends.Sub(notice) != c.notice || ends.Sub(ask) != c.ask {
			t.Errorf("%s: notice %s and ask %s before the limit", c.total, ends.Sub(notice), ends.Sub(ask))
		}
	}
}

// recordedWind is the harness's adapter noting, as each message is framed to
// be sent, the time and whether the run already has it on record.
type recordedWind struct {
	adapter.WindsDown
	w                 *windDown
	steered, asked    time.Time
	noticed, askNoted bool
}

func (r *recordedWind) SteerCommand(message string) []byte {
	r.steered, r.noticed = time.Now(), r.w.noticed()
	return r.WindsDown.SteerCommand(message)
}

func (r *recordedWind) LastAskCommands(message string) []byte {
	r.asked, r.askNoted = time.Now(), r.w.asked()
	return r.WindsDown.LastAskCommands(message)
}

// The notice and the last ask each wait for their time, and each is on
// record before the harness can read it: a harness that answers the notice
// at once is otherwise still held to its open steps.
func TestAWindDownsMessagesWaitForTheirTimesAndAreRecordedFirst(t *testing.T) {
	ad, err := adapter.Get(adapter.AgentryHarnessAdapterName)
	if err != nil {
		t.Fatal(err)
	}
	winds := ad.(adapter.WindsDown)
	gate, err := openStopGate(winds, []byte("the task"))
	if err != nil {
		t.Fatal(err)
	}
	defer gate.close()
	const limit = time.Second
	rd := &runDirs{wind: &windDown{rec: receipt.WindDown{Available: true}}, harnessEnds: time.Now().Add(limit)}
	notice, ask := windTimes(rd.harnessEnds, limit)
	r := &recordedWind{WindsDown: winds, w: rd.wind}
	stop := rd.startWindDown(context.Background(), gate, r, Params{Budgets: spec.Budgets{TimeoutSeconds: 1}, Stderr: io.Discard})
	in := bufio.NewReader(gate.stdin())
	var got []string
	for range 4 {
		line, err := in.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var c proto.Command
		if err := json.Unmarshal(line, &c); err != nil {
			t.Fatal(err)
		}
		got = append(got, c.Type)
	}
	stop()
	if want := []string{proto.CmdPrompt, proto.CmdSteer, proto.CmdInterrupt, proto.CmdPrompt}; !slices.Equal(got, want) {
		t.Errorf("the harness was sent %v, want %v", got, want)
	}
	if r.steered.Before(notice) || r.asked.Before(ask) {
		t.Errorf("sent early: the notice by %s, the last ask by %s", notice.Sub(r.steered), ask.Sub(r.asked))
	}
	if !r.noticed || !r.askNoted {
		t.Errorf("on record before it was sent: the notice %v, the last ask %v, want both", r.noticed, r.askNoted)
	}
}

// A run that answers on its own after the notice, steps still open, is
// asked nothing more and not started again: it was told to finish.
func TestARunToldToFinishIsNotAskedAboutItsOpenSteps(t *testing.T) {
	g := &gatedHarness{script: func(h *gatedIO) int {
		h.read()
		h.tool("read_input")
		h.checklist(1)
		if c, ok := h.read(); !ok || c.Type != proto.CmdSteer {
			return 2
		}
		h.emit(proto.Event{Type: proto.TypeSteered, Count: 1})
		h.answer("One step is done; two are left.")
		if h.ending() != "" {
			return 2
		}
		return h.end("One step is done; two are left.")
	}}
	p, f := windFixture(t, g, 0)
	env, err := Run(context.Background(), f, p)
	if err != nil || env.Status != "ok" || len(env.Restarts) != 0 {
		t.Fatalf("run: %v, restarts %+v", err, env.Restarts)
	}
	if starts, commands := g.snapshot(); starts != 1 || len(commands) != 3 || commands[2].Type != proto.CmdAccept {
		t.Errorf("%d starts, commands %+v", starts, commands)
	}
	if w := env.WindDown; w == nil || w.NoticeAt == "" || w.AskedAt != "" {
		t.Errorf("wind-down record %+v", w)
	}
}

// A harness started again on its conversation after the notice, here after
// a passing failure of its model's connection, is not told again, and is
// still asked for its answer at the limit.
func TestAHarnessStartedAgainIsNotToldTwice(t *testing.T) {
	g := &gatedHarness{}
	g.script = func(h *gatedIO) int {
		h.read()
		if starts, _ := g.snapshot(); starts == 1 {
			h.tool("read_input")
			h.checklist(1)
			if c, ok := h.read(); !ok || c.Type != proto.CmdSteer {
				return 2
			}
			h.emit(proto.Event{Type: proto.TypeError, Class: proto.ClassTransport, Text: "unexpected EOF"})
			h.emit(proto.Event{Type: proto.TypeTurnEnd, Reason: proto.EndError})
			return 1
		}
		if c, ok := h.read(); !ok || c.Type != proto.CmdInterrupt {
			return 2
		}
		h.emit(proto.Event{Type: proto.TypeTurnEnd, Reason: proto.EndInterrupted})
		if c, ok := h.read(); !ok || !c.NoCalls {
			return 2
		}
		h.answer("One step is done.")
		return h.end("One step is done.")
	}
	p, f := windFixture(t, g, 2)
	env, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitTimeout || string(env.Result) != `"One step is done."` {
		t.Fatalf("the run ended %v, result %s", err, env.Result)
	}
	starts, commands := g.snapshot()
	var steers int
	for _, c := range commands {
		if c.Type == proto.CmdSteer {
			steers++
		}
	}
	if starts != 2 || steers != 1 {
		t.Errorf("%d starts, %d notices: %+v", starts, steers, commands)
	}
}

// Only a harness that stopped its turn for the last ask was asked: one that
// ended first ended on its own. One open step is enough for the timeout.
func TestAnAnswerToTheLastAskWithAnOpenStepIsATimeout(t *testing.T) {
	rd := &runDirs{wind: &windDown{rec: receipt.WindDown{Available: true, AskedAt: "2026-12-04T12:00:00Z"}}}
	rd.checklistCopy = filepath.Join(t.TempDir(), "checklist.md")
	if err := os.WriteFile(rd.checklistCopy, []byte("# Checklist\n\n- [x] one\n- [ ] two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := Params{Budgets: spec.Budgets{TimeoutSeconds: 60}}
	if out := rd.woundDownOutcome(agentOutcome{}, p, false); out.err != nil || out.woundDown {
		t.Errorf("a harness that never stopped: %+v", out)
	}
	var ce *ClassifiedError
	if out := rd.woundDownOutcome(agentOutcome{}, p, true); !errors.As(out.err, &ce) || ce.Code != ExitTimeout || !out.woundDown ||
		!strings.Contains(out.err.Error(), "1 step of its checklist open") {
		t.Errorf("one open step: %+v", out)
	}
}

// A harness started again after the last ask is not asked a second time.
func TestAHarnessStartedAgainAfterTheLastAskIsNotAskedAgain(t *testing.T) {
	g := &gatedHarness{}
	g.script = func(h *gatedIO) int {
		h.read()
		if starts, _ := g.snapshot(); starts == 1 {
			h.tool("read_input")
			h.read()
			h.read()
			h.emit(proto.Event{Type: proto.TypeTurnEnd, Reason: proto.EndInterrupted})
			h.read()
			h.emit(proto.Event{Type: proto.TypeError, Class: proto.ClassTransport, Text: "unexpected EOF"})
			h.emit(proto.Event{Type: proto.TypeTurnEnd, Reason: proto.EndError})
			return 1
		}
		h.answer("Done.")
		h.ending()
		return h.end("Done.")
	}
	p, f := windFixture(t, g, 1)
	if _, err := Run(context.Background(), f, p); err != nil {
		t.Fatalf("run: %v", err)
	}
	starts, commands := g.snapshot()
	var kinds []string
	for _, c := range commands {
		kinds = append(kinds, c.Type)
	}
	if starts != 2 || strings.Join(kinds, " ") != "prompt steer interrupt prompt prompt accept" {
		t.Errorf("%d starts, commands %v", starts, kinds)
	}
}
