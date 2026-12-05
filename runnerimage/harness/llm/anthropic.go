package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// AnthropicBaseURL is the Anthropic API's own address.
const AnthropicBaseURL = "https://api.anthropic.com"

// anthropicVersion is the API version the client is written against.
const anthropicVersion = "2026-10-21"

// anthropicFallbackBeta is the beta that lets a request name the models
// its server sends it on to when the model asked declines it.
const anthropicFallbackBeta = "server-side-fallback-2026-07-01"

// Anthropic reaches a model over the Anthropic Messages API.
type Anthropic struct {
	// BaseURL is the server's address with no trailing slash.
	BaseURL string
	// Model is the model's id.
	Model string
	// Key returns the API key. It is called for every request, so the key
	// is held nowhere else.
	Key func() string
	// HTTP sends the requests. It must not set a response timeout: a
	// reply streams for as long as the model writes.
	HTTP *http.Client
	// Effort, when set, asks for adaptive thinking at this output_config
	// effort. Empty asks for no thinking, which leaves it to the model.
	Effort string
	// ShowReasoning asks for a summary of the thinking, which a newer
	// model leaves empty unless asked.
	ShowReasoning bool
	// Fallback asks the server to send a request the model declines on
	// to the model it recommends for what the request was declined for,
	// where it has one; the reply then says so.
	Fallback bool
	// SystemNotes sends the runtime's own messages as system messages in
	// the conversation where the API takes one there (see notesApart).
	SystemNotes bool
	// Answer, when set, is the shape a request that asks for it
	// (Request.Answer) is answered in, by output_config.format. It is
	// prepared for DialectAnthropic.
	Answer *Answer
	// StrictTools sends a tool strict where its schema qualifies, within
	// the API's limits on one request, which the answer's schema counts
	// against whether or not the request asks for it, so the tools are
	// sent the same way on every request.
	StrictTools bool
}

// The request body. A cache marker goes on the last tool, on the system
// prompt and on the last block of each of the last two messages, which is
// the most the API allows and lets a server reuse everything before the
// newest message.
type (
	aCache struct {
		Type string `json:"type"`
	}
	aSource struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	}
	aBlock struct {
		Type string `json:"type"`
		Text string `json:"text,omitempty"`

		// Thinking is set, even when it is empty, on a thinking block: the
		// server returns a block with a signature and no text when it keeps
		// the reasoning to itself, and takes the block back only whole.
		Thinking  *string `json:"thinking,omitempty"`
		Signature string  `json:"signature,omitempty"`
		Data      string  `json:"data,omitempty"`

		ID    string          `json:"id,omitempty"`
		Name  string          `json:"name,omitempty"`
		Input json.RawMessage `json:"input,omitempty"`

		ToolUseID string   `json:"tool_use_id,omitempty"`
		Content   []aBlock `json:"content,omitempty"`
		IsError   bool     `json:"is_error,omitempty"`

		Source *aSource `json:"source,omitempty"`

		CacheControl *aCache `json:"cache_control,omitempty"`

		// raw, when set, is the whole block as the server wrote it, sent
		// back as it came.
		raw json.RawMessage
	}
	aMessage struct {
		Role    string   `json:"role"`
		Content []aBlock `json:"content"`
	}
	aTool struct {
		Name         string          `json:"name"`
		Description  string          `json:"description,omitempty"`
		InputSchema  json.RawMessage `json:"input_schema"`
		Strict       bool            `json:"strict,omitempty"`
		CacheControl *aCache         `json:"cache_control,omitempty"`
	}
	aRequest struct {
		Model     string     `json:"model"`
		MaxTokens int        `json:"max_tokens"`
		Stream    bool       `json:"stream"`
		System    []aBlock   `json:"system,omitempty"`
		Tools     []aTool    `json:"tools,omitempty"`
		Choice    *aChoice   `json:"tool_choice,omitempty"`
		Messages  []aMessage `json:"messages"`
		Thinking  *aThinking `json:"thinking,omitempty"`
		Output    *aOutput   `json:"output_config,omitempty"`
		Fallbacks string     `json:"fallbacks,omitempty"`
	}
	aThinking struct {
		Type    string `json:"type"`
		Display string `json:"display,omitempty"`
	}
	aOutput struct {
		Effort string   `json:"effort,omitempty"`
		Format *aFormat `json:"format,omitempty"`
	}
	aFormat struct {
		Type   string          `json:"type"`
		Schema json.RawMessage `json:"schema"`
	}
	aChoice struct {
		Type string `json:"type"`
	}
)

