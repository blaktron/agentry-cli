package harnesstest

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// reasoningAPI is one of the APIs the harness speaks: how a run's model is
// set to it, what of the reasoning settings it takes, and where its request
// body says how hard the model is to reason.
type reasoningAPI struct {
	name  string
	model func(*scriptedmodel.Server) func(map[string]any)
	// settings are the model's reasoning settings the API takes.
	settings map[string]any
	// asked is the request body's members that carry those settings, by
	// their path from the body's top.
	asked map[string]any
	// signed is true of an API whose replies' reasoning goes back as the
	// signature the server put on a call, never as the words of it.
	signed bool
}

var reasoningAPIs = []reasoningAPI{
	{
		name:     "anthropic",
		model:    func(*scriptedmodel.Server) func(map[string]any) { return func(map[string]any) {} },
		settings: map[string]any{"effort": "high", "showReasoning": true},
		asked: map[string]any{
			"thinking":      map[string]any{"type": "adaptive", "display": "summarized"},
			"output_config": map[string]any{"effort": "high"},
		},
	},
	{
		name:     "openai-responses",
		model:    openai,
		settings: map[string]any{"effort": "xhigh"},
		asked:    map[string]any{"reasoning": map[string]any{"effort": "xhigh"}},
	},
	{
		name:     "gemini",
		model:    gemini,
		signed:   true,
		settings: map[string]any{"effort": "low", "showReasoning": true},
		asked: map[string]any{
			"generationConfig.thinkingConfig": map[string]any{"thinkingLevel": "low", "includeThoughts": true},
		},
	},
	{
		name:     "chat-completions",
		model:    func(m *scriptedmodel.Server) func(map[string]any) { return chat(m, nil) },
		settings: map[string]any{"replayReasoning": true},
	},
}

// withSettings adds the API's reasoning settings to the run's model.
func (a reasoningAPI) withSettings(model *scriptedmodel.Server) func(map[string]any) {
	return both(a.model(model), func(c map[string]any) {
		for k, v := range a.settings {
			c["model"].(map[string]any)[k] = v
		}
	})
}

// carries reports whether a request body carries the reasoning of a reply
// the model made earlier: its words, or on an API that signs it, the
// signature.
func (a reasoningAPI) carries(body []byte, reasoning string) bool {
	if a.signed {
		return strings.Contains(string(body), `"thoughtSignature"`)
	}
	return strings.Contains(string(body), reasoning)
}

// sendsNoWords fails the test when a request on an API that signs its
// reasoning carries the words of it, which are the server's to keep.
func (a reasoningAPI) sendsNoWords(t *testing.T, reqs []scriptedmodel.Request, words ...string) {
	t.Helper()
	if !a.signed {
		return
	}
	for i, r := range reqs {
		for _, w := range words {
			if strings.Contains(string(r.Body), w) {
				t.Errorf("request %d carries the words of the reasoning %q", i+1, w)
			}
		}
	}
}

// member is the value at a dotted path in a request body, or nil.
func member(t *testing.T, body []byte, path string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("the request body is not JSON: %v", err)
	}
	for _, k := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func TestEveryRequestAsksForTheEffortTheConfigurationNames(t *testing.T) {
	for _, api := range reasoningAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t,
				asks("c1", "fs_read", `{"path":"a.txt"}`).WithReasoning("The file comes first."),
				scriptedmodel.Text("It holds hello."),
			)
			g := newGateway(t, "fs_read")
			g.call = func(context.Context, string, json.RawMessage) (string, string) { return textResult("hello"), "" }
			code, _, stderr := run(t, model, g, runOpts{configEdit: api.withSettings(model)})
			if code != harness.ExitAnswered {
				t.Fatalf("exit %d, stderr: %s", code, stderr)
			}
			reqs := model.Requests()
			if len(reqs) != 2 {
				t.Fatalf("%d requests", len(reqs))
			}
			for i, r := range reqs {
				for path, want := range api.asked {
					if got := member(t, r.Body, path); !reflect.DeepEqual(got, want) {
						t.Errorf("request %d: %s is %v, want %v", i+1, path, got, want)
					}
				}
			}
			// The reasoning of the reply goes back with it while the
			// conversation stands as it was written.
			if !api.carries(reqs[1].Body, "The file comes first.") {
				t.Error("the second request does not carry the first reply's reasoning")
			}
			api.sendsNoWords(t, reqs, "The file comes first.")
		})
	}
}

