package harnesstest

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// A tool that never answers one call holds the turn for the limit a call is
// given and no longer. The call is cancelled at the gateway, the model reads
// that it timed out and how long it was given, and the turn goes on: the
// next call is made and answered.
func TestACallThatNeverReturnsIsGivenUpAtItsLimit(t *testing.T) {
	model := scriptedmodel.New(t,
		asks("c1", "fs_read", `{"path":"a.txt"}`),
		asks("c2", "fs_read", `{"path":"b.txt"}`),
		scriptedmodel.Text("Only b.txt could be read."),
	)
	g := newGateway(t, "fs_read")
	g.call = func(ctx context.Context, _ string, args json.RawMessage) (string, string) {
		if strings.Contains(string(args), "a.txt") {
			<-ctx.Done()
			return textResult("too late"), ""
		}
		return textResult("the second file"), ""
	}
	code, events, stderr := run(t, model, g, runOpts{configEdit: set("callTimeoutSeconds", 1)})
	if end := last(t, events, proto.TypeTurnEnd); code != harness.ExitAnswered || end.Text != "Only b.txt could be read." {
		t.Fatalf("exit %d, the turn ended %+v, stderr: %s", code, end, stderr)
	}
	reqs := model.Requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests, want 3", len(reqs))
	}

	// The model reads the failure, with the limit named.
	read := lastMessage(t, reqs[1]).Results
	if len(read) != 1 || !read[0].IsError || !strings.HasPrefix(read[0].Text, "Timed out: the tool gave no result within 1 second, and the call was cancelled.") {
		t.Errorf("the result the model read for the call that hung: %+v", read)
	}
	if next := lastMessage(t, reqs[2]).Results; len(next) != 1 || next[0].IsError || next[0].Text != "the second file" {
		t.Errorf("the result the model read for the call after it: %+v", next)
	}

	// The gateway was told the first call is cancelled, and no other.
	calls, cancels := g.cancelled()
	if len(calls) != 2 || !slices.Equal(cancels, calls[:1]) {
		t.Errorf("calls %v, cancelled %v: want the first call cancelled alone", calls, cancels)
	}

	// The events report it as a failed call, with how long it was waited
	// for; the one after it as a call that returned.
	var results []proto.Event
	for _, ev := range events {
		if ev.Type == proto.TypeToolResult {
			results = append(results, ev)
		}
	}
	if len(results) != 2 {
		t.Fatalf("tool results in the events: %+v", results)
	}
	if hung := results[0]; hung.CallID != "c1" || !hung.Failed || hung.DurationMS == nil || *hung.DurationMS < 1000 || *hung.DurationMS > 10000 {
		t.Errorf("the event of the call that hung: %+v, duration %v", hung, hung.DurationMS)
	}
	if ok := results[1]; ok.CallID != "c2" || ok.Failed || ok.DurationMS == nil || *ok.DurationMS >= 1000 {
		t.Errorf("the event of the call after it: %+v", ok)
	}

	// A reader of the finished run counts one failed call of two.
	if shown := shownOf(t, events, "Read the files."); !strings.Contains(shown, `"calls":2`) || !strings.Contains(shown, `"failed":1`) {
		t.Errorf("the finished run does not count one failed call of two:\n%s", shown)
	}
}

// A call that answers inside its limit is not touched by it, and no call
// has a limit where the configuration sets none.
func TestACallInsideItsLimitIsNotCancelled(t *testing.T) {
	for name, edit := range map[string]func(map[string]any){
		"a limit the call stays inside": set("callTimeoutSeconds", 30),
		"no limit":                      nil,
	} {
		t.Run(name, func(t *testing.T) {
			model := scriptedmodel.New(t, asks("c1", "fs_read", `{"path":"a.txt"}`), scriptedmodel.Text("Done."))
			g := newGateway(t, "fs_read")
			code, events, stderr := run(t, model, g, runOpts{configEdit: edit})
			if end := last(t, events, proto.TypeTurnEnd); code != harness.ExitAnswered || end.Text != "Done." {
				t.Fatalf("exit %d, the turn ended %+v, stderr: %s", code, end, stderr)
			}
			if _, cancels := g.cancelled(); len(cancels) != 0 {
				t.Errorf("a call that returned was cancelled: %v", cancels)
			}
			if res := lastMessage(t, model.Requests()[1]).Results; len(res) != 1 || res[0].IsError {
				t.Errorf("the result the model read: %+v", res)
			}
		})
	}
}

// A turn stopped while a call with a limit is in flight settles the call
// once, as stopped and not as timed out, and the gateway is told the call
// is cancelled.
func TestAStopDuringACallWithALimitSettlesItOnce(t *testing.T) {
	model := scriptedmodel.New(t, asks("c1", "fs_read", `{"path":"a.txt"}`), scriptedmodel.Text("Carrying on."))
	g := newGateway(t, "fs_read")
	started := make(chan struct{})
	g.call = func(ctx context.Context, _ string, _ json.RawMessage) (string, string) {
		close(started)
		<-ctx.Done()
		return textResult("too late"), ""
	}
	dir := t.TempDir()
	s := serve(t, model, g, dir, set("callTimeoutSeconds", 30))
	s.open("chat-1")
	s.send(proto.Command{Type: proto.CmdPrompt, Text: "Read a.txt."})
	ask, _ := s.until(proto.TypePermission)
	s.send(proto.Command{Type: proto.CmdPermit, CallID: ask.CallID})
	<-started
	s.send(proto.Command{Type: proto.CmdInterrupt})
	if end, _ := s.until(proto.TypeTurnEnd); end.Reason != proto.EndInterrupted {
		t.Fatalf("the turn's end: %+v", end)
	}
	var results []string
	for _, e := range entries(t, dir, "chat-1") {
		if e.Kind == convo.KindResult {
			results = append(results, e.Result.Text)
		}
	}
	if len(results) != 1 || !strings.HasPrefix(results[0], "The turn was stopped before this call returned") {
		t.Errorf("the record's results for the stopped call: %q", results)
	}
	if calls, cancels := g.cancelled(); len(calls) != 1 || !slices.Equal(cancels, calls) {
		t.Errorf("calls %v, cancelled %v: want the stopped call cancelled", calls, cancels)
	}
}
