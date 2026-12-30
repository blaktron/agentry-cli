package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// acpSession is the docker-agent SessionDriver: a minimal Agent Client
// Protocol client (JSON-RPC 2.0, newline-delimited, over the harness
// container's attached stdio). It speaks exactly what the runner needs —
// initialize, session/new, session/prompt — and answers every agent→client
// request itself: a permission request is granted allow_once for a tool the
// run's gateway serves (SessionOptions.GatewayTools) and denied for
// anything else (no human approves anything), and any other request is
// refused as unsupported, so the harness can never reach the host through
// the client side of the protocol.
type acpSession struct {
	rw              io.ReadWriteCloser
	protocolVersion int

	writeMu sync.Mutex // one JSON line at a time

	mu      sync.Mutex // pending + turn state
	nextID  int
	pending map[int]chan rpcMessage
	turn    *turnState

	sessionID string
	events    chan Event
	eventGate eventGate // orders sends against close(events)
	readDone  chan struct{}
	readErr   error // why the reader stopped before the output did; read once readDone is closed
	closeOnce sync.Once

	// permit says whether a permission request for a tool is granted. Nil
	// denies everything.
	permit func(tool string) bool
	// lastUsed is the last cumulative `used` a usage_update carried, so
	// each update is reported as its delta.
	lastUsed int64

	// continueID is the conversation Start is asked to load
	// (SessionOptions.ContinueID); continued says it did, and notContinued
	// why it did not.
	continueID   string
	continued    bool
	notContinued string
	// loading is set while session/load replays the stored conversation:
	// those updates are history the person has already seen, not this
	// session's events.
	loading bool
}

// turnState accumulates one Prompt's answer.
type turnState struct {
	text strings.Builder
	// totalTokens sums the usage_update deltas seen during the turn, the
	// turn's usage when the prompt result carries none.
	totalTokens int64
}

type rpcMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *rpcError        `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// detail is the explanation a harness puts in the error's data: docker-agent
// and the ACP SDK answer a failed request with the generic "Internal error"
// and carry the runtime's own words as data.error (or data as a string).
func (e *rpcError) detail() string {
	var text string
	if json.Unmarshal(e.Data, &text) == nil {
		return text
	}
	var obj struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(e.Data, &obj)
	return obj.Error
}

// runtimeCode is docker-agent's classification of a failed prompt
// (model_error, tool_failed, rate_limited, …), "" when the data has none.
func (e *rpcError) runtimeCode() string {
	var obj struct {
		RuntimeCode string `json:"runtimeCode"`
	}
	_ = json.Unmarshal(e.Data, &obj)
	return obj.RuntimeCode
}

// harnessRPCError is the harness's JSON-RPC error answer to a request.
type harnessRPCError struct {
	method string
	rpc    *rpcError
}

// Error is one line: the method, the code, the message, and the first line
// of the data's explanation when it adds to the message.
func (e *harnessRPCError) Error() string {
	msg := fmt.Sprintf("%s: harness error %d: %s", e.method, e.rpc.Code, firstLineOf(e.rpc.Message))
	if d := firstLineOf(e.rpc.detail()); d != "" && d != firstLineOf(e.rpc.Message) {
		msg += ": " + d
	}
	return msg
}

// promptOutOfCredits reports whether a failed prompt is a provider out of
// credits: its words say so and the harness did not attribute the failure
// to anything but the model (a tool's output that says 402 is not the
// provider's answer).
func promptOutOfCredits(err error) bool {
	var rpcErr *harnessRPCError
	if errors.As(err, &rpcErr) {
		if code := rpcErr.rpc.runtimeCode(); code != "" && code != "model_error" {
			return false
		}
	}
	return OutOfCredits(err.Error())
}

// newACPSession starts the reader; the protocol begins with Start. permit
// decides permission requests (nil denies everything).
func newACPSession(rw io.ReadWriteCloser, protocolVersion int, permit func(tool string) bool) *acpSession {
	s := &acpSession{
		rw:              rw,
		protocolVersion: protocolVersion,
		pending:         map[int]chan rpcMessage{},
		events:          make(chan Event, 256),
		readDone:        make(chan struct{}),
		permit:          permit,
	}
	go s.readLoop()
	return s
}

// Session implements Adapter. Permission requests are granted for the
// gateway's tools and denied for anything else.
func (d *dockerAgent) Session(_ context.Context, rw io.ReadWriteCloser, opts SessionOptions) (SessionDriver, error) {
	if rw == nil {
		return nil, errors.New("docker-agent session: nil transport")
	}
	allowed := make(map[string]bool, len(opts.GatewayTools))
	for _, t := range opts.GatewayTools {
		allowed[t] = true
	}
	s := newACPSession(rw, acpProtocolVersion, func(tool string) bool { return allowed[tool] })
	s.continueID = opts.ContinueID
	return s, nil
}

// Start implements SessionDriver.
func (s *acpSession) Start(ctx context.Context) error {
	res, err := s.call(ctx, "initialize", map[string]any{
		"protocolVersion": s.protocolVersion,
		"clientCapabilities": map[string]any{
			// The client offers the harness nothing: no filesystem, no
			// terminal. Tools are the gateway's, declared in the plan.
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
		"clientInfo": map[string]any{"name": "agentry", "version": "runner"},
	})
	if err != nil {
		return err
	}
	var init struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession bool `json:"loadSession"`
		} `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(res, &init); err != nil {
		return fmt.Errorf("initialize: decode: %w", err)
	}
	if init.ProtocolVersion != s.protocolVersion {
		return fmt.Errorf("initialize: harness speaks ACP protocol version %d, runner expects %d", init.ProtocolVersion, s.protocolVersion)
	}
	if s.continueID != "" {
		if !init.AgentCapabilities.LoadSession {
			s.notContinued = "the harness does not offer to load a stored conversation"
		} else if err := s.load(ctx); err != nil {
			if ctx.Err() != nil {
				return err
			}
			s.notContinued = "the harness could not load the stored conversation: " + err.Error()
		} else {
			s.sessionID, s.continued = s.continueID, true
			return nil
		}
	}
	id, err := s.newSession(ctx)
	if err != nil {
		return err
	}
	s.sessionID = id
	return nil
}

