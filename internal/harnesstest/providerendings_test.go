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

// A refusal ends the turn with the category its provider named, on the
// turn's end and its failure, on each API that names one; on the APIs that
// name none, with none.
func TestARefusalsCategoryEndsTheTurnWithIt(t *testing.T) {
	const words = "This request was declined."
	for _, tc := range []struct {
		name string
		api  func(*scriptedmodel.Server) func(map[string]any)
		step scriptedmodel.Step
		want string
	}{
		{"anthropic, refused", wireAPIs[0].on, scriptedmodel.Refused(words).InCategory("cyber"), "cyber"},
		{"anthropic, filtered", wireAPIs[0].on, scriptedmodel.Filtered("The first step is").InCategory("frontier_llm"), "frontier_llm"},
		{"anthropic, in no category", wireAPIs[0].on, scriptedmodel.Refused(words), ""},
		{"gemini, blocked in a harm category", gemini, scriptedmodel.Refused(words).InCategory("HARM_CATEGORY_DANGEROUS_CONTENT"), "dangerous_content"},
		{"gemini, filtered in a harm category", gemini, scriptedmodel.Filtered("The first step is").InCategory("HARM_CATEGORY_HATE_SPEECH"), "hate_speech"},
		{"gemini, blocked for what the prompt held", gemini, scriptedmodel.Refused(words), "prohibited_content"},
		{"gemini, filtered with no rating", gemini, scriptedmodel.Filtered("The first step is"), ""},
		{"responses", openai, scriptedmodel.Refused(words).InCategory("cyber"), ""},
		{"chat completions", func(m *scriptedmodel.Server) func(map[string]any) { return chat(m, nil) }, scriptedmodel.Refused(words).InCategory("cyber"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := scriptedmodel.New(t, tc.step)
			g := newGateway(t, "fs_read")
			code, events, stderr := run(t, model, g, runOpts{configEdit: tc.api(model)})
			end := last(t, events, proto.TypeTurnEnd)
			if code != harness.ExitIncomplete || end.Reason != proto.EndRefused || end.Category != tc.want {
				t.Fatalf("exit %d, the turn ended %+v, want category %q; stderr: %s", code, end, tc.want, stderr)
			}
			failure := last(t, events, proto.TypeError)
			if failure.Class != proto.ClassRefusal || failure.Category != tc.want {
				t.Errorf("the failure: %+v", failure)
			}
			if said := fmt.Sprintf("category %q", tc.want); tc.want != "" && !strings.Contains(failure.Text, said) {
				t.Errorf("the failure does not say %s: %q", said, failure.Text)
			}
			if tc.want == "" && strings.Contains(failure.Text, "category") {
				t.Errorf("a refusal in no category names one: %q", failure.Text)
			}
		})
	}
}

// The Anthropic API's explanation of a refusal is passed on as its words.
func TestAnAnthropicRefusalsExplanationIsItsWords(t *testing.T) {
	model := scriptedmodel.New(t, scriptedmodel.Refused("This request was declined because it could enable cyber harm.").InCategory("cyber"))
	g := newGateway(t, "fs_read")
	_, events, _ := run(t, model, g, runOpts{})
	if failure := last(t, events, proto.TypeError); !strings.Contains(failure.Text, "could enable cyber harm") {
		t.Errorf("the failure: %q", failure.Text)
	}
}

// overloadRetry retries nothing but an overloaded server, at once, twice.
var overloadRetry = set("retry", map[string]any{
	"attempts": 0, "baseSeconds": 0, "maxSeconds": 0,
	"capacity": map[string]any{"attempts": 2, "baseSeconds": 0, "maxSeconds": 0},
})

