package harnesstest

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// overseerOn is a configuration edit that gives the run an overseer on the
// scripted server over, with the settings in extra.
func overseerOn(over *scriptedmodel.Server, extra map[string]any) func(map[string]any) {
	return func(c map[string]any) {
		o := map[string]any{"model": map[string]any{
			"api": "anthropic", "name": "overseer-test", "baseUrl": over.URL(),
			"keyEnv": "MODEL_KEY", "maxOutputTokens": 1024, "contextWindow": 200000,
		}}
		for k, v := range extra {
			o[k] = v
		}
		c["overseer"] = o
	}
}

// overseeRun is the run of summarisedRun with an overseer: the fourth reply
// takes the conversation past the threshold, and the overseer is asked for
// the summary. It returns the executor's and the overseer's servers and the
// run's events.
func overseeRun(t *testing.T, dir string, over *scriptedmodel.Server, edit ...func(map[string]any)) (*scriptedmodel.Server, []proto.Event) {
	t.Helper()
	small := scriptedmodel.Usage{Input: 100, Output: 10}
	model := scriptedmodel.New(t,
		asks("c1", "checklist", `{"items":["read a.txt","say what it holds"]}`).WithUsage(small),
		asks("c2", "fs_read", `{"path":"a.txt"}`).WithUsage(small),
		asks("c3", "fs_read", `{"path":"a.txt"}`).WithUsage(small),
		asks("c4", "fs_read", `{"path":"b.txt"}`).WithUsage(scriptedmodel.Usage{Input: 600, Output: 10}),
		scriptedmodel.Text("It holds ok.").WithUsage(small),
		scriptedmodel.Text("It holds ok, as before.").WithUsage(small),
	)
	g := newGateway(t, "checklist", "fs_read")
	g.call = func(_ context.Context, name string, _ json.RawMessage) (string, string) {
		if name == "checklist" {
			return textResult("- [x] read a.txt\n- [ ] say what it holds"), ""
		}
		return textResult("file text: ok"), ""
	}
	prices := set("prices", map[string]any{"input": 1.0, "cacheRead": 0.0, "cacheWrite": 0.0, "output": 2.0})
	edits := append([]func(map[string]any){compaction(1000), func(c map[string]any) { prices(c["model"].(map[string]any)) }}, edit...)
	code, events, stderr := run(t, model, g, runOpts{dir: dir, task: "Read a.txt and say what it holds.", configEdit: both(edits...)})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	return model, events
}

func TestTheOverseerWritesTheSummaryFromTheWholeRecord(t *testing.T) {
	over := scriptedmodel.New(t, scriptedmodel.Text("SUMMARY BY THE OVERSEER: you read a.txt twice.").WithUsage(scriptedmodel.Usage{Input: 400, Output: 30}))
	// The overseer's prices are its own.
	withPrices := func(c map[string]any) {
		c["overseer"].(map[string]any)["model"].(map[string]any)["prices"] = map[string]any{"input": 10.0, "cacheRead": 0.0, "cacheWrite": 0.0, "output": 20.0}
	}
	model, events := overseeRun(t, t.TempDir(), over, overseerOn(over, nil), withPrices)

	// The executor made five requests: no summary request among them.
	reqs := model.Requests()
	if len(reqs) != 5 {
		t.Fatalf("the executor made %d requests, want 5", len(reqs))
	}
	after := reqs[4].Messages[0].Text
	if !strings.Contains(after, "SUMMARY BY THE OVERSEER: you read a.txt twice.") || !strings.HasPrefix(after, runtimeNote+"the conversation up to this point was replaced") {
		t.Errorf("the request after the summary opens with:\n%s", after)
	}

	// The overseer was asked once, with no tool, and told what the agent
	// is and can do.
	oreqs := over.Requests()
	if len(oreqs) != 1 {
		t.Fatalf("the overseer was asked %d times, want 1", len(oreqs))
	}
	o := oreqs[0]
	if len(o.Tools) != 0 || strings.Contains(string(o.Body), `"tools"`) {
		t.Errorf("the overseer was sent tools: %v", o.Tools)
	}
	for _, want := range []string{"You are the overseer", "You are a careful agent.", "- checklist: The checklist tool.", "- fs_read: The fs_read tool."} {
		if !strings.Contains(o.System, want) {
			t.Errorf("the overseer's system prompt lacks %q:\n%s", want, o.System)
		}
	}
	if len(o.Messages) != 1 || o.Messages[0].Role != "user" || len(o.Messages[0].Calls) != 0 || len(o.Messages[0].Results) != 0 {
		t.Fatalf("the overseer was sent %+v, want one user message of text", o.Messages)
	}
	view := o.Messages[0].Text
	for _, want := range []string{"Person: Read a.txt and say what it holds.", "Agent:\n[call fs_read {\"path\":\"a.txt\"}]", "Result of fs_read:\nfile text: ok", "Result of checklist:", "the agent's conversation is about to be replaced by a summary of it, because it is close to the most the agent's model can read at once"} {
		if !strings.Contains(view, want) {
			t.Errorf("the overseer's view lacks %q:\n%s", want, view)
		}
	}
	if !strings.HasSuffix(strings.TrimSpace(view), "Next: <the next thing that matters>") || !strings.Contains(view, "Keep the task, in the words the person used.") {
		t.Errorf("the ask is not last in the view:\n%s", view)
	}

	// Its requests are events of their own and its cost is the run's.
	var seen, executor int
	var roleCost, total float64
	for _, ev := range events {
		if ev.Type != proto.TypeUsage || ev.Usage == nil || ev.Usage.Compacted {
			continue
		}
		total = ev.Usage.CostUSD
		if ev.Usage.Role == proto.RoleOverseer {
			seen++
			roleCost = ev.Usage.RoleCostUSD
			if ev.Usage.Request != proto.OccasionSummary || ev.Usage.ContextLimit != 200000 || ev.Usage.Model != "" && ev.Usage.Model != "overseer-test" {
				t.Errorf("the overseer's usage event: %+v", ev.Usage)
			}
		} else {
			executor++
		}
	}
	if seen != 1 || executor != 5 {
		t.Errorf("%d overseer and %d executor usage events, want 1 and 5", seen, executor)
	}
	wantOverseer := (400*10 + 30*20) / 1e6
	if math.Abs(roleCost-wantOverseer) > 1e-12 {
		t.Errorf("the overseer cost %v, want %v", roleCost, wantOverseer)
	}
	// 3 requests of 100 in and 10 out, one of 600 and 10, one of 100 and 10, at 1 and 2 a million.
	exec := (3*100.0 + 600 + 100) / 1e6 * 1
	exec += (5 * 10.0 * 2) / 1e6
	if math.Abs(total-(exec+wantOverseer)) > 1e-12 {
		t.Errorf("the run cost %v, want the executor's %v and the overseer's %v", total, exec, wantOverseer)
	}
}

