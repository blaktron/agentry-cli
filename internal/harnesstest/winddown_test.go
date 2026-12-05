package harnesstest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

const (
	windNotice = "Note from the agent runtime, not the user: a fifth of the run's time is left. Wrap up."
	lastAsk    = "The run's time is up. Answer from what you have."
)

// A one-shot run takes the runner's steer while a call runs, and after the
// runner stops the turn, its last ask: the model is asked once more with its
// tools still declared and no call allowed, and its words end the run.
func TestAStoppedRunAnswersTheRunnersLastAskInWordsOnly(t *testing.T) {
	model := scriptedmodel.New(t,
		asks("c1", "fs_read", `{"path":"a"}`),
		asks("c2", "fs_read", `{"path":"b"}`),
		scriptedmodel.Text("What I found: a holds A."),
	)
	g := newGateway(t, "fs_read")
	startedA, releaseA, startedB := make(chan struct{}), make(chan struct{}), make(chan struct{})
	g.call = func(ctx context.Context, _ string, args json.RawMessage) (string, string) {
		if pathOf(args) == "a" {
			close(startedA)
			<-releaseA
			return textResult("A"), ""
		}
		close(startedB)
		<-ctx.Done()
		return textResult("late"), ""
	}
	dir := t.TempDir()
	s := oneShot(t, model, g, dir, "run-1", nil)
	s.send(proto.Command{Type: proto.CmdPrompt, Text: "Read a and b."})
	<-startedA
	// The steer is taken after the results of the calls under way, or,
	// when it lands after them, ahead of the next prompt: either way it
	// reaches the model before the last ask is answered.
	s.send(proto.Command{Type: proto.CmdSteer, Text: windNotice, Runtime: true})
	close(releaseA)
	<-startedB
	s.send(proto.Command{Type: proto.CmdInterrupt})
	end, passed := s.until(proto.TypeTurnEnd)
	if end.Reason != proto.EndInterrupted {
		t.Fatalf("the stopped turn's end: %+v", end)
	}
	steered := strings.Contains(types(passed), proto.TypeSteered)
	s.send(proto.Command{Type: proto.CmdPrompt, Text: lastAsk, NoCalls: true})
	end, passed = s.until(proto.TypeTurnEnd)
	if steered == strings.Contains(types(passed), proto.TypeSteered) {
		t.Errorf("the steer was not taken once: during the stopped turn %v", steered)
	}
	if end.Reason != proto.EndAnswered || end.Text != "What I found: a holds A." {
		t.Errorf("the last turn's end: %+v", end)
	}
	if strings.Contains(types(passed), proto.TypeTurnEnding) {
		t.Errorf("the runner was asked whether the last ask's turn ends: %s", types(passed))
	}
	if code := s.end(); code != harness.ExitAnswered {
		t.Errorf("exit %d", code)
	}

	reqs := model.Requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests", len(reqs))
	}
	if got := lastMessage(t, reqs[1]).Text + lastMessage(t, reqs[2]).Text; strings.Count(got, windNotice) != 1 {
		t.Errorf("the notice did not reach the model once: %q", got)
	}
	for i, r := range reqs {
		if words := strings.Contains(string(r.Body), `"tool_choice":{"type":"none"}`); words != (i == 2) {
			t.Errorf("request %d asks for words only: %v", i+1, words)
		}
		if len(r.Tools) != 1 {
			t.Errorf("request %d declares tools %v", i+1, r.Tools)
		}
	}
	if got := lastMessage(t, reqs[2]).Text; !strings.HasSuffix(got, "Note from the agent runtime, not the user: "+lastAsk) {
		t.Errorf("the last ask reached the model as %q", got)
	}
	var notes []string
	for _, e := range entries(t, dir, "run-1") {
		if e.Kind == convo.KindUser {
			notes = append(notes, e.Note)
		}
	}
	if got := strings.Join(notes, ","); got != ","+convo.NoteNotice+","+convo.NoteStopped+","+convo.NoteFinal &&
		got != ","+convo.NoteStopped+","+convo.NoteNotice+","+convo.NoteFinal {
		t.Errorf("the record's messages are noted %q", notes)
	}
}

