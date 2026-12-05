package harnesstest

import (
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// A turn the runner answers with a continue in words only goes on with the
// runner's message, asks the model with no call allowed, and ends on that
// answer without asking the runner again.
func TestAContinueInWordsOnlyEndsTheTurnOnTheNextAnswer(t *testing.T) {
	model := scriptedmodel.New(t, scriptedmodel.Text(`{"count": "three"}`), scriptedmodel.Text(`{"count": 3}`))
	g := newGateway(t, "fs_read")
	code, events, _ := run(t, model, g, runOpts{answers: []proto.Command{
		{Type: proto.CmdContinue, Text: "Your answer does not match the schema: count must be a number.", NoCalls: true},
	}})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d: %s", code, types(events))
	}
	if end := last(t, events, proto.TypeTurnEnd); end.Text != `{"count": 3}` {
		t.Errorf("turn end %+v", end)
	}
	if n := strings.Count(types(events), proto.TypeTurnEnding); n != 1 {
		t.Errorf("the runner was asked %d times whether the turn ends", n)
	}
	reqs := model.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	if strings.Contains(string(reqs[0].Body), "tool_choice") || !strings.Contains(string(reqs[1].Body), `"tool_choice":{"type":"none"}`) || len(reqs[1].Tools) != 1 {
		t.Errorf("the second request is not for words only: %s", reqs[1].Body)
	}
	if got := lastMessage(t, reqs[1]).Text; got != "Note from the agent runtime, not the user: Your answer does not match the schema: count must be a number." {
		t.Errorf("the model was told %q", got)
	}
}
