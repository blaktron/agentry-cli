package scriptedmodel

import (
	"fmt"
	"net/http"
)

// The endings below are written from each API's published reference. None
// was captured from a running server, so a client that reads them is shown
// to read what the reference describes.

// Refused is a reply in which the model declines to answer. Chat
// Completions and the Responses API carry words in the reply's refusal
// member, apart from its text. The Anthropic API ends the reply with the
// stop reason refusal and carries no words. The Gemini API answers with no
// candidate and a block reason, and words as the block reason's message.
func Refused(words string) Step { return Step{kind: kindRefusal, text: words} }

// Filtered is a reply the server's own content filter ended, after text
// had arrived: Chat Completions ends it with the finish reason
// content_filter, the Responses API as incomplete for content_filter and
// the Gemini API with the finish reason SAFETY. The Anthropic API has one
// ending for a filter and a refusal, the stop reason refusal.
func Filtered(text string) Step { return Step{kind: kindReply, text: text, filtered: true} }

// InCategory names the area of its policy the server gives for a refusal
// or a filtered reply: the Anthropic API's stop_details category, and on
// the Gemini API a safety rating that blocked it in that harm category
// (HARM_CATEGORY_…), with the block or finish reason SAFETY. The other
// APIs name none, and leave it out.
func (s Step) InCategory(category string) Step { s.category = category; return s }

// Fallback is a model's decline of a request that the server sent on to
// another model, which answered: what the Anthropic API reports with a
// fallback block and the count of each attempt.
type Fallback struct {
	// Category is the area of its policy the server names for the
	// decline; empty names none.
	Category string
	// Declined is the declined attempt's token count.
	Declined Usage
	// Partial and Reasoning are what the declining model wrote before it
	// declined: text the answering model carries on from, and reasoning
	// that is the declining model's alone. Both empty, it declined before
	// it wrote anything.
	Partial, Reasoning string
}

// FellBack makes the reply the answer of the model the step names (Model),
// or claude-opus-4-8, after the model asked declined the request and the
// server sent it on: a stream on the Anthropic API alone.
func (s Step) FellBack(f Fallback) Step { s.fallback = &f; return s }

// EndedFor ends a reply for a reason of the server's own, which is sent as
// the API's word for why a reply ended: the Anthropic stop reason, the
// finish reason of Chat Completions and of the Gemini API, and the reason a
// reply of the Responses API is incomplete. The reply's text and calls are
// sent whole before it.
func (s Step) EndedFor(reason string) Step { s.stop = reason; return s }

// Overloaded starts a stream, sends text, and then reports in the stream
// that the server is overloaded, as each API does once it has answered 200.
// A request that asks for no stream has no reply to break off: it is
// refused with the status the API gives an overloaded server.
func Overloaded(text string) Step { return Step{kind: kindOverload, text: text} }

// overloadedWhole is the refusal an overloaded server gives a request that
// asked for no stream.
func (s Step) overloadedWhole(api API) Step {
	whole := Status(http.StatusServiceUnavailable, overloadedWords)
	if api == Anthropic {
		whole = Status(529, "Overloaded")
	}
	whole.header = s.header
	return whole
}

// Garbled puts into a reply's stream what no API sends: a data line that is
// not JSON, a comment line, and an event of a type the API does not have.
// The reply goes on to its end after them. A reply that is not streamed is
// sent as it is.
func (s Step) Garbled() Step { s.garbled = true; return s }

// WithoutCallIDs sends a reply's calls with no id, as some servers of
// Chat Completions do, whatever ids the script names. The Gemini API gives
// a call an id only when the script names one, and none with this. The
// Anthropic and Responses APIs cannot leave one out: there the step answers
// 500 and fails the test.
func (s Step) WithoutCallIDs() Step { s.noCallIDs = true; return s }

// ReasoningIn sends a Chat Completions reply's reasoning in the member
// field, as servers name it differently: reasoning_content, reasoning,
// thinking, or reasoning_details (a list of reasoning.text items). The other
// APIs have one place for reasoning and ignore it.
func (s Step) ReasoningIn(field string) Step { s.reasoningField = field; return s }

// CallsAsText writes a Chat Completions reply's calls into its text, each as
// <tool_call>{"name":…,"arguments":…}</tool_call>, and sends no
// tool_calls, as a server does whose tool-call parsing is off. The reply
// ends as text does.
func (s Step) CallsAsText() Step { s.callsAsText = true; return s }