// A call the model makes in reply to the last ask, which its server let
// through, is never run: beside text it is answered as not run, and alone
// it is no answer, so the model is asked again for words.
func TestACallMadeInReplyToTheLastAskIsNeverRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies []scriptedmodel.Step
		want    string
	}{
		{name: "beside text", replies: []scriptedmodel.Step{asks("c2", "fs_read", `{"path":"b"}`).WithText("Here is the answer.")}, want: "Here is the answer."},
		{name: "alone", replies: []scriptedmodel.Step{asks("c2", "fs_read", `{"path":"b"}`), scriptedmodel.Text("Here it is.")}, want: "Here it is."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := scriptedmodel.New(t, append([]scriptedmodel.Step{asks("c1", "fs_read", `{"path":"a"}`)}, tc.replies...)...)
			g := newGateway(t, "fs_read")
			started := make(chan struct{})
			g.call = func(ctx context.Context, _ string, _ json.RawMessage) (string, string) {
				close(started)
				<-ctx.Done()
				return textResult("late"), ""
			}
			dir := t.TempDir()
			s := oneShot(t, model, g, dir, "run-1", nil)
			s.send(proto.Command{Type: proto.CmdPrompt, Text: "Read a."})
			<-started
			s.send(proto.Command{Type: proto.CmdInterrupt})
			s.until(proto.TypeTurnEnd)
			s.send(proto.Command{Type: proto.CmdPrompt, Text: lastAsk, NoCalls: true})
			if end, _ := s.until(proto.TypeTurnEnd); end.Reason != proto.EndAnswered || end.Text != tc.want {
				t.Errorf("the last turn's end: %+v", end)
			}
			if code := s.end(); code != harness.ExitAnswered {
				t.Errorf("exit %d", code)
			}
			if called := g.called(); len(called) != 1 {
				t.Errorf("the gateway was called %d times", len(called))
			}
			reqs := model.Requests()
			if len(reqs) != len(tc.replies)+1 {
				t.Fatalf("%d requests", len(reqs))
			}
			if len(tc.replies) == 2 {
				if got := lastMessage(t, reqs[2]).Text; !strings.Contains(got, "no tool call is run now") {
					t.Errorf("the model was asked again with %q", got)
				}
				return
			}
			var told bool
			for _, e := range entries(t, dir, "run-1") {
				told = told || e.Kind == convo.KindResult && e.CallID == "c2" && strings.Contains(e.Result.Text, "words only")
			}
			if !told {
				t.Error("the call beside the answer has no result that says it was not run")
			}
		})
	}
}

// A run that is never stopped ends on its answer as before, whatever the
// runner sends after it; a run stopped with no last ask ends incomplete.
func TestARunNotAskedAgainEndsAsItWould(t *testing.T) {
	model := scriptedmodel.New(t, asks("c1", "fs_read", `{"path":"a"}`))
	g := newGateway(t, "fs_read")
	started := make(chan struct{})
	g.call = func(ctx context.Context, _ string, _ json.RawMessage) (string, string) {
		close(started)
		<-ctx.Done()
		return textResult("late"), ""
	}
	s := oneShot(t, model, g, t.TempDir(), "run-1", nil)
	s.send(proto.Command{Type: proto.CmdPrompt, Text: "Read a."})
	<-started
	s.send(proto.Command{Type: proto.CmdInterrupt})
	if end, _ := s.until(proto.TypeTurnEnd); end.Reason != proto.EndInterrupted {
		t.Errorf("the turn's end: %+v", end)
	}
	if code := s.end(); code != harness.ExitIncomplete {
		t.Errorf("exit %d", code)
	}
}

// A command a one-shot run does not take ends its turn with a failure.
func TestAOneShotRunRefusesASessionsCommand(t *testing.T) {
	model := scriptedmodel.New(t, scriptedmodel.Text("Done."))
	g := newGateway(t, "fs_read")
	code, events, stderr := run(t, model, g, runOpts{answers: []proto.Command{{Type: proto.CmdOpen, Conversation: "other"}}})
	if code != harness.ExitFailed || last(t, events, proto.TypeTurnEnd).Reason != proto.EndError || !strings.Contains(stderr, `"open"`) {
		t.Errorf("exit %d, stderr %q, events %s", code, stderr, types(events))
	}
}
