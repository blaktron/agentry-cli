package harnesstest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// overlapping lets the named tools' calls be sent together, at most limit
// unanswered at once.
func overlapping(limit int, tools ...string) func(map[string]any) {
	return func(c map[string]any) {
		c["calls"] = map[string]any{"maxInFlight": limit, "overlap": tools}
	}
}

// reads is a reply that asks for one read a path, each with its own id.
func reads(paths ...string) scriptedmodel.Step {
	var calls []scriptedmodel.Call
	for i, p := range paths {
		calls = append(calls, scriptedmodel.Call{ID: fmt.Sprintf("r%d", i+1), Name: "fs_read", Arguments: fmt.Sprintf(`{"path":%q}`, p)})
	}
	return scriptedmodel.ToolCalls(calls...)
}

// pathOf is the path a call was given.
func pathOf(args json.RawMessage) string {
	var a struct{ Path string }
	_ = json.Unmarshal(args, &a)
	return a.Path
}

// results is the tool results the model was sent after the last reply of a
// request, in the order it was sent them: one message on the Messages API
// and Gemini, one tool message each on Chat Completions.
func results(t *testing.T, r scriptedmodel.Request) []scriptedmodel.Result {
	t.Helper()
	last := -1
	for i, m := range r.Messages {
		if m.Role == "assistant" {
			last = i
		}
	}
	if last < 0 {
		t.Fatalf("the request holds no reply: %s", roles(r))
	}
	var out []scriptedmodel.Result
	for _, m := range r.Messages[last+1:] {
		out = append(out, m.Results...)
	}
	return out
}

// tracker is a gateway's record of which calls are open.
type tracker struct {
	mu       sync.Mutex
	open     int
	most     int
	sequence []string
}

func (k *tracker) start(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.open++
	k.most = max(k.most, k.open)
	k.sequence = append(k.sequence, "start "+name)
}

func (k *tracker) end(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.open--
	k.sequence = append(k.sequence, "end "+name)
}

func (k *tracker) now() (open, most int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.open, k.most
}

// waitFor waits until cond holds. After five seconds it marks the test
// failed and reports false. Called from a goroutine of the test's, that
// goroutine is started with background.
func waitFor(t *testing.T, what string, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Errorf("waited five seconds for %s", what)
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

// background runs f on a goroutine that the test waits for before it ends, so
// nothing f reports comes after the test.
func background(t *testing.T, f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	t.Cleanup(func() { <-done })
}

// Eight reads are in flight at once, and never more, whatever the reply asks.
func TestAGroupOfReadsIsInFlightTogetherUpToTheLimit(t *testing.T) {
	paths := []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}
	model := scriptedmodel.New(t, reads(paths...), scriptedmodel.Text("Read them all."))
	g := newGateway(t, "fs_read")
	var k tracker
	release := make(chan struct{})
	g.call = func(ctx context.Context, _ string, args json.RawMessage) (string, string) {
		k.start(pathOf(args))
		defer k.end(pathOf(args))
		select {
		case <-release:
		case <-ctx.Done():
		}
		return textResult("text of " + pathOf(args)), ""
	}
	background(t, func() {
		waitFor(t, "eight calls in flight", func() bool { open, _ := k.now(); return open == 8 })
		// Long enough for a ninth to arrive if one were sent.
		time.Sleep(100 * time.Millisecond)
		close(release)
	})

	code, events, stderr := run(t, model, g, runOpts{configEdit: overlapping(8, "fs_read")})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if _, most := k.now(); most != 8 {
		t.Errorf("at most %d calls were in flight, want 8", most)
	}
	if got := g.called(); len(got) != len(paths) {
		t.Errorf("the gateway was sent %d calls, want %d", len(got), len(paths))
	}
	// Each call is announced, in the reply's order, before any is answered.
	var announced []string
	for _, ev := range events {
		if ev.Type == proto.TypeToolResult && len(announced) < len(paths) {
			t.Fatalf("a result came before every call was announced: %s", types(events))
		}
		if ev.Type == proto.TypeToolCall {
			announced = append(announced, ev.CallID)
		}
	}
	if strings.Join(announced, ",") != "r1,r2,r3,r4,r5,r6,r7,r8,r9,r10" {
		t.Errorf("calls announced as %v", announced)
	}
	got := results(t, model.Requests()[1])
	if len(got) != len(paths) {
		t.Fatalf("the model was sent %d results, want %d", len(got), len(paths))
	}
	for i, r := range got {
		if r.CallID != fmt.Sprintf("r%d", i+1) || r.Text != "text of "+paths[i] || r.IsError {
			t.Errorf("result %d: %+v", i+1, r)
		}
	}
}

