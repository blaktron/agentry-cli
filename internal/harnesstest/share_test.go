package harnesstest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// window sets the model's context window, in tokens.
func window(tokens int) func(map[string]any) {
	return func(c map[string]any) { c["model"].(map[string]any)["contextWindow"] = tokens }
}

// cutMark is how a result that was cut ends its kept part.
const cutMark = "[Note from the agent runtime: this result was "

// A group of large results in a conversation near its window is cut so that
// the group fits half the room left: each result to its share, with the
// notice that says so, and the next request fits the window.
func TestAGroupOfLargeResultsNearTheWindowIsCutToItsShare(t *testing.T) {
	const (
		windowTokens = 20000
		used         = 12000
		size         = 20000
	)
	paths := []string{"1", "2", "3", "4", "5", "6", "7", "8"}
	model := scriptedmodel.New(t,
		reads(paths...).WithUsage(scriptedmodel.Usage{Input: used, Output: 50}),
		scriptedmodel.Text("Read them all."),
	)
	g := newGateway(t, "fs_read")
	g.call = func(_ context.Context, _ string, args json.RawMessage) (string, string) {
		return textResult(strings.Repeat(pathOf(args), size)), ""
	}
	code, _, stderr := run(t, model, g, runOpts{configEdit: both(overlapping(8, "fs_read"), window(windowTokens))})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	got := results(t, model.Requests()[1])
	if len(got) != len(paths) {
		t.Fatalf("the model was sent %d results, want %d", len(got), len(paths))
	}
	// The room left is the window less what the last request counted and
	// what has been added since; the group takes half of it, at the 3.5
	// bytes a token the harness reckons with until a request teaches it
	// another rate.
	room := windowTokens - used - 50
	most := room * 7 / 2 / 2 / len(paths)
	total := 0
	for i, r := range got {
		total += len(r.Text)
		if !strings.HasPrefix(r.Text, paths[i]) || !strings.Contains(r.Text, cutMark+fmt.Sprint(size)) {
			t.Errorf("result %d was not cut with the notice: %.80q…", i+1, r.Text)
		}
		if len(r.Text) > most || len(r.Text) < most*95/100 {
			t.Errorf("result %d is %d bytes, not its share of about %d", i+1, len(r.Text), most)
		}
	}
	if tokens := used + 50 + total*2/7; tokens > windowTokens {
		t.Errorf("the next request holds about %d tokens, more than the window's %d", tokens, windowTokens)
	}
}

// A single result is held only to the result limit, and so is a group when
// the window is not known.
func TestAResultAloneOrWithNoWindowKeepsTheResultLimit(t *testing.T) {
	const size = 20000
	for _, tc := range []struct {
		name  string
		step  scriptedmodel.Step
		edit  func(map[string]any)
		calls int
	}{
		{name: "one call near the window", step: reads("1").WithUsage(scriptedmodel.Usage{Input: 12000, Output: 50}), edit: window(20000), calls: 1},
		{name: "a group with no window", step: reads("1", "2", "3", "4", "5", "6", "7", "8").WithUsage(scriptedmodel.Usage{Input: 12000, Output: 50}), edit: func(map[string]any) {}, calls: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := scriptedmodel.New(t, tc.step, scriptedmodel.Text("Done."))
			g := newGateway(t, "fs_read")
			g.call = func(_ context.Context, _ string, args json.RawMessage) (string, string) {
				return textResult(strings.Repeat(pathOf(args), size)), ""
			}
			code, _, stderr := run(t, model, g, runOpts{configEdit: both(overlapping(8, "fs_read"), tc.edit)})
			if code != harness.ExitAnswered {
				t.Fatalf("exit %d, stderr: %s", code, stderr)
			}
			got := results(t, model.Requests()[1])
			if len(got) != tc.calls {
				t.Fatalf("the model was sent %d results, want %d", len(got), tc.calls)
			}
			for i, r := range got {
				if len(r.Text) != size || strings.Contains(r.Text, cutMark) {
					t.Errorf("result %d was cut: %d bytes", i+1, len(r.Text))
				}
			}
		})
	}
}

// A group's share gives way to a smaller result limit, and never falls below
// the least a result may hold, however little room is left.
func TestAGroupsShareKeepsTheResultLimitAndTheLeastAResultHolds(t *testing.T) {
	const size = 20000
	for _, tc := range []struct {
		name string
		used int
		edit func(map[string]any)
		want int
	}{
		{name: "a result limit below the share", used: 1000, edit: set("results", map[string]any{"maxBytes": 1500}), want: 1500},
		{name: "no room left", used: 30000, edit: func(map[string]any) {}, want: proto.MinResultBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := scriptedmodel.New(t, reads("1", "2", "3").WithUsage(scriptedmodel.Usage{Input: tc.used, Output: 50}), scriptedmodel.Text("Done."))
			g := newGateway(t, "fs_read")
			g.call = func(_ context.Context, _ string, args json.RawMessage) (string, string) {
				return textResult(strings.Repeat(pathOf(args), size)), ""
			}
			code, _, stderr := run(t, model, g, runOpts{configEdit: both(overlapping(8, "fs_read"), window(20000), tc.edit)})
			if code != harness.ExitAnswered {
				t.Fatalf("exit %d, stderr: %s", code, stderr)
			}
			got := results(t, model.Requests()[1])
			if len(got) != 3 {
				t.Fatalf("the model was sent %d results, want 3", len(got))
			}
			for i, r := range got {
				if len(r.Text) > tc.want || len(r.Text) < tc.want-64 || !strings.Contains(r.Text, cutMark) {
					t.Errorf("result %d is %d bytes, want about %d with the notice", i+1, len(r.Text), tc.want)
				}
			}
		})
	}
}