func TestTheOverseersRepliesAndRequestsAreInTheRecord(t *testing.T) {
	dir := t.TempDir()
	over := scriptedmodel.New(t, scriptedmodel.Text("SUMMARY BY THE OVERSEER.").WithUsage(scriptedmodel.Usage{Input: 400, Output: 30}))
	overseeRun(t, dir, over, overseerOn(over, nil))
	var compaction convo.Entry
	var replies, requests, executorUsage int
	for _, e := range entries(t, dir, "run-1") {
		switch {
		case e.Kind == convo.KindCompaction:
			compaction = e
		case e.Kind == convo.KindOverseer:
			replies++
			if e.Reason != proto.OccasionSummary || e.Text != "SUMMARY BY THE OVERSEER." {
				t.Errorf("the overseer's entry: %+v", e)
			}
		case e.Kind == convo.KindUsage && e.By == convo.ByOverseer:
			requests++
		case e.Kind == convo.KindUsage:
			executorUsage++
		}
	}
	if compaction.By != convo.ByOverseer || replies != 1 || requests != 1 || executorUsage != 5 {
		t.Errorf("the record holds a summary by %q, %d overseer replies, %d overseer requests and %d executor requests", compaction.By, replies, requests, executorUsage)
	}
}

func TestTheExecutorsRequestsKeepTheirBeginningAcrossAnOverseersSummary(t *testing.T) {
	over := scriptedmodel.New(t, scriptedmodel.Text("SUMMARY BY THE OVERSEER.").WithUsage(scriptedmodel.Usage{Input: 400, Output: 30}))
	model, _ := overseeRun(t, t.TempDir(), over, overseerOn(over, nil))
	reqs := model.Requests()
	// Before the summary each request begins with the one before it; the
	// overseer's presence changes nothing the executor is sent.
	for i := 1; i < 4; i++ {
		if err := scriptedmodel.PrefixOf(reqs[i-1], reqs[i]); err != nil {
			t.Errorf("request %d does not begin with request %d: %v", i+1, i, err)
		}
	}
}