// Results that return out of order are sent to the model in the order it
// made the calls, one result a call, on each of the four APIs.
func TestResultsThatReturnOutOfOrderReachTheModelInCallOrder(t *testing.T) {
	for _, api := range []struct {
		name string
		edit func(*scriptedmodel.Server) func(map[string]any)
	}{
		{"messages", func(*scriptedmodel.Server) func(map[string]any) { return nil }},
		{"chat completions", func(m *scriptedmodel.Server) func(map[string]any) { return chat(m, nil) }},
		{"responses", openai},
		{"gemini", gemini},
	} {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t, reads("a", "b", "c"), scriptedmodel.Text("Done."))
			g := newGateway(t, "fs_read")
			// c returns first, then b, then a.
			returned := map[string]chan struct{}{"a": make(chan struct{}), "b": make(chan struct{}), "c": make(chan struct{})}
			after := map[string]string{"a": "b", "b": "c"}
			g.call = func(ctx context.Context, _ string, args json.RawMessage) (string, string) {
				p := pathOf(args)
				defer close(returned[p])
				if next, ok := after[p]; ok {
					select {
					case <-returned[next]:
					case <-ctx.Done():
					case <-time.After(5 * time.Second):
						return "", p + " was not sent together with " + next
					}
					// Room for the answer before it to reach the harness.
					time.Sleep(50 * time.Millisecond)
				}
				return textResult("text of " + p), ""
			}
			edit := overlapping(8, "fs_read")
			if e := api.edit(model); e != nil {
				edit = both(e, edit)
			}
			code, events, stderr := run(t, model, g, runOpts{configEdit: edit})
			if code != harness.ExitAnswered {
				t.Fatalf("exit %d, stderr: %s", code, stderr)
			}
			var order []string
			for _, ev := range events {
				if ev.Type == proto.TypeToolResult {
					order = append(order, ev.CallID)
				}
			}
			if strings.Join(order, ",") != "r3,r2,r1" {
				t.Fatalf("the results returned as %v, want the last call's first", order)
			}
			got := results(t, model.Requests()[1])
			var said []string
			for _, r := range got {
				said = append(said, r.CallID+"="+r.Text)
			}
			if strings.Join(said, " ") != "r1=text of a r2=text of b r3=text of c" {
				t.Errorf("the model was sent %v", said)
			}
		})
	}
}

// A reply that uses one id for two calls keeps each result with its own
// call when the second returns first.
func TestAnIDUsedTwiceInAGroupKeepsEachResultWithItsCall(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(
			scriptedmodel.Call{ID: "same", Name: "fs_read", Arguments: `{"path":"slow"}`},
			scriptedmodel.Call{ID: "same", Name: "fs_read", Arguments: `{"path":"fast"}`},
		),
		scriptedmodel.Text("Done."),
	)
	g := newGateway(t, "fs_read")
	fast := make(chan struct{})
	g.call = func(ctx context.Context, _ string, args json.RawMessage) (string, string) {
		if pathOf(args) == "slow" {
			select {
			case <-fast:
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				return "", "slow was not sent together with fast"
			}
			// Room for the fast answer to reach the harness first.
			time.Sleep(50 * time.Millisecond)
		} else {
			defer close(fast)
		}
		return textResult("text of " + pathOf(args)), ""
	}
	dir := t.TempDir()
	code, _, stderr := run(t, model, g, runOpts{dir: dir, configEdit: both(chat(model, nil), overlapping(8, "fs_read"))})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	got := results(t, model.Requests()[1])
	if len(got) != 2 || got[0].Text != "text of slow" || got[1].Text != "text of fast" {
		t.Errorf("the model was sent %+v", got)
	}
	// The record says which call each result answers.
	var places []string
	for _, e := range entries(t, dir, "run-1") {
		if e.Kind == convo.KindResult {
			places = append(places, fmt.Sprintf("%d=%s", e.Place, e.Result.Text))
		}
	}
	if strings.Join(places, " ") != "2=text of fast 1=text of slow" {
		t.Errorf("the record's results: %v", places)
	}
}