// Recall is a Chat Completions server whose chat template reads an earlier
// reply's reasoning from the member field alone: the reply is the text of
// the reasoning the conversation's last assistant message carried there.
// Reasoning sent in any other member is dropped, as a template drops what it
// does not read, and the reply then says it does not know.
func Recall(field string) Step {
	return Chosen(func(r Request) Step {
		for i := len(r.Messages) - 1; i >= 0; i-- {
			m := r.Messages[i]
			if m.Role != "assistant" {
				continue
			}
			if m.ReasoningField == field && m.Reasoning != "" {
				return Text(m.Reasoning)
			}
			break
		}
		return Text("I do not know.")
	})
}

// broken says the script breaks the reply's stream off part way.
func (s Step) broken() bool {
	return s.kind == kindStall || s.kind == kindDrop || s.kind == kindOverload
}

// breakOff ends a stream as a broken step ends it: it stalls, drops, or
// reports the server overloaded. It reports whether the step is such a one.
func (s Step) breakOff(x *exchange) bool {
	switch s.kind {
	case kindStall:
		x.hold()
	case kindDrop:
		x.drop()
	case kindOverload:
		s.overload(x)
	}
	return s.broken()
}

const overloadedWords = "The server is overloaded. Please try again later."

// overload is the failure a server reports inside a stream it has already
// begun.
func (s Step) overload(x *exchange) {
	switch x.req.API {
	case Anthropic:
		x.event("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
	case Responses:
		x.event("error", fmt.Sprintf(`{"type":"error","code":"server_is_overloaded","message":%s,"param":null}`, q(overloadedWords)))
	case Gemini:
		x.event("", fmt.Sprintf(`{"error":{"code":503,"message":%s,"status":"UNAVAILABLE"}}`, q(overloadedWords)))
	default:
		x.event("", fmt.Sprintf(`{"error":{"message":%s,"type":"server_error","param":null,"code":"overloaded"}}`, q(overloadedWords)))
	}
}

// garble writes what a client has to pass over.
func (s Step) garble(x *exchange) {
	if !s.garbled {
		return
	}
	x.line(": a comment line")
	x.line(`data: {"cut": "off in the midd`)
	x.line("")
	x.event("x-not-in-the-api", `{"type":"x-not-in-the-api","note":"no client knows this event"}`)
}

// unsupported answers a step the request's API has no form of, and fails
// the test.
func (x *exchange) unsupported(what string) {
	x.fail("scriptedmodel: the %s API has no %s", x.req.API, what)
	http.Error(x.w, "scriptedmodel: the script asks for what this API cannot send", http.StatusInternalServerError)
}

// playRefusal answers a request with the model's refusal.
func (s Step) playRefusal(x *exchange) {
	switch x.req.API {
	case Anthropic:
		s.refuseAnthropic(x)
	case Responses:
		s.refuseResponses(x)
	case Gemini:
		s.refuseGemini(x)
	default:
		s.refuseChat(x)
	}
}

func (s Step) refuseAnthropic(x *exchange) {
	id := fmt.Sprintf("msg_%d", x.n)
	usage := s.anthropicUsage()
	if !x.req.Stream {
		x.json(http.StatusOK, fmt.Sprintf(`{"id":%s,"type":"message","role":"assistant","model":%s,"content":[],"stop_reason":"refusal","stop_sequence":null,"stop_details":%s,"usage":%s}`,
			q(id), q(x.req.Model), s.stopDetails(), usage))
		return
	}
	x.sse()
	x.event("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":%s,"type":"message","role":"assistant","model":%s,"content":[],"stop_reason":null,"stop_sequence":null,"usage":%s}}`,
		q(id), q(x.req.Model), usage))
	s.garble(x)
	x.event("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null,"stop_details":%s},"usage":{"output_tokens":%d}}`, s.stopDetails(), s.usage.Output))
	x.event("message_stop", `{"type":"message_stop"}`)
}

