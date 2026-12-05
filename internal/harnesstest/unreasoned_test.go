package harnesstest

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// unreasonedScript is a model on a server of one's own that reasons for two
// replies and then goes on calling, each call new and each reply with a
// word of text, but with no reasoning: what the ladder sees is the missing
// reasoning alone.
func unreasonedScript() []scriptedmodel.Step {
	n := 0
	bare := func() scriptedmodel.Step {
		n++
		return asks(fmt.Sprintf("c%d", n), "search", fmt.Sprintf(`{"query":"needle-%d"}`, n)).WithText("Searching on.")
	}
	thought := func() scriptedmodel.Step {
		return bare().WithReasoning("The last search found nothing; try another word.")
	}
	return []scriptedmodel.Step{
		// No reasoning before the model has reasoned is its manner.
		bare(), bare(),
		thought(), thought(),
		bare(), bare(), bare(), // a message
		bare(), bare(), bare(), // a summary
		scriptedmodel.Text("SUMMARY: ten searches found nothing. Next: write the answer."),
		bare(), bare(), bare(), // a message
		bare(), bare(), bare(), // a message again: this ends no turn
		scriptedmodel.Text("Nothing was found."),
	}
}

var unreasonedLoop = set("loop", map[string]any{"repeats": 3, "unreasoned": 3, "escalateAfter": 1, "summaries": 1})

func TestRepliesThatStopReasoningGoFromAMessageToASummaryAndNeverEndTheTurn(t *testing.T) {
	model := scriptedmodel.New(t, unreasonedScript()...)
	code, events, stderr := run(t, model, newGateway(t, "search"), runOpts{configEdit: both(chat(model, nil), compaction(1_000_000), unreasonedLoop)})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	reqs := model.Requests()
	for i := 1; i <= 6; i++ {
		if m := lastMessage(t, reqs[i]); strings.Contains(m.Text, runtimeNote) {
			t.Errorf("request %d ends with the runtime's message: %s", i+1, m.Text)
		}
	}
	if m := lastMessage(t, reqs[7]); !strings.HasPrefix(m.Text, runtimeNote+"your last 3 replies made calls with no reasoning before them, though you reasoned earlier in this conversation.") ||
		strings.Contains(m.Text, "needle") {
		t.Errorf("the first message: %s", m.Text)
	}
	if ask := lastMessage(t, reqs[10]); !strings.Contains(ask.Text, "this conversation is about to be replaced by a summary of it, because your recent replies made calls without reasoning about them") {
		t.Errorf("the request after three more replies without reasoning: %s", ask.Text)
	}
	if m := lastMessage(t, reqs[11]); !strings.Contains(m.Text, "because you went on making calls without reasoning about them, after being told") {
		t.Errorf("the request after the summary ends with: %s", m.Text)
	}
	if c := warnings(events, proto.WarnCompaction); len(c) != 1 || !strings.Contains(c[0].Summary, "to make a fresh start after calls made without reasoning about them.") {
		t.Errorf("the summary the conversation rests on: %+v", c)
	}
	w := warnings(events, proto.WarnLoopNudge)
	if len(w) != 3 || w[0].Reason != proto.NudgeUnreasoned || w[0].Count != 3 || w[0].Tool != "" {
		t.Errorf("loop warnings: %+v", w)
	}
	c := warnings(events, proto.WarnCompaction)
	if len(c) != 1 || c[0].Reason != proto.CompactionLoop || c[0].Streak != proto.NudgeUnreasoned {
		t.Errorf("compaction warnings: %+v", c)
	}
}

// The signal is a rule over what the model sent: the same replies give the
// same messages and the same summary, at the same places, every time.
func TestTheSameRepliesGiveTheSameDecisions(t *testing.T) {
	decisions := func() ([]string, []proto.Event) {
		model := scriptedmodel.New(t, unreasonedScript()...)
		_, events, _ := run(t, model, newGateway(t, "search"), runOpts{configEdit: both(chat(model, nil), compaction(1_000_000), unreasonedLoop)})
		var said []string
		for _, r := range model.Requests() {
			said = append(said, lastMessage(t, r).Text)
		}
		var ladder []proto.Event
		for _, ev := range append(warnings(events, proto.WarnLoopNudge), warnings(events, proto.WarnCompaction)...) {
			ladder = append(ladder, proto.Event{Code: ev.Code, Reason: ev.Reason, Count: ev.Count, Streak: ev.Streak, Text: ev.Text})
		}
		return said, ladder
	}
	saidA, ladderA := decisions()
	saidB, ladderB := decisions()
	if !reflect.DeepEqual(saidA, saidB) || !reflect.DeepEqual(ladderA, ladderB) {
		t.Errorf("one run:\n%q\n%+v\nthe next:\n%q\n%+v", saidA, ladderA, saidB, ladderB)
	}
}