// An overloaded server is retried on its own schedule, before its stream
// and inside it, on each API, and a rate limit is not taken for one.
func TestAnOverloadedServerIsRetriedOnItsOwnSchedule(t *testing.T) {
	for _, api := range wireAPIs {
		t.Run(api.name, func(t *testing.T) {
			busy := scriptedmodel.Status(503, "The model is overloaded. Please try again later.")
			if api.name == "anthropic" {
				busy = scriptedmodel.Status(529, "Overloaded")
			}
			model := scriptedmodel.New(t,
				busy,
				scriptedmodel.Overloaded("Half an ans"),
				scriptedmodel.Text("Done."),
				// A rate limit takes the ordinary schedule, which retries
				// nothing here.
				scriptedmodel.Status(429, "Rate limit reached."),
				// Overloads past their schedule end the turn.
				busy, busy, busy,
			)
			g := newGateway(t, "fs_read")
			edit := both(api.on(model), overloadRetry)

			code, events, stderr := run(t, model, g, runOpts{configEdit: edit})
			if code != harness.ExitAnswered || read(events, proto.TypeText) != "Done." {
				t.Fatalf("exit %d, text %q, stderr: %s", code, read(events, proto.TypeText), stderr)
			}
			w := warnings(events, proto.WarnRetry)
			if len(w) != 2 {
				t.Fatalf("retries: %+v", w)
			}
			for i, ev := range w {
				if ev.Class != proto.ClassCapacity || ev.Count != i+1 || !strings.Contains(ev.Text, fmt.Sprintf("attempt %d of 2", i+1)) {
					t.Errorf("retry %d: %+v", i+1, ev)
				}
			}

			code, events, _ = run(t, model, g, runOpts{configEdit: edit})
			if e := last(t, events, proto.TypeError); code != harness.ExitFailed || e.Class != proto.ClassRateLimit || len(warnings(events, proto.WarnRetry)) != 0 {
				t.Errorf("a rate limit: exit %d, %+v, %d retries", code, e, len(warnings(events, proto.WarnRetry)))
			}

			code, events, _ = run(t, model, g, runOpts{configEdit: edit})
			if e := last(t, events, proto.TypeError); code != harness.ExitFailed || e.Class != proto.ClassCapacity || len(warnings(events, proto.WarnRetry)) != 2 {
				t.Errorf("overloads past their schedule: exit %d, %+v, %d retries", code, e, len(warnings(events, proto.WarnRetry)))
			}
			if n := len(model.Requests()); n != 7 {
				t.Errorf("%d requests, want 7", n)
			}
		})
	}
}

// fallbackOn asks for the Anthropic API's own fallback, at prices for the
// model asked and for the one that answers in its place.
var fallbackOn = func(c map[string]any) {
	m := c["model"].(map[string]any)
	m["fallback"] = true
	m["prices"] = map[string]any{"input": 10.0, "cacheRead": 1.0, "cacheWrite": 12.5, "output": 50.0}
	m["otherPrices"] = map[string]any{"claude-opus-4-8": map[string]any{"input": 5.0, "cacheRead": 0.5, "cacheWrite": 6.25, "output": 25.0}}
}

func TestTheAnthropicAPIsFallbackIsAskedForWhenConfigured(t *testing.T) {
	model := scriptedmodel.New(t, scriptedmodel.Text("One."), scriptedmodel.Text("Two."))
	g := newGateway(t, "fs_read")
	run(t, model, g, runOpts{configEdit: fallbackOn})
	run(t, model, g, runOpts{})
	asked, unasked := model.Requests()[0], model.Requests()[1]
	if beta := asked.Header.Get("anthropic-beta"); beta != "server-side-fallback-2026-07-01" || !strings.Contains(string(asked.Body), `"fallbacks":"default"`) {
		t.Errorf("asked: beta %q, body %s", beta, asked.Body)
	}
	if beta := unasked.Header.Get("anthropic-beta"); beta != "" || strings.Contains(string(unasked.Body), "fallbacks") {
		t.Errorf("not asked: beta %q, body %s", beta, unasked.Body)
	}
}