// reasoningMeta is what a reasoning part keeps for the server: a thinking
// block's signature, or a redacted block's data.
type reasoningMeta struct {
	Signature string `json:"signature,omitempty"`
	Redacted  string `json:"redacted,omitempty"`
}

var ephemeral = &aCache{Type: "ephemeral"}

// MarshalJSON writes a block the server wrote as it came, and any other
// block from its members.
func (b aBlock) MarshalJSON() ([]byte, error) {
	if b.raw != nil {
		return b.raw, nil
	}
	type plain aBlock
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(plain(b)); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// strictBudget is the test a tool's schema passes to be sent strict on req:
// it qualifies, and the request's strict schemas stay within the API's
// limits, the answer's counted first. Tools are taken in the request's
// order, so the same tools are sent the same way on every request.
func (a *Anthropic) strictBudget(req Request) func(json.RawMessage) (json.RawMessage, bool) {
	if !a.StrictTools || req.Plain {
		return func(json.RawMessage) (json.RawMessage, bool) { return nil, false }
	}
	var used schemaCost
	if a.Answer != nil {
		used = a.Answer.cost
	}
	n := 0
	return func(schema json.RawMessage) (json.RawMessage, bool) {
		s, cost, ok := strictSchema(DialectAnthropic, schema)
		if !ok || n == anthropicStrictTools {
			return nil, false
		}
		if next := used.plus(cost); next.optional <= anthropicOptional && next.unions <= anthropicUnions {
			used, n = next, n+1
			return s, true
		}
		return nil, false
	}
}

func (a *Anthropic) body(req Request) ([]byte, error) {
	out := aRequest{Model: a.Model, MaxTokens: req.MaxTokens, Stream: true}
	if a.Effort != "" {
		out.Thinking = &aThinking{Type: "adaptive"}
		if a.ShowReasoning {
			out.Thinking.Display = "summarized"
		}
		out.Output = &aOutput{Effort: a.Effort}
	}
	if a.Fallback {
		out.Fallbacks = "default"
	}
	if req.System != "" {
		out.System = []aBlock{{Type: "text", Text: req.System, CacheControl: ephemeral}}
	}
	if req.Answer && a.Answer != nil && !req.Plain {
		if out.Output == nil {
			out.Output = &aOutput{}
		}
		out.Output.Format = &aFormat{Type: "json_schema", Schema: a.Answer.Schema}
	}
	strict := a.strictBudget(req)
	for _, t := range req.Tools {
		schema := t.Schema
		if len(bytes.TrimSpace(schema)) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		tool := aTool{Name: t.Name, Description: t.Description, InputSchema: schema}
		if s, ok := strict(schema); ok {
			tool.InputSchema, tool.Strict = s, true
		}
		out.Tools = append(out.Tools, tool)
	}
	if n := len(out.Tools); n > 0 {
		out.Tools[n-1].CacheControl = ephemeral
		if req.NoCalls {
			out.Choice = &aChoice{Type: "none"}
		}
	}
	for _, m := range req.Messages {
		msg := aMessage{Role: string(m.Role)}
		for _, p := range m.Parts {
			b, ok := anthropicBlock(p)
			if ok {
				msg.Content = append(msg.Content, b)
			}
		}
		if len(msg.Content) == 0 {
			continue
		}
		out.Messages = append(out.Messages, msg)
	}
	if a.SystemNotes {
		out.Messages = notesApart(out.Messages, req.Messages)
	}
	// A thinking block takes no marker, nor does a block that goes back
	// as the server wrote it, so the marker goes on the last block of a
	// message that can carry one. A system message takes none.
	marked := 0
	for i := len(out.Messages) - 1; i >= 0 && marked < 2; i-- {
		if out.Messages[i].Role == "system" {
			continue
		}
		c := out.Messages[i].Content
		for j := len(c) - 1; j >= 0; j-- {
			if c[j].Type != "thinking" && c[j].Type != "redacted_thinking" && c[j].raw == nil {
				c[j].CacheControl = ephemeral
				marked++
				break
			}
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// notesApart moves the runtime's own messages at the end of each user
// message into a system message of their own after it. The API takes a
// system message inside the conversation only after a user message and
// before the model's reply (or at the end), and of text only; so a user
// message keeps its runtime text when that text is all it holds (a system
// message would follow the model's reply) or when the person's words or a
// result follow it, and a system message is put back into the user message
// it follows when anything but a reply comes after it. Which part is the
// runtime's is the conversation's record, never the text's mark: the
// person's words and a tool's result go as they are whatever they say.
// sent is out's messages as built from msgs, one for each that has blocks.
func notesApart(sent []aMessage, msgs []Message) []aMessage {
	var out []aMessage
	k := 0
	for _, m := range msgs {
		if k >= len(sent) {
			break
		}
		// A message with no block was not sent.
		has := false
		for _, p := range m.Parts {
			if _, ok := anthropicBlock(p); ok {
				has = true
				break
			}
		}
		if !has {
			continue
		}
		msg := sent[k]
		k++
		notes := 0
		if m.Role == User {
			// The runtime's texts at the end, counted as sent blocks.
			for i := len(m.Parts) - 1; i >= 0; i-- {
				p := m.Parts[i]
				if p.Kind != Text || !p.Runtime {
					break
				}
				if p.Text != "" {
					notes++
				}
			}
		}
		if notes == 0 || notes == len(msg.Content) {
			out = append(out, msg)
			continue
		}
		head := len(msg.Content) - notes
		out = append(out, aMessage{Role: msg.Role, Content: msg.Content[:head]})
		note := aMessage{Role: "system"}
		for _, b := range msg.Content[head:] {
			note.Content = append(note.Content, aBlock{Type: "text", Text: b.Text})
		}
		out = append(out, note)
	}
	// A system message followed by anything but the model's reply goes
	// back into the message before it.
	for i := 0; i < len(out); i++ {
		if out[i].Role == "system" && i+1 < len(out) && out[i+1].Role != string(Assistant) {
			out[i-1].Content = append(out[i-1].Content, out[i].Content...)
			out = append(out[:i], out[i+1:]...)
			i--
		}
	}
	return out
}

func anthropicBlock(p Part) (aBlock, bool) {
	switch p.Kind {
	case Text:
		if p.Text == "" {
			return aBlock{}, false
		}
		return aBlock{Type: "text", Text: p.Text}, true
	case Reasoning:
		var meta reasoningMeta
		_ = json.Unmarshal(p.Meta, &meta)
		switch {
		case meta.Redacted != "":
			return aBlock{Type: "redacted_thinking", Data: meta.Redacted}, true
		case meta.Signature != "":
			text := p.Text
			return aBlock{Type: "thinking", Thinking: &text, Signature: meta.Signature}, true
		}
		// Reasoning with no signature is not this server's, and it
		// refuses a thinking block it did not sign.
		return aBlock{}, false
	case Call:
		// The API takes a call's input only as an object. A call whose
		// arguments were cut is sent back with none; its result says why
		// it was not run.
		args := json.RawMessage(p.Arguments)
		if !isObject(args) {
			args = json.RawMessage(`{}`)
		}
		return aBlock{Type: "tool_use", ID: p.CallID, Name: p.Name, Input: args}, true
	case Fallback:
		// The server's own record of a fallback goes back where it was.
		// One this client did not read from the server is not its.
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(p.Meta, &head) != nil || head.Type != "fallback" {
			return aBlock{}, false
		}
		return aBlock{Type: head.Type, raw: p.Meta}, true
	case Result:
		b := aBlock{Type: "tool_result", ToolUseID: p.CallID, IsError: p.Failed}
		// The API refuses an empty text block; a result with nothing in
		// it is sent with no content.
		if p.Text != "" {
			b.Content = append(b.Content, aBlock{Type: "text", Text: p.Text})
		}
		for _, img := range p.Images {
			b.Content = append(b.Content, aBlock{Type: "image", Source: &aSource{Type: "base64", MediaType: img.MediaType, Data: img.Data}})
		}
		return b, true
	}
	return aBlock{}, false
}

// Stream sends req and reads the reply's event stream.
func (a *Anthropic) Stream(ctx context.Context, req Request, onDelta func(Delta)) (*Response, error) {
	body, err := a.body(req)
	if err != nil {
		return nil, &Error{Class: BadRequest, Message: err.Error()}
	}
	base := strings.TrimRight(a.BaseURL, "/")
	if base == "" {
		base = AnthropicBaseURL
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Class: BadRequest, Message: err.Error()}
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	hreq.Header.Set("anthropic-version", anthropicVersion)
	if a.Fallback {
		hreq.Header.Set("anthropic-beta", anthropicFallbackBeta)
	}
	hreq.Header.Set("x-api-key", a.Key())

	res, err := a.HTTP.Do(hreq)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, anthropicHTTPError(res)
	}
	return a.read(ctx, res.Body, onDelta)
}

// transportError is a failure with no answer from the server. A cancelled
// request is returned as the context's own error.
func transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &Error{Class: Transport, Message: err.Error()}
}

func anthropicHTTPError(res *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var wire struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &wire)
	msg := wire.Error.Message
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	}
	if msg == "" {
		msg = res.Status
	}
	e := withWindow(&Error{Status: res.StatusCode, Message: msg, Class: anthropicClass(res.StatusCode, wire.Error.Type, msg)})
	e.RetryAfter = retryAfter(res.Header)
	return e
}

