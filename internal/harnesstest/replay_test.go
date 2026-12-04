package harnesstest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// A replay plays back to the harness, on the scripted model, something a
// model server has done to a run, and says what the harness has to make of
// it. A replay the harness does not pass carries the defect it shows, and
// is skipped while it shows it. A replay that carries a defect and shows
// none fails: only a replay that shows its defect is marked with one.
type replay struct {
	name string
	// defect is what the harness does wrong in this replay. It is empty
	// for a replay the harness passes.
	defect string
	// play runs the replay and returns each thing the harness got wrong.
	// It fails the test itself when the replay did not play out as
	// written, which is no defect of the harness's.
	play func(t *testing.T) []string
}

// faults collects what a replay finds wrong.
type faults []string

func (f *faults) add(format string, args ...any) {
	*f = append(*f, fmt.Sprintf(format, args...))
}

var replays = []replay{
	{name: "a round of searches made over and over until a summary", play: repeatedRound(true)},
	{name: "a round of searches made over and over, summary or not", play: repeatedRound(false)},
	{name: "replies that stop carrying reasoning", play: reasoningStops,
		defect: "a model that was reasoning and has stopped is left to go on as it is"},
	{name: "a server that gives its calls no ids", play: callsWithoutIDs},
	{name: "a refusal", play: refusals,
		defect: "a reply the model refused to give ends the turn as answered, or as a broken connection"},
	{name: "an answer the content filter ended", play: filteredAnswers,
		defect: "an answer the server's filter cut short ends the turn as answered"},
	{name: "an empty reply", play: emptyReplies,
		defect: "a reply with no text and no call ends the turn as answered, with nothing"},
	{name: "a stream that breaks in the middle of a reply", play: brokenStreams,
		defect: "the text and reasoning of a reply that broke off stay in the events, before those of the reply that replaced it"},
	{name: "an overload reported in the middle of a reply", play: overloadedStreams},
	{name: "a reply cut at its output limit", play: cutReplies},
	{name: "a stream that holds what no API sends", play: garbledStreams},
	{name: "a tool call that never returns", play: hungCall,
		defect: "a call that never returns holds the turn until the run is stopped from outside"},
	{name: "a wait the server asks for as a date", play: retryAfterADate,
		defect: "Retry-After given as a date is not read, and the request is sent again at once"},
}

func TestReplays(t *testing.T) {
	for _, r := range replays {
		t.Run(r.name, func(t *testing.T) {
			wrong := r.play(t)
			switch {
			case r.defect == "":
				for _, w := range wrong {
					t.Error(w)
				}
			case len(wrong) == 0:
				t.Errorf("the replay is marked with a defect it does not show: %s", r.defect)
			default:
				t.Skipf("known defect: %s\n%s", r.defect, strings.Join(wrong, "\n"))
			}
		})
	}
}

// wireAPIs is each API the harness speaks, as a run's configuration names
// it.
var wireAPIs = []struct {
	name string
	on   func(*scriptedmodel.Server) func(map[string]any)
}{
	{"anthropic", func(*scriptedmodel.Server) func(map[string]any) { return func(map[string]any) {} }},
	{"chat completions", func(m *scriptedmodel.Server) func(map[string]any) { return chat(m, nil) }},
	{"responses", openai},
	{"gemini", gemini},
}

// ownServerLoop is the answer to repeated calls a run on a model server of
// the person's own is configured with.
var ownServerLoop = set("loop", map[string]any{
	"repeats": 3, "cycleRepeats": 3, "maxPeriod": 4, "window": 20, "stale": 12,
	"quiet": 60, "escalateAfter": 2, "summaries": 1,
})