func TestARequestWithNoEffortNamedAsksForNone(t *testing.T) {
	for _, api := range reasoningAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t, scriptedmodel.Text("Done."))
			code, _, stderr := run(t, model, newGateway(t, "fs_read"), runOpts{configEdit: api.model(model)})
			if code != harness.ExitAnswered {
				t.Fatalf("exit %d, stderr: %s", code, stderr)
			}
			body := model.Requests()[0].Body
			for _, path := range []string{"thinking", "output_config", "reasoning", "reasoning_effort", "generationConfig.thinkingConfig"} {
				if got := member(t, body, path); got != nil {
					t.Errorf("%s is %v", path, got)
				}
			}
		})
	}
}

func TestReasoningSettingsAnAPIDoesNotTakeAreRefused(t *testing.T) {
	for name, c := range map[string]struct {
		api      func(*scriptedmodel.Server) func(map[string]any)
		settings map[string]any
	}{
		"an effort on Chat Completions":      {func(m *scriptedmodel.Server) func(map[string]any) { return chat(m, nil) }, map[string]any{"effort": "high"}},
		"reasoning in words on Chat":         {func(m *scriptedmodel.Server) func(map[string]any) { return chat(m, nil) }, map[string]any{"showReasoning": true}},
		"reasoning in words on OpenAI's API": {openai, map[string]any{"effort": "high", "showReasoning": true}},
		"a level no API names":               {gemini, map[string]any{"effort": "ultra"}},
		"a level asked that no API names":    {openai, map[string]any{"effort": "high", "effortAsked": "minimal"}},
	} {
		t.Run(name, func(t *testing.T) {
			model := scriptedmodel.New(t, scriptedmodel.Text("Done."))
			api := reasoningAPI{model: c.api, settings: c.settings}
			code, _, _ := run(t, model, newGateway(t, "fs_read"), runOpts{configEdit: api.withSettings(model)})
			if code != harness.ExitUsage {
				t.Errorf("exit %d", code)
			}
			if n := len(model.Requests()); n != 0 {
				t.Errorf("%d requests were sent", n)
			}
		})
	}
}

func TestAnEffortNotSentAsNamedIsReportedAtTheStart(t *testing.T) {
	for name, c := range map[string]struct {
		api      func(*scriptedmodel.Server) func(map[string]any)
		settings map[string]any
		want     string // the warning's words, or "" for none
	}{
		"a lower level": {openai, map[string]any{"effort": "high", "effortAsked": "max"},
			"The model takes no effort max, so it was asked for high."},
		"none at all": {func(m *scriptedmodel.Server) func(map[string]any) { return chat(m, nil) }, map[string]any{"effortAsked": "xhigh"},
			"The model takes no reasoning effort, so the effort xhigh was not sent."},
		"the level asked": {gemini, map[string]any{"effort": "high", "effortAsked": "high"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			model := scriptedmodel.New(t, scriptedmodel.Text("Done."))
			api := reasoningAPI{model: c.api, settings: c.settings}
			code, events, stderr := run(t, model, newGateway(t, "fs_read"), runOpts{configEdit: api.withSettings(model)})
			if code != harness.ExitAnswered {
				t.Fatalf("exit %d, stderr: %s", code, stderr)
			}
			w := warnings(events, proto.WarnEffort)
			if c.want == "" {
				if len(w) != 0 {
					t.Errorf("warnings: %+v", w)
				}
				return
			}
			if len(w) != 1 || w[0].Reason != c.settings["effortAsked"] || w[0].Text != c.want {
				t.Fatalf("warnings: %+v", w)
			}
			// It comes once, right after the harness is ready, before any
			// request is answered.
			if events[0].Type != proto.TypeReady || events[1].Code != proto.WarnEffort {
				t.Errorf("events: %s", types(events))
			}
		})
	}
}

