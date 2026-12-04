package harnesstest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// when reads a time as the record and the events write it.
func when(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("%q is not a time: %v", s, err)
	}
	if at.Location() != time.UTC {
		t.Errorf("%q is not in UTC", s)
	}
	return at
}

// A model that takes a while to send its first byte and a tool that takes a
// while to answer are both read from the run afterwards: every request's
// usage event and record entry carry when it was sent, when its reply began
// and when it was whole, with the model that answered, and every tool
// result how long the tool took. A reply begins with the first byte of its
// body: a server can send its headers long before.
func TestARunRecordsWhenEachRequestAndEachCallHappened(t *testing.T) {
	const (
		slowReply = 300 * time.Millisecond
		slowBody  = 350 * time.Millisecond
		slowTool  = 250 * time.Millisecond
		slowFail  = 200 * time.Millisecond
	)
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(
			scriptedmodel.Call{ID: "toolu_1", Name: "fs_read", Arguments: `{"path":"a.txt"}`},
			scriptedmodel.Call{ID: "toolu_2", Name: "fs_read", Arguments: `{"path":"slow.txt"}`},
			scriptedmodel.Call{ID: "toolu_3", Name: "no_such_tool", Arguments: `{}`},
		).WithUsage(scriptedmodel.Usage{Input: 40, CacheWrite: 900, Output: 30}),
		scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "toolu_4", Name: "fs_read", Arguments: `{"path":"gone.txt"}`}).
			After(slowReply).AnsweredBy("claude-test-20260101").
			WithUsage(scriptedmodel.Usage{Input: 12, CacheRead: 940, Output: 9}),
		scriptedmodel.Text("Both read.").BodyAfter(slowBody),
	)
	g := newGateway(t, "fs_read")
	g.call = func(ctx context.Context, _ string, args json.RawMessage) (string, string) {
		hold := func(d time.Duration) {
			select {
			case <-time.After(d):
			case <-ctx.Done():
			}
		}
		switch {
		case strings.Contains(string(args), "slow.txt"):
			hold(slowTool)
		case strings.Contains(string(args), "gone.txt"):
			hold(slowFail)
			return "", "no such file"
		}
		return textResult("held"), ""
	}
	dir := t.TempDir()
	before := time.Now()
	code, events, stderr := run(t, model, g, runOpts{dir: dir})
	after := time.Now()
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}

	// The events.
	var usages []proto.Usage
	results := map[string]proto.Event{}
	for _, ev := range events {
		switch ev.Type {
		case proto.TypeUsage:
			usages = append(usages, *ev.Usage)
		case proto.TypeToolResult:
			results[ev.CallID] = ev
		}
	}
	if len(usages) != 3 || len(results) != 4 {
		t.Fatalf("%d usage events and %d results, want 3 and 4: %s", len(usages), len(results), types(events))
	}
	type span struct{ started, first, ended time.Time }
	read := func(started, first, ended string) span {
		s := span{when(t, started), when(t, first), when(t, ended)}
		if s.started.After(s.first) || s.first.After(s.ended) {
			t.Errorf("a request's times are out of order: sent %s, first byte %s, whole %s", started, first, ended)
		}
		if s.started.Before(before) || s.ended.After(after) {
			t.Errorf("a request's times (%s to %s) lie outside the run (%s to %s)", started, ended, before.UTC(), after.UTC())
		}
		return s
	}
	quick, slow := read(usages[0].Started, usages[0].FirstByte, usages[0].Ended), read(usages[1].Started, usages[1].FirstByte, usages[1].Ended)
	late := read(usages[2].Started, usages[2].FirstByte, usages[2].Ended)
	if wait := late.first.Sub(late.started); wait < slowBody {
		t.Errorf("a reply whose body the model held for %s after its headers began %s after it was sent", slowBody, wait)
	}
	if wait := slow.first.Sub(slow.started); wait < slowReply {
		t.Errorf("the held reply's first byte came %s after it was sent, and the model held it for %s", wait, slowReply)
	}
	if wait := quick.first.Sub(quick.started); wait >= slowReply {
		t.Errorf("a reply nothing held took %s to its first byte", wait)
	}
	if !slow.started.After(quick.ended) {
		t.Error("the second request was sent before the first reply was whole")
	}
	if usages[0].Model != "claude-test" || usages[1].Model != "claude-test-20260101" {
		t.Errorf("the models that answered: %q, %q", usages[0].Model, usages[1].Model)
	}
	if !usages[0].CacheReported || !usages[1].CacheReported || usages[1].CacheRead != 940 || usages[1].Input != 12 {
		t.Errorf("cached and fresh input are not told apart: %+v", usages)
	}
	took := func(id string) int64 {
		t.Helper()
		ms := results[id].DurationMS
		if ms == nil {
			t.Fatalf("the result of %s says nothing of how long the tool took", id)
		}
		return *ms
	}
	if got := took("toolu_2"); got < slowTool.Milliseconds() {
		t.Errorf("the slow call took %d ms by its result, and the tool held it for %s", got, slowTool)
	}
	if got := took("toolu_1"); got >= slowTool.Milliseconds() {
		t.Errorf("a call nothing held took %d ms by its result", got)
	}
	// A call the tool failed took its time like any other.
	if r := results["toolu_4"]; !r.Failed || took("toolu_4") < slowFail.Milliseconds() {
		t.Errorf("a call the tool failed after %s: %+v", slowFail, r)
	}
	// A call that was never sent took no time that could be measured.
	if r := results["toolu_3"]; !r.Failed || r.DurationMS != nil {
		t.Errorf("a call to no tool: %+v", r)
	}

	// The record says the same.
	var recorded []convo.Entry
	durations := map[string]*int64{}
	for _, e := range entries(t, dir, "run-1") {
		switch e.Kind {
		case convo.KindUsage:
			recorded = append(recorded, e)
		case convo.KindResult:
			durations[e.CallID] = e.DurationMS
		}
	}
	if len(recorded) != 3 {
		t.Fatalf("%d usage entries, want 3", len(recorded))
	}
	for i, e := range recorded {
		u := usages[i]
		if e.Started != u.Started || e.FirstByte != u.FirstByte || e.Ended != u.Ended || e.Model != u.Model {
			t.Errorf("request %d: the record has %s, %s, %s by %q, the event %s, %s, %s by %q",
				i+1, e.Started, e.FirstByte, e.Ended, e.Model, u.Started, u.FirstByte, u.Ended, u.Model)
		}
		if e.Usage == nil || e.Usage.Input != u.Input || e.Usage.CacheRead != u.CacheRead || e.Usage.CacheWrite != u.CacheWrite || e.Usage.CacheReported != u.CacheReported {
			t.Errorf("request %d: the record counts %+v, the event %+v", i+1, e.Usage, u)
		}
	}
	for id, r := range results {
		d := durations[id]
		if (d == nil) != (r.DurationMS == nil) || d != nil && *d != *r.DurationMS {
			t.Errorf("call %s: the record and the event disagree on how long it took", id)
		}
	}
}