// newSession is session/new: a new conversation, whose id it returns.
func (s *acpSession) newSession(ctx context.Context) (string, error) {
	res, err := s.call(ctx, "session/new", map[string]any{
		// The harness's cwd is meaningless inside the sandbox (no
		// workspace mount, no filesystem tools); the toolset is the plan's.
		"cwd":        "/tmp",
		"mcpServers": []any{},
	})
	if err != nil {
		return "", err
	}
	var ns struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(res, &ns); err != nil || ns.SessionID == "" {
		return "", fmt.Errorf("session/new: no session id in %s", string(res))
	}
	return ns.SessionID, nil
}

// NewConversation implements Renewing: session/new on the running harness.
// The new session's usage counts from nothing, so the next update's `used`
// is its whole size.
func (s *acpSession) NewConversation(ctx context.Context) (string, error) {
	if s.sessionID == "" {
		return "", errors.New("session not started")
	}
	id, err := s.newSession(ctx)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.sessionID, s.lastUsed = id, 0
	s.continued, s.notContinued = false, ""
	s.mu.Unlock()
	return id, nil
}

// load asks the harness to continue the stored conversation continueID
// names. The harness replays it as session/update notifications before it
// answers; those are dropped (loading), so the session's events and receipts
// hold only what happens from here on.
func (s *acpSession) load(ctx context.Context) error {
	s.mu.Lock()
	s.loading = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.loading = false
		s.mu.Unlock()
	}()
	_, err := s.call(ctx, "session/load", map[string]any{
		"sessionId":  s.continueID,
		"cwd":        "/tmp",
		"mcpServers": []any{},
	})
	return err
}

// ConversationID implements Continuing.
func (s *acpSession) ConversationID() string { return s.sessionID }

// Continued implements Continuing.
func (s *acpSession) Continued() (bool, string) { return s.continued, s.notContinued }