// A call that runs alone waits for every call before it, and holds every
// call after it; the reads on either side of it overlap.
func TestAWriteBetweenReadsRunsAlone(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(
			scriptedmodel.Call{ID: "c1", Name: "fs_read", Arguments: `{"path":"a"}`},
			scriptedmodel.Call{ID: "c2", Name: "fs_read", Arguments: `{"path":"b"}`},
			scriptedmodel.Call{ID: "c3", Name: "fs_write", Arguments: `{"path":"w"}`},
			scriptedmodel.Call{ID: "c4", Name: "fs_read", Arguments: `{"path":"c"}`},
			scriptedmodel.Call{ID: "c5", Name: "fs_read", Arguments: `{"path":"d"}`},
		),
		scriptedmodel.Text("Done."),
	)
	g := newGateway(t, "fs_read", "fs_write")
	var k tracker
	// Each read waits until its partner in the group has started, so the
	// two can only finish if they were sent together.
	partner := map[string]string{"a": "b", "b": "a", "c": "d", "d": "c"}
	var mu sync.Mutex
	started := map[string]chan struct{}{}
	startedOf := func(p string) chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		if started[p] == nil {
			started[p] = make(chan struct{})
		}
		return started[p]
	}
	g.call = func(ctx context.Context, _ string, args json.RawMessage) (string, string) {
		p := pathOf(args)
		k.start(p)
		defer k.end(p)
		close(startedOf(p))
		if other, ok := partner[p]; ok {
			select {
			case <-startedOf(other):
			case <-time.After(5 * time.Second):
				return "", p + " was not sent together with " + other
			}
		}
		// Long enough for a call sent too early to start meanwhile.
		time.Sleep(20 * time.Millisecond)
		return textResult("ok"), ""
	}
	code, _, stderr := run(t, model, g, runOpts{configEdit: overlapping(8, "fs_read")})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	for _, r := range results(t, model.Requests()[1]) {
		if r.IsError {
			t.Errorf("result %+v", r)
		}
	}
	seq := strings.Join(k.sequence, ", ")
	// The write starts after both reads before it ended, and ends before
	// either read after it starts.
	w := strings.Index(seq, "start w")
	if w < 0 || strings.LastIndex(seq[:w], "end a") < 0 || strings.LastIndex(seq[:w], "end b") < 0 {
		t.Errorf("the write did not wait for the reads before it: %s", seq)
	}
	if !strings.Contains(seq, "start w, end w, start") {
		t.Errorf("a call overlapped the write: %s", seq)
	}
	if _, most := k.now(); most != 2 {
		t.Errorf("at most %d calls were in flight, want 2: %s", most, seq)
	}
}

// With no calls block, a reply's calls run one at a time, in the model's
// order.
func TestWithNoCallsBlockCallsRunOneAtATime(t *testing.T) {
	model := scriptedmodel.New(t, reads("a", "b", "c"), scriptedmodel.Text("Done."))
	g := newGateway(t, "fs_read")
	var k tracker
	g.call = func(_ context.Context, _ string, args json.RawMessage) (string, string) {
		k.start(pathOf(args))
		defer k.end(pathOf(args))
		time.Sleep(10 * time.Millisecond)
		return textResult("ok"), ""
	}
	if code, _, stderr := run(t, model, g, runOpts{}); code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got := strings.Join(k.sequence, ", "); got != "start a, end a, start b, end b, start c, end c" {
		t.Errorf("the calls ran as %s", got)
	}
}

// A failed call is that call's result, and the others of its group finish.
func TestAFailedCallDoesNotEndTheOthersOfItsGroup(t *testing.T) {
	model := scriptedmodel.New(t, reads("a", "missing", "c"), scriptedmodel.Text("Two of three."))
	g := newGateway(t, "fs_read")
	g.call = func(_ context.Context, _ string, args json.RawMessage) (string, string) {
		if pathOf(args) == "missing" {
			return "", "no such file"
		}
		time.Sleep(20 * time.Millisecond)
		return textResult("text of " + pathOf(args)), ""
	}
	if code, _, stderr := run(t, model, g, runOpts{configEdit: overlapping(8, "fs_read")}); code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	got := results(t, model.Requests()[1])
	if len(got) != 3 || got[0].Text != "text of a" || !got[1].IsError || !strings.Contains(got[1].Text, "no such file") || got[2].Text != "text of c" {
		t.Errorf("the model was sent %+v", got)
	}
}

// An unknown tool, or arguments that are not an object, are answered in the
// group and never sent; the other calls are sent.
func TestACallThatCannotBeSentIsAnsweredInItsGroup(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(
			scriptedmodel.Call{ID: "c1", Name: "fs_read", Arguments: `{"path":"a"}`},
			scriptedmodel.Call{ID: "c2", Name: "fs_read", Arguments: `["a"]`},
			scriptedmodel.Call{ID: "c3", Name: "no_such_tool", Arguments: `{}`},
			scriptedmodel.Call{ID: "c4", Name: "fs_read", Arguments: `{"path":"b"}`},
		),
		scriptedmodel.Text("Done."),
	)
	g := newGateway(t, "fs_read")
	if code, _, stderr := run(t, model, g, runOpts{configEdit: overlapping(8, "fs_read")}); code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got := g.called(); len(got) != 2 {
		t.Errorf("the gateway was sent %v", got)
	}
	got := results(t, model.Requests()[1])
	if len(got) != 4 || got[0].IsError || !got[1].IsError || !got[2].IsError || got[3].IsError {
		t.Errorf("the model was sent %+v", got)
	}
}

