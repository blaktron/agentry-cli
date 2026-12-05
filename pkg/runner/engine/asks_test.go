package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/compile"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// asked is a run's record of asks already made, by reason.
func asked(reasons ...string) *runDirs {
	rd := &runDirs{}
	for _, r := range reasons {
		rd.restarts = append(rd.restarts, receipt.Restart{Reason: r})
	}
	return rd
}

// A harness the engine answers on its running process counts each reason
// apart; Docker Agent keeps one count for all of them.
func TestOnlyTheRunnersOwnHarnessCountsEachReasonApart(t *testing.T) {
	gated, _ := gatedFixture(t, &gatedHarness{})
	if !countsApart(gated) {
		t.Fatal("the runner's own harness, run autonomously, does not count each reason apart")
	}
	dockerAgent, _ := fixture(t)
	if countsApart(dockerAgent) {
		t.Fatal("Docker Agent counts each reason apart")
	}
	for name, change := range map[string]func(h *spec.HarnessSpec){
		"a harness run on the host":            func(h *spec.HarnessSpec) { h.Host = &spec.HostProcessSpec{} },
		"a harness driven as one session turn": func(h *spec.HarnessSpec) { h.OneTurn = &spec.SessionSpec{} },
		"a harness that is not given its task": func(h *spec.HarnessSpec) { h.Agent.StdinTask = false },
	} {
		q := gated
		plan := *gated.Plan
		change(&plan.Harness)
		q.Plan = &plan
		if countsApart(q) {
			t.Errorf("%s counts each reason apart", name)
		}
	}
	if !countsApart(gated) {
		t.Fatal("the fixture's plan was changed")
	}
}

// Each reason has its own limit, the three together have theirs, and the
// schema repair is outside the total.
func TestEachReasonIsCountedApartWithinAStatedTotal(t *testing.T) {
	p, _ := gatedFixture(t, &gatedHarness{})
	loop, empty, reasoning, finish, schema := receipt.RestartLoopDetected, receipt.RestartEmptyAnswer, receipt.RestartReasoningOnly, receipt.RestartFinishCheck, receipt.RestartSchemaRepair
	for name, tc := range map[string]struct {
		rd      *runDirs
		reason  string
		may     bool
		last    bool
		counted int
	}{
		"both loop asks spent, a finish check":     {asked(loop, loop), finish, true, false, 0},
		"both loop asks spent, a third":            {asked(loop, loop), loop, false, false, 2},
		"both empty-answer asks, a finish check":   {asked(empty, reasoning), finish, true, false, 0},
		"an empty answer and one of reasoning":     {asked(empty, reasoning), reasoning, false, false, 2},
		"one empty answer, the second is the last": {asked(empty), empty, true, true, 1},
		"the first finish check":                   {asked(), finish, true, false, 0},
		"the second finish check is the last":      {asked(finish), finish, true, true, 1},
		"both finish checks spent":                 {asked(finish, finish), finish, false, false, 2},
		"three asked, the fourth is the last":      {asked(loop, empty, finish), loop, true, true, 1},
		"the total spent":                          {asked(loop, loop, empty, empty), finish, false, false, 0},
		"the total spent, a schema repair":         {asked(loop, loop, empty, empty), schema, true, true, 0},
		"the schema repair spent":                  {asked(schema), schema, false, false, 1},
		"a schema repair is not in the total":      {asked(schema, loop, loop, empty), finish, true, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			if may := tc.rd.mayAsk(p, tc.reason); may != tc.may {
				t.Errorf("mayAsk = %t, want %t", may, tc.may)
			}
			if tc.may {
				if last := tc.rd.lastAsk(p, tc.reason); last != tc.last {
					t.Errorf("lastAsk = %t, want %t", last, tc.last)
				}
			}
			if n := tc.rd.asksOf(tc.reason); n != tc.counted {
				t.Errorf("asksOf = %d, want %d", n, tc.counted)
			}
		})
	}
}