// A request that failed and was sent again is timed as the attempt that was
// answered: what the failed attempt and the wait after it took is no part
// of how long the model took to answer.
func TestARequestSentAgainIsTimedAsTheAttemptThatWasAnswered(t *testing.T) {
	const failsAfter = 300 * time.Millisecond
	model := scriptedmodel.New(t,
		scriptedmodel.Status(503, "The server is overloaded.").After(failsAfter),
		// A name no model has is not written down.
		scriptedmodel.Text("Here.").AnsweredBy(strings.Repeat("m", 300)),
	)
	g := newGateway(t, "fs_read")
	before := time.Now()
	code, events, stderr := run(t, model, g, runOpts{configEdit: retry(2, 1, 1, 30)})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	again := warnings(events, proto.WarnRetry)
	if len(again) != 1 {
		t.Fatalf("%d requests were sent again, want 1: %s", len(again), types(events))
	}
	waited := time.Duration(again[0].WaitMs) * time.Millisecond
	if waited < 500*time.Millisecond || waited > time.Second {
		t.Fatalf("the wait before the request was sent again is %s, outside half a second to one", waited)
	}
	u := last(t, events, proto.TypeUsage).Usage
	started, first, ended := when(t, u.Started), when(t, u.FirstByte), when(t, u.Ended)
	// The failed attempt took failsAfter, and the wait after it what its
	// warning says.
	if early := started.Sub(before); early < failsAfter+waited {
		t.Errorf("the request is timed from %s into the run, before the attempt that was answered was sent", early)
	}
	if started.After(first) || first.After(ended) || ended.Sub(started) >= failsAfter {
		t.Errorf("the answered attempt: sent %s, first byte %s, whole %s", u.Started, u.FirstByte, u.Ended)
	}
	if u.Model != "" {
		t.Errorf("the model that answered is written as %d bytes", len(u.Model))
	}
}

// A summary is a request like any other, and is timed like one.
func TestASummaryRequestIsTimedToo(t *testing.T) {
	const slowSummary = 250 * time.Millisecond
	model := scriptedmodel.New(t,
		asks("toolu_1", "fs_read", `{"path":"big.txt"}`).WithUsage(scriptedmodel.Usage{Input: 300, Output: 20}),
		scriptedmodel.Text("SUMMARY: the task is to read big.txt; it was read and holds only x.").After(slowSummary).
			WithUsage(scriptedmodel.Usage{Input: 760, Output: 40}),
		scriptedmodel.Text("It holds only x.").WithUsage(scriptedmodel.Usage{Input: 120, Output: 8}),
	)
	g := newGateway(t, "fs_read")
	g.call = func(context.Context, string, json.RawMessage) (string, string) {
		return textResult(strings.Repeat("x", 1400)), ""
	}
	dir := t.TempDir()
	code, events, stderr := run(t, model, g, runOpts{dir: dir, configEdit: compaction(1000)})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if n := len(warnings(events, proto.WarnCompaction)); n != 1 {
		t.Fatalf("%d summaries, want 1: %s", n, types(events))
	}
	var summary *convo.Entry
	for _, e := range entries(t, dir, "run-1") {
		if e.Kind == convo.KindUsage && e.Reason != "" {
			summary = &e
		}
	}
	if summary == nil {
		t.Fatal("the record has no usage entry for the summary's request")
	}
	if wait := when(t, summary.FirstByte).Sub(when(t, summary.Started)); wait < slowSummary {
		t.Errorf("the summary's first byte came %s after it was asked for, and the model held it for %s", wait, slowSummary)
	}
	var timed, sized int
	for _, ev := range events {
		if ev.Type != proto.TypeUsage {
			continue
		}
		// The event that says how large the conversation is after the
		// summary is no request, and has no times.
		if ev.Usage.Compacted {
			sized++
			if ev.Usage.Started != "" || ev.Usage.FirstByte != "" || ev.Usage.Ended != "" || ev.Usage.Model != "" {
				t.Errorf("the size after a summary carries a request's times: %+v", ev.Usage)
			}
			continue
		}
		timed++
		when(t, ev.Usage.Started)
		when(t, ev.Usage.FirstByte)
		when(t, ev.Usage.Ended)
	}
	if timed != 3 || sized != 1 {
		t.Errorf("%d timed requests and %d sizes, want 3 and 1", timed, sized)
	}
}
