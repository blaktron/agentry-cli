package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/mcp"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// changingSource is a tool source whose list becomes next once a call is
// made, and which then says its list changed. The first failures readings
// of the changed list fail.
type changingSource struct {
	mu       sync.Mutex
	tools    []string
	next     []string
	changed  bool
	failures int
	lists    int
}

func (*changingSource) Initialize(context.Context) error { return nil }

func (s *changingSource) ListTools(context.Context) ([]mcp.Tool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists++
	if s.lists > 1 && s.failures > 0 {
		s.failures--
		return nil, errors.New("the gateway could not be reached")
	}
	var out []mcp.Tool
	for _, name := range s.tools {
		out = append(out, mcp.Tool{Name: name, Description: "Does " + name + ".", InputSchema: json.RawMessage(`{"type":"object"}`)})
	}
	return out, nil
}

func (s *changingSource) CallTool(context.Context, string, json.RawMessage) (*mcp.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next != nil {
		s.tools, s.next, s.changed = s.next, nil, true
	}
	return &mcp.Result{Content: []mcp.Content{{Type: "text", Text: "done"}}}, nil
}

func (s *changingSource) ToolsChanged() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	was := s.changed
	s.changed = false
	return was
}

// toolWatcher is a model that makes calls replies calls of the tool
// "old", each with its reasoning, then answers. It keeps the tools and the
// messages each request was sent with.
type toolWatcher struct {
	calls    int
	asked    int
	tools    [][]string
	reasoned []bool
}

func (m *toolWatcher) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (*llm.Response, error) {
	m.asked++
	var names []string
	for _, t := range req.Tools {
		names = append(names, t.Name)
	}
	m.tools = append(m.tools, names)
	reasoned := false
	for _, msg := range req.Messages {
		for _, p := range msg.Parts {
			reasoned = reasoned || p.Kind == llm.Reasoning
		}
	}
	m.reasoned = append(m.reasoned, reasoned)
	if m.asked <= m.calls {
		return &llm.Response{
			Parts: []llm.Part{
				{Kind: llm.Reasoning, Text: "the old tool first"},
				{Kind: llm.Call, CallID: "c" + string(rune('0'+m.asked)), Name: "old", Arguments: "{}"},
			},
			Finish: llm.FinishToolCalls,
		}, nil
	}
	return &llm.Response{Parts: []llm.Part{{Kind: llm.Text, Text: "finished"}}, Finish: llm.FinishStop}, nil
}

// changedRun runs one turn of model against src and returns what it wrote.
func changedRun(t *testing.T, model *toolWatcher, src *changingSource) []proto.Event {
	t.Helper()
	var out bytes.Buffer
	h := New(proto.Config{
		Version: proto.Version, SessionDir: t.TempDir(),
		Model: proto.Model{API: proto.APIChat, Name: "m"},
	}, model, src, &out)
	if err := h.Start(t.Context(), "c"); err != nil {
		t.Fatalf("start: %v\n%s", err, out.String())
	}
	if _, err := h.Prompt(t.Context(), "go"); err != nil {
		t.Fatalf("prompt: %v\n%s", err, out.String())
	}
	var events []proto.Event
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var ev proto.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		events = append(events, ev)
	}
	return events
}

func changes(events []proto.Event) []proto.Event {
	var out []proto.Event
	for _, ev := range events {
		if ev.Type == proto.TypeWarning && ev.Code == proto.WarnToolsChanged {
			out = append(out, ev)
		}
	}
	return out
}

func TestAChangedToolListReachesTheNextRequestAndIsSaidSo(t *testing.T) {
	src := &changingSource{tools: []string{"old", "kept"}, next: []string{"kept", "new"}}
	model := &toolWatcher{calls: 1}
	events := changedRun(t, model, src)

	if got := strings.Join(model.tools[0], ","); got != "kept,old" {
		t.Errorf("the request made before the change carried %s", got)
	}
	if got := strings.Join(model.tools[1], ","); got != "kept,new" {
		t.Errorf("the request after the change carried %s", got)
	}
	if model.reasoned[1] {
		t.Error("the reply made before the change went back with its reasoning")
	}
	got := changes(events)
	if len(got) != 1 {
		t.Fatalf("%d tools_changed warnings", len(got))
	}
	if ev := got[0]; ev.Count != 2 || strings.Join(ev.Tools, ",") != "kept,new" ||
		ev.Text != "The gateway's tools changed: new added, old removed; the next request carries the 2 tools listed now." {
		t.Errorf("the warning: %+v", ev)
	}
}

func TestAListThatSaysItChangedButDidNotChangesNothing(t *testing.T) {
	src := &changingSource{tools: []string{"old"}, next: []string{"old"}}
	model := &toolWatcher{calls: 1}
	events := changedRun(t, model, src)
	if n := len(changes(events)); n != 0 {
		t.Errorf("%d tools_changed warnings for a list that stayed the same", n)
	}
	if !model.reasoned[1] {
		t.Error("the reply's reasoning was dropped though nothing changed")
	}
}

func TestAChangedListThatCannotBeReadIsReadBeforeTheRequestAfter(t *testing.T) {
	src := &changingSource{tools: []string{"old"}, next: []string{"new", "old"}, failures: 1}
	model := &toolWatcher{calls: 2}
	events := changedRun(t, model, src)
	want := []string{"old", "old", "new,old"}
	for i, w := range want {
		if got := strings.Join(model.tools[i], ","); got != w {
			t.Errorf("request %d carried %s, want %s", i+1, got, w)
		}
	}
	if got := changes(events); len(got) != 1 || got[0].Text != "The gateway's tools changed: new added; the next request carries the 2 tools listed now." {
		t.Errorf("the warnings: %+v", got)
	}
}
