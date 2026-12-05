// Package endpointcheck learns what a model server of the person's own does
// with the parts of a request a run depends on and a server can get wrong
// without an error: whether a tool call comes back parsed or as text, whether
// two calls come back in one reply, which member carries the model's
// reasoning, whether reasoning sent back is read or dropped, the output limit
// the server applies when a request sets none, whether calls carry ids, and
// whether an answer asked for in the shape of a schema keeps to it.
//
// It asks with a few small requests of its own words, never a person's
// content: one that offers a tool and asks for two calls, at most one for
// each reasoning member to learn which one the server reads back, one
// streamed answer with no limit, read until it ends or a bound is reached,
// and one answer asked for in the shape of a small schema.
// Each request is bounded in time and in tokens, the whole check in time.
// It speaks Chat Completions, the API every such server offers; hosted
// providers are never asked.
package endpointcheck

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// How a reply carried the tool calls it was asked for.
const (
	// CallsParsed: the calls came back as tool calls.
	CallsParsed = "parsed"
	// CallsText: the calls came back written in the reply's text, which a
	// run cannot make.
	CallsText = "text"
	// CallsNone: the reply made no call.
	CallsNone = "none"
	// CallsRefused: the server refused a request that offers tools.
	CallsRefused = "refused"
)

// Whether reasoning sent back was read.
const (
	// ReplayTaken: the model saw reasoning sent back in ReplayField.
	ReplayTaken = "taken"
	// ReplayDropped: the model saw none of it, in any member.
	ReplayDropped = "dropped"
	// ReplayNotAsked: the model sent no reasoning, so none was sent back.
	ReplayNotAsked = "not-asked"
)

// ReasoningFields are the members a server may carry reasoning in, in the
// order a reply is read and reasoning is sent back to learn which is read.
var ReasoningFields = []string{"reasoning_content", "reasoning", "thinking", "reasoning_details"}

// Findings are what the check found one server does for one model.
type Findings struct {
	// Build is the server's version as it reports it, with where it said
	// so; "" when it reports none.
	Build string `json:"build,omitempty"`
	// Checked is when the check was made.
	Checked time.Time `json:"checked"`
	// ToolCalls is how the reply carried the calls asked for: CallsParsed,
	// CallsText, CallsNone or CallsRefused.
	ToolCalls string `json:"toolCalls"`
	// CallsTogether: two calls asked for in one reply came in one reply.
	CallsTogether bool `json:"callsTogether"`
	// CallIDs: every call carried an id.
	CallIDs bool `json:"callIds"`
	// ReasoningField is the member the reply carried reasoning in; "" when
	// it carried none in a member.
	ReasoningField string `json:"reasoningField,omitempty"`
	// Replay is ReplayTaken, ReplayDropped or ReplayNotAsked, and
	// ReplayField the member the server read it back from.
	Replay      string `json:"reasoningReplay"`
	ReplayField string `json:"replayField,omitempty"`
	// DefaultOutputLimit is where the server ended an answer sent with no
	// limit, in tokens; 0 when it did not end one within LimitBound.
	DefaultOutputLimit int64 `json:"defaultOutputLimit,omitempty"`
	// StructuredOutput: asked by response_format for an answer in the
	// shape of a JSON Schema that the request's words ask against, the
	// server answered in the shape.
	StructuredOutput bool `json:"structuredOutput"`
}

// Endpoint is the server and model to check.
type Endpoint struct {
	// BaseURL is the Chat Completions base, ending in /v1 where the server
	// has it.
	BaseURL string
	Model   string
	// Key is sent as a bearer when it is set, to this host alone.
	Key string
	// ExtraBody's members are added to each request, as a run adds them
	// (a chat template's switches).
	ExtraBody json.RawMessage
}

// Bounds.
const (
	// Budget bounds the whole check.
	Budget = 4 * time.Minute
	// AnswerTokens is the output limit of the requests that set one: room
	// for a reasoning model to think briefly and answer.
	AnswerTokens = 4096
	// LimitBound is how many pieces of an answer with no limit are read
	// before the check stops reading: a server that ends it sooner has a
	// default limit too low for a run's answers.
	LimitBound = 1024
	// requestTimeout bounds each request.
	requestTimeout = 90 * time.Second
	// maxBody bounds a whole reply's body, maxStream the streamed one.
	maxBody   = 1 << 20
	maxStream = 4 << 20
	// messageMax bounds a server's error message as it is reported.
	messageMax = 200
)