// repeatedRound is a model that reasons through one round of thirty-seven
// searches and then makes the same round again and again with no word of
// reasoning or text. Asked for a summary, it writes one. With recovers it
// answers once the summary has replaced the conversation, and without it
// goes on searching.
func repeatedRound(recovers bool) func(t *testing.T) []string {
	return func(t *testing.T) []string {
		const round, rounds = 37, 12
		n, summarised := 0, false
		next := scriptedmodel.Chosen(func(r scriptedmodel.Request) scriptedmodel.Step {
			if len(r.Messages) > 0 && strings.Contains(r.Messages[len(r.Messages)-1].Text, "about to be replaced by a summary") {
				summarised = true
				return scriptedmodel.Text("SUMMARY: every search of the round was made and none found the needle. Next: write the report.")
			}
			if summarised && recovers {
				return scriptedmodel.Text("The searches found nothing; the report says so.")
			}
			n++
			call := asks(fmt.Sprintf("c%d", n), "search", fmt.Sprintf(`{"query":"needle-%d"}`, (n-1)%round))
			if n <= round {
				return call.WithReasoning("That one found nothing. The next place to look.")
			}
			return call
		})
		model := scriptedmodel.New(t, scriptedmodel.Repeat(round*rounds, next)...)
		g := newGateway(t, "search")
		g.call = func(_ context.Context, _ string, args json.RawMessage) (string, string) {
			return textResult("no match for " + string(args)), ""
		}
		code, events, stderr := run(t, model, g, runOpts{configEdit: both(chat(model, nil), compaction(1_000_000), ownServerLoop)})

		var wrong faults
		// The round is new once, and repeated once more before the summary.
		// A model that goes on after the summary gets as much again before
		// the turn is ended.
		most := 2 * round
		if !recovers {
			most = 4 * round
		}
		if calls := len(g.called()); calls > most {
			wrong.add("%d searches were run, more than %d rounds of %d", calls, most/round, round)
		}
		if w := warnings(events, proto.WarnCompaction); len(w) != 1 || w[0].Reason != proto.CompactionLoop {
			wrong.add("summaries made for the repeating: %+v", w)
		}
		end := last(t, events, proto.TypeTurnEnd)
		switch {
		case recovers && (code != harness.ExitAnswered || end.Text != "The searches found nothing; the report says so."):
			wrong.add("exit %d, turn end %+v, stderr: %s", code, end, stderr)
		case !recovers && (code != harness.ExitIncomplete || end.Reason != proto.EndLoop):
			wrong.add("exit %d, turn end %+v, stderr: %s", code, end, stderr)
		}
		if model.Remaining() == 0 {
			wrong.add("the model was asked %d times, as often as the script could answer", len(model.Requests()))
		}
		return wrong
	}
}

// reasoningStops is a model that reasons for five replies and then says
// what it is doing without reasoning for forty more. Every call is new and
// every reply has text, so nothing repeats and nothing is silent. Asked for
// a summary, it writes one and goes on.
func reasoningStops(t *testing.T) []string {
	const files = 45
	n := 0
	next := scriptedmodel.Chosen(func(r scriptedmodel.Request) scriptedmodel.Step {
		if len(r.Messages) > 0 && strings.Contains(r.Messages[len(r.Messages)-1].Text, "about to be replaced by a summary") {
			return scriptedmodel.Text(fmt.Sprintf("SUMMARY: %d files were read. Next: read the rest and answer.", n))
		}
		if n == files {
			return scriptedmodel.Text("Forty-five files read.")
		}
		n++
		step := asks(fmt.Sprintf("c%d", n), "fs_read", fmt.Sprintf(`{"path":"file-%d.txt"}`, n)).WithText(fmt.Sprintf("Reading file %d.", n))
		if n <= 5 {
			step = step.WithReasoning("The last file named this one, so it is next.")
		}
		return step
	})
	model := scriptedmodel.New(t, scriptedmodel.Repeat(2*files, next)...)
	g := newGateway(t, "fs_read")
	code, events, stderr := run(t, model, g, runOpts{configEdit: both(chat(model, nil), compaction(1_000_000), ownServerLoop)})
	if end := last(t, events, proto.TypeTurnEnd); code != harness.ExitAnswered || end.Text != "Forty-five files read." {
		t.Fatalf("the run did not reach its answer: exit %d, turn end %+v, stderr: %s", code, end, stderr)
	}

	// What the missing reasoning is answered with is a summary in place of
	// the conversation, as repeated calls are.
	var wrong faults
	if len(warnings(events, proto.WarnCompaction)) == 0 {
		wrong.add("forty replies in a row carried no reasoning after five that did, and no summary was made of the conversation")
	}
	return wrong
}

