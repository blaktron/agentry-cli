package harnesstest

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// A turn stopped with calls in flight tells the gateway each of them is
// cancelled, by its request's id, and a result the gateway sends after the
// stop is not recorded: each call keeps the one result the stop gave it.
func TestAStopTellsTheGatewayEachCallInFlightIsCancelled(t *testing.T) {
	model := scriptedmodel.New(t, reads("a", "b", "c"), scriptedmodel.Text("Stopped."))
	g := newGateway(t, "fs_read")
	var k tracker
	g.call = func(ctx context.Context, _ string, args json.RawMessage) (string, string) {
		k.start(pathOf(args))
		<-ctx.Done()
		return textResult("late"), ""
	}
	dir := t.TempDir()
	s := serve(t, model, g, dir, overlapping(3, "fs_read"))
	s.open("chat-1")
	s.send(proto.Command{Type: proto.CmdPrompt, Text: "Read a, b and c."})
	for range 3 {
		ask, _ := s.until(proto.TypePermission)
		s.send(proto.Command{Type: proto.CmdPermit, CallID: ask.CallID})
	}
	if !waitFor(t, "three calls in flight", func() bool { open, _ := k.now(); return open == 3 }) {
		t.FailNow()
	}
	s.send(proto.Command{Type: proto.CmdInterrupt})
	if end, _ := s.until(proto.TypeTurnEnd); end.Reason != proto.EndInterrupted {
		t.Fatalf("the turn's end: %+v", end)
	}
	if code := s.end(); code != harness.ExitAnswered {
		t.Errorf("exit %d", code)
	}
	calls, cancels := g.cancelled()
	slices.Sort(calls)
	slices.Sort(cancels)
	if len(calls) != 3 || !slices.Equal(cancels, calls) {
		t.Errorf("calls %v, cancel notices for %v", calls, cancels)
	}
	results := map[string]int{}
	for _, e := range entries(t, dir, "chat-1") {
		if e.Kind == convo.KindResult {
			results[e.CallID]++
			if e.Result.Text == "late" {
				t.Errorf("the record holds the late result of %s", e.CallID)
			}
		}
	}
	if len(results) != 3 || results["r1"] != 1 || results["r2"] != 1 || results["r3"] != 1 {
		t.Errorf("results recorded per call: %v", results)
	}
}
