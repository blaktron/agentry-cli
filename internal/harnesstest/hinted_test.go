package harnesstest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
)

// hinted is a calls block that classes no tool itself, but for those named
// alone, and lets a tool the gateway marks read-only overlap.
func hinted(alone ...string) func(map[string]any) {
	return func(c map[string]any) {
		c["calls"] = map[string]any{"maxInFlight": 8, "alone": alone, "hinted": true}
	}
}

// company is a gateway's record of how many calls were open as each began.
// A call stays open until another is open beside it, or for a second when
// none comes, so two calls sent together are seen together however late
// either starts.
type company struct {
	mu    sync.Mutex
	open  int
	began map[string]int
}

func newCompany() *company { return &company{began: map[string]int{}} }

func (k *company) call(id string) {
	k.mu.Lock()
	k.open++
	k.began[id] = k.open
	k.mu.Unlock()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		k.mu.Lock()
		beside := k.open > 1
		k.mu.Unlock()
		if beside {
			break
		}
	}
	k.mu.Lock()
	k.open--
	k.mu.Unlock()
}

// A tool of a declared server that the gateway lists as read-only may
// overlap others; one that is not marked, and one the configuration names
// to run alone whatever it is marked, runs alone.
func TestAToolMarkedReadOnlyOverlapsAndOthersRunAlone(t *testing.T) {
	calls := []scriptedmodel.Call{
		{ID: "s1", Name: "docs_search", Arguments: `{"path":"a"}`},
		{ID: "s2", Name: "docs_search", Arguments: `{"path":"b"}`},
		{ID: "w1", Name: "docs_write", Arguments: `{"path":"c"}`},
		{ID: "b1", Name: "browser_snapshot", Arguments: `{"path":"d"}`},
		{ID: "b2", Name: "browser_snapshot", Arguments: `{"path":"e"}`},
		{ID: "s3", Name: "docs_search", Arguments: `{"path":"f"}`},
		{ID: "s4", Name: "docs_search", Arguments: `{"path":"g"}`},
	}
	model := scriptedmodel.New(t, scriptedmodel.ToolCalls(calls...), scriptedmodel.Text("Done."))
	g := newGateway(t, "browser_snapshot", "docs_search", "docs_write")
	g.readOnly = map[string]bool{"docs_search": true, "browser_snapshot": true}
	k := newCompany()
	g.call = func(_ context.Context, name string, args json.RawMessage) (string, string) {
		k.call(name + ":" + pathOf(args))
		return textResult("ok"), ""
	}
	code, _, stderr := run(t, model, g, runOpts{configEdit: hinted("browser_snapshot")})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	pairs := func(a, b string) bool {
		got := []int{k.began[a], k.began[b]}
		slices.Sort(got)
		return slices.Equal(got, []int{1, 2})
	}
	if !pairs("docs_search:a", "docs_search:b") || !pairs("docs_search:f", "docs_search:g") {
		t.Errorf("the marked searches did not overlap: %v", k.began)
	}
	for _, id := range []string{"docs_write:c", "browser_snapshot:d", "browser_snapshot:e"} {
		if k.began[id] != 1 {
			t.Errorf("%s began with %d calls open, want it alone: %v", id, k.began[id], k.began)
		}
	}
	if len(k.began) != len(calls) {
		t.Errorf("the gateway ran %d calls, want %d", len(k.began), len(calls))
	}
}

// Without hinted, the mark is not read: every tool the configuration does
// not class runs alone.
func TestWithoutHintedAMarkedToolRunsAlone(t *testing.T) {
	model := scriptedmodel.New(t, scriptedmodel.ToolCalls(
		scriptedmodel.Call{ID: "s1", Name: "docs_search", Arguments: `{"path":"a"}`},
		scriptedmodel.Call{ID: "s2", Name: "docs_search", Arguments: `{"path":"b"}`},
	), scriptedmodel.Text("Done."))
	g := newGateway(t, "docs_search")
	g.readOnly = map[string]bool{"docs_search": true}
	k := newCompany()
	g.call = func(_ context.Context, name string, args json.RawMessage) (string, string) {
		k.call(fmt.Sprint(name, ":", pathOf(args)))
		return textResult("ok"), ""
	}
	code, _, stderr := run(t, model, g, runOpts{configEdit: overlapping(8)})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if k.began["docs_search:a"] != 1 || k.began["docs_search:b"] != 1 {
		t.Errorf("the marked searches overlapped without hinted: %v", k.began)
	}
}
