package scriptedmodel

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// q is s as a JSON string.
func q(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// callID is the id a call carries: its own, or one made from the request's
// number and the call's place in the reply.
func callID(prefix string, x *exchange, i int, c Call) string {
	if c.ID != "" {
		return c.ID
	}
	return fmt.Sprintf("%s_%d_%d", prefix, x.n, i+1)
}

func anthropicError(status int, message string) string {
	kind := "api_error"
	switch {
	case status == 529:
		kind = "overloaded_error"
	case status == http.StatusTooManyRequests:
		kind = "rate_limit_error"
	case status == http.StatusUnauthorized:
		kind = "authentication_error"
	case status == http.StatusForbidden:
		kind = "permission_error"
	case status == http.StatusRequestEntityTooLarge:
		kind = "request_too_large"
	case status >= 400 && status < 500:
		kind = "invalid_request_error"
	}
	return fmt.Sprintf(`{"type":"error","error":{"type":%s,"message":%s}}`, q(kind), q(message))
}

func chatError(status int, message string) string {
	kind, code := "server_error", "null"
	switch {
	case status == http.StatusTooManyRequests:
		kind, code = "requests", `"rate_limit_exceeded"`
	case status == http.StatusUnauthorized:
		kind, code = "invalid_request_error", `"invalid_api_key"`
	case status == http.StatusPaymentRequired:
		kind, code = "insufficient_quota", `"insufficient_quota"`
	case status >= 400 && status < 500:
		kind = "invalid_request_error"
	}
	return fmt.Sprintf(`{"error":{"message":%s,"type":%s,"param":null,"code":%s}}`, q(message), q(kind), code)
}

// playAnthropic answers as the Anthropic Messages API: a stream of typed
// events when the request asked for one, a whole message otherwise.
func (s Step) playAnthropic(x *exchange) {
	if s.noCallIDs {
		x.unsupported("call without an id")
		return
	}
	stop := "end_turn"
	switch {
	case s.stop != "":
		stop = s.stop
	case s.filtered:
		stop = "refusal"
	case s.cut:
		stop = "max_tokens"
	case len(s.calls) > 0:
		stop = "tool_use"
	}
	usage := s.anthropicUsage()
	id := fmt.Sprintf("msg_%d", x.n)
	signature := fmt.Sprintf("signature-%d", x.n)
	// A request a model declined names, at its start, the model that
	// answered when the decline came before anything was written, and the
	// model asked for otherwise.
	served, started := x.req.Model, x.req.Model
	if f := s.fallback; f != nil {
		if !x.req.Stream {
			x.unsupported("fallback in a whole message")
			return
		}
		served = s.model
		if served == "" {
			served = "claude-opus-4-8"
		}
		if f.Partial == "" && f.Reasoning == "" {
			started = served
		}
	}

	if !x.req.Stream && s.kind == kindReply {
		var blocks []string
		if s.reasoning != "" {
			blocks = append(blocks, fmt.Sprintf(`{"type":"thinking","thinking":%s,"signature":%s}`, q(s.reasoning), q(signature)))
		}
		if s.text != "" {
			blocks = append(blocks, fmt.Sprintf(`{"type":"text","text":%s}`, q(s.text)))
		}
		for i, c := range s.calls {
			if s.cut {
				// A whole message cannot carry half a call: the
				// server ends the message before it.
				continue
			}
			blocks = append(blocks, fmt.Sprintf(`{"type":"tool_use","id":%s,"name":%s,"input":%s}`, q(callID("toolu", x, i, c)), q(c.Name), c.Arguments))
		}
		x.json(http.StatusOK, fmt.Sprintf(`{"id":%s,"type":"message","role":"assistant","model":%s,"content":[%s],"stop_reason":%s,"stop_sequence":null,"usage":%s}`,
			q(id), q(x.req.Model), join(blocks), q(stop), usage))
		return
	}

	x.sse()
	first := s.usage
	if f := s.fallback; f != nil && started == x.req.Model {
		first = f.Declined
	}
	x.event("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":%s,"type":"message","role":"assistant","model":%s,"content":[],"stop_reason":null,"stop_sequence":null,"usage":%s}}`,
		q(id), q(started), fmt.Sprintf(`{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":0}`, first.Input, first.CacheWrite, first.CacheRead)))
	s.garble(x)

	index := 0
	block := func(start string, deltas ...string) {
		x.event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, index, start))
		for _, d := range deltas {
			x.event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, index, d))
		}
	}
	end := func() {
		x.event("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, index))
		index++
	}

	if f := s.fallback; f != nil {
		if f.Reasoning != "" {
			block(`{"type":"thinking","thinking":"","signature":""}`,
				`{"type":"thinking_delta","thinking":`+q(f.Reasoning)+`}`,
				`{"type":"signature_delta","signature":`+q("declined-"+signature)+`}`)
			end()
		}
		if f.Partial != "" {
			block(`{"type":"text","text":""}`, `{"type":"text_delta","text":`+q(f.Partial)+`}`)
			end()
		}
		category := "null"
		if f.Category != "" {
			category = q(f.Category)
		}
		block(fmt.Sprintf(`{"type":"fallback","from":{"model":%s},"to":{"model":%s},"trigger":{"type":"refusal","category":%s}}`, q(x.req.Model), q(served), category))
		end()
	}
	if s.reasoning != "" {
		a, b := halves(s.reasoning)
		block(`{"type":"thinking","thinking":"","signature":""}`,
			`{"type":"thinking_delta","thinking":`+q(a)+`}`,
			`{"type":"thinking_delta","thinking":`+q(b)+`}`,
			`{"type":"signature_delta","signature":`+q(signature)+`}`)
		end()
	}
	if s.text != "" {
		a, b := halves(s.text)
		block(`{"type":"text","text":""}`, `{"type":"text_delta","text":`+q(a)+`}`)
		if s.breakOff(x) {
			return
		}
		x.event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%s}}`, index, q(b)))
		end()
	} else if s.breakOff(x) {
		return
	}
	for i, c := range s.calls {
		start := fmt.Sprintf(`{"type":"tool_use","id":%s,"name":%s,"input":{}}`, q(callID("toolu", x, i, c)), q(c.Name))
		a, b := halves(c.Arguments)
		block(start, `{"type":"input_json_delta","partial_json":`+q(a)+`}`, `{"type":"input_json_delta","partial_json":`+q(b)+`}`)
		end()
	}
	details, iterations := "", ""
	if stop == "refusal" {
		details = `,"stop_details":` + s.stopDetails()
	}
	if f := s.fallback; f != nil {
		count := func(u Usage) string {
			return fmt.Sprintf(`"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d`, u.Input, u.CacheWrite, u.CacheRead, u.Output)
		}
		iterations = fmt.Sprintf(`,"iterations":[{"type":"message","model":%s,%s},{"type":"fallback_message","model":%s,%s}]`,
			q(x.req.Model), count(f.Declined), q(served), count(s.usage))
	}
	x.event("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%s,"stop_sequence":null%s},"usage":{"output_tokens":%d%s}}`, q(stop), details, s.usage.Output, iterations))
	x.event("message_stop", `{"type":"message_stop"}`)
}