// A harness that dies with calls in flight leaves each sent call to be
// answered as interrupted and each unsent one as not run, and none is sent
// again.
func TestAHarnessKilledWithCallsInFlightSendsNoneAgain(t *testing.T) {
	model := scriptedmodel.New(t, reads("a", "b", "c"), scriptedmodel.Text("Two were interrupted and one never ran."))
	g := newGateway(t, "fs_read")
	var k tracker
	g.call = func(ctx context.Context, _ string, args json.RawMessage) (string, string) {
		k.start(pathOf(args))
		<-ctx.Done()
		return textResult("late"), ""
	}
	ctx, kill := context.WithCancel(context.Background())
	background(t, func() {
		waitFor(t, "two calls in flight", func() bool { open, _ := k.now(); return open == 2 })
		kill()
	})
	dir := t.TempDir()
	if code, _, _ := run(t, model, g, runOpts{dir: dir, ctx: ctx, configEdit: overlapping(2, "fs_read")}); code != harness.ExitFailed {
		t.Errorf("exit %d, want %d", code, harness.ExitFailed)
	}
	if got := g.called(); len(got) != 2 {
		t.Fatalf("the gateway was sent %v before the harness died", got)
	}

	g.call = func(context.Context, string, json.RawMessage) (string, string) { return textResult("ok"), "" }
	code, _, stderr := run(t, model, g, runOpts{dir: dir, task: "Carry on.", configEdit: overlapping(2, "fs_read")})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got := g.called(); len(got) != 2 {
		t.Errorf("a call was sent again: %v", got)
	}
	got := results(t, model.Requests()[1])
	if len(got) != 3 || got[0].Text != convo.Interrupted || got[1].Text != convo.Interrupted || got[2].Text != convo.NotRun {
		t.Errorf("the model was sent %+v", got)
	}
}

// A session stopped with calls of a group in flight settles each call once,
// and writes nothing after its turn_end.
func TestAStoppedSessionSettlesEveryCallOfAGroupOnce(t *testing.T) {
	model := scriptedmodel.New(t, reads("a", "b", "c"), scriptedmodel.Text("Stopped."))
	g := newGateway(t, "fs_read")
	var k tracker
	g.call = func(ctx context.Context, _ string, args json.RawMessage) (string, string) {
		k.start(pathOf(args))
		<-ctx.Done()
		return textResult("late"), ""
	}
	dir := t.TempDir()
	s := serve(t, model, g, dir, overlapping(2, "fs_read"))
	s.open("chat-1")
	s.send(proto.Command{Type: proto.CmdPrompt, Text: "Read a, b and c."})
	// Each call is asked about in the reply's order, before any is sent.
	for _, want := range []string{"r1", "r2", "r3"} {
		ask, _ := s.until(proto.TypePermission)
		if ask.CallID != want {
			t.Fatalf("permission asked for %s, want %s", ask.CallID, want)
		}
		if open, _ := k.now(); open != 0 {
			t.Fatalf("a call was sent before the group was permitted")
		}
		s.send(proto.Command{Type: proto.CmdPermit, CallID: ask.CallID})
	}
	if !waitFor(t, "two calls in flight", func() bool { open, _ := k.now(); return open == 2 }) {
		t.FailNow()
	}
	s.send(proto.Command{Type: proto.CmdInterrupt})
	if end, _ := s.until(proto.TypeTurnEnd); end.Reason != proto.EndInterrupted {
		t.Fatalf("the turn's end: %+v", end)
	}
	if code := s.end(); code != harness.ExitAnswered {
		t.Errorf("exit %d", code)
	}
	ended := false
	for _, ev := range s.all {
		if ended {
			t.Errorf("an event after turn_end: %+v", ev)
		}
		ended = ended || ev.Type == proto.TypeTurnEnd
	}
	byPlace := map[int][]string{}
	for _, e := range entries(t, dir, "chat-1") {
		if e.Kind == convo.KindResult {
			byPlace[e.Place] = append(byPlace[e.Place], e.Result.Text)
		}
	}
	if len(byPlace) != 3 || len(byPlace[1]) != 1 || len(byPlace[2]) != 1 || len(byPlace[3]) != 1 {
		t.Fatalf("the record's results: %v", byPlace)
	}
	for place := 1; place <= 2; place++ {
		if !strings.Contains(byPlace[place][0], "stopped before this call returned") {
			t.Errorf("call %d: %q", place, byPlace[place][0])
		}
	}
	if !strings.HasPrefix(byPlace[3][0], "Not run") {
		t.Errorf("call 3: %q", byPlace[3][0])
	}
	if got := g.called(); len(got) != 2 {
		t.Errorf("the gateway was sent %v", got)
	}
}