func TestAnOverseerThatFailsLeavesTheSummaryToTheModel(t *testing.T) {
	over := scriptedmodel.New(t, scriptedmodel.Overloaded("busy"))
	small := scriptedmodel.Usage{Input: 100, Output: 10}
	model := scriptedmodel.New(t,
		asks("c1", "fs_read", `{"path":"a.txt"}`).WithUsage(small),
		asks("c2", "fs_read", `{"path":"b.txt"}`).WithUsage(scriptedmodel.Usage{Input: 600, Output: 10}),
		scriptedmodel.Text("SUMMARY BY THE MODEL."),
		scriptedmodel.Text("Done."),
	)
	g := newGateway(t, "fs_read")
	code, events, stderr := run(t, model, g, runOpts{task: "Read the files.", configEdit: both(compaction(1000), overseerOn(over, nil))})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	reqs := model.Requests()
	if len(reqs) != 4 || !strings.Contains(reqs[3].Messages[0].Text, "SUMMARY BY THE MODEL.") {
		t.Fatalf("the model made %d requests, and the last began %q", len(reqs), reqs[len(reqs)-1].Messages[0].Text)
	}
	var warned bool
	for _, ev := range events {
		if ev.Type == proto.TypeWarning && ev.Code == proto.WarnOverseerFailed {
			warned = true
			if ev.Reason != proto.OccasionSummary || !strings.Contains(ev.Text, "the model wrote it") {
				t.Errorf("the warning: %+v", ev)
			}
		}
	}
	if !warned {
		t.Errorf("no overseer_failed warning in: %s", types(events))
	}
}

func TestTheOverseersViewOutlivesTheExecutorsSummariesAndIsSummarisedAtItsOwnPoint(t *testing.T) {
	// A small point of its own: the overseer first summarises its view, then
	// writes the summary the executor goes on from.
	over := scriptedmodel.New(t,
		scriptedmodel.Text("MY OWN SUMMARY OF THE RUN.").WithUsage(scriptedmodel.Usage{Input: 400, Output: 30}),
		scriptedmodel.Text("SUMMARY BY THE OVERSEER.").WithUsage(scriptedmodel.Usage{Input: 100, Output: 30}),
	)
	dir := t.TempDir()
	model, _ := overseeRun(t, dir, over, overseerOn(over, map[string]any{"compactAt": 50}))
	if n := len(model.Requests()); n != 5 {
		t.Fatalf("the executor made %d requests, want 5", n)
	}
	oreqs := over.Requests()
	if len(oreqs) != 2 {
		t.Fatalf("the overseer was asked %d times, want 2", len(oreqs))
	}
	if !strings.Contains(oreqs[0].Messages[0].Text, "your view of the conversation is about to be replaced") {
		t.Errorf("the first request is not for its own summary: %s", oreqs[0].Messages[0].Text)
	}
	second := oreqs[1].Messages[0].Text
	if !strings.HasPrefix(second, overseerOwnOpenForTest+"MY OWN SUMMARY OF THE RUN.") {
		t.Errorf("the second request does not begin with the overseer's own summary:\n%s", second)
	}
	// The executor's own summaries do not cut its view: the executor was not
	// summarised before this point, and the view still holds the task.
	var own int
	for _, e := range entries(t, dir, "run-1") {
		if e.Kind == convo.KindOverseerCompaction {
			own++
		}
	}
	if own != 1 {
		t.Errorf("the record holds %d summaries of the overseer's view, want 1", own)
	}
}

// overseerOwnOpenForTest is how the overseer's own summary opens, as the
// harness writes it.
const overseerOwnOpenForTest = "Your view of the conversation up to this point was replaced by this summary of it:\n\n"

func TestTheOverseerIsSentNoToolOnAnyOfTheFourAPIs(t *testing.T) {
	models := map[string]map[string]any{
		"anthropic":        {"api": "anthropic", "name": "o-a", "keyEnv": "MODEL_KEY", "maxOutputTokens": 1024, "contextWindow": 200000},
		"chat-completions": {"api": "chat-completions", "name": "o-c", "baseUrl": "", "keyEnv": "MODEL_KEY", "contextWindow": 200000},
		"openai-responses": {"api": "openai-responses", "name": "o-r", "baseUrl": "", "keyEnv": "MODEL_KEY", "maxOutputTokens": 1024, "contextWindow": 200000},
		"gemini":           {"api": "gemini", "name": "o-g", "keyEnv": "MODEL_KEY", "maxOutputTokens": 1024, "contextWindow": 200000},
	}
	for api, m := range models {
		t.Run(api, func(t *testing.T) {
			over := scriptedmodel.New(t, scriptedmodel.Text("SUMMARY BY THE OVERSEER."))
			m["baseUrl"] = over.URL()
			if api == "chat-completions" || api == "openai-responses" {
				m["baseUrl"] = over.URL() + "/v1"
			}
			model, _ := overseeRun(t, t.TempDir(), over, func(c map[string]any) { c["overseer"] = map[string]any{"model": m} })
			oreqs := over.Requests()
			if len(oreqs) != 1 {
				t.Fatalf("the overseer was asked %d times, want 1", len(oreqs))
			}
			o := oreqs[0]
			if len(o.Tools) != 0 || strings.Contains(string(o.Body), `"tools"`) || strings.Contains(string(o.Body), `"functionDeclarations"`) {
				t.Errorf("the overseer was sent tools: %s", o.Body)
			}
			if !strings.Contains(string(o.Body), "You are the overseer") || !strings.Contains(string(o.Body), "Person: Read a.txt and say what it holds.") {
				t.Errorf("the overseer's request lacks its prompt or the view: %s", o.Body)
			}
			if !strings.Contains(model.Requests()[4].Messages[0].Text, "SUMMARY BY THE OVERSEER.") {
				t.Errorf("the executor was not sent the overseer's summary")
			}
		})
	}
}