// The notes say each ask's number of its own kind's limit.
func TestAnAsksNumberIsOfItsOwnKind(t *testing.T) {
	gated, _ := gatedFixture(t, &gatedHarness{})
	rd := asked(receipt.RestartLoopDetected, receipt.RestartEmptyAnswer, receipt.RestartReasoningOnly)
	for reason, want := range map[string][2]int{
		receipt.RestartLoopDetected:  {1, loopAsks},
		receipt.RestartReasoningOnly: {2, emptyAnswerAsks},
		receipt.RestartFinishCheck:   {0, finishChecks},
		receipt.RestartSchemaRepair:  {0, schemaRepairs},
	} {
		if n, of := rd.askNumber(gated, reason); n != want[0] || of != want[1] {
			t.Errorf("%s: %d of %d, want %d of %d", reason, n, of, want[0], want[1])
		}
	}
	// Docker Agent's notes keep the shared count, and its finish checks
	// their own number.
	dockerAgent, _ := fixture(t)
	rd = asked(receipt.RestartEmptyAnswer, receipt.RestartFinishCheck)
	rd.finishChecks = []receipt.FinishCheck{{Open: 1}}
	if n, of := rd.askNumber(dockerAgent, receipt.RestartEmptyAnswer); n != 2 || of != finishChecks {
		t.Errorf("Docker Agent, an early end: %d of %d", n, of)
	}
	if n, of := rd.askNumber(dockerAgent, receipt.RestartFinishCheck); n != 1 || of != finishChecks {
		t.Errorf("Docker Agent, a finish check: %d of %d", n, of)
	}
	if !asked(receipt.RestartLoopDetected).lastAsk(dockerAgent, receipt.RestartFinishCheck) || asked().lastAsk(dockerAgent, receipt.RestartFinishCheck) {
		t.Error("Docker Agent's last ask is not the second of all reasons together")
	}
}

// A run that used both its empty-answer asks is still asked about its open
// steps, twice, and no more: the total of four holds.
func TestBothEmptyAnswerAsksLeaveTheFinishChecks(t *testing.T) {
	g := &gatedHarness{script: func(h *gatedIO) int {
		h.read()
		h.tool("read_input")
		h.checklist(1)
		h.answer("")
		if h.ending() == "" {
			return h.end("")
		}
		h.emit(proto.Event{Type: proto.TypeReasoning, Text: "Perhaps the answer is the list."})
		h.answer("")
		if h.ending() == "" {
			return h.end("")
		}
		for n := 1; ; n++ {
			h.answer("One step is done.")
			if h.ending() == "" {
				return h.end("One step is done.")
			}
			if n > 5 {
				return 2
			}
		}
	}}
	p, f := gatedFixture(t, g)
	var stderr bytes.Buffer
	p.Stderr = &stderr
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, stderr.String())
	}
	_, commands := g.snapshot()
	var kinds []string
	for _, c := range commands[1:] {
		kinds = append(kinds, string(c.Type))
	}
	if strings.Join(kinds, " ") != "continue continue continue continue accept" {
		t.Fatalf("commands %+v", commands)
	}
	var reasons []string
	for _, r := range env.Restarts {
		reasons = append(reasons, r.Reason)
	}
	if want := []string{receipt.RestartEmptyAnswer, receipt.RestartReasoningOnly, receipt.RestartFinishCheck, receipt.RestartFinishCheck}; strings.Join(reasons, " ") != strings.Join(want, " ") {
		t.Fatalf("restarts %v", reasons)
	}
	if strings.Contains(commands[3].Text, "last time") || !strings.Contains(commands[4].Text, "This is the last time you are asked") {
		t.Fatalf("the finish checks: %q / %q", commands[3].Text, commands[4].Text)
	}
	for _, want := range []string{
		"ended its turn with an empty answer; it was told to go on (1 of 2)",
		"ended its turn with an answer of reasoning only; it was told to go on (2 of 2)",
		"finished with 2 checklist step(s) open; it was told to go on (1 of 2)",
		"finished with 2 checklist step(s) open; it was told to go on (2 of 2)",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr.String())
		}
	}
}