// anthropicClass sorts a failure by its status, then by the error type the
// API names, then by its words: the refusal of a conversation that is too
// long is an ordinary 400 told apart only by its message.
func anthropicClass(status int, kind, message string) Class {
	lower := strings.ToLower(message)
	switch {
	case kind == "overloaded_error" || status == 529 || status == http.StatusServiceUnavailable:
		return Capacity
	case kind == "rate_limit_error" || status == http.StatusTooManyRequests:
		return RateLimit
	case status == http.StatusPaymentRequired || strings.Contains(lower, "credit balance is too low"):
		return Credits
	case kind == "authentication_error" || kind == "permission_error" || status == http.StatusUnauthorized || status == http.StatusForbidden:
		return Auth
	case strings.Contains(lower, "prompt is too long") || kind == "request_too_large" || status == http.StatusRequestEntityTooLarge:
		return Overflow
	case status >= 400 && status < 500:
		return BadRequest
	}
	return Server
}

// The stream's events, as far as the client reads them.
type aEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message struct {
		Model string `json:"model"`
		Usage aUsage `json:"usage"`
	} `json:"message"`
	ContentBlock struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
		Text string `json:"text"`
		Data string `json:"data"`
		// From, To and Trigger are a fallback block's: the model that
		// declined, the one the request went on to, and why.
		From    aModelRef  `json:"from"`
		To      aModelRef  `json:"to"`
		Trigger aRefDetail `json:"trigger"`
	} `json:"content_block"`
	Delta struct {
		Type        string      `json:"type"`
		Text        string      `json:"text"`
		Thinking    string      `json:"thinking"`
		Signature   string      `json:"signature"`
		PartialJSON string      `json:"partial_json"`
		StopReason  string      `json:"stop_reason"`
		StopDetails *aRefDetail `json:"stop_details"`
	} `json:"delta"`
	Usage struct {
		aUsage
		// Iterations is the count of each attempt at the request when
		// the server sent it on to another model: a declined attempt is
		// a message, the attempt that answered a fallback_message.
		Iterations []aIteration `json:"iterations"`
	} `json:"usage"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type aUsage struct {
	Input      int64 `json:"input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	// CacheRead is nil when the server's count has no such member.
	CacheRead *int64 `json:"cache_read_input_tokens"`
	Output    int64  `json:"output_tokens"`
}

