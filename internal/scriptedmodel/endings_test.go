package scriptedmodel

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// apis is each wire API with a request that asks it for a stream and one
// that asks for a whole reply.
var apis = []struct {
	api                       API
	path, wholePath           string
	streamBody, wholeBody     string
	endEvent, endData, endKey string
}{
	{api: Anthropic, path: anthropicPath, wholePath: anthropicPath,
		streamBody: `{"model":"m","stream":true,"messages":[]}`, wholeBody: `{"model":"m","messages":[]}`, endEvent: "message_stop"},
	{api: ChatCompletions, path: chatPath, wholePath: chatPath,
		streamBody: `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[]}`, wholeBody: `{"model":"m","messages":[]}`, endData: "[DONE]"},
	{api: Responses, path: responsesPath, wholePath: responsesPath,
		streamBody: `{"model":"m","stream":true,"input":[]}`, wholeBody: `{"model":"m","input":[]}`, endEvent: "response.completed"},
	{api: Gemini, path: geminiPath, wholePath: "/v1beta/models/gemini-x:generateContent",
		streamBody: `{"contents":[]}`, wholeBody: `{"contents":[]}`, endKey: "finishReason"},
}

// objects is a stream's events as JSON objects, with the count of those
// whose data is no JSON object.
func objects(evs []event) (objs []map[string]any, other int) {
	for _, e := range evs {
		var m map[string]any
		if json.Unmarshal([]byte(e.data), &m) != nil || m == nil {
			other++
			continue
		}
		objs = append(objs, m)
	}
	return objs, other
}