// playChat answers as Chat Completions: a stream of chunks ended by [DONE]
// when the request asked for one, a whole completion otherwise. A stream
// carries usage only when the request set stream_options.include_usage, as
// OpenAI's does.
func (s Step) playChat(x *exchange) {
	finish := "stop"
	switch {
	case s.stop != "":
		finish = s.stop
	case s.filtered:
		finish = "content_filter"
	case s.cut:
		finish = "length"
	case len(s.calls) > 0:
		finish = "tool_calls"
	}
	usage := s.chatUsage()
	id := fmt.Sprintf("chatcmpl-%d", x.n)
	// idOf is a call's id member, with its comma, or nothing.
	idOf := func(i int, c Call) string {
		if s.noCallIDs {
			return ""
		}
		return `"id":` + q(callID("call", x, i, c)) + `,`
	}

	if s.callsAsText {
		s.text += callsText(s.calls)
		s.calls = nil
		if finish == "tool_calls" {
			finish = "stop"
		}
	}
	if !x.req.Stream && s.kind == kindReply {
		msg := `"role":"assistant","content":` + q(s.text)
		if s.reasoning != "" {
			msg += `,` + s.reasoningMember(s.reasoning)
		}
		var calls []string
		for i, c := range s.calls {
			calls = append(calls, fmt.Sprintf(`{%s"type":"function","function":{"name":%s,"arguments":%s}}`, idOf(i, c), q(c.Name), q(c.Arguments)))
		}
		if len(calls) > 0 {
			msg += `,"tool_calls":[` + join(calls) + `]`
		}
		x.json(http.StatusOK, fmt.Sprintf(`{"id":%s,"object":"chat.completion","created":0,"model":%s,"choices":[{"index":0,"message":{%s},"finish_reason":%s}],"usage":%s}`,
			q(id), q(x.req.Model), msg, q(finish), usage))
		return
	}

	chunk := func(delta, finishReason string) {
		x.event("", fmt.Sprintf(`{"id":%s,"object":"chat.completion.chunk","created":0,"model":%s,"choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`,
			q(id), q(x.req.Model), delta, finishReason))
	}

	x.sse()
	chunk(`{"role":"assistant","content":""}`, "null")
	if s.held > 0 && !s.keepAlive(x, func(t string) { chunk(`{"content":`+q(t)+`}`, "null") }) {
		return
	}
	s.garble(x)
	if s.reasoning != "" {
		a, b := halves(s.reasoning)
		chunk(`{`+s.reasoningMember(a)+`}`, "null")
		chunk(`{`+s.reasoningMember(b)+`}`, "null")
	}
	if s.text != "" {
		a, b := halves(s.text)
		chunk(`{"content":`+q(a)+`}`, "null")
		if !s.broken() {
			chunk(`{"content":`+q(b)+`}`, "null")
		}
	}
	if s.breakOff(x) {
		return
	}
	for i, c := range s.calls {
		a, b := halves(c.Arguments)
		chunk(fmt.Sprintf(`{"tool_calls":[{"index":%d,%s"type":"function","function":{"name":%s,"arguments":""}}]}`, i, idOf(i, c), q(c.Name)), "null")
		chunk(fmt.Sprintf(`{"tool_calls":[{"index":%d,"function":{"arguments":%s}}]}`, i, q(a)), "null")
		chunk(fmt.Sprintf(`{"tool_calls":[{"index":%d,"function":{"arguments":%s}}]}`, i, q(b)), "null")
	}
	chunk(`{}`, q(finish))
	if x.req.IncludeUsage {
		x.event("", fmt.Sprintf(`{"id":%s,"object":"chat.completion.chunk","created":0,"model":%s,"choices":[],"usage":%s}`, q(id), q(x.req.Model), usage))
	}
	x.event("", "[DONE]")
}