// A model that never reasons, one that keeps reasoning, and a configuration
// that looks for no such streak are never told.
func TestRepliesWithoutReasoningAreNoStreakUntilAModelThatReasonedStops(t *testing.T) {
	n := 0
	call := func(reasoning string) scriptedmodel.Step {
		n++
		s := asks(fmt.Sprintf("c%d", n), "search", fmt.Sprintf(`{"query":"needle-%d"}`, n)).WithText("Searching on.")
		if reasoning != "" {
			s = s.WithReasoning(reasoning)
		}
		return s
	}
	for name, c := range map[string]struct {
		steps []scriptedmodel.Step
		loop  func(map[string]any)
	}{
		"a model that never reasons": {
			steps: []scriptedmodel.Step{call(""), call(""), call(""), call(""), call(""), call(""), call(""), scriptedmodel.Text("Done.")},
			loop:  unreasonedLoop,
		},
		"a model that keeps reasoning": {
			steps: []scriptedmodel.Step{call("a"), call("b"), call("c"), call("d"), call("e"), call("f"), call("g"), scriptedmodel.Text("Done.")},
			loop:  unreasonedLoop,
		},
		"no such streak looked for": {
			steps: []scriptedmodel.Step{call("a"), call(""), call(""), call(""), call(""), call(""), call(""), scriptedmodel.Text("Done.")},
			loop:  set("loop", map[string]any{"repeats": 3, "escalateAfter": 1, "summaries": 1}),
		},
	} {
		model := scriptedmodel.New(t, c.steps...)
		code, events, stderr := run(t, model, newGateway(t, "search"), runOpts{configEdit: both(chat(model, nil), compaction(1_000_000), c.loop)})
		if code != harness.ExitAnswered {
			t.Fatalf("%s: exit %d, stderr: %s", name, code, stderr)
		}
		if w := warnings(events, proto.WarnLoopNudge); len(w) != 0 {
			t.Errorf("%s was told: %+v", name, w)
		}
	}
}

// A request that waits far longer for its first byte than the ones before
// it, though it began with every message of the one before it, is told in
// the events; the turn goes on as it would have.
func TestAFirstByteFarSlowerThanUsualIsTold(t *testing.T) {
	const slow = 5300 * time.Millisecond
	n := 0
	call := func() scriptedmodel.Step {
		n++
		return asks(fmt.Sprintf("c%d", n), "search", fmt.Sprintf(`{"query":"needle-%d"}`, n))
	}
	model := scriptedmodel.New(t, call(), call(), call(), call(), scriptedmodel.Text("Nothing was found.").After(slow))
	code, events, stderr := run(t, model, newGateway(t, "search"), runOpts{configEdit: chat(model, nil)})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	w := warnings(events, proto.WarnFirstByteSlow)
	if len(w) != 1 {
		t.Fatalf("first byte warnings: %+v", w)
	}
	if w[0].WaitMs < int(slow/time.Millisecond) || w[0].Count <= 0 || w[0].Count*4 > w[0].WaitMs ||
		!strings.Contains(w[0].Text, "reading the whole conversation again instead of using its cache") {
		t.Errorf("the warning: %+v", w[0])
	}
	// It comes after the slow request's own usage, so a reader puts it there.
	usages := 0
	for _, ev := range events {
		if ev.Type == proto.TypeUsage {
			usages++
		}
		if ev.Type == proto.TypeWarning && ev.Code == proto.WarnFirstByteSlow && usages != 5 {
			t.Errorf("the warning follows usage %d, want 5", usages)
		}
	}
	if end := last(t, events, proto.TypeTurnEnd); end.Reason != proto.EndAnswered || end.Text != "Nothing was found." {
		t.Errorf("the turn ended %+v", end)
	}
}

// A reply that reasons ends a run of replies without reasoning even when it
// makes no call, as an answer the runner sends the model on from does.
func TestAnAnswerThatReasonsEndsARunWithoutReasoning(t *testing.T) {
	n := 0
	call := func(reasoning string) scriptedmodel.Step {
		n++
		s := asks(fmt.Sprintf("c%d", n), "search", fmt.Sprintf(`{"query":"needle-%d"}`, n)).WithText("Searching on.")
		if reasoning != "" {
			s = s.WithReasoning(reasoning)
		}
		return s
	}
	model := scriptedmodel.New(t,
		call("Start with the index."), call(""), call(""),
		scriptedmodel.Text("Two searches found nothing.").WithReasoning("Nothing yet; say so."),
		call(""), call(""),
		scriptedmodel.Text("Nothing was found."),
	)
	answers := []proto.Command{{Type: proto.CmdContinue, Text: "Look once more."}, {Type: proto.CmdAccept}}
	code, events, stderr := run(t, model, newGateway(t, "search"), runOpts{configEdit: both(chat(model, nil), compaction(1_000_000), unreasonedLoop), answers: answers})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if w := warnings(events, proto.WarnLoopNudge); len(w) != 0 {
		t.Errorf("the model was told: %+v", w)
	}
}