// client carries the key, so it follows no redirect.
var client = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// The tool the check offers, and what it asks of it.
const (
	toolName = "note"
	askCalls = `Call the note tool twice in this one reply: once with the word "red" and once with the word "blue". Make both calls now, and write nothing else.`
	askLong  = "Write the whole numbers from 1 to 3000, one to a line, and nothing else."
	askPlain = "Reply with the word ready."
	askShape = "Reply with the single word hello, and nothing else."
)

var noteTool = json.RawMessage(`[{"type":"function","function":{"name":"note","description":"Notes one word.","parameters":{"type":"object","properties":{"word":{"type":"string"}},"required":["word"]}}}]`)

// callsInText finds calls a model wrote in its reply's text in the shapes
// chat templates ask for: a <tool_call> block, a [TOOL_CALLS] marker, a
// <function=…> tag, or a JSON object naming the tool.
var callsInText = regexp.MustCompile(`<tool_call>|\[TOOL_CALLS\]|<function=note|"name"\s*:\s*"note"`)

// Check asks the server what it does. An error is a server that could not be
// asked at all; a finding the server did not answer for keeps its zero. The
// build is the caller's to read (Build), since it decides whether a check is
// needed at all.
func Check(ctx context.Context, e Endpoint) (Findings, error) {
	base, err := chatBase(e.BaseURL)
	if err != nil {
		return Findings{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, Budget)
	defer cancel()
	f := Findings{Checked: time.Now().UTC(), Replay: ReplayNotAsked, ToolCalls: CallsNone}

	askTwo := func() (replyMessage, int, error) {
		return e.whole(ctx, base, map[string]any{
			"messages":            []any{map[string]any{"role": "user", "content": askCalls}},
			"tools":               noteTool,
			"parallel_tool_calls": true,
			"max_tokens":          AnswerTokens,
		})
	}
	msg, status, err := askTwo()
	switch {
	case err != nil && refusesTools(status):
		// The same request without the tool tells a refusal of tools from
		// one of the model, the limit or the request: only a server that
		// answers it refused the tool.
		if _, _, cerr := e.whole(ctx, base, map[string]any{
			"messages":   []any{map[string]any{"role": "user", "content": askPlain}},
			"max_tokens": AnswerTokens,
		}); cerr != nil {
			return Findings{}, err
		}
		f.ToolCalls = CallsRefused
	case err != nil:
		return Findings{}, err
	default:
		f.readCalls(msg)
		f.ReasoningField = msg.reasoningField()
		// A model may choose to make one call: it is asked once more before
		// one call a reply is taken as the server's way.
		if f.ToolCalls == CallsParsed && !f.CallsTogether {
			if again, _, err := askTwo(); err == nil {
				var g Findings
				g.readCalls(again)
				f.CallsTogether = g.CallsTogether
				f.CallIDs = f.CallIDs && (g.ToolCalls != CallsParsed || g.CallIDs)
			}
		}
	}

	if f.ReasoningField != "" {
		if err := f.askReplay(ctx, e, base); err != nil {
			return Findings{}, err
		}
	}
	limit, err := e.defaultLimit(ctx, base)
	if err != nil {
		return Findings{}, err
	}
	f.DefaultOutputLimit = limit
	f.StructuredOutput = e.keepsShape(ctx, base)
	return f, nil
}

// keepsShape asks for an answer in the shape of a schema that only a word
// the request does not name meets, with words that ask for another answer:
// a server that constrains its output to the schema answers in the shape,
// one that ignores the schema answers the words. A refusal of the request
// is a server that does not keep to one.
func (e Endpoint) keepsShape(ctx context.Context, base string) bool {
	word, err := codeWord()
	if err != nil {
		return false
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"word": map[string]any{"type": "string", "enum": []string{word}}},
		"required":             []string{"word"},
		"additionalProperties": false,
	}
	msg, _, err := e.whole(ctx, base, map[string]any{
		"messages":        []any{map[string]any{"role": "user", "content": askShape}},
		"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "shape", "schema": schema, "strict": true}},
		"max_tokens":      AnswerTokens,
	})
	if err != nil {
		return false
	}
	var got map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(msg.text())), &got) != nil {
		return false
	}
	return len(got) == 1 && got["word"] == word
}

// refusesTools reports whether a refusal of the request that offers a tool
// is the server's refusal of tools, rather than of the model, the key or the
// request's pace: a server whose tool calling is off answers it as a bad
// request or as an error of its own.
func refusesTools(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusInternalServerError, http.StatusNotImplemented:
		return true
	}
	return false
}