type (
	aModelRef struct {
		Model string `json:"model"`
	}
	// aRefDetail is why a model declined: a refusal's stop details, or a
	// fallback block's trigger.
	aRefDetail struct {
		Category    *string `json:"category"`
		Explanation *string `json:"explanation"`
	}
	aIteration struct {
		Type  string `json:"type"`
		Model string `json:"model"`
		aUsage
	}
)

func (d *aRefDetail) category() string {
	if d == nil || d.Category == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(*d.Category))
}

func (u aUsage) count() Usage {
	out := Usage{Input: u.Input, CacheWrite: u.CacheWrite, Output: u.Output}
	if u.CacheRead != nil {
		out.CacheRead, out.CacheReported = *u.CacheRead, true
	}
	return out
}

// block is one content block being put together from its deltas.
type block struct {
	kind      string
	text      strings.Builder
	signature strings.Builder
	redacted  string
	id, name  string
	args      strings.Builder
	// fallback is a fallback block as the server wrote it, and declined
	// the attempt it closes.
	fallback json.RawMessage
	declined Attempt
}

func (a *Anthropic) read(ctx context.Context, r io.Reader, onDelta func(Delta)) (*Response, error) {
	var (
		blocks  []*block
		byIndex = map[int]*block{}
		// A server that names no stop reason ended the reply as it ends
		// an answer.
		resp       = &Response{Finish: FinishStop}
		stopped    bool
		iterations []aIteration
	)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 32<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[len("data:"):])
		var ev aEvent
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "message_start":
			u := ev.Message.Usage
			resp.Model = ev.Message.Model
			resp.Usage.Input, resp.Usage.CacheWrite, resp.Usage.Output = u.Input, u.CacheWrite, u.Output
			if u.CacheRead != nil {
				resp.Usage.CacheRead, resp.Usage.CacheReported = *u.CacheRead, true
			}
		case "content_block_start":
			b := &block{kind: ev.ContentBlock.Type, id: ev.ContentBlock.ID, name: ev.ContentBlock.Name, redacted: ev.ContentBlock.Data}
			b.text.WriteString(ev.ContentBlock.Text)
			if b.kind == "fallback" {
				var whole struct {
					Block json.RawMessage `json:"content_block"`
				}
				_ = json.Unmarshal(data, &whole)
				b.fallback = whole.Block
				b.declined = Attempt{Model: ev.ContentBlock.From.Model, Category: ev.ContentBlock.Trigger.category()}
				if to := ev.ContentBlock.To.Model; to != "" {
					resp.Model = to
				}
			}
			byIndex[ev.Index] = b
			blocks = append(blocks, b)
		case "content_block_delta":
			b := byIndex[ev.Index]
			if b == nil {
				continue
			}
			switch ev.Delta.Type {
			case "text_delta":
				b.text.WriteString(ev.Delta.Text)
				if onDelta != nil && ev.Delta.Text != "" {
					onDelta(Delta{Kind: Text, Text: ev.Delta.Text})
				}
			case "thinking_delta":
				b.text.WriteString(ev.Delta.Thinking)
				if onDelta != nil && ev.Delta.Thinking != "" {
					onDelta(Delta{Kind: Reasoning, Text: ev.Delta.Thinking})
				}
			case "signature_delta":
				b.signature.WriteString(ev.Delta.Signature)
			case "input_json_delta":
				b.args.WriteString(ev.Delta.PartialJSON)
			}
		case "message_delta":
			if ev.Usage.Output != 0 {
				resp.Usage.Output = ev.Usage.Output
			}
			if len(ev.Usage.Iterations) > 0 {
				iterations = ev.Usage.Iterations
			}
			switch ev.Delta.StopReason {
			case "end_turn", "stop_sequence":
				resp.Finish = FinishStop
			case "tool_use":
				resp.Finish = FinishToolCalls
			case "max_tokens":
				resp.Finish = FinishLength
			case "refusal":
				resp.Finish, resp.Stop = FinishRefusal, ev.Delta.StopReason
				resp.Category = ev.Delta.StopDetails.category()
				if d := ev.Delta.StopDetails; d != nil && d.Explanation != nil {
					resp.Refusal = strings.TrimSpace(*d.Explanation)
				}
			case "":
			default:
				resp.Finish, resp.Stop = FinishOther, ev.Delta.StopReason
			}
		case "message_stop":
			stopped = true
		case "error":
			return nil, withWindow(&Error{Class: anthropicClass(0, ev.Error.Type, ev.Error.Message), Message: ev.Error.Message})
		}
		if stopped {
			break
		}
	}
	if err := sc.Err(); err != nil {
		return nil, transportError(ctx, err)
	}
	if !stopped {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &Error{Class: Transport, Message: "the reply's stream ended before the reply did"}
	}
	// Before the last fallback, the reply is the declined model's: only its
	// text goes on, as the model that answered carried on from it.
	last := -1
	for i, b := range blocks {
		if b.fallback != nil {
			last = i
			resp.Declined = append(resp.Declined, b.declined)
		}
	}
	for i, b := range blocks {
		if i < last && b.kind != "text" && b.fallback == nil {
			continue
		}
		switch b.kind {
		case "fallback":
			if b.fallback != nil {
				resp.Parts = append(resp.Parts, Part{Kind: Fallback, Meta: b.fallback})
			}
		case "text":
			if b.text.Len() > 0 {
				resp.Parts = append(resp.Parts, Part{Kind: Text, Text: b.text.String()})
			}
		case "thinking":
			meta, _ := json.Marshal(reasoningMeta{Signature: b.signature.String()})
			resp.Parts = append(resp.Parts, Part{Kind: Reasoning, Text: b.text.String(), Meta: meta})
		case "redacted_thinking":
			meta, _ := json.Marshal(reasoningMeta{Redacted: b.redacted})
			resp.Parts = append(resp.Parts, Part{Kind: Reasoning, Meta: meta})
		case "tool_use":
			args := b.args.String()
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			resp.Parts = append(resp.Parts, Part{Kind: Call, CallID: b.id, Name: b.name, Arguments: args})
		}
	}
	countAttempts(resp, iterations)
	return resp, nil
}