func TestReasoningIsLeftOutAfterASummaryOnEveryAPI(t *testing.T) {
	for _, api := range reasoningAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t,
				asks("c1", "fs_read", `{"path":"big.txt"}`).WithReasoning("big.txt first.").WithUsage(scriptedmodel.Usage{Input: 1000, Output: 20}),
				asks("c2", "fs_read", `{"path":"a.txt"}`).WithReasoning("Now a.txt, the short one.").WithUsage(scriptedmodel.Usage{Input: 5200, Output: 20}),
				scriptedmodel.Text("SUMMARY: big.txt is read; reading a.txt."),
				scriptedmodel.Text("Done.").WithReasoning("All read."),
			)
			g := newGateway(t, "fs_read")
			g.call = func(_ context.Context, _ string, args json.RawMessage) (string, string) {
				if strings.Contains(string(args), "big.txt") {
					return textResult(strings.Repeat("row of big.txt\n", 400)), ""
				}
				return textResult("a small result"), ""
			}
			code, events, stderr := run(t, model, g, runOpts{configEdit: both(api.withSettings(model), compaction(10000))})
			if code != harness.ExitAnswered {
				t.Fatalf("exit %d, stderr: %s", code, stderr)
			}
			if w := warnings(events, proto.WarnCompaction); len(w) != 1 {
				t.Fatalf("warnings: %+v", w)
			}
			reqs := model.Requests()
			if len(reqs) != 4 {
				t.Fatalf("%d requests", len(reqs))
			}
			// Before the summary, each request carries the reasoning of
			// the replies before it.
			for _, want := range []string{"big.txt first.", "Now a.txt, the short one."} {
				if !api.carries(reqs[2].Body, want) {
					t.Errorf("the summary request lost the reasoning %q", want)
				}
			}
			api.sendsNoWords(t, reqs, "big.txt first.", "Now a.txt, the short one.")
			// After it, the reply kept from before goes back without the
			// words of its reasoning. A signature stays with its call: the
			// call is part of the turn still under way, and the server
			// that signed it asks for it back.
			if body := string(reqs[3].Body); strings.Contains(body, "big.txt first.") || strings.Contains(body, "Now a.txt, the short one.") {
				t.Error("the request after the summary carries reasoning written before it")
			}
			if api.signed && !api.carries(reqs[3].Body, "") {
				t.Error("the call kept after the summary lost its signature")
			}
			for path, want := range api.asked {
				if got := member(t, reqs[3].Body, path); !reflect.DeepEqual(got, want) {
					t.Errorf("after the summary, %s is %v, want %v", path, got, want)
				}
			}
		})
	}
}

func TestReasoningIsLeftOutAfterOldResultsAreClearedOnEveryAPI(t *testing.T) {
	for _, api := range reasoningAPIs {
		t.Run(api.name, func(t *testing.T) {
			cold := set("coldClear", map[string]any{"afterSeconds": 300, "keepTurns": 1, "minBytes": 512})
			dir := t.TempDir()
			g := newGateway(t, "fs_read")
			turn := 0
			g.call = func(context.Context, string, json.RawMessage) (string, string) {
				return textResult(fmt.Sprintf("turn %d: %s", turn, strings.Repeat("abcdefghij", 60))), ""
			}
			var last scriptedmodel.Request
			for turn = 1; turn <= 2; turn++ {
				model := scriptedmodel.New(t,
					asks(fmt.Sprintf("read-%d", turn), "fs_read", `{"path":"a.txt"}`).WithReasoning(fmt.Sprintf("The reasoning of turn %d.", turn)),
					scriptedmodel.Text(fmt.Sprintf("Turn %d is done.", turn)),
				)
				code, _, stderr := run(t, model, g, runOpts{dir: dir, task: fmt.Sprintf("Do turn %d.", turn), configEdit: both(api.withSettings(model), cold)})
				if code != harness.ExitAnswered {
					t.Fatalf("turn %d: exit %d, stderr: %s", turn, code, stderr)
				}
				last = model.Requests()[1]
			}
			if !api.carries(last.Body, "The reasoning of turn 2.") {
				t.Fatal("a request inside a turn does not carry its reply's reasoning")
			}

			age(t, dir, "run-1", time.Hour)
			turn = 3
			model := scriptedmodel.New(t,
				asks("read-3", "fs_read", `{"path":"a.txt"}`).WithReasoning("The reasoning of turn 3."),
				scriptedmodel.Text("Turn 3 is done."),
			)
			code, events, stderr := run(t, model, g, runOpts{dir: dir, task: "Do turn 3.", configEdit: both(api.withSettings(model), cold)})
			if code != harness.ExitAnswered {
				t.Fatalf("turn 3: exit %d, stderr: %s", code, stderr)
			}
			if w := warnings(events, proto.WarnColdClear); len(w) != 1 {
				t.Fatalf("warnings: %+v", w)
			}
			reqs := model.Requests()
			if strings.Contains(string(reqs[0].Body), "The reasoning of turn") {
				t.Error("the first request after the clear carries reasoning written before it")
			}
			if !api.carries(reqs[1].Body, "The reasoning of turn 3.") {
				t.Error("the reply made after the clear lost its reasoning")
			}
			api.sendsNoWords(t, append(reqs, last), "The reasoning of turn")
			for path, want := range api.asked {
				if got := member(t, reqs[0].Body, path); !reflect.DeepEqual(got, want) {
					t.Errorf("after the clear, %s is %v, want %v", path, got, want)
				}
			}
		})
	}
}