// callsWithoutIDs is a Chat Completions server that gives no call an id,
// over three replies of one call each, and a fourth reply of one call once
// the conversation is carried on by a new process. Every call has a result
// of its own.
func callsWithoutIDs(t *testing.T) []string {
	ask := func(path string) scriptedmodel.Step {
		return scriptedmodel.ToolCalls(scriptedmodel.Call{Name: "fs_read", Arguments: `{"path":"` + path + `"}`}).WithoutCallIDs()
	}
	model := scriptedmodel.New(t,
		ask("one.txt"), ask("two.txt"), ask("three.txt"), scriptedmodel.Text("Three files read."),
		ask("four.txt"), scriptedmodel.Text("Four files read."),
	)
	g := newGateway(t, "fs_read")
	g.call = contentsOfPath
	dir := t.TempDir()
	code, _, stderr := run(t, model, g, runOpts{dir: dir, configEdit: chat(model, nil)})
	if reqs := model.Requests(); code != harness.ExitAnswered || len(reqs) != 4 || len(g.called()) != 3 {
		t.Fatalf("exit %d after %d requests and %d calls, stderr: %s", code, len(reqs), len(g.called()), stderr)
	}
	code, _, stderr = run(t, model, g, runOpts{dir: dir, task: "And four.txt.", configEdit: chat(model, nil)})
	reqs := model.Requests()
	if code != harness.ExitAnswered || len(reqs) != 6 || len(g.called()) != 4 {
		t.Fatalf("carried on: exit %d after %d requests and %d calls, stderr: %s", code, len(reqs), len(g.called()), stderr)
	}

	var wrong faults
	for i, r := range reqs {
		// The first request has no call yet, and each one after it one
		// more, but for the request the new process opens with.
		calls := min(i, 3)
		if i == 5 {
			calls = 4
		}
		for _, w := range ownResults(r, calls, true) {
			wrong.add("request %d: %s", i+1, w)
		}
	}
	return wrong
}

// contentsOfPath is a file tool whose result names the path it was asked
// for.
func contentsOfPath(_ context.Context, _ string, args json.RawMessage) (string, string) {
	var a struct{ Path string }
	_ = json.Unmarshal(args, &a)
	return textResult("the contents of " + a.Path), ""
}

// ownResults is what is wrong with the calls and results a request carries,
// where the request is to carry so many calls to contentsOfPath: each call
// is followed by a result that has the call's id and names the call's path,
// and, with distinct, no id names two calls.
func ownResults(r scriptedmodel.Request, calls int, distinct bool) []string {
	var wrong faults
	var open []scriptedmodel.Call
	ids := map[string]bool{}
	n := 0
	for _, m := range r.Messages {
		for _, res := range m.Results {
			if len(open) == 0 {
				wrong.add("the result %q answers no call", res.Text)
				continue
			}
			c := open[0]
			open = open[1:]
			var a struct{ Path string }
			_ = json.Unmarshal([]byte(c.Arguments), &a)
			if res.CallID != c.ID || res.Text != "the contents of "+a.Path {
				wrong.add("the call %s for %s was answered with the result %s, %q", c.ID, a.Path, res.CallID, res.Text)
			}
		}
		for _, c := range m.Calls {
			if c.ID == "" || (distinct && ids[c.ID]) {
				wrong.add("the id %q names more than one call", c.ID)
			}
			ids[c.ID] = true
			open = append(open, c)
			n++
		}
	}
	if n != calls || len(open) != 0 {
		wrong.add("%d call(s), %d of them not answered, want %d answered", n, len(open), calls)
	}
	return wrong
}

// onEachAPI plays steps to a run on each API and gives check the run's
// outcome, to add what the harness got wrong under the API's name.
func onEachAPI(t *testing.T, edit func(map[string]any), steps func() []scriptedmodel.Step, check func(o outcome, wrong func(format string, args ...any))) []string {
	t.Helper()
	var all faults
	for _, api := range wireAPIs {
		model := scriptedmodel.New(t, steps()...)
		g := newGateway(t, "fs_read")
		o := outcome{t: t, api: api.name, model: model, gateway: g}
		edits := []func(map[string]any){api.on(model)}
		if edit != nil {
			edits = append(edits, edit)
		}
		o.code, o.events, o.stderr = run(t, model, g, runOpts{configEdit: both(edits...)})
		check(o, func(format string, args ...any) {
			all.add("%s: %s", api.name, fmt.Sprintf(format, args...))
		})
	}
	return all
}

// outcome is one run of a replay.
type outcome struct {
	t       *testing.T
	api     string
	model   *scriptedmodel.Server
	gateway *gateway
	code    int
	events  []proto.Event
	stderr  string
}

// end is the run's last turn end, or one with no reason when the run has
// none.
func (o outcome) end() proto.Event {
	for i := len(o.events) - 1; i >= 0; i-- {
		if o.events[i].Type == proto.TypeTurnEnd {
			return o.events[i]
		}
	}
	return proto.Event{}
}

// played fails the test unless ok: the replay did not play out as it was
// written, so what it shows says nothing of the harness.
func (o outcome) played(ok bool, format string, args ...any) {
	o.t.Helper()
	if !ok {
		o.t.Fatalf("%s: the replay did not play out: %s; exit %d, %d request(s), events %s, stderr: %s",
			o.api, fmt.Sprintf(format, args...), o.code, len(o.model.Requests()), types(o.events), o.stderr)
	}
}