// at walks nested objects and lists by key and index.
func at(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			l, _ := v.([]any)
			if k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

// whole posts a request that asks for no stream and decodes the reply.
func whole(t *testing.T, s *Server, path, body string) map[string]any {
	t.Helper()
	resp := post(t, context.Background(), s.URL()+path, body)
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if resp.StatusCode != 200 || json.Unmarshal(raw, &m) != nil {
		t.Fatalf("a whole reply: status %d, %s", resp.StatusCode, raw)
	}
	return m
}

// ended reports whether a stream reached the end its API gives a reply.
func ended(a int, evs []event) bool {
	for _, e := range evs {
		if apis[a].endEvent != "" && e.name == apis[a].endEvent || apis[a].endData != "" && e.data == apis[a].endData ||
			apis[a].endKey != "" && strings.Contains(e.data, `"`+apis[a].endKey+`"`) {
			return true
		}
	}
	return false
}

// wholeText is the text of a reply that was not streamed, whatever the API.
func wholeText(m map[string]any) string {
	var b strings.Builder
	add := func(v any) {
		if s, ok := v.(string); ok {
			b.WriteString(s)
		}
	}
	add(at(m, "content", 0, "text"))               // Anthropic
	add(at(m, "choices", 0, "message", "content")) // Chat Completions
	add(at(m, "output", 0, "content", 0, "text"))  // Responses
	parts, _ := at(m, "candidates", 0, "content", "parts").([]any)
	for _, p := range parts { // Gemini
		add(at(p, "text"))
	}
	return b.String()
}

// streamed is the text a stream's events add up to, whatever the API.
func streamed(objs []map[string]any) string {
	var b strings.Builder
	for _, o := range objs {
		for _, path := range [][]any{
			{"delta", "text"},                                // Anthropic
			{"choices", 0, "delta", "content"},               // Chat Completions
			{"candidates", 0, "content", "parts", 0, "text"}, // Gemini
		} {
			if s, ok := at(o, path...).(string); ok {
				b.WriteString(s)
			}
		}
		if o["type"] == "response.output_text.delta" {
			s, _ := o["delta"].(string)
			b.WriteString(s)
		}
	}
	return b.String()
}

func TestARefusalAsEachAPISendsIt(t *testing.T) {
	const words = "I can't help with that."
	for i, a := range apis {
		t.Run(a.api.String(), func(t *testing.T) {
			s := New(t, Refused(words).WithUsage(Usage{Input: 40, Output: 9}), Refused(words))
			_, evs := stream(t, s, a.path, a.streamBody)
			objs, other := objects(evs)
			if !ended(i, evs) && a.api != Gemini {
				t.Errorf("the stream did not reach its end: %+v", evs)
			}
			if got := streamed(objs); got != "" {
				t.Errorf("a refusal sent text of the answer: %q", got)
			}
			var refusal strings.Builder
			var stop, block, blockWords, item any
			for _, o := range objs {
				if r, ok := at(o, "choices", 0, "delta", "refusal").(string); ok {
					refusal.WriteString(r)
				}
				if o["type"] == "response.refusal.delta" {
					r, _ := o["delta"].(string)
					refusal.WriteString(r)
				}
				if v := at(o, "delta", "stop_reason"); v != nil {
					stop = v
				}
				if v := at(o, "choices", 0, "finish_reason"); v != nil {
					stop = v
				}
				if v := at(o, "promptFeedback", "blockReason"); v != nil {
					block, blockWords = v, at(o, "promptFeedback", "blockReasonMessage")
					if o["candidates"] != nil {
						t.Errorf("a blocked prompt has candidates: %v", o)
					}
				}
				if o["type"] == "response.completed" {
					item = at(o, "response", "output", 0, "content", 0)
				}
			}
			switch a.api {
			case Anthropic:
				if stop != "refusal" {
					t.Errorf("stop reason %v, want refusal", stop)
				}
			case ChatCompletions:
				if refusal.String() != words || stop != "stop" || other != 1 {
					t.Errorf("refusal %q, finish %v, %d events that are no object (want [DONE] alone)", refusal.String(), stop, other)
				}
			case Responses:
				if refusal.String() != words || at(item, "type") != "refusal" || at(item, "refusal") != words {
					t.Errorf("refusal %q, the finished item's content %v", refusal.String(), item)
				}
			case Gemini:
				if block == nil || blockWords != words {
					t.Errorf("block reason %v, message %v", block, blockWords)
				}
			}

			m := whole(t, s, a.wholePath, a.wholeBody)
			var ok bool
			switch a.api {
			case Anthropic:
				content, _ := m["content"].([]any)
				ok = m["stop_reason"] == "refusal" && len(content) == 0
			case ChatCompletions:
				ok = at(m, "choices", 0, "message", "refusal") == words && at(m, "choices", 0, "message", "content") == nil
			case Responses:
				ok = at(m, "output", 0, "content", 0, "refusal") == words
			case Gemini:
				ok = at(m, "promptFeedback", "blockReason") != nil && m["candidates"] == nil
			}
			if !ok {
				t.Errorf("the whole reply: %v", m)
			}
		})
	}
}

// stops plays one streamed and one whole reply of s to the API at index a
// of apis. streamText is the text the stream held, inStream the word the
// stream gave for why the reply ended, nil when it gave none, and inWhole
// the word the whole reply gave.
func stops(t *testing.T, a int, s *Server) (streamText string, inStream, inWhole any) {
	t.Helper()
	_, evs := stream(t, s, apis[a].path, apis[a].streamBody)
	objs, _ := objects(evs)
	for _, o := range objs {
		for _, path := range [][]any{
			{"delta", "stop_reason"}, {"choices", 0, "finish_reason"}, {"candidates", 0, "finishReason"},
			{"response", "incomplete_details", "reason"},
		} {
			if v := at(o, path...); v != nil {
				inStream = v
			}
		}
		if apis[a].api == Responses && o["type"] == "response.completed" {
			t.Error("a reply the server ended early was sent as completed")
		}
	}
	m := whole(t, s, apis[a].wholePath, apis[a].wholeBody)
	switch apis[a].api {
	case Anthropic:
		inWhole = m["stop_reason"]
	case ChatCompletions:
		inWhole = at(m, "choices", 0, "finish_reason")
	case Responses:
		inWhole = at(m, "incomplete_details", "reason")
	case Gemini:
		inWhole = at(m, "candidates", 0, "finishReason")
	}
	return streamed(objs), inStream, inWhole
}

func TestAnAnswerTheContentFilterEnded(t *testing.T) {
	// What each API names the ending, in a stream and in a whole reply.
	want := map[API]string{Anthropic: "refusal", ChatCompletions: "content_filter", Responses: "content_filter", Gemini: "SAFETY"}
	for i, a := range apis {
		t.Run(a.api.String(), func(t *testing.T) {
			s := New(t, Filtered("The first step is"), Filtered("The first step is"))
			text, inStream, inWhole := stops(t, i, s)
			if text != "The first step is" {
				t.Errorf("the text before the stop: %q", text)
			}
			if inStream != want[a.api] {
				t.Errorf("the stream ended as %v, want %s", inStream, want[a.api])
			}
			if inWhole != want[a.api] {
				t.Errorf("the whole reply ended as %v, want %s", inWhole, want[a.api])
			}
		})
	}
}

func TestAReplyEndedForAReasonOfTheServersOwn(t *testing.T) {
	for i, a := range apis {
		t.Run(a.api.String(), func(t *testing.T) {
			s := New(t, Text("Half an answer").EndedFor("a_reason_of_its_own"), Text("Half an answer").EndedFor("a_reason_of_its_own"))
			text, inStream, inWhole := stops(t, i, s)
			if text != "Half an answer" {
				t.Errorf("the text before the stop: %q", text)
			}
			if inStream != "a_reason_of_its_own" || inWhole != "a_reason_of_its_own" {
				t.Errorf("the reply ended as %v in a stream and %v whole, want the reason the script gave", inStream, inWhole)
			}
		})
	}
}

func TestAnOverloadReportedInsideAStream(t *testing.T) {
	for i, a := range apis {
		t.Run(a.api.String(), func(t *testing.T) {
			s := New(t, Overloaded("Working on it"))
			resp, evs := stream(t, s, a.path, a.streamBody)
			if resp.StatusCode != 200 {
				t.Fatalf("status %d: the failure is reported in a stream that began", resp.StatusCode)
			}
			objs, _ := objects(evs)
			if got := streamed(objs); got == "" || !strings.HasPrefix("Working on it", got) {
				t.Errorf("the text before the failure: %q", got)
			}
			if ended(i, evs) {
				t.Errorf("an overloaded stream reached a reply's end: %+v", evs)
			}
			lastObj := objs[len(objs)-1]
			var words string
			switch a.api {
			case Anthropic:
				if evs[len(evs)-1].name != "error" || at(lastObj, "error", "type") != "overloaded_error" {
					t.Errorf("the last event: %+v", evs[len(evs)-1])
				}
				words, _ = at(lastObj, "error", "message").(string)
			case Responses:
				if evs[len(evs)-1].name != "error" || lastObj["type"] != "error" {
					t.Errorf("the last event: %+v", evs[len(evs)-1])
				}
				words, _ = lastObj["message"].(string)
			case Gemini:
				if at(lastObj, "error", "status") != "UNAVAILABLE" {
					t.Errorf("the last chunk: %v", lastObj)
				}
				words, _ = at(lastObj, "error", "message").(string)
			default:
				words, _ = at(lastObj, "error", "message").(string)
			}
			if !strings.Contains(strings.ToLower(words), "overloaded") {
				t.Errorf("the failure's words: %q", words)
			}
		})
	}
}

func TestAnOverloadedServerRefusesARequestThatAsksForNoStream(t *testing.T) {
	for _, a := range apis {
		t.Run(a.api.String(), func(t *testing.T) {
			s := New(t, Overloaded("Working on it"))
			resp := post(t, context.Background(), s.URL()+a.wholePath, a.wholeBody)
			raw, _ := io.ReadAll(resp.Body)
			want := 503
			if a.api == Anthropic {
				want = 529
			}
			var m map[string]any
			if resp.StatusCode != want || json.Unmarshal(raw, &m) != nil || m["error"] == nil || strings.Contains(string(raw), "Working on it") {
				t.Errorf("status %d, want %d: %s", resp.StatusCode, want, raw)
			}
		})
	}
}

func TestAStreamThatHoldsWhatNoAPISends(t *testing.T) {
	for i, a := range apis {
		t.Run(a.api.String(), func(t *testing.T) {
			s := New(t, Text("Fine.").Garbled(), Text("Fine.").Garbled())
			_, evs := stream(t, s, a.path, a.streamBody)
			objs, other := objects(evs)
			var unknown bool
			for _, e := range evs {
				unknown = unknown || e.name == "x-not-in-the-api"
			}
			// Chat Completions ends with [DONE], which is no object either.
			wantOther := 1
			if a.api == ChatCompletions {
				wantOther = 2
			}
			if !unknown || other != wantOther {
				t.Errorf("an event of no known type: %v; %d events that are no JSON object, want %d", unknown, other, wantOther)
			}
			// A reader that passes over them reads the reply to its end.
			if got := streamed(objs); got != "Fine." || !ended(i, evs) {
				t.Errorf("read %q, ended %v", got, ended(i, evs))
			}
			// A reply that is not streamed has nowhere to hold them, and is
			// sent as it is.
			if got := wholeText(whole(t, s, a.wholePath, a.wholeBody)); got != "Fine." {
				t.Errorf("the whole reply's text: %q", got)
			}
		})
	}
}

func TestCallsWithoutIDs(t *testing.T) {
	step := func() Step {
		return ToolCalls(Call{Name: "fs_read", Arguments: `{"path":"a.txt"}`}, Call{ID: "given", Name: "fs_list", Arguments: `{}`}).WithoutCallIDs()
	}
	t.Run("chat-completions", func(t *testing.T) {
		s := New(t, step(), step())
		_, evs := stream(t, s, chatPath, `{"model":"m","stream":true,"messages":[]}`)
		for _, e := range evs {
			if strings.Contains(e.data, `"id":"call`) || strings.Contains(e.data, `"id":"given"`) {
				t.Errorf("a call carries an id: %s", e.data)
			}
		}
		got, done := readChat(t, evs)
		if !done || len(got.calls) != 2 || got.calls[0].Name != "fs_read" || got.calls[0].Arguments != `{"path":"a.txt"}` || got.calls[1].Name != "fs_list" || got.finish != "tool_calls" {
			t.Errorf("the calls: %+v, finish %q", got.calls, got.finish)
		}
		m := whole(t, s, chatPath, `{"model":"m","messages":[]}`)
		call, _ := at(m, "choices", 0, "message", "tool_calls", 1).(map[string]any)
		if _, has := call["id"]; has || at(call, "function", "name") != "fs_list" {
			t.Errorf("the whole reply's second call: %v", call)
		}
	})
	t.Run("gemini", func(t *testing.T) {
		// calls is the names of a reply's calls, and ids those that carry
		// an id, in a stream's chunks or in a whole reply's one candidate.
		calls := func(replies []map[string]any) (names, ids []any) {
			for _, o := range replies {
				parts, _ := at(o, "candidates", 0, "content", "parts").([]any)
				for _, p := range parts {
					if c := at(p, "functionCall"); c != nil {
						names = append(names, at(c, "name"))
						if id := at(c, "id"); id != nil {
							ids = append(ids, id)
						}
					}
				}
			}
			return names, ids
		}
		s := New(t, step(), step(), ToolCalls(Call{ID: "given", Name: "fs_list", Arguments: `{}`}))
		_, evs := stream(t, s, geminiPath, `{"contents":[]}`)
		objs, _ := objects(evs)
		if names, ids := calls(objs); len(names) != 2 || len(ids) != 0 {
			t.Errorf("a stream's calls %v carry the ids %v", names, ids)
		}
		m := whole(t, s, "/v1beta/models/gemini-x:generateContent", `{"contents":[]}`)
		if names, ids := calls([]map[string]any{m}); len(names) != 2 || len(ids) != 0 {
			t.Errorf("a whole reply's calls %v carry the ids %v", names, ids)
		}
		// Without the step's say-so, an id the script names is sent.
		_, evs = stream(t, s, geminiPath, `{"contents":[]}`)
		objs, _ = objects(evs)
		if _, ids := calls(objs); len(ids) != 1 || ids[0] != "given" {
			t.Errorf("the id the script named: %v", ids)
		}
	})
	// The other two APIs cannot leave an id out.
	for _, path := range []string{anthropicPath, responsesPath} {
		t.Run(path, func(t *testing.T) {
			rec := &recorder{TB: t}
			s := New(rec, step(), step())
			for i, body := range []string{`{"model":"m","stream":true,"messages":[],"input":[]}`, `{"model":"m","messages":[],"input":[]}`} {
				resp := post(t, context.Background(), s.URL()+path, body)
				if resp.StatusCode != 500 || len(rec.errors) != i+1 {
					t.Errorf("request %d: status %d, the test failed %d times; want 500 and %d", i+1, resp.StatusCode, len(rec.errors), i+1)
				}
			}
			for _, f := range rec.cleanups {
				f()
			}
		})
	}
}

func TestAStepThatPicksItsAnswerFromTheRequest(t *testing.T) {
	// The answer follows the path asked: the model's name on Gemini is in
	// the path, and in the body elsewhere.
	byStream := Chosen(func(r Request) Step {
		if r.Stream {
			return Text("A stream was asked for.")
		}
		return Text("A whole reply was asked for.")
	})
	for i, a := range apis {
		t.Run(a.api.String(), func(t *testing.T) {
			s := New(t, byStream, byStream)
			_, evs := stream(t, s, a.path, a.streamBody)
			objs, _ := objects(evs)
			if got := streamed(objs); got != "A stream was asked for." || !ended(i, evs) {
				t.Errorf("the stream: %q", got)
			}
			if got := wholeText(whole(t, s, a.wholePath, a.wholeBody)); got != "A whole reply was asked for." {
				t.Errorf("the whole reply: %q", got)
			}
			if s.Remaining() != 0 {
				t.Errorf("remaining %d, want 0", s.Remaining())
			}
		})
	}
	// The step is given the request as the server read it.
	seen := 0
	s := New(t, Chosen(func(r Request) Step {
		seen = len(r.Messages)
		return Text("Read.")
	}))
	stream(t, s, chatPath, `{"model":"m","stream":true,"messages":[{"role":"user","content":"one"},{"role":"user","content":"two"}]}`)
	if seen != 2 {
		t.Errorf("the step saw %d messages, want 2", seen)
	}
}

func TestReasoningInANamedMember(t *testing.T) {
	for _, field := range []string{"reasoning_content", "reasoning", "thinking"} {
		t.Run(field, func(t *testing.T) {
			s := New(t, Text("ok").WithReasoning("weighing it").ReasoningIn(field), Text("ok").WithReasoning("weighing it").ReasoningIn(field))
			m := whole(t, s, chatPath, `{"model":"m","messages":[]}`)
			if got := at(m, "choices", 0, "message", field); got != "weighing it" {
				t.Errorf("the whole reply's %s: %v", field, got)
			}
			_, evs := stream(t, s, chatPath, `{"model":"m","stream":true,"messages":[]}`)
			var joined strings.Builder
			for _, e := range evs {
				var o map[string]any
				if json.Unmarshal([]byte(e.data), &o) == nil {
					if v, ok := at(o, "choices", 0, "delta", field).(string); ok {
						joined.WriteString(v)
					}
				}
			}
			if joined.String() != "weighing it" {
				t.Errorf("the stream's %s: %q", field, joined.String())
			}
		})
	}
	t.Run("reasoning_details", func(t *testing.T) {
		s := New(t, Text("ok").WithReasoning("weighing it").ReasoningIn("reasoning_details"))
		m := whole(t, s, chatPath, `{"model":"m","messages":[]}`)
		if got := at(m, "choices", 0, "message", "reasoning_details", 0, "text"); got != "weighing it" {
			t.Errorf("the whole reply's reasoning_details: %v", at(m, "choices", 0, "message"))
		}
	})
}

func TestCallsWrittenAsText(t *testing.T) {
	s := New(t, ToolCalls(Call{Name: "note", Arguments: `{"word":"red"}`}).CallsAsText())
	m := whole(t, s, chatPath, `{"model":"m","messages":[]}`)
	msg, _ := at(m, "choices", 0, "message").(map[string]any)
	if _, has := msg["tool_calls"]; has {
		t.Errorf("the reply carries tool_calls: %v", msg)
	}
	if msg["content"] != `<tool_call>{"name":"note","arguments":{"word":"red"}}</tool_call>` || at(m, "choices", 0, "finish_reason") != "stop" {
		t.Errorf("the reply: %v, finish %v", msg, at(m, "choices", 0, "finish_reason"))
	}
}

func TestRecallReadsReasoningFromOneMemberAlone(t *testing.T) {
	conversation := func(member string) string {
		return `{"model":"m","messages":[{"role":"user","content":"go"},{"role":"assistant","content":"",` + member + `,"tool_calls":[{"id":"c1","type":"function","function":{"name":"note","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"noted"}]}`
	}
	s := New(t, Recall("reasoning"), Recall("reasoning"), Recall("reasoning_details"))
	if got := at(whole(t, s, chatPath, conversation(`"reasoning":"the word is plum"`)), "choices", 0, "message", "content"); got != "the word is plum" {
		t.Errorf("reasoning sent in the member it reads: %v", got)
	}
	if got := at(whole(t, s, chatPath, conversation(`"reasoning_content":"the word is plum"`)), "choices", 0, "message", "content"); got != "I do not know." {
		t.Errorf("reasoning sent in another member: %v", got)
	}
	if got := at(whole(t, s, chatPath, conversation(`"reasoning_details":[{"type":"reasoning.text","text":"the word is plum"}]`)), "choices", 0, "message", "content"); got != "the word is plum" {
		t.Errorf("reasoning sent as reasoning_details: %v", got)
	}
	for i, r := range s.Requests() {
		if m := r.Messages[1]; m.Reasoning != "the word is plum" {
			t.Errorf("request %d: the assistant message's reasoning read as %q from %q", i, m.Reasoning, m.ReasoningField)
		}
	}
}