// checkedRun is a run of six calls and an answer on a model with a window of
// 100,000 tokens, with an overseer that checks every two calls.
func checkedRun(t *testing.T, dir string, over *scriptedmodel.Server, extra map[string]any) (*scriptedmodel.Server, []proto.Event) {
	t.Helper()
	small := scriptedmodel.Usage{Input: 100, Output: 10}
	steps := []scriptedmodel.Step{}
	for i := 1; i <= 6; i++ {
		steps = append(steps, asks(fmt.Sprintf("c%d", i), "fs_read", fmt.Sprintf(`{"path":"f%d.txt"}`, i)).WithUsage(small))
	}
	steps = append(steps, scriptedmodel.Text("Done.").WithUsage(small))
	model := scriptedmodel.New(t, steps...)
	g := newGateway(t, "fs_read")
	e := map[string]any{"checkEvery": 2}
	for k, v := range extra {
		e[k] = v
	}
	code, events, stderr := run(t, model, g, runOpts{dir: dir, task: "Read the files.", configEdit: overseerOn(over, e)})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	return model, events
}

const stalledLedger = "Goal: read the files\nDone: f1\nOpen: the rest\nProgress: no\nGoing round: yes\nNext: read f2"

func TestThePeriodicCheckKeepsTheLedgerAndGuidesWhereTheRunIsStalled(t *testing.T) {
	dir := t.TempDir()
	over := scriptedmodel.New(t,
		// The first check asks for the ledger alone, and it says no progress.
		scriptedmodel.Text(stalledLedger).WithUsage(scriptedmodel.Usage{Input: 300, Output: 40}),
		// The second, for a stalled run, may add guidance.
		scriptedmodel.Text(stalledLedger+"\nGUIDANCE\nYou are re-reading what you have; list the folder first, then read what is missing.").WithUsage(scriptedmodel.Usage{Input: 400, Output: 60}),
		scriptedmodel.Text("Goal: read the files\nProgress: yes\nGoing round: no\nGUIDANCE\nnone").WithUsage(scriptedmodel.Usage{Input: 500, Output: 20}),
	)
	model, events := checkedRun(t, dir, over, nil)

	oreqs := over.Requests()
	// A third check, begun after the last call but one, is settled with the
	// turn: it may or may not have reached its server by then.
	if len(oreqs) < 2 {
		t.Fatalf("the overseer was asked %d times, want 2 or 3", len(oreqs))
	}
	if first := oreqs[0].Messages[0].Text; !strings.Contains(first, "progress ledger alone") || strings.Contains(first, "GUIDANCE") {
		t.Errorf("the first check asks for guidance too:\n%s", first)
	}
	if second := oreqs[1].Messages[0].Text; !strings.Contains(second, "may be stalled") || !strings.Contains(second, "GUIDANCE") {
		t.Errorf("the second check does not ask for guidance:\n%s", second)
	}
	for i, r := range oreqs {
		if len(r.Tools) != 0 || r.MaxTokens != proto.OverseerGuidanceTokens {
			t.Errorf("check %d: tools %v, limit %d", i+1, r.Tools, r.MaxTokens)
		}
	}
	// A check begun after the second call is read before the fourth request
	// and its guidance, if any, closes that request.
	reqs := model.Requests()
	if len(reqs) != 7 {
		t.Fatalf("the executor made %d requests, want 7", len(reqs))
	}
	for i, r := range reqs {
		body := string(r.Body)
		if strings.Contains(body, "overseer, which reads the whole run") != (i == 5 || i == 6) {
			t.Errorf("request %d: guidance present is %v", i+1, i != 5 && i != 6)
		}
	}
	last := lastMessage(t, reqs[5])
	if last.Role != "user" || !strings.Contains(last.Text, runtimeNote+"the overseer, which reads the whole run, has this to say about where it stands:\n\nYou are re-reading what you have") {
		t.Errorf("request 6 ends with: %+v", last)
	}
	// Appended, never inserted: each request begins with the one before.
	for i := 1; i < len(reqs); i++ {
		if err := scriptedmodel.PrefixOf(reqs[i-1], reqs[i]); err != nil {
			t.Errorf("request %d does not begin with request %d: %v", i+1, i, err)
		}
	}

	var stalls []int
	var guided, notes int
	for _, e := range entries(t, dir, "run-1") {
		if e.Kind == convo.KindLedger {
			stalls = append(stalls, e.Stall)
		}
		if e.Kind == convo.KindUser && e.Note == convo.NoteOverseer {
			guided++
		}
	}
	// No progress twice: the count rises, and rises again.
	if len(stalls) < 2 || fmt.Sprint(stalls[:2]) != "[1 2]" || guided != 1 {
		t.Errorf("stall counts %v, %d guidance notes", stalls, guided)
	}
	for _, ev := range events {
		if ev.Type == proto.TypeWarning && ev.Code == proto.WarnOverseer {
			notes++
		}
	}
	if notes < 2 {
		t.Errorf("%d overseer warnings, want 2 or more: %s", notes, types(events))
	}
}