// A request the model declined and its provider sent on to another model
// is reported as such, its declined attempt is counted, and each attempt is
// costed at the prices of the model that made it.
func TestAFallbackModelsAnswerIsReportedCountedAndCosted(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.Text("Answered in its place.").WithUsage(scriptedmodel.Usage{Input: 400, Output: 20}).
			FellBack(scriptedmodel.Fallback{Category: "cyber", Declined: scriptedmodel.Usage{Input: 500}}).AnsweredBy("claude-opus-4-8"),
	)
	g := newGateway(t, "fs_read")
	code, events, stderr := run(t, model, g, runOpts{configEdit: fallbackOn})
	if code != harness.ExitAnswered || last(t, events, proto.TypeTurnEnd).Text != "Answered in its place." {
		t.Fatalf("exit %d, %s, stderr: %s", code, types(events), stderr)
	}
	if got, want := types(events), "ready text warning usage usage turn_ending turn_end"; got != want {
		t.Errorf("events: %s, want %s", got, want)
	}
	w := warnings(events, proto.WarnFallback)
	if len(w) != 1 || w[0].From != "claude-test" || w[0].To != "claude-opus-4-8" || w[0].Category != "cyber" ||
		w[0].Text != `The model claude-test declined the request (category "cyber"), and its provider sent it on to claude-opus-4-8.` {
		t.Fatalf("the fallback: %+v", w)
	}
	var usages []proto.Usage
	for _, ev := range events {
		if ev.Type == proto.TypeUsage {
			usages = append(usages, *ev.Usage)
		}
	}
	declined, answered := usages[0], usages[1]
	if declined.Request != proto.RequestDeclined || declined.Model != "claude-test" || declined.Input != 500 || declined.Output != 0 {
		t.Errorf("the declined attempt: %+v", declined)
	}
	if answered.Request != "" || answered.Model != "claude-opus-4-8" || answered.Input != 400 || answered.Output != 20 || answered.ContextTokens != 400 {
		t.Errorf("the answer: %+v", answered)
	}
	// 500 at the asked model's 10 a million; 400 and 20 at the fallback's
	// 5 and 25.
	if want := (500*10.0 + 400*5.0 + 20*25.0) / 1e6; answered.CostUSD < want-1e-12 || answered.CostUSD > want+1e-12 {
		t.Errorf("the conversation's cost: %v, want %v", answered.CostUSD, want)
	}
}

// What the declining model wrote before it declined goes back to the model
// as text only, with the provider's record of the fallback in its place:
// its reasoning is its own and is not sent again.
func TestWhatADecliningModelWroteGoesBackAsTextOnly(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "toolu_1", Name: "fs_read", Arguments: `{"path":"a.txt"}`}).WithText(" the file first.").
			FellBack(scriptedmodel.Fallback{Category: "cyber", Partial: "I will read", Reasoning: "The declining model's own thought."}),
		scriptedmodel.Text("It says hello."),
	)
	g := newGateway(t, "fs_read")
	g.call = func(_ context.Context, name string, args json.RawMessage) (string, string) {
		return `{"content":[{"type":"text","text":"hello"}]}`, ""
	}
	code, events, stderr := run(t, model, g, runOpts{configEdit: fallbackOn})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got := read(events, proto.TypeText); got != "I will read the file first.It says hello." {
		t.Errorf("the text: %q", got)
	}
	// Its reasoning was shown as it came, as all reasoning is.
	if got := joined(events, proto.TypeReasoning); got != "The declining model's own thought." {
		t.Errorf("the reasoning shown: %q", got)
	}
	reqs := model.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	var said string
	for _, m := range reqs[1].Messages {
		if m.Role == "assistant" {
			said = string(m.Raw)
		}
	}
	partial, block, continued, call := strings.Index(said, `"I will read"`), strings.Index(said, `"type":"fallback"`), strings.Index(said, `" the file first."`), strings.Index(said, `"tool_use"`)
	if partial < 0 || block < partial || continued < block || call < continued {
		t.Errorf("the reply went back as %s", said)
	}
	if strings.Contains(said, "declining model's own thought") || strings.Contains(said, "thinking") {
		t.Errorf("the declining model's reasoning went back: %s", said)
	}
	if !strings.Contains(said, `"from":{"model":"claude-test"}`) || !strings.Contains(said, `"to":{"model":"claude-opus-4-8"}`) {
		t.Errorf("the fallback did not go back as it came: %s", said)
	}
}
