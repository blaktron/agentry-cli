package harnesstest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// A gateway that says, among a call's messages, that its tool list
// changed: the request already made keeps its tools, the next one carries
// the new list, and the events say so.
func TestAToolListChangedMidRunReachesTheNextRequest(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "toolu_1", Name: "fs_read", Arguments: `{"path":"a.txt"}`}),
		scriptedmodel.Text("Done."),
	)
	g := newGateway(t, "fs_read", "old_tool")
	g.stream, g.listChanged = true, true
	g.notices = []string{`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`}
	g.call = func(context.Context, string, json.RawMessage) (string, string) {
		g.setTools("fs_read", "new_tool")
		return `{"content":[{"type":"text","text":"a"}]}`, ""
	}

	code, events, stderr := run(t, model, g, runOpts{})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	reqs := model.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d model requests", len(reqs))
	}
	if got := strings.Join(reqs[0].Tools, ","); got != "fs_read,old_tool" {
		t.Errorf("the request before the change carried %s", got)
	}
	if got := strings.Join(reqs[1].Tools, ","); got != "fs_read,new_tool" {
		t.Errorf("the request after the change carried %s", got)
	}
	var warned []proto.Event
	for _, ev := range events {
		if ev.Type == proto.TypeWarning && ev.Code == proto.WarnToolsChanged {
			warned = append(warned, ev)
		}
	}
	if len(warned) != 1 || strings.Join(warned[0].Tools, ",") != "fs_read,new_tool" ||
		!strings.Contains(warned[0].Text, "new_tool added, old_tool removed") {
		t.Errorf("the change was said as %+v", warned)
	}
}