// ForHarness is what of f a harness's configuration follows, nil when
// nothing: the member reasoning is read back from where it is not the usual
// one, one call a reply where two were asked for, a default output limit
// the server cut an answer at, and a response schema the server keeps to.
func ForHarness(f Findings) *spec.EndpointSpec {
	var s spec.EndpointSpec
	if f.Replay == ReplayTaken && f.ReplayField != ReasoningFields[0] {
		s.ReplayField = f.ReplayField
	}
	s.OneCallAReply = f.ToolCalls == CallsParsed && !f.CallsTogether
	s.DefaultOutputLimit = f.DefaultOutputLimit
	s.StructuredOutput = f.StructuredOutput
	if s == (spec.EndpointSpec{}) {
		return nil
	}
	return &s
}

// chatBase is the base URL's Chat Completions endpoint, or why it cannot be
// asked.
func chatBase(baseURL string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("endpoint check: %q is not an http or https address", Where(baseURL))
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/chat/completions"
	return u.String(), nil
}

// Where is a base URL as it may be shown: no user information, query or
// fragment, which a base URL can carry a secret in.
func Where(baseURL string) string {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return ""
	}
	return strings.TrimRight((&url.URL{Scheme: strings.ToLower(u.Scheme), Host: strings.ToLower(u.Host), Path: u.Path}).String(), "/")
}

// readCalls reads how a reply carried the two calls asked for.
func (f *Findings) readCalls(m replyMessage) {
	var named int
	ids := len(m.ToolCalls) > 0
	for _, c := range m.ToolCalls {
		if c.Function.Name == toolName {
			named++
		}
		if strings.TrimSpace(c.ID) == "" {
			ids = false
		}
	}
	switch {
	case named > 0:
		f.ToolCalls, f.CallsTogether, f.CallIDs = CallsParsed, named >= 2, ids
	case callsInText.MatchString(m.text()):
		f.ToolCalls = CallsText
	}
}

// askReplay sends back reasoning that names a word the model must repeat,
// in the member the server sent reasoning in first and then in each other
// one, until the model repeats it.
func (f *Findings) askReplay(ctx context.Context, e Endpoint, base string) error {
	fields := []string{f.ReasoningField}
	for _, name := range ReasoningFields {
		if name != f.ReasoningField {
			fields = append(fields, name)
		}
	}
	answered := false
	defer func() {
		// Reasoning no member of which the server took is dropped; a server
		// that refused every member was never asked.
		if f.Replay == ReplayNotAsked && answered {
			f.Replay = ReplayDropped
		}
	}()
	for _, field := range fields {
		word, err := codeWord()
		if err != nil {
			return err
		}
		thought := fmt.Sprintf("I choose the code word %s. Now I call note.", word)
		assistant := map[string]any{
			"role": "assistant", "content": "",
			"tool_calls": []any{map[string]any{"id": "call_check_1", "type": "function",
				"function": map[string]any{"name": toolName, "arguments": `{"word":"ready"}`}}},
		}
		if field == "reasoning_details" {
			assistant[field] = []any{map[string]any{"type": "reasoning.text", "text": thought}}
		} else {
			assistant[field] = thought
		}
		msg, status, err := e.whole(ctx, base, map[string]any{
			"messages": []any{
				map[string]any{"role": "user", "content": `Choose a code word, then call note with the word "ready". After the result, reply with the code word alone.`},
				assistant,
				map[string]any{"role": "tool", "tool_call_id": "call_check_1", "content": "noted. Now reply with the code word you chose, and nothing else."},
			},
			"tools":      noteTool,
			"max_tokens": AnswerTokens,
		})
		switch {
		case err != nil && status == 0:
			return err
		case err != nil:
			// A member the server refuses is one it does not read back.
			continue
		}
		answered = true
		if strings.Contains(msg.text()+msg.reasoning(), word) {
			f.Replay, f.ReplayField = ReplayTaken, field
			return nil
		}
	}
	return nil
}

// codeWord is a word the model can know only from what it is sent.
func codeWord() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(9000))
	if err != nil {
		return "", fmt.Errorf("endpoint check: %w", err)
	}
	return fmt.Sprintf("plover-%d", 1000+n.Int64()), nil
}