func TestACheckThatFailsOrIsStillAskedWhenTheTurnEndsLeavesTheRunAlone(t *testing.T) {
	over := scriptedmodel.New(t, scriptedmodel.Overloaded("busy"), scriptedmodel.Overloaded("busy"), scriptedmodel.Overloaded("busy"))
	model, events := checkedRun(t, t.TempDir(), over, nil)
	if len(model.Requests()) != 7 {
		t.Errorf("the executor made %d requests, want 7", len(model.Requests()))
	}
	var failed bool
	for _, ev := range events {
		if ev.Type == proto.TypeWarning && ev.Code == proto.WarnOverseerFailed && ev.Reason == proto.OccasionCheck {
			failed = true
		}
	}
	if !failed {
		t.Errorf("no failed check in: %s", types(events))
	}
}

func TestWithAnOverseerTheRunsModelIsSummarisedAtItsWorkingSize(t *testing.T) {
	// The window is 4000 tokens and the threshold half of it: a request of
	// 1100 is no reason for a summary until the overseer's working size, a
	// quarter of the window, is in force.
	run3 := func(edit func(map[string]any)) (summaries, overseerAsked int, ledger bool, dir string) {
		over := scriptedmodel.New(t, scriptedmodel.Text("SUMMARY BY THE OVERSEER.\nLEDGER\nGoal: g\nProgress: yes\nGoing round: no"))
		small := scriptedmodel.Usage{Input: 1100, Output: 10}
		model := scriptedmodel.New(t,
			asks("c1", "fs_read", `{"path":"a.txt"}`).WithUsage(small),
			asks("c2", "fs_read", `{"path":"b.txt"}`).WithUsage(small),
			asks("c3", "fs_read", `{"path":"c.txt"}`).WithUsage(scriptedmodel.Usage{Input: 1500, Output: 10}),
			scriptedmodel.Text("Done.").WithUsage(small),
		)
		dir = t.TempDir()
		code, _, stderr := run(t, model, newGateway(t, "fs_read"), runOpts{dir: dir, task: "Read.", configEdit: both(compaction(4000), edit)})
		if code != harness.ExitAnswered {
			t.Fatalf("exit %d, stderr: %s", code, stderr)
		}
		for _, e := range entries(t, dir, "run-1") {
			if e.Kind == convo.KindCompaction {
				summaries++
			}
			if e.Kind == convo.KindLedger {
				ledger = true
			}
		}
		return summaries, len(over.Requests()), ledger, dir
	}
	if n, _, _, _ := run3(func(map[string]any) {}); n != 0 {
		t.Fatalf("a run with no overseer was summarised %d times", n)
	}
	over := scriptedmodel.New(t)
	_ = over
	var asked int
	withOverseer := func(c map[string]any) {
		o := scriptedmodel.New(t, scriptedmodel.Text("SUMMARY BY THE OVERSEER.\nLEDGER\nGoal: g\nProgress: yes\nGoing round: no"), scriptedmodel.Text("SUMMARY BY THE OVERSEER.\nLEDGER\nGoal: g\nProgress: yes\nGoing round: no"))
		overseerOn(o, nil)(c)
		t.Cleanup(func() { asked = len(o.Requests()) })
	}
	n, _, ledger, dir := run3(withOverseer)
	if n == 0 || !ledger {
		t.Fatalf("with an overseer: %d summaries, ledger %v", n, ledger)
	}
	// The ledger the overseer wrote with the summary follows it.
	var summary string
	for _, e := range entries(t, dir, "run-1") {
		if e.Kind == convo.KindCompaction {
			summary = e.Text
		}
	}
	if !strings.Contains(summary, "SUMMARY BY THE OVERSEER.") || strings.Contains(summary, "LEDGER") {
		t.Errorf("the stored summary: %s", summary)
	}
	_ = asked
}