// A run that was asked once after an empty answer and whose harness then
// ended twice on its loop detector is started again both times, and is
// still asked about its open steps twice: by the harness's ask, or, when a
// start ends without asking, by starting it again.
func TestBothLoopAsksLeaveTheFinishChecks(t *testing.T) {
	loop := func(h *gatedIO) int {
		h.tool("read_input")
		h.checklist(1)
		h.emit(proto.Event{Type: proto.TypeUsage, Usage: &proto.Usage{Input: 100, Output: 10, ContextTokens: 100}})
		h.emit(proto.Event{Type: proto.TypeError, Class: proto.ClassHarness, Text: "loop detected: the model kept repeating calls (read_input) that returned nothing new"})
		return 3
	}
	for name, tc := range map[string]struct {
		asks   bool
		starts int
	}{
		"asked by the harness":        {asks: true, starts: 3},
		"a harness that does not ask": {asks: false, starts: 4},
	} {
		t.Run(name, func(t *testing.T) {
			g := &gatedHarness{}
			g.script = func(h *gatedIO) int {
				h.read()
				g.mu.Lock()
				start := g.starts
				g.mu.Unlock()
				switch {
				case start == 1:
					h.tool("read_input")
					h.answer("")
					if h.ending() == "" {
						return h.end("")
					}
					return loop(h)
				case start == 2:
					return loop(h)
				case !tc.asks:
					// It ends on its answer without asking the runner.
					h.checklist(1)
					h.answer("One step is done.")
					return h.end("One step is done.")
				}
				h.answer("One step is done.")
				if h.ending() == "" {
					return h.end("One step is done.")
				}
				// The total is spent: the answer after the finish check
				// stands.
				h.answer("One step is done.")
				if h.ending() != "" {
					return 2
				}
				return h.end("One step is done.")
			}
			p, f := gatedFixture(t, g)
			var stderr bytes.Buffer
			p.Stderr = &stderr
			env, err := Run(context.Background(), f, p)
			if err != nil {
				t.Fatalf("run failed: %v\n%s", err, stderr.String())
			}
			if starts, _ := g.snapshot(); starts != tc.starts {
				t.Fatalf("the harness was started %d times, want %d", starts, tc.starts)
			}
			var reasons []string
			for _, r := range env.Restarts {
				reasons = append(reasons, r.Reason)
			}
			want := []string{receipt.RestartEmptyAnswer, receipt.RestartLoopDetected, receipt.RestartLoopDetected, receipt.RestartFinishCheck}
			if strings.Join(reasons, " ") != strings.Join(want, " ") {
				t.Fatalf("restarts %v, want %v", reasons, want)
			}
			// The total of four is spent: the second finish check never
			// comes, and the one made says it is the last.
			if !strings.Contains(env.Restarts[3].Message, "This is the last time you are asked") {
				t.Fatalf("the finish check: %q", env.Restarts[3].Message)
			}
			if !strings.Contains(stderr.String(), "(a repeated call ended it); starting it again on its conversation (2 of 2)") {
				t.Fatalf("stderr: %s", stderr.String())
			}
		})
	}
}

// jsonGated is gatedFixture for a plan that declares an output schema.
func jsonGated(t *testing.T, g *gatedHarness) (Params, *dockerx.Fake) {
	t.Helper()
	p, f := gatedFixture(t, g)
	schema := []byte(`{"type":"object","required":["answer"],"properties":{"answer":{"type":"integer"}}}`)
	if err := os.WriteFile(filepath.Join(p.WorkspaceSrc, compile.OutputSchemaFile), schema, 0o644); err != nil {
		t.Fatal(err)
	}
	p.Plan.Harness.ResultKind = "json"
	p.Plan.Output = spec.OutputSpec{SchemaFile: compile.OutputSchemaFile, SchemaSHA256: sha256Hex(schema)}
	p.Stderr = io.Discard
	return p, f
}