// Prompt implements SessionDriver.
func (s *acpSession) Prompt(ctx context.Context, text string) (*Turn, error) {
	if s.sessionID == "" {
		return nil, errors.New("session not started")
	}
	s.mu.Lock()
	s.turn = &turnState{}
	s.mu.Unlock()
	res, err := s.call(ctx, "session/prompt", map[string]any{
		"sessionId": s.sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": text}},
	})
	s.mu.Lock()
	turn := s.turn
	s.turn = nil
	s.mu.Unlock()
	if err != nil {
		// A provider out of credits fails the prompt with its own words
		// (docker-agent's ACP error), which end the session as that.
		if promptOutOfCredits(err) {
			s.emit(Event{Kind: EventOutOfCredits, Text: err.Error()})
		}
		return nil, err
	}
	var pr struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			InputTokens  int `json:"inputTokens"`
			OutputTokens int `json:"outputTokens"`
			TotalTokens  int `json:"totalTokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(res, &pr); err != nil {
		return nil, fmt.Errorf("session/prompt: decode: %w", err)
	}
	out := &Turn{StopReason: pr.StopReason, Text: turn.text.String()}
	if pr.Usage != nil {
		out.Usage = &TurnUsage{InputTokens: pr.Usage.InputTokens, OutputTokens: pr.Usage.OutputTokens, TotalTokens: pr.Usage.TotalTokens}
		s.emit(Event{Kind: EventUsage, InputTokens: int64(pr.Usage.InputTokens), OutputTokens: int64(pr.Usage.OutputTokens), Raw: rawCopy(res)})
	} else if turn.totalTokens > 0 {
		// docker-agent's prompt result carries no usage; the turn's
		// usage_update deltas are the record (already emitted as events).
		out.Usage = &TurnUsage{TotalTokens: int(turn.totalTokens)}
	}
	return out, nil
}

// Interrupt implements Interrupter: session/cancel, a notification, after
// which the harness answers the session/prompt in flight with the stop
// reason "cancelled".
func (s *acpSession) Interrupt(context.Context) error {
	s.mu.Lock()
	inTurn := s.turn != nil
	s.mu.Unlock()
	if !inTurn || s.sessionID == "" {
		return nil
	}
	return s.send(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": s.sessionID}})
}

// Events implements SessionDriver.
func (s *acpSession) Events() <-chan Event { return s.events }

// Close implements SessionDriver: closing the transport is stdin EOF for
// the harness, which exits; the reader drains its last lines and the
// events channel closes. The engine bounds the wait by removing the
// container, which ends the reader too.
func (s *acpSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.rw.Close()
		<-s.readDone
		s.mu.Lock()
		for id, ch := range s.pending {
			close(ch)
			delete(s.pending, id)
		}
		s.mu.Unlock()
		s.eventGate.close(s.events)
	})
	return err
}

func (s *acpSession) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.rw.Write(append(b, '\n'))
	return err
}

func (s *acpSession) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	ch := make(chan rpcMessage, 1)
	s.pending[id] = ch
	s.mu.Unlock()
	if err := s.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	answered := func(m rpcMessage, ok bool) (json.RawMessage, error) {
		if !ok {
			return nil, endedEarly(method, s.readErr)
		}
		if m.Error != nil {
			return nil, &harnessRPCError{method: method, rpc: m.Error}
		}
		return m.Result, nil
	}
	select {
	case m, ok := <-ch:
		return answered(m, ok)
	case <-ctx.Done():
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	case <-s.readDone:
		// A harness that answers and exits at once leaves both the answer
		// and the end of the stream ready, and select picks between them
		// at random. The reader hands an answer over before it can see the
		// end of the stream, so an answer is already waiting if one came.
		select {
		case m, ok := <-ch:
			return answered(m, ok)
		default:
			return nil, endedEarly(method, s.readErr)
		}
	}
}

// readLoop dispatches responses to callers and handles everything the
// harness sends on its own.
func (s *acpSession) readLoop() {
	defer close(s.readDone)
	sc := Lines(s.rw)
	defer func() { s.readErr = LinesErr(sc) }()
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var m rpcMessage
		if err := json.Unmarshal(line, &m); err != nil {
			// Not protocol: keep it as an observation, never an error.
			s.emit(Event{Kind: EventOther, Text: string(line), Raw: rawCopy(line)})
			continue
		}
		switch {
		case m.Method != "" && m.ID != nil:
			s.handleRequest(m, line)
		case m.Method != "":
			s.handleNotification(m, line)
		case m.ID != nil:
			var id int
			if err := json.Unmarshal(*m.ID, &id); err != nil {
				continue
			}
			s.mu.Lock()
			ch := s.pending[id]
			delete(s.pending, id)
			s.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	}
}

// The extension notifications the default harness build sends when it
// changes the conversation's history: an applied compaction, with why it
// ran, and old tool results replaced with placeholders after the model
// server's prompt cache expired. They are apart from the agent's messages,
// so counting them never reads the agent's words.
const (
	acpCompactionMethod     = "_agentry/session_compaction"
	acpResultsClearedMethod = "_agentry/results_cleared"
)

func (s *acpSession) handleNotification(m rpcMessage, line []byte) {
	switch m.Method {
	case "session/update":
	case acpCompactionMethod, acpResultsClearedMethod:
		s.handleHistoryChange(m, line)
		return
	default:
		s.emit(Event{Kind: EventOther, Text: m.Method, Raw: rawCopy(line)})
		return
	}
	var p struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			// Content is a message chunk's one content block, or a tool
			// call update's list of tool call contents.
			Content json.RawMessage `json:"content"`
			Title   string          `json:"title"`
			Status  string          `json:"status"`
			// ToolCallID names the call a tool_call or tool_call_update is
			// about; Name is the tool's own name where the harness sends
			// one beside its display title (docker-agent does).
			ToolCallID string `json:"toolCallId"`
			Name       string `json:"name"`
			// usage_update (docker-agent): cumulative context tokens used
			// and the context size (0 when the provider does not say).
			Used int64 `json:"used"`
			Size int64 `json:"size"`
			// Cost is the running cost a harness that prices the session
			// reports. A pointer because docker-agent 1.128.0 sends no cost
			// field at all, and absent must stay distinguishable from zero:
			// against such a harness the session's cost ceiling cannot
			// fire, and the envelope says so rather than leaving
			// usage.costUsd 0 to read as a free session.
			Cost *struct {
				Amount   float64 `json:"amount"`
				Currency string  `json:"currency"`
			} `json:"cost"`
		} `json:"update"`
	}
	_ = json.Unmarshal(m.Params, &p)
	u := p.Update
	s.mu.Lock()
	loading := s.loading
	if loading && u.SessionUpdate == "usage_update" {
		// The stored conversation's context, so the first update after it
		// reports only what this session adds.
		s.lastUsed = u.Used
	}
	s.mu.Unlock()
	if loading {
		return
	}
	switch u.SessionUpdate {
	case "usage_update":
		// `used` is cumulative across the session; report the delta since
		// the previous update as this step's tokens. No input/output split
		// exists, so only TotalTokens is set.
		s.mu.Lock()
		delta := u.Used - s.lastUsed
		if delta < 0 || s.lastUsed == 0 {
			delta = u.Used
		}
		s.lastUsed = u.Used
		if s.turn != nil {
			s.turn.totalTokens += delta
		}
		s.mu.Unlock()
		// `used` is also the conversation's size now, and `size` the
		// model's window when the provider says it.
		ev := Event{Kind: EventUsage, TotalTokens: delta, ContextTokens: u.Used, ContextLimit: u.Size, Raw: rawCopy(line)}
		// The engine keeps the high-water mark of a reported cost, so a
		// harness whose figure is per step rather than running
		// under-enforces and never over-kills. An amount in another
		// currency is left out rather than passed off as dollars.
		if u.Cost != nil && (u.Cost.Currency == "" || u.Cost.Currency == "USD") {
			ev.CostUSD = u.Cost.Amount
		}
		s.emit(ev)
	case "agent_message_chunk":
		var chunk struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(u.Content, &chunk)
		s.mu.Lock()
		if s.turn != nil {
			s.turn.text.WriteString(chunk.Text)
		}
		s.mu.Unlock()
		s.emit(Event{Kind: EventAssistantText, Text: chunk.Text, Raw: rawCopy(line)})
	case "tool_call":
		// One tool call per tool_call update; updates of its status are
		// observations, so --max-turns counts calls, not progress.
		tool := u.Name
		if tool == "" {
			tool = u.Title
		}
		s.emit(Event{Kind: EventToolCall, Text: u.Title, Tool: tool, CallID: u.ToolCallID, Raw: rawCopy(line)})
	case "tool_call_update":
		// A call's last update, completed or failed, is its result; the
		// ones before it say only that it is under way.
		if u.Status != "completed" && u.Status != "failed" {
			s.emit(Event{Kind: EventOther, Text: u.SessionUpdate, Raw: rawCopy(line)})
			return
		}
		text, redacted := acpToolContent(u.Content)
		s.emit(Event{Kind: EventToolResult, Tool: u.Name, CallID: u.ToolCallID, Failed: u.Status == "failed", Text: text, Redacted: redacted, Raw: rawCopy(line)})
	default:
		s.emit(Event{Kind: EventOther, Text: u.SessionUpdate, Raw: rawCopy(line)})
	}
}

// handleHistoryChange passes on a compaction (EventCompaction, its reason in
// the receipt's words) or a results clear (EventResultsCleared). Neither
// counts while a stored conversation is replayed: the history changes they
// report belong to the segment that made them.
func (s *acpSession) handleHistoryChange(m rpcMessage, line []byte) {
	s.mu.Lock()
	loading := s.loading
	s.mu.Unlock()
	if loading {
		return
	}
	var p struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(m.Params, &p)
	if m.Method == acpCompactionMethod {
		s.emit(Event{Kind: EventCompaction, Text: dockerAgentReasonWords(p.Reason), Raw: rawCopy(line)})
		return
	}
	s.emit(Event{Kind: EventResultsCleared, Text: p.Reason, Raw: rawCopy(line)})
}

// acpToolContent is the text of a tool call update's content: each
// "content" entry's text block, joined, and whether an entry was an
// embedded resource (joinText). Diffs and terminals carry no text of their
// own and are left to the receipts.
func acpToolContent(raw json.RawMessage) (text string, redacted bool) {
	var items []struct {
		Type    string    `json:"type"`
		Content textBlock `json:"content"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return "", false
	}
	var blocks []textBlock
	for _, it := range items {
		if it.Type == "content" {
			blocks = append(blocks, it.Content)
		}
	}
	return joinText(blocks)
}