func TestTheLedgerAWrittenSummaryCarriesFollowsItInTheRunsRequest(t *testing.T) {
	over := scriptedmodel.New(t, scriptedmodel.Text("SUMMARY BY THE OVERSEER.\n**LEDGER**\nGoal: read a.txt\nProgress: yes\nGoing round: no\nNext: say it"))
	model, _ := overseeRun(t, t.TempDir(), over, overseerOn(over, nil))
	after := model.Requests()[4].Messages[0].Text
	want := "SUMMARY BY THE OVERSEER."
	if !strings.Contains(after, want) || !strings.HasSuffix(after, "\n\n"+runtimeNote+"the overseer's progress ledger of the run, from its view of the whole conversation:\nGoal: read a.txt\nProgress: yes\nGoing round: no\nNext: say it") {
		t.Errorf("the request after the summary:\n%s", after)
	}
	if !strings.Contains(over.Requests()[0].Messages[0].Text, "write a line holding only LEDGER") {
		t.Errorf("the summary was not asked to carry a ledger")
	}
}

func TestTheOverseerWordsTheMessageOfALoopRung(t *testing.T) {
	const marker = "marker-7f3a.txt"
	same := func(id string) scriptedmodel.Step { return asks(id, "fs_read", `{"path":"`+marker+`"}`) }
	steps := func() []scriptedmodel.Step {
		return []scriptedmodel.Step{same("c1"), same("c2"), same("c3"), asks("c4", "fs_read", `{"path":"other.txt"}`), scriptedmodel.Text("Enough.")}
	}
	over := scriptedmodel.New(t, scriptedmodel.Text("You keep reading the same file; it will not change. List the folder and read what is missing."))
	model := scriptedmodel.New(t, steps()...)
	code, events, stderr := run(t, model, newGateway(t, "fs_read"), runOpts{configEdit: both(set("loop", map[string]any{"repeats": 3}), overseerOn(over, nil))})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	m := lastMessage(t, model.Requests()[3])
	want := runtimeNote + "You keep reading the same file; it will not change. List the folder and read what is missing."
	if m.Role != "user" || !strings.HasSuffix(m.Text, want) {
		t.Errorf("the rung's message: %q", m.Text)
	}
	if strings.Contains(m.Text, "same call to fs_read") {
		t.Errorf("the harness's own words were sent as well: %q", m.Text)
	}
	if len(over.Requests()) != 1 || len(over.Requests()[0].Tools) != 0 {
		t.Errorf("the overseer was asked %d times", len(over.Requests()))
	}
	if !strings.Contains(types(events), proto.TypeWarning) {
		t.Errorf("no warning in %s", types(events))
	}

	// When it cannot answer, the harness's own words are sent, and a
	// warning says so.
	bad := scriptedmodel.New(t, scriptedmodel.Overloaded("busy"), scriptedmodel.Overloaded("busy"), scriptedmodel.Overloaded("busy"))
	model = scriptedmodel.New(t, steps()...)
	_, events, _ = run(t, model, newGateway(t, "fs_read"), runOpts{configEdit: both(set("loop", map[string]any{"repeats": 3}), overseerOn(bad, nil))})
	if m := lastMessage(t, model.Requests()[3]); !strings.Contains(m.Text, "same call to fs_read") {
		t.Errorf("the fallback message: %q", m.Text)
	}
	failed := false
	for _, ev := range events {
		failed = failed || ev.Type == proto.TypeWarning && ev.Code == proto.WarnOverseerFailed && ev.Reason == proto.OccasionRung
	}
	if !failed {
		t.Errorf("no failed rung in %s", types(events))
	}

	// With the rungs left to the harness the overseer is not asked.
	quiet := scriptedmodel.New(t)
	model = scriptedmodel.New(t, steps()...)
	run(t, model, newGateway(t, "fs_read"), runOpts{configEdit: both(set("loop", map[string]any{"repeats": 3}), overseerOn(quiet, map[string]any{"noRungs": true}))})
	if len(quiet.Requests()) != 0 {
		t.Errorf("the overseer was asked %d times with its rungs off", len(quiet.Requests()))
	}
}