// An answer that does not match the output schema is sent back once, in
// words only, with the validator's words: a valid answer after it is the
// run's result, and a second invalid one fails the run as before, with the
// validator's last words. The answer to the words-only ask is the one a
// harness asks for in the schema's shape where the provider can constrain
// it; it is checked all the same, so JSON that misses the schema still
// fails the run.
func TestAnAnswerThatDoesNotMatchTheSchemaIsSentBackOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		second string
		code   int
		err    string
	}{
		"then a valid answer":              {second: `{"answer":42}`},
		"then invalid again":               {second: `the answer is 42`, code: ExitOutputSchema, err: "is not valid JSON"},
		"then JSON that misses the schema": {second: `{"answer":"42"}`, code: ExitOutputSchema, err: "does not satisfy"},
	} {
		t.Run(name, func(t *testing.T) {
			g := &gatedHarness{script: func(h *gatedIO) int {
				h.read()
				h.tool("read_input")
				h.answer(`{"answer":"forty-two"}`)
				if h.ending() == "" {
					return h.end(`{"answer":"forty-two"}`)
				}
				h.answer(tc.second)
				if h.ending() != "" {
					return 2
				}
				return h.end(tc.second)
			}}
			p, f := jsonGated(t, g)
			env, err := Run(context.Background(), f, p)
			_, commands := g.snapshot()
			if len(commands) != 3 || commands[1].Type != proto.CmdContinue || !commands[1].NoCalls || commands[2].Type != proto.CmdAccept {
				t.Fatalf("commands %+v", commands)
			}
			repair := commands[1].Text
			if !strings.Contains(repair, "does not satisfy "+compile.OutputSchemaFile) || !strings.Contains(repair, "as JSON that matches the schema") || strings.Contains(repair, "receipts") {
				t.Fatalf("the repair: %q", repair)
			}
			if len(env.Restarts) != 1 || env.Restarts[0].Reason != receipt.RestartSchemaRepair || env.Restarts[0].Message != repair {
				t.Fatalf("restarts %+v", env.Restarts)
			}
			if tc.code == 0 {
				if err != nil || string(env.Result) != `{"answer":42}` || env.ExitCode != ExitOK {
					t.Fatalf("err %v, result %s", err, env.Result)
				}
				return
			}
			var ce *ClassifiedError
			if !errors.As(err, &ce) || ce.Code != tc.code || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("the run's error: %v", err)
			}
		})
	}
}

// A valid answer, and a text run's answer, are not sent back.
func TestAnAnswerThatMatchesIsNotSentBack(t *testing.T) {
	g := &gatedHarness{script: func(h *gatedIO) int {
		h.read()
		h.tool("read_input")
		h.answer(`{"answer":42}`)
		if h.ending() != "" {
			return 2
		}
		return h.end(`{"answer":42}`)
	}}
	p, f := jsonGated(t, g)
	env, err := Run(context.Background(), f, p)
	if err != nil || len(env.Restarts) != 0 {
		t.Fatalf("err %v, restarts %+v", err, env.Restarts)
	}
	rd := &runDirs{}
	text, _ := gatedFixture(t, &gatedHarness{})
	if m := rd.schemaRepair(text, `{"answer":"forty-two"}`); m != "" {
		t.Fatalf("a text run's answer was sent back: %q", m)
	}
}

// The validator's words are bounded.
func TestASchemaRepairsMessageIsBounded(t *testing.T) {
	m := schemaRepairMessage(errors.New(strings.Repeat("é", maxSchemaMessage) + rawOutputKept))
	if len(m) > maxSchemaMessage+200 || strings.Contains(m, "receipts") || !strings.Contains(m, "…") {
		t.Fatalf("message of %d bytes: %q", len(m), m[len(m)-120:])
	}
}

// An empty reply after a finish check is an empty answer, not the answer
// before the ask; a third empty answer is not asked about; and the run that
// ends on it with steps open is started again for its last finish check.
func TestAnEmptyReplyAfterAFinishCheckIsAskedAboutTwiceAtMost(t *testing.T) {
	g := &gatedHarness{script: func(h *gatedIO) int {
		h.read()
		h.tool("read_input")
		h.checklist(1)
		h.answer("One step is done.")
		for n := 0; n < 5; n++ {
			if h.ending() == "" {
				return h.end("")
			}
			h.answer("")
		}
		return 2
	}}
	p, f := gatedFixture(t, g)
	p.Stderr = io.Discard
	env, _ := Run(context.Background(), f, p)
	starts, commands := g.snapshot()
	var kinds []string
	for _, c := range commands {
		kinds = append(kinds, string(c.Type))
	}
	if starts != 2 || strings.Join(kinds, " ") != "prompt continue continue continue accept prompt accept" {
		t.Fatalf("%d starts, commands %+v", starts, commands)
	}
	var reasons []string
	for _, r := range env.Restarts {
		reasons = append(reasons, r.Reason)
	}
	if want := []string{receipt.RestartFinishCheck, receipt.RestartEmptyAnswer, receipt.RestartEmptyAnswer, receipt.RestartFinishCheck}; strings.Join(reasons, " ") != strings.Join(want, " ") {
		t.Fatalf("restarts %v, want %v", reasons, want)
	}
	if !strings.Contains(commands[5].Text, "This is the last time you are asked") {
		t.Fatalf("the second start's finish check: %q", commands[5].Text)
	}
}