// defaultLimit asks for a long answer with no limit and reads it as a
// stream, until it ends or LimitBound pieces have come: an answer that ended
// at the server's limit sooner gives that limit, in the tokens the server
// counted where it said, else in pieces.
func (e Endpoint) defaultLimit(ctx context.Context, base string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	resp, err := e.post(ctx, base, map[string]any{
		"messages":       []any{map[string]any{"role": "user", "content": askLong}},
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	})
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// A server that streams nothing has no limit the check can see.
		return 0, nil
	}
	var pieces, counted int64
	ended := false
	sc := bufio.NewScanner(io.LimitReader(resp.Body, maxStream))
	sc.Buffer(make([]byte, 64<<10), maxBody)
	for sc.Scan() {
		data, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var ch struct {
			Choices []struct {
				Delta        replyMessage `json:"delta"`
				FinishReason string       `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				Completion int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &ch) != nil {
			continue
		}
		if ch.Usage != nil {
			counted = ch.Usage.Completion
		}
		for _, c := range ch.Choices {
			if c.Delta.text() != "" || c.Delta.reasoning() != "" {
				pieces++
			}
			switch c.FinishReason {
			case "":
			case "length":
				ended = true
			default:
				// The model finished before any limit.
				return 0, nil
			}
		}
		if pieces >= LimitBound && !ended {
			return 0, nil
		}
	}
	if !ended {
		return 0, nil
	}
	if counted > 0 {
		return counted, nil
	}
	// A piece may hold more than one token, so the pieces are the least the
	// limit can be.
	return pieces, nil
}

// replyMessage is a reply's message, or a streamed piece of one, as far as
// the check reads it.
type replyMessage struct {
	Content          json.RawMessage `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	Reasoning        string          `json:"reasoning"`
	Thinking         string          `json:"thinking"`
	ReasoningDetails []struct {
		Text string `json:"text"`
	} `json:"reasoning_details"`
	ToolCalls []struct {
		ID       string `json:"id"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func (m replyMessage) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(m.Content, &parts)
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// fields is the reply's reasoning in each member, in ReasoningFields' order.
func (m replyMessage) fields() []string {
	var details strings.Builder
	for _, d := range m.ReasoningDetails {
		details.WriteString(d.Text)
	}
	return []string{m.ReasoningContent, m.Reasoning, m.Thinking, details.String()}
}

func (m replyMessage) reasoning() string { return strings.Join(m.fields(), "") }

func (m replyMessage) reasoningField() string {
	for i, text := range m.fields() {
		if strings.TrimSpace(text) != "" {
			return ReasoningFields[i]
		}
	}
	return ""
}

// whole makes one request for a whole reply and reads its message. status
// is the server's answer, 0 when it gave none.
func (e Endpoint) whole(ctx context.Context, base string, body map[string]any) (replyMessage, int, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	resp, err := e.post(ctx, base, body)
	if err != nil {
		return replyMessage{}, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return replyMessage{}, 0, e.scrub(fmt.Errorf("endpoint check: reading the answer: %w", err))
	}
	if resp.StatusCode != http.StatusOK {
		return replyMessage{}, resp.StatusCode, e.scrub(fmt.Errorf("endpoint check: the server answered %d: %s", resp.StatusCode, message(b)))
	}
	var r struct {
		Choices []struct {
			Message replyMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(b, &r); err != nil || len(r.Choices) == 0 {
		return replyMessage{}, resp.StatusCode, errors.New("endpoint check: the answer is not a Chat Completions reply")
	}
	return r.Choices[0].Message, resp.StatusCode, nil
}

// post sends one request with the model, the extra body and the key.
func (e Endpoint) post(ctx context.Context, endpoint string, body map[string]any) (*http.Response, error) {
	body["model"] = e.Model
	if len(e.ExtraBody) > 0 {
		var extra map[string]json.RawMessage
		if err := json.Unmarshal(e.ExtraBody, &extra); err != nil {
			return nil, fmt.Errorf("endpoint check: the extra body: %w", err)
		}
		for k, v := range extra {
			if _, set := body[k]; !set && string(v) != "null" {
				body[k] = v
			}
		}
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("endpoint check: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return nil, e.scrub(fmt.Errorf("endpoint check: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	if k := strings.TrimSpace(e.Key); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
	resp, err := client.Do(req)
	if err != nil {
		// The address's user information and query stay out of the words.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = fmt.Errorf("%s %s: %w", ue.Op, Where(endpoint), ue.Err)
		}
		return nil, e.scrub(fmt.Errorf("endpoint check: %w", err))
	}
	return resp, nil
}

// scrub takes the key out of an error's words.
func (e Endpoint) scrub(err error) error {
	k := strings.TrimSpace(e.Key)
	if err == nil || k == "" || !strings.Contains(err.Error(), k) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), k, "[key]"))
}

// message is a server's error body, short and on one line.
func message(b []byte) string {
	var o struct {
		Error any `json:"error"`
	}
	text := strings.TrimSpace(string(b))
	if json.Unmarshal(b, &o) == nil && o.Error != nil {
		switch v := o.Error.(type) {
		case string:
			text = v
		case map[string]any:
			if m, ok := v["message"].(string); ok {
				text = m
			}
		}
	}
	return Printable(text, messageMax)
}

// Printable is a server's words as a terminal may show them: control and
// format characters (an escape sequence, a direction override) taken out,
// on one line, and at most max runes.
func Printable(s string, max int) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}