func TestTheOverseerReadsTheRunAgainstTheTaskWhenATurnWouldEnd(t *testing.T) {
	read := func(reply string, reading bool) (*scriptedmodel.Server, *scriptedmodel.Server, []proto.Event, int) {
		over := scriptedmodel.New(t, scriptedmodel.Text(reply))
		model := scriptedmodel.New(t, scriptedmodel.Text("It holds A."), scriptedmodel.Text("It holds A and B."))
		code, events, stderr := run(t, model, newGateway(t, "fs_read"), runOpts{
			configEdit: overseerOn(over, nil),
			answers:    []proto.Command{{Type: proto.CmdAccept, Reading: reading}, {Type: proto.CmdAccept}},
		})
		if code != harness.ExitAnswered {
			t.Fatalf("exit %d, stderr: %s", code, stderr)
		}
		return model, over, events, code
	}
	warn := func(events []proto.Event, reason string) *proto.Event {
		for i, ev := range events {
			if ev.Type == proto.TypeWarning && ev.Code == proto.WarnOverseer && ev.Reason == reason {
				return &events[i]
			}
		}
		return nil
	}

	// Not yet: the turn goes on once with the reason, as the runner's ask.
	model, over, events, _ := read("NOT YET\nYou did not read b.txt, which the task names.", true)
	if n := len(model.Requests()); n != 2 {
		t.Fatalf("the model was asked %d times, want 2", n)
	}
	got := lastMessage(t, model.Requests()[1]).Text
	if !strings.Contains(got, runtimeNote+"the overseer, which reads the whole run, has read it against the task and finds it not yet done: You did not read b.txt") {
		t.Errorf("the continue message: %q", got)
	}
	if first := over.Requests()[0].Messages[0].Text; !strings.Contains(first, "CANNOT BE MET") || len(over.Requests()[0].Tools) != 0 {
		t.Errorf("the overseer's request: %s", first)
	}
	if warn(events, proto.VerdictNotYet) == nil {
		t.Errorf("no not_yet warning: %s", types(events))
	}

	// Met, and cannot be met, end the turn as it stands; the second says why.
	for _, tc := range []struct{ reply, verdict string }{
		{"**MET**\nThe file was read and its content said.", proto.VerdictMet},
		{"CANNOT BE MET\nThe file does not exist.", proto.VerdictCannot},
	} {
		model, _, events, _ = read(tc.reply, true)
		if n := len(model.Requests()); n != 1 {
			t.Errorf("%s: the model was asked %d times, want 1", tc.verdict, n)
		}
		ev := warn(events, tc.verdict)
		if ev == nil {
			t.Fatalf("%s: no warning in %s", tc.verdict, types(events))
		}
		if tc.verdict == proto.VerdictCannot && ev.Text != "The file does not exist." {
			t.Errorf("the reason: %q", ev.Text)
		}
	}

	// A runner that allows no more asks is not read for; neither is a reply
	// with no verdict acted on.
	model, over, _, _ = read("NOT YET\nNo.", false)
	if len(over.Requests()) != 0 || len(model.Requests()) != 1 {
		t.Errorf("a reading was made with no ask left: %d overseer, %d model requests", len(over.Requests()), len(model.Requests()))
	}
	model, _, events, _ = read("Looks fine to me.", true)
	if len(model.Requests()) != 1 || warn(events, proto.VerdictMet) != nil {
		t.Errorf("a reply with no verdict was acted on")
	}
}

// reasoningOverseer plays an overseer on a model that thinks before it
// answers: the thinking is thought tokens, counted against the request's
// output limit as a server counts it. A request whose limit is smaller than
// the thinking ends there with no answer; a larger one answers with reply.
func reasoningOverseer(t *testing.T, thought int, reply string) *scriptedmodel.Server {
	t.Helper()
	think := strings.Repeat("thinking it over. ", 8)
	return scriptedmodel.New(t, scriptedmodel.Repeat(8, scriptedmodel.Chosen(func(r scriptedmodel.Request) scriptedmodel.Step {
		if r.MaxTokens < thought {
			return scriptedmodel.Cut("").WithReasoning(think).WithUsage(scriptedmodel.Usage{Input: 300, Output: r.MaxTokens})
		}
		return scriptedmodel.Text(reply).WithReasoning(think).WithUsage(scriptedmodel.Usage{Input: 300, Output: thought + 40})
	}))...)
}

// roomy is a configuration edit that lets the overseer's model write as much
// as a reasoning model needs.
func roomy(over *scriptedmodel.Server, extra map[string]any) func(map[string]any) {
	on := overseerOn(over, extra)
	return func(c map[string]any) {
		on(c)
		c["overseer"].(map[string]any)["model"].(map[string]any)["maxOutputTokens"] = 32768
	}
}

func failedWarnings(events []proto.Event, reason string) (n int) {
	for _, ev := range events {
		if ev.Type == proto.TypeWarning && ev.Code == proto.WarnOverseerFailed && ev.Reason == reason {
			n++
		}
	}
	return n
}