func (s *acpSession) handleRequest(m rpcMessage, line []byte) {
	switch m.Method {
	case "session/request_permission":
		var p struct {
			ToolCall struct {
				Name  string `json:"name"`
				Title string `json:"title"`
			} `json:"toolCall"`
			Options []struct {
				OptionID string `json:"optionId"`
				Kind     string `json:"kind"`
			} `json:"options"`
		}
		_ = json.Unmarshal(m.Params, &p)
		// docker-agent names the tool in toolCall.name, and in its title
		// unless the tool carries a display title of its own (a browser's
		// "Navigate to a URL"); the name is what it calls, so it decides,
		// and the title only where no name is sent. It asks once per call,
		// whatever the YAML safety mode says. A gateway tool is
		// granted — the gateway is the only toolset and the policy bounds
		// its catalog — with allow_once so every approval is a line in the
		// transcript; anything else is denied: pick a reject option when
		// offered, cancel otherwise. Denial is not a control: a tool that
		// must not run is kept out of the gateway's catalog.
		tool := p.ToolCall.Name
		if tool == "" {
			tool = p.ToolCall.Title
		}
		kind := EventPermissionDenied
		reply := map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
		if s.permit != nil && s.permit(tool) {
			for _, want := range []string{"allow_once", "allow_always"} {
				for _, o := range p.Options {
					if o.Kind == want {
						reply = map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": o.OptionID}}
						kind = EventPermissionGranted
						break
					}
				}
				if kind == EventPermissionGranted {
					break
				}
			}
		}
		if kind == EventPermissionDenied {
			for _, o := range p.Options {
				if o.Kind == "reject_once" || o.Kind == "reject_always" {
					reply = map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": o.OptionID}}
					break
				}
			}
		}
		_ = s.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": reply})
		s.emit(Event{Kind: kind, Text: tool, Raw: rawCopy(line)})
	default:
		_ = s.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{
			"code": -32601, "message": "not supported by the agentry runner: " + m.Method}})
		s.emit(Event{Kind: EventOther, Text: "refused " + m.Method, Raw: rawCopy(line)})
	}
}

func (s *acpSession) emit(ev Event) { s.eventGate.send(s.events, ev) }

func firstLineOf(msg string) string {
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		return msg[:i]
	}
	return msg
}