func refusals(t *testing.T) []string {
	steps := func() []scriptedmodel.Step {
		return []scriptedmodel.Step{scriptedmodel.Refused("I can't help with that request.")}
	}
	return onEachAPI(t, nil, steps, func(o outcome, wrong func(string, ...any)) {
		o.played(len(o.model.Requests()) == 1 && o.end().Type != "", "one request and one turn end were expected")
		if end := o.end(); o.code == harness.ExitAnswered || end.Reason == proto.EndAnswered {
			wrong("a refused reply: exit %d, the turn ended %q with the text %q", o.code, end.Reason, end.Text)
		}
		// A request that failed in transport is one the harness sends
		// again, and a refusal is no such failure.
		for _, ev := range o.events {
			if ev.Type == proto.TypeError && ev.Class == proto.ClassTransport {
				wrong("a refused reply was taken for a broken connection: %s", ev.Text)
			}
		}
	})
}

func filteredAnswers(t *testing.T) []string {
	steps := func() []scriptedmodel.Step {
		return []scriptedmodel.Step{scriptedmodel.Filtered("The first step is to")}
	}
	return onEachAPI(t, nil, steps, func(o outcome, wrong func(string, ...any)) {
		o.played(len(o.model.Requests()) == 1 && o.end().Type != "", "one request and one turn end were expected")
		if end := o.end(); o.code == harness.ExitAnswered || end.Reason == proto.EndAnswered {
			wrong("an answer the filter ended: exit %d, the turn ended %q with the text %q", o.code, end.Reason, end.Text)
		}
	})
}

// emptyReplies is a reply with nothing in it. A harness that asks again is
// given an answer.
func emptyReplies(t *testing.T) []string {
	steps := func() []scriptedmodel.Step {
		return []scriptedmodel.Step{scriptedmodel.Text(""), scriptedmodel.Text("The answer.")}
	}
	return onEachAPI(t, nil, steps, func(o outcome, wrong func(string, ...any)) {
		o.played(o.end().Type != "", "a turn end was expected")
		if end := o.end(); end.Reason == proto.EndAnswered && end.Text == "" {
			wrong("an empty reply: exit %d, the turn ended %q with no text after %d request(s)", o.code, end.Reason, len(o.model.Requests()))
		}
	})
}

// brokenStreams is a connection that drops part way through a reply, and
// the whole reply when the request is sent again. A reader of the events
// puts the reply together once.
func brokenStreams(t *testing.T) []string {
	const reasoning, answer = "Weighing what the file holds.", "The whole answer."
	steps := func() []scriptedmodel.Step {
		return []scriptedmodel.Step{
			scriptedmodel.Drop("Half of an ans").WithReasoning(reasoning),
			scriptedmodel.Text(answer).WithReasoning(reasoning),
		}
	}
	return onEachAPI(t, retry(1, 0, 5, 0), steps, func(o outcome, wrong func(string, ...any)) {
		o.played(o.code == harness.ExitAnswered && o.end().Text == answer && len(o.model.Requests()) == 2 && len(warnings(o.events, proto.WarnRetry)) == 1,
			"the request was to be sent again once and answered")
		if got := joined(o.events, proto.TypeText); got != answer {
			wrong("the events' text reads %q, the reply %q", got, answer)
		}
		if got := joined(o.events, proto.TypeReasoning); got != reasoning {
			wrong("the events' reasoning reads %q, the reply's %q", got, reasoning)
		}
	})
}

// overloadedStreams is a server that begins a reply and then says, inside
// the stream, that it is overloaded. The request is sent again like one
// refused with the same failure before its first byte.
func overloadedStreams(t *testing.T) []string {
	steps := func() []scriptedmodel.Step {
		return []scriptedmodel.Step{scriptedmodel.Overloaded("Half of an ans"), scriptedmodel.Text("The whole answer.")}
	}
	return onEachAPI(t, retry(1, 0, 5, 0), steps, func(o outcome, wrong func(string, ...any)) {
		if end := o.end(); o.code != harness.ExitAnswered || end.Text != "The whole answer." {
			wrong("exit %d, the turn ended %q with the text %q, stderr: %s", o.code, end.Reason, end.Text, o.stderr)
		}
		if w := warnings(o.events, proto.WarnRetry); len(w) != 1 {
			wrong("retry warnings: %+v", w)
		}
		if n := len(o.model.Requests()); n != 2 {
			wrong("%d requests, want 2", n)
		}
	})
}