// countAttempts gives a reply that a fallback answered the count of each
// attempt from the server's iterations: the declined attempts theirs, and
// the reply that of the attempt that answered, which the server names
// last. Iterations with no fallback in them change nothing.
func countAttempts(resp *Response, iterations []aIteration) {
	answered := -1
	for i, it := range iterations {
		if it.Type == "fallback_message" {
			answered = i
		}
	}
	if answered < 0 {
		return
	}
	// Each declined attempt is the next attempt by the model its fallback
	// names; an attempt by another model is no decline. Attempts past the
	// fallbacks the reply held are declines it did not show.
	n := 0
	for _, it := range iterations[:answered] {
		if it.Type != "message" && it.Type != "fallback_message" {
			continue
		}
		if n == len(resp.Declined) {
			resp.Declined = append(resp.Declined, Attempt{})
		}
		d := &resp.Declined[n]
		if d.Model != "" && it.Model != "" && d.Model != it.Model {
			continue
		}
		if it.Model != "" {
			d.Model = it.Model
		}
		d.Usage = it.count()
		n++
	}
	resp.Usage = iterations[answered].count()
	if m := iterations[answered].Model; m != "" {
		resp.Model = m
	}
}

// isObject reports whether raw is a JSON object.
func isObject(raw json.RawMessage) bool {
	var v map[string]json.RawMessage
	return json.Unmarshal(raw, &v) == nil && v != nil
}

// IsError reports whether err is a model failure of class c.
func IsError(err error, c Class) bool {
	var e *Error
	return errors.As(err, &e) && e.Class == c
}