// reasoningMember is a Chat Completions message member carrying text as
// the step's reasoning, in the member the step names.
func (s Step) reasoningMember(text string) string {
	switch s.reasoningField {
	case "", "reasoning_content":
		return `"reasoning_content":` + q(text)
	case "reasoning_details":
		return `"reasoning_details":[{"type":"reasoning.text","text":` + q(text) + `}]`
	}
	return q(s.reasoningField) + `:` + q(text)
}

// callsText is calls written as text, the way a chat template asks a model
// to write them.
func callsText(calls []Call) string {
	var b strings.Builder
	for _, c := range calls {
		args := c.Arguments
		if args == "" {
			args = "{}"
		}
		fmt.Fprintf(&b, "<tool_call>{\"name\":%s,\"arguments\":%s}</tool_call>", q(c.Name), args)
	}
	return b.String()
}

func join(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ","
		}
		out += p
	}
	return out
}

// playResponses answers as the OpenAI Responses API: a stream of typed
// events ended by response.completed, or by response.incomplete when the
// reply stopped at the output limit; a whole response when the request
// asked for no stream. Reasoning is a reasoning item with a summary and an
// encrypted_content a client sends back to continue without stored state.
func (s Step) playResponses(x *exchange) {
	if s.noCallIDs {
		x.unsupported("call without an id")
		return
	}
	id := fmt.Sprintf("resp_%d", x.n)
	usage := s.responsesUsage()

	var items []string
	reasoningItem := fmt.Sprintf(`{"type":"reasoning","id":"rs_%d","summary":[{"type":"summary_text","text":%s}],"encrypted_content":"encrypted-%d"}`, x.n, q(s.reasoning), x.n)
	messageItem := fmt.Sprintf(`{"type":"message","id":"msg_%d","role":"assistant","status":"completed","content":[{"type":"output_text","text":%s,"annotations":[]}]}`, x.n, q(s.text))
	callItem := func(i int, c Call) string {
		return fmt.Sprintf(`{"type":"function_call","id":"fc_%d_%d","call_id":%s,"name":%s,"arguments":%s,"status":"completed"}`, x.n, i+1, q(callID("call", x, i, c)), q(c.Name), q(c.Arguments))
	}
	if s.reasoning != "" {
		items = append(items, reasoningItem)
	}
	if s.text != "" {
		items = append(items, messageItem)
	}
	if !s.cut {
		for i, c := range s.calls {
			items = append(items, callItem(i, c))
		}
	}
	status, details := "completed", "null"
	switch {
	case s.stop != "":
		status, details = "incomplete", `{"reason":`+q(s.stop)+`}`
	case s.filtered:
		status, details = "incomplete", `{"reason":"content_filter"}`
	case s.cut:
		status, details = "incomplete", `{"reason":"max_output_tokens"}`
	}
	response := fmt.Sprintf(`{"id":%s,"object":"response","model":%s,"status":%s,"incomplete_details":%s,"output":[%s],"usage":%s}`,
		q(id), q(x.req.Model), q(status), details, join(items), usage)

	if !x.req.Stream && s.kind == kindReply {
		x.json(http.StatusOK, response)
		return
	}

	x.sse()
	send := func(typ, rest string) {
		x.event(typ, fmt.Sprintf(`{"type":%s,%s}`, q(typ), rest))
	}
	send("response.created", fmt.Sprintf(`"response":{"id":%s,"object":"response","model":%s,"status":"in_progress","output":[]}`, q(id), q(x.req.Model)))
	s.garble(x)
	index := 0
	if s.reasoning != "" {
		a, b := halves(s.reasoning)
		send("response.output_item.added", fmt.Sprintf(`"output_index":%d,"item":{"type":"reasoning","id":"rs_%d","summary":[]}`, index, x.n))
		send("response.reasoning_summary_text.delta", fmt.Sprintf(`"output_index":%d,"summary_index":0,"delta":%s`, index, q(a)))
		send("response.reasoning_summary_text.delta", fmt.Sprintf(`"output_index":%d,"summary_index":0,"delta":%s`, index, q(b)))
		send("response.output_item.done", fmt.Sprintf(`"output_index":%d,"item":%s`, index, reasoningItem))
		index++
	}
	if s.text != "" {
		a, b := halves(s.text)
		send("response.output_item.added", fmt.Sprintf(`"output_index":%d,"item":{"type":"message","id":"msg_%d","role":"assistant","status":"in_progress","content":[]}`, index, x.n))
		send("response.output_text.delta", fmt.Sprintf(`"output_index":%d,"content_index":0,"delta":%s`, index, q(a)))
		if s.breakOff(x) {
			return
		}
		send("response.output_text.delta", fmt.Sprintf(`"output_index":%d,"content_index":0,"delta":%s`, index, q(b)))
		send("response.output_item.done", fmt.Sprintf(`"output_index":%d,"item":%s`, index, messageItem))
		index++
	} else if s.breakOff(x) {
		return
	}
	for i, c := range s.calls {
		a, b := halves(c.Arguments)
		send("response.output_item.added", fmt.Sprintf(`"output_index":%d,"item":{"type":"function_call","id":"fc_%d_%d","call_id":%s,"name":%s,"arguments":"","status":"in_progress"}`, index, x.n, i+1, q(callID("call", x, i, c)), q(c.Name)))
		send("response.function_call_arguments.delta", fmt.Sprintf(`"output_index":%d,"delta":%s`, index, q(a)))
		if s.cut {
			// The reply stopped inside this call: it is never done.
			break
		}
		send("response.function_call_arguments.delta", fmt.Sprintf(`"output_index":%d,"delta":%s`, index, q(b)))
		send("response.output_item.done", fmt.Sprintf(`"output_index":%d,"item":%s`, index, callItem(i, c)))
		index++
	}
	if s.cut || s.filtered || s.stop != "" {
		send("response.incomplete", `"response":`+response)
		return
	}
	send("response.completed", `"response":`+response)
}