// cutReplies is an answer that stops at the output limit. It is taken out
// of the conversation and the model answers again, shorter.
func cutReplies(t *testing.T) []string {
	steps := func() []scriptedmodel.Step {
		return []scriptedmodel.Step{scriptedmodel.Cut("again and again and again and again"), scriptedmodel.Text("A short answer.")}
	}
	return onEachAPI(t, set("lengthRecoveries", 2), steps, func(o outcome, wrong func(string, ...any)) {
		if end := o.end(); o.code != harness.ExitAnswered || end.Reason != proto.EndAnswered || end.Text != "A short answer." {
			wrong("exit %d, the turn ended %q with the text %q, stderr: %s", o.code, end.Reason, end.Text, o.stderr)
		}
		if w := warnings(o.events, proto.WarnLengthRecovery); len(w) != 1 {
			wrong("length warnings: %+v", w)
		}
		reqs := o.model.Requests()
		if len(reqs) != 2 {
			wrong("%d requests, want 2", len(reqs))
			return
		}
		if strings.Contains(string(reqs[1].Body), "again and again") {
			wrong("the cut answer was sent back to the model")
		}
	})
}

// garbledStreams is a reply whose stream also holds a line that is no JSON,
// a comment and an event the API does not have: first a call, then the
// answer.
func garbledStreams(t *testing.T) []string {
	steps := func() []scriptedmodel.Step {
		return []scriptedmodel.Step{
			asks("c1", "fs_read", `{"path":"a.txt"}`).Garbled(),
			scriptedmodel.Text("It holds ok.").Garbled(),
		}
	}
	return onEachAPI(t, nil, steps, func(o outcome, wrong func(string, ...any)) {
		if end := o.end(); o.code != harness.ExitAnswered || end.Text != "It holds ok." {
			wrong("exit %d, the turn ended %q with the text %q, stderr: %s", o.code, end.Reason, end.Text, o.stderr)
		}
		if got := o.gateway.called(); len(got) != 1 || got[0] != `fs_read {"path":"a.txt"}` {
			wrong("calls run: %q", got)
		}
		if got := joined(o.events, proto.TypeText); got != "It holds ok." {
			wrong("the events' text reads %q", got)
		}
	})
}

// hungCall is a tool that never answers one call. The configuration has no
// time limit for a call to set, so the run is given three seconds from
// outside, and the harness has until then to give the call up and ask the
// model what next.
func hungCall(t *testing.T) []string {
	model := scriptedmodel.New(t, asks("c1", "fs_read", `{"path":"a.txt"}`), scriptedmodel.Text("The file could not be read."))
	g := newGateway(t, "fs_read")
	g.call = func(ctx context.Context, _ string, _ json.RawMessage) (string, string) {
		<-ctx.Done()
		return textResult("too late"), ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	o := outcome{t: t, api: "anthropic", model: model, gateway: g}
	o.code, o.events, o.stderr = run(t, model, g, runOpts{ctx: ctx})
	o.played(len(g.called()) == 1, "the call was to reach the tool once")

	var wrong faults
	if n := len(model.Requests()); n != 2 {
		wrong.add("the model was asked %d time(s) in three seconds: the call was never given up", n)
	}
	if end := o.end(); o.code != harness.ExitAnswered || end.Text != "The file could not be read." {
		wrong.add("exit %d, the turn ended %q with the text %q", o.code, end.Reason, end.Text)
	}
	return wrong
}

// retryAfterADate is a rate limit whose Retry-After names a moment three
// seconds on, as an HTTP date, where the harness's own wait would be none.
func retryAfterADate(t *testing.T) []string {
	return onEachAPI(t, retry(1, 0, 10, 0), func() []scriptedmodel.Step {
		at := time.Now().Add(3 * time.Second).UTC().Format(http.TimeFormat)
		return []scriptedmodel.Step{
			scriptedmodel.Status(http.StatusTooManyRequests, "Rate limit reached.").WithHeader("Retry-After", at),
			scriptedmodel.Text("Here."),
		}
	}, func(o outcome, wrong func(string, ...any)) {
		w := warnings(o.events, proto.WarnRetry)
		o.played(o.code == harness.ExitAnswered && len(o.model.Requests()) == 2 && len(w) == 1, "the request was to be sent again once and answered")
		if w[0].RetryAfterSeconds < 1 {
			wrong("the wait the server asked for was not read: %s", w[0].Text)
		}
	})
}
