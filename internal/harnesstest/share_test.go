package harnesstest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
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
	// The room left is at most the window less what the last request
	// counted; the group may take half of it, at no fewer than 2 bytes a
	// token, the least the harness ever reckons with.
	room := windowTokens - used
	most := room * 6 / 2 / len(paths)
	total := 0
	for i, r := range got {
		total += len(r.Text)
		if !strings.HasPrefix(r.Text, paths[i]) || !strings.Contains(r.Text, cutMark+fmt.Sprint(size)) {
			t.Errorf("result %d was not cut with the notice: %.80q…", i+1, r.Text)
		}
		if len(r.Text) > most {
			t.Errorf("result %d is %d bytes, more than its share of %d", i+1, len(r.Text), most)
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