func geminiError(status int, message string) string {
	name := "INTERNAL"
	switch {
	case status == http.StatusTooManyRequests:
		name = "RESOURCE_EXHAUSTED"
	case status == http.StatusServiceUnavailable:
		name = "UNAVAILABLE"
	case status == http.StatusUnauthorized:
		name = "UNAUTHENTICATED"
	case status == http.StatusForbidden:
		name = "PERMISSION_DENIED"
	case status >= 400 && status < 500:
		name = "INVALID_ARGUMENT"
	}
	return fmt.Sprintf(`{"error":{"code":%d,"message":%s,"status":%s}}`, status, q(message), q(name))
}

// playGemini answers as the Gemini API's generateContent: for the streaming
// method a stream of chunks, each a whole response object holding the parts
// that arrived, the last with the finish reason and the token count; for the
// plain method one response. A call arrives whole in one part, with the
// thought signature a client sends back with it. The API has no half call:
// a reply that stops at the output limit ends before the call.
func (s Step) playGemini(x *exchange) {
	finish := "STOP"
	switch {
	case s.stop != "":
		finish = s.stop
	case s.filtered:
		finish = "SAFETY"
	case s.cut:
		finish = "MAX_TOKENS"
	}
	usage := fmt.Sprintf(`{"promptTokenCount":%d,"cachedContentTokenCount":%d,"candidatesTokenCount":%d,"thoughtsTokenCount":%d,"totalTokenCount":%d}`,
		s.usage.Input+s.usage.CacheRead, s.usage.CacheRead, s.usage.Output-s.usage.Reasoning, s.usage.Reasoning, s.usage.Input+s.usage.CacheRead+s.usage.Output)
	signature := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("signature-%d", x.n)))

	var parts []string
	if s.reasoning != "" {
		a, b := halves(s.reasoning)
		parts = append(parts, fmt.Sprintf(`{"text":%s,"thought":true}`, q(a)), fmt.Sprintf(`{"text":%s,"thought":true}`, q(b)))
	}
	if s.text != "" {
		a, b := halves(s.text)
		parts = append(parts, fmt.Sprintf(`{"text":%s}`, q(a)), fmt.Sprintf(`{"text":%s}`, q(b)))
	}
	if !s.cut {
		for i, c := range s.calls {
			id := ""
			if c.ID != "" && !s.noCallIDs {
				id = `"id":` + q(c.ID) + `,`
			}
			args := c.Arguments
			if args == "" {
				args = "{}"
			}
			sig := ""
			if i == 0 {
				sig = `,"thoughtSignature":` + q(signature)
			}
			parts = append(parts, fmt.Sprintf(`{"functionCall":{%s"name":%s,"args":%s}%s}`, id, q(c.Name), args, sig))
		}
	}
	chunk := func(part, tail string) string {
		content := `{"role":"model","parts":[` + part + `]}`
		return fmt.Sprintf(`{"candidates":[{"content":%s,"index":0%s}]%s,"modelVersion":%s}`, content, tail, "", q(x.req.Model))
	}
	last := fmt.Sprintf(`,"finishReason":%s`, q(finish))
	if s.filtered {
		last += s.geminiBlocked()
	}

	if !x.req.Stream && s.kind == kindReply {
		x.json(http.StatusOK, fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[%s]},"index":0%s}],"usageMetadata":%s,"modelVersion":%s}`, join(parts), last, usage, q(x.req.Model)))
		return
	}

	x.sse()
	s.garble(x)
	if s.broken() {
		// A reply with text breaks off half way through it, after its
		// reasoning. One with none breaks off after its first part.
		arrive := min(1, len(parts))
		if s.text != "" && s.reasoning != "" {
			arrive = 3
		}
		for _, p := range parts[:arrive] {
			x.event("", chunk(p, ""))
		}
		s.breakOff(x)
		return
	}
	for _, p := range parts {
		x.event("", chunk(p, ""))
	}
	x.event("", fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[]},"index":0%s}],"usageMetadata":%s,"modelVersion":%s}`, last, usage, q(x.req.Model)))
}

// anthropicUsage is a reply's token count as the Anthropic API writes it.
func (s Step) anthropicUsage() string {
	return fmt.Sprintf(`{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}`,
		s.usage.Input, s.usage.CacheWrite, s.usage.CacheRead, s.usage.Output)
}

// chatUsage is a reply's token count as Chat Completions writes it.
func (s Step) chatUsage() string {
	return fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d},"completion_tokens_details":{"reasoning_tokens":%d}}`,
		s.usage.Input+s.usage.CacheRead, s.usage.Output, s.usage.Input+s.usage.CacheRead+s.usage.Output, s.usage.CacheRead, s.usage.Reasoning)
}

// responsesUsage is a reply's token count as the Responses API writes it.
func (s Step) responsesUsage() string {
	return fmt.Sprintf(`{"input_tokens":%d,"input_tokens_details":{"cached_tokens":%d},"output_tokens":%d,"output_tokens_details":{"reasoning_tokens":%d},"total_tokens":%d}`,
		s.usage.Input+s.usage.CacheRead, s.usage.CacheRead, s.usage.Output, s.usage.Reasoning, s.usage.Input+s.usage.CacheRead+s.usage.Output)
}