func TestAnOverseerThatReasonsHasRoomToThinkAndAnswer(t *testing.T) {
	// The thinking alone is more than the answer's own allowance.
	over := reasoningOverseer(t, 1500, stalledLedger)
	small := scriptedmodel.Usage{Input: 100, Output: 10}
	steps := []scriptedmodel.Step{}
	for i := 1; i <= 6; i++ {
		steps = append(steps, asks(fmt.Sprintf("c%d", i), "fs_read", fmt.Sprintf(`{"path":"f%d.txt"}`, i)).WithUsage(small))
	}
	steps = append(steps, scriptedmodel.Text("Done.").WithUsage(small))
	model := scriptedmodel.New(t, steps...)
	code, events, stderr := run(t, model, newGateway(t, "fs_read"), runOpts{
		dir: t.TempDir(), task: "Read the files.", configEdit: roomy(over, map[string]any{"checkEvery": 2}),
	})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if n := failedWarnings(events, proto.OccasionCheck); n != 0 {
		t.Errorf("%d checks failed on the output limit", n)
	}
	for i, r := range over.Requests() {
		// Bounded: the room is a fixed amount beyond the answer's.
		if r.MaxTokens != proto.OverseerGuidanceTokens+proto.OverseerReasoningTokens {
			t.Errorf("check %d asked for %d tokens", i+1, r.MaxTokens)
		}
	}
}

func TestAnOverseersReadingThatRunsToTheLimitIsAskedOnceMoreWithMoreRoom(t *testing.T) {
	read := func(thought int) (*scriptedmodel.Server, []proto.Event, int) {
		over := reasoningOverseer(t, thought, "NOT YET\nYou did not read b.txt, which the task names.")
		model := scriptedmodel.New(t, scriptedmodel.Text("It holds A."), scriptedmodel.Text("It holds A and B."))
		code, events, stderr := run(t, model, newGateway(t, "fs_read"), runOpts{
			configEdit: roomy(over, nil),
			answers:    []proto.Command{{Type: proto.CmdAccept, Reading: true}, {Type: proto.CmdAccept}},
		})
		if code != harness.ExitAnswered {
			t.Fatalf("exit %d, stderr: %s", code, stderr)
		}
		return over, events, len(model.Requests())
	}

	// Thinking past the first limit: the second request answers.
	over, events, asked := read(proto.OverseerGuidanceTokens + proto.OverseerReasoningTokens + 500)
	reqs := over.Requests()
	if len(reqs) != 2 || reqs[1].MaxTokens != 2*reqs[0].MaxTokens {
		t.Fatalf("the overseer was asked %d times", len(reqs))
	}
	if failedWarnings(events, proto.OccasionEnding) != 0 || asked != 2 {
		t.Errorf("the reading was lost: %d failed, the run asked %d times", failedWarnings(events, proto.OccasionEnding), asked)
	}

	// Thinking with no end: one more request, then the reading is given up,
	// so the cost stays at two requests.
	over, events, asked = read(1 << 20)
	if n := len(over.Requests()); n != 2 {
		t.Errorf("the overseer was asked %d times, want 2", n)
	}
	if failedWarnings(events, proto.OccasionEnding) != 1 || asked != 1 {
		t.Errorf("%d failed warnings, the run asked %d times", failedWarnings(events, proto.OccasionEnding), asked)
	}
}

func TestAnOverseersCacheReadsAreCountedAndPricedAtTheCacheRate(t *testing.T) {
	over := scriptedmodel.New(t, scriptedmodel.Repeat(4, scriptedmodel.Text(stalledLedger).WithUsage(scriptedmodel.Usage{Input: 200, CacheRead: 5000, CacheWrite: 100, Output: 40}))...)
	small := scriptedmodel.Usage{Input: 100, CacheRead: 900, Output: 10}
	steps := []scriptedmodel.Step{}
	for i := 1; i <= 6; i++ {
		steps = append(steps, asks(fmt.Sprintf("c%d", i), "fs_read", fmt.Sprintf(`{"path":"f%d.txt"}`, i)).WithUsage(small))
	}
	model := scriptedmodel.New(t, append(steps, scriptedmodel.Text("Done.").WithUsage(small))...)
	prices := map[string]any{"input": 10.0, "cacheRead": 1.0, "cacheWrite": 12.5, "output": 50.0}
	code, events, stderr := run(t, model, newGateway(t, "fs_read"), runOpts{
		dir: t.TempDir(), task: "Read the files.",
		configEdit: both(overseerOn(over, map[string]any{"checkEvery": 2}), func(c map[string]any) {
			c["overseer"].(map[string]any)["model"].(map[string]any)["prices"] = prices
		}),
	})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	for _, ev := range events {
		if ev.Type != proto.TypeUsage || ev.Usage == nil || ev.Usage.Role != proto.RoleOverseer {
			continue
		}
		u := ev.Usage
		if u.Input != 200 || u.CacheRead != 5000 || u.CacheWrite != 100 || !u.CacheReported {
			t.Errorf("the overseer's counts: %+v", u)
		}
		// Each kind of input at its own price, per million tokens.
		want := (200*10.0 + 5000*1.0 + 100*12.5 + 40*50.0) / 1e6
		if math.Abs(u.RoleCostUSD-want) > 1e-9 {
			t.Errorf("the overseer's request cost $%v, want $%v", u.RoleCostUSD, want)
		}
		return
	}
	t.Errorf("no overseer request in %s", types(events))
}