func (s Step) refuseChat(x *exchange) {
	id := fmt.Sprintf("chatcmpl-%d", x.n)
	usage := s.chatUsage()
	if !x.req.Stream {
		x.json(http.StatusOK, fmt.Sprintf(`{"id":%s,"object":"chat.completion","created":0,"model":%s,"choices":[{"index":0,"message":{"role":"assistant","content":null,"refusal":%s},"finish_reason":"stop"}],"usage":%s}`,
			q(id), q(x.req.Model), q(s.text), usage))
		return
	}
	chunk := func(delta, finishReason string) {
		x.event("", fmt.Sprintf(`{"id":%s,"object":"chat.completion.chunk","created":0,"model":%s,"choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`,
			q(id), q(x.req.Model), delta, finishReason))
	}
	x.sse()
	chunk(`{"role":"assistant","content":null,"refusal":""}`, "null")
	s.garble(x)
	a, b := halves(s.text)
	chunk(`{"refusal":`+q(a)+`}`, "null")
	chunk(`{"refusal":`+q(b)+`}`, "null")
	chunk(`{}`, `"stop"`)
	if x.req.IncludeUsage {
		x.event("", fmt.Sprintf(`{"id":%s,"object":"chat.completion.chunk","created":0,"model":%s,"choices":[],"usage":%s}`, q(id), q(x.req.Model), usage))
	}
	x.event("", "[DONE]")
}

func (s Step) refuseResponses(x *exchange) {
	id := fmt.Sprintf("resp_%d", x.n)
	usage := s.responsesUsage()
	item := fmt.Sprintf(`{"type":"message","id":"msg_%d","role":"assistant","status":"completed","content":[{"type":"refusal","refusal":%s}]}`, x.n, q(s.text))
	response := fmt.Sprintf(`{"id":%s,"object":"response","model":%s,"status":"completed","incomplete_details":null,"output":[%s],"usage":%s}`,
		q(id), q(x.req.Model), item, usage)
	if !x.req.Stream {
		x.json(http.StatusOK, response)
		return
	}
	send := func(typ, rest string) {
		x.event(typ, fmt.Sprintf(`{"type":%s,%s}`, q(typ), rest))
	}
	x.sse()
	send("response.created", fmt.Sprintf(`"response":{"id":%s,"object":"response","model":%s,"status":"in_progress","output":[]}`, q(id), q(x.req.Model)))
	s.garble(x)
	send("response.output_item.added", fmt.Sprintf(`"output_index":0,"item":{"type":"message","id":"msg_%d","role":"assistant","status":"in_progress","content":[]}`, x.n))
	a, b := halves(s.text)
	send("response.refusal.delta", `"output_index":0,"content_index":0,"delta":`+q(a))
	send("response.refusal.delta", `"output_index":0,"content_index":0,"delta":`+q(b))
	send("response.refusal.done", `"output_index":0,"content_index":0,"refusal":`+q(s.text))
	send("response.output_item.done", `"output_index":0,"item":`+item)
	send("response.completed", `"response":`+response)
}

// stopDetails is the Anthropic API's account of a refusal: its category,
// or none, and the step's words as its explanation.
func (s Step) stopDetails() string {
	category, explanation := "null", "null"
	if s.category != "" {
		category = q(s.category)
	}
	if s.kind == kindRefusal && s.text != "" {
		explanation = q(s.text)
	}
	return fmt.Sprintf(`{"type":"refusal","category":%s,"explanation":%s}`, category, explanation)
}

// geminiBlocked is the safety ratings member of a Gemini answer the step
// blocks in its category, and nothing when it names none.
func (s Step) geminiBlocked() string {
	if s.category == "" {
		return ""
	}
	return fmt.Sprintf(`,"safetyRatings":[{"category":"HARM_CATEGORY_HARASSMENT","probability":"NEGLIGIBLE"},{"category":%s,"probability":"HIGH","blocked":true}]`, q(s.category))
}

func (s Step) refuseGemini(x *exchange) {
	reason := "PROHIBITED_CONTENT"
	if s.category != "" {
		reason = "SAFETY"
	}
	body := fmt.Sprintf(`{"promptFeedback":{"blockReason":%s,"blockReasonMessage":%s%s},"usageMetadata":{"promptTokenCount":%d,"totalTokenCount":%d},"modelVersion":%s}`,
		q(reason), q(s.text), s.geminiBlocked(), s.usage.Input+s.usage.CacheRead, s.usage.Input+s.usage.CacheRead, q(x.req.Model))
	if !x.req.Stream {
		x.json(http.StatusOK, body)
		return
	}
	x.sse()
	s.garble(x)
	x.event("", body)
}
