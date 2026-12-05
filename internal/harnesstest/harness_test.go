// Package harnesstest runs the runner's own harness end to end against a
// scripted model and a scripted tool gateway, with no network and no key.
package harnesstest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

const (
	modelKey     = "model-key-value"
	gatewayToken = "gateway-token-value"
)

// gateway is a scripted MCP server over streamable HTTP.
type gateway struct {
	t   *testing.T
	srv *httptest.Server

	// tools is what tools/list answers, pageSize a page (0 is all at once).
	tools    []string
	pageSize int
	// readOnly are the tools the listing marks read-only.
	readOnly map[string]bool
	// definitions, when set, is what tools/list answers in place of tools:
	// the tools as a real server lists them.
	definitions json.RawMessage
	// call answers tools/call: a result object, or a JSON-RPC error.
	call func(ctx context.Context, name string, args json.RawMessage) (result string, rpcError string)
	// stream answers tools/call as an event stream, with notices among the
	// messages before the answer.
	stream  bool
	notices []string
	// listChanged says the gateway tells its clients of a changed tool
	// list. It offers no stream of its own: a GET is answered 405.
	listChanged bool

	mu      sync.Mutex
	calls   []string
	headers []http.Header
	// ids are the request ids of the calls, in the order they arrived, and
	// cancels the request ids the gateway was told are cancelled.
	ids     []int64
	cancels []int64
}

func newGateway(t *testing.T, tools ...string) *gateway {
	g := &gateway{t: t, tools: tools}
	g.call = func(context.Context, string, json.RawMessage) (string, string) {
		return `{"content":[{"type":"text","text":"ok"}]}`, ""
	}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(func() {
		g.srv.CloseClientConnections()
		g.srv.Close()
	})
	return g
}

func (g *gateway) called() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

// cancelled is the request ids of the calls made and of those the gateway
// was told are cancelled.
func (g *gateway) cancelled() (calls, cancels []int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]int64(nil), g.ids...), append([]int64(nil), g.cancels...)
}

// setTools changes what tools/list answers.
func (g *gateway) setTools(tools ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tools = tools
}

func (g *gateway) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		http.Error(w, "no stream", http.StatusMethodNotAllowed)
		return
	}
	var msg struct {
		ID     *int64 `json:"id"`
		Method string `json:"method"`
		Params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
			Cursor    string          `json:"cursor"`
			RequestID *int64          `json:"requestId"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	g.mu.Lock()
	g.headers = append(g.headers, r.Header.Clone())
	g.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer "+gatewayToken {
		http.Error(w, "no bearer", http.StatusUnauthorized)
		return
	}
	answer := func(result, rpcError string) {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, *msg.ID, result)
		if rpcError != "" {
			body = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":%q}}`, *msg.ID, rpcError)
		}
		if g.stream && msg.Method == "tools/call" {
			// An event's data is one line.
			var one bytes.Buffer
			if err := json.Compact(&one, []byte(body)); err == nil {
				body = one.String()
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
			for _, n := range g.notices {
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", n)
			}
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}

	switch msg.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "session-1")
		answer(fmt.Sprintf(`{"protocolVersion":"2025-06-18","capabilities":{"tools":{"listChanged":%t}},"serverInfo":{"name":"gateway","version":"test"}}`, g.listChanged), "")
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "notifications/cancelled":
		if msg.ID != nil || msg.Params.RequestID == nil {
			http.Error(w, "a cancel notice has no id of its own and names a request", http.StatusBadRequest)
			return
		}
		g.mu.Lock()
		g.cancels = append(g.cancels, *msg.Params.RequestID)
		g.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		if g.definitions != nil {
			answer(`{"tools":`+string(g.definitions)+`}`, "")
			return
		}
		g.mu.Lock()
		tools := g.tools
		g.mu.Unlock()
		start := 0
		if msg.Params.Cursor != "" {
			_, _ = fmt.Sscanf(msg.Params.Cursor, "%d", &start)
		}
		end := len(tools)
		next := ""
		if g.pageSize > 0 && start+g.pageSize < end {
			end = start + g.pageSize
			next = fmt.Sprintf(`,"nextCursor":"%d"`, end)
		}
		var items []string
		for _, name := range tools[start:end] {
			mark := ""
			if g.readOnly[name] {
				mark = `,"annotations":{"readOnlyHint":true}`
			}
			items = append(items, fmt.Sprintf(`{"name":%q,"description":"The %s tool.","inputSchema":{"type":"object","properties":{"path":{"type":"string"}}}%s}`, name, name, mark))
		}
		answer(fmt.Sprintf(`{"tools":[%s]%s}`, strings.Join(items, ","), next), "")
	case "tools/call":
		g.mu.Lock()
		g.calls = append(g.calls, msg.Params.Name+" "+string(msg.Params.Arguments))
		g.ids = append(g.ids, *msg.ID)
		g.mu.Unlock()
		answer(g.call(r.Context(), msg.Params.Name, msg.Params.Arguments))
	default:
		answer("", "no such method")
	}
}

// run runs the harness's one-shot mode and returns its exit code, its
// events and what it wrote to stderr.
type runOpts struct {
	dir          string // the session folder; a new one when empty
	conversation string
	task         string
	maxSteps     int
	ctx          context.Context
	configEdit   func(map[string]any)
	// answers are the runner's commands after the prompt, in order: one
	// for each turn_ending. Stdin ends after them.
	answers []proto.Command
	// stdin replaces the prompt and the answers with these bytes.
	stdin *string
}

func run(t *testing.T, model *scriptedmodel.Server, g *gateway, o runOpts) (int, []proto.Event, string) {
	t.Helper()
	if o.dir == "" {
		o.dir = t.TempDir()
	}
	if o.conversation == "" {
		o.conversation = "run-1"
	}
	if o.task == "" {
		o.task = "Read a.txt and say what it holds."
	}
	if o.ctx == nil {
		o.ctx = context.Background()
	}
	cfg := map[string]any{
		"version": proto.Version,
		"model": map[string]any{
			"api": "anthropic", "name": "claude-test", "baseUrl": model.URL(),
			"keyEnv": "MODEL_KEY", "maxOutputTokens": 1024, "contextWindow": 200000,
		},
		"system":     "You are a careful agent.",
		"gateway":    map[string]any{"url": g.srv.URL + "/mcp", "tokenEnv": "MCP_GATEWAY_TOKEN"},
		"sessionDir": o.dir,
	}
	if o.maxSteps > 0 {
		cfg["maxSteps"] = o.maxSteps
	}
	if o.configEdit != nil {
		o.configEdit(cfg)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "harness.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(name string) string {
		return map[string]string{"MODEL_KEY": modelKey, "MCP_GATEWAY_TOKEN": gatewayToken}[name]
	}
	var stdin bytes.Buffer
	for _, cmd := range append([]proto.Command{{Type: proto.CmdPrompt, Text: o.task}}, o.answers...) {
		line, _ := json.Marshal(cmd)
		stdin.Write(append(line, '\n'))
	}
	if o.stdin != nil {
		stdin.Reset()
		stdin.WriteString(*o.stdin)
	}
	var stdout, stderr bytes.Buffer
	code := harness.Run(o.ctx, []string{"--config", path, "--conversation", o.conversation}, &stdin, &stdout, &stderr, env)

	var events []proto.Event
	sc := bufio.NewScanner(&stdout)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		var ev proto.Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("stdout line is not an event: %q", sc.Text())
		}
		events = append(events, ev)
	}
	for i, ev := range events {
		if ev.V != proto.Version || ev.Seq != int64(i+1) {
			t.Fatalf("event %d has v %d seq %d", i+1, ev.V, ev.Seq)
		}
	}
	return code, events, stderr.String()
}

func types(events []proto.Event) string {
	var out []string
	for _, ev := range events {
		// Pieces of one text or reasoning stream count once.
		if n := len(out); n > 0 && out[n-1] == ev.Type && (ev.Type == proto.TypeText || ev.Type == proto.TypeReasoning) {
			continue
		}
		out = append(out, ev.Type)
	}
	return strings.Join(out, " ")
}

func last(t *testing.T, events []proto.Event, typ string) proto.Event {
	t.Helper()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == typ {
			return events[i]
		}
	}
	t.Fatalf("no %s event in: %s", typ, types(events))
	return proto.Event{}
}

// untimed is a request's count without its times, which no two runs share.
func untimed(u proto.Usage) proto.Usage {
	u.Started, u.FirstByte, u.Ended = "", "", ""
	return u
}

func joined(events []proto.Event, typ string) string {
	var b strings.Builder
	for _, ev := range events {
		if ev.Type == typ {
			b.WriteString(ev.Text)
		}
	}
	return b.String()
}

// read is the text of the events of typ as a reader of the stream holds it:
// what a request streamed before it failed and was sent again is dropped,
// as the retry's warning says.
func read(events []proto.Event, typ string) string {
	var whole, reply strings.Builder
	for _, ev := range events {
		switch {
		case ev.Type == typ:
			reply.WriteString(ev.Text)
		case ev.Type == proto.TypeUsage, ev.Type == proto.TypeTurnEnd:
			whole.WriteString(reply.String())
			reply.Reset()
		case ev.Type == proto.TypeWarning && ev.Code == proto.WarnRetry:
			reply.Reset()
		}
	}
	return whole.String() + reply.String()
}

func TestOneRunEndToEnd(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "toolu_1", Name: "fs_read", Arguments: `{"path":"a.txt"}`}).
			WithText("I will read it.").WithReasoning("The file comes first.").
			WithUsage(scriptedmodel.Usage{Input: 40, CacheWrite: 900, Output: 30}),
		scriptedmodel.Text("It holds one word: hello.").
			WithUsage(scriptedmodel.Usage{Input: 12, CacheRead: 940, Output: 9}),
	)
	g := newGateway(t, "fs_write", "fs_read")
	g.call = func(_ context.Context, name string, args json.RawMessage) (string, string) {
		return `{"content":[{"type":"text","text":"hello"}]}`, ""
	}
	dir := t.TempDir()

	code, events, stderr := run(t, model, g, runOpts{dir: dir})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got, want := types(events), "ready reasoning text usage tool_call tool_result text usage turn_ending turn_end"; got != want {
		t.Fatalf("events: %s\nwant:   %s", got, want)
	}
	if ready := events[0]; strings.Join(ready.Tools, ",") != "fs_read,fs_write" || ready.Conversation != "run-1" {
		t.Errorf("ready: %+v", ready)
	}
	if got := joined(events, proto.TypeReasoning); got != "The file comes first." {
		t.Errorf("reasoning %q", got)
	}
	if got := joined(events, proto.TypeText); got != "I will read it.It holds one word: hello." {
		t.Errorf("text %q", got)
	}
	var call, result proto.Event
	var usages []proto.Usage
	for _, ev := range events {
		switch ev.Type {
		case proto.TypeToolCall:
			call = ev
		case proto.TypeToolResult:
			result = ev
		case proto.TypeUsage:
			usages = append(usages, *ev.Usage)
		}
	}
	if call.CallID != "toolu_1" || call.Tool != "fs_read" || string(call.Arguments) != `{"path":"a.txt"}` {
		t.Errorf("tool_call: %+v", call)
	}
	if result.CallID != "toolu_1" || result.Tool != "fs_read" || result.Text != "hello" || result.Failed {
		t.Errorf("tool_result: %+v", result)
	}
	want := []proto.Usage{
		{Input: 40, CacheWrite: 900, CacheReported: true, Output: 30, Model: "claude-test", ContextTokens: 940, ContextLimit: 200000},
		{Input: 12, CacheRead: 940, CacheReported: true, Output: 9, Model: "claude-test", ContextTokens: 952, ContextLimit: 200000},
	}
	if len(usages) != 2 || untimed(usages[0]) != want[0] || untimed(usages[1]) != want[1] {
		t.Errorf("usage %+v\nwant  %+v", usages, want)
	}
	if end := last(t, events, proto.TypeTurnEnd); end.Reason != proto.EndAnswered || end.Text != "It holds one word: hello." || end.Conversation != "run-1" {
		t.Errorf("turn_end: %+v", end)
	}

	// What the model was sent.
	reqs := model.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d model requests, want 2", len(reqs))
	}
	first, second := reqs[0], reqs[1]
	if first.Path != "/v1/messages" || first.Header.Get("x-api-key") != modelKey || first.Header.Get("anthropic-version") == "" {
		t.Errorf("request: path %q, headers %v", first.Path, first.Header)
	}
	if first.Model != "claude-test" || !first.Stream || first.MaxTokens != 1024 || first.System != "You are a careful agent." {
		t.Errorf("request: %+v", first)
	}
	if strings.Join(first.Tools, ",") != "fs_read,fs_write" {
		t.Errorf("the model was offered %v, want exactly the gateway's tools in name order", first.Tools)
	}
	if len(first.Messages) != 1 || first.Messages[0].Role != "user" || first.Messages[0].Text != "Read a.txt and say what it holds." {
		t.Errorf("first request's messages: %+v", first.Messages)
	}
	if len(second.Messages) != 3 {
		t.Fatalf("second request has %d messages, want 3", len(second.Messages))
	}
	if m := second.Messages[1]; m.Role != "assistant" || m.Text != "I will read it." || m.Reasoning != "The file comes first." || len(m.Calls) != 1 || m.Calls[0].ID != "toolu_1" {
		t.Errorf("the reply sent back: %+v", m)
	}
	if !strings.Contains(string(second.Messages[1].Raw), `"signature":"signature-1"`) {
		t.Errorf("the reasoning went back without its signature: %s", second.Messages[1].Raw)
	}
	if m := second.Messages[2]; m.Role != "user" || len(m.Results) != 1 || m.Results[0] != (scriptedmodel.Result{CallID: "toolu_1", Text: "hello"}) {
		t.Errorf("the result sent back: %+v", m)
	}
	if err := scriptedmodel.PrefixOf(first, second); err != nil {
		t.Errorf("the second request does not continue the first: %v", err)
	}
	for _, r := range reqs {
		if n := strings.Count(string(r.Body), `"cache_control"`); n < 2 || n > 4 {
			t.Errorf("a request carries %d cache markers, want 2 to 4", n)
		}
	}

	// What the gateway was sent.
	if got := g.called(); len(got) != 1 || got[0] != `fs_read {"path":"a.txt"}` {
		t.Errorf("gateway calls: %v", got)
	}
	g.mu.Lock()
	lastHeader := g.headers[len(g.headers)-1]
	g.mu.Unlock()
	if lastHeader.Get("Mcp-Session-Id") != "session-1" || lastHeader.Get("Mcp-Protocol-Version") != "2025-06-18" {
		t.Errorf("the call did not carry the session: %v", lastHeader)
	}

	// What was recorded.
	raw, err := os.ReadFile(filepath.Join(dir, "run-1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var e convo.Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		kinds = append(kinds, e.Kind)
	}
	if got, want := strings.Join(kinds, " "), "header frame user assistant usage call result assistant usage"; got != want {
		t.Errorf("log: %s\nwant: %s", got, want)
	}
	if strings.Contains(string(raw), modelKey) || strings.Contains(string(raw), gatewayToken) {
		t.Error("the log holds a credential")
	}
}

func TestACutCallIsNeverRun(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.CutToolCall("fs_write", `{"path":"report.md","content":"# Fin`),
		scriptedmodel.Text("Written in two parts instead."),
	)
	g := newGateway(t, "fs_write")
	dir := t.TempDir()

	code, events, _ := run(t, model, g, runOpts{dir: dir})
	if code != harness.ExitIncomplete {
		t.Errorf("exit %d, want %d", code, harness.ExitIncomplete)
	}
	if end := last(t, events, proto.TypeTurnEnd); end.Reason != proto.EndAnswerCut {
		t.Errorf("turn_end: %+v", end)
	}
	if strings.Contains(types(events), proto.TypeToolCall) {
		t.Errorf("a cut call was reported as run: %s", types(events))
	}
	if got := g.called(); len(got) != 0 {
		t.Fatalf("a cut call reached the gateway: %v", got)
	}

	// The conversation carries on: the model is told the call was not run.
	code, _, stderr := run(t, model, g, runOpts{dir: dir, task: "Go on."})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	reqs := model.Requests()
	resumed := reqs[len(reqs)-1]
	if len(resumed.Messages) != 3 {
		t.Fatalf("resumed request has %d messages, want 3", len(resumed.Messages))
	}
	m := resumed.Messages[2]
	if len(m.Results) != 1 || !m.Results[0].IsError || !strings.Contains(m.Results[0].Text, "output limit") || m.Text != "Go on." {
		t.Errorf("the message after the cut call: %+v", m)
	}
	if !strings.Contains(string(resumed.Messages[1].Raw), `"input":{}`) {
		t.Errorf("the cut call went back with its half arguments: %s", resumed.Messages[1].Raw)
	}
	if err := scriptedmodel.PrefixOf(reqs[0], resumed); err != nil {
		t.Errorf("the resumed request does not continue the first: %v", err)
	}
	if got := g.called(); len(got) != 0 {
		t.Errorf("the cut call was run on the second start: %v", got)
	}
}

func TestACallInterruptedMidwayIsNotRunAgain(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "toolu_1", Name: "run_command", Arguments: `{"command":"make deploy"}`}),
		scriptedmodel.Text("The deploy was interrupted; I did not repeat it."),
	)
	g := newGateway(t, "run_command")
	started := make(chan struct{})
	g.call = func(ctx context.Context, _ string, _ json.RawMessage) (string, string) {
		close(started)
		<-ctx.Done()
		return `{"content":[]}`, ""
	}
	dir := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	code, events, _ := run(t, model, g, runOpts{dir: dir, ctx: ctx})
	if code != harness.ExitFailed {
		t.Errorf("exit %d, want %d", code, harness.ExitFailed)
	}
	if end := last(t, events, proto.TypeTurnEnd); end.Reason != proto.EndError {
		t.Errorf("turn_end: %+v", end)
	}

	g.call = func(context.Context, string, json.RawMessage) (string, string) {
		return `{"content":[{"type":"text","text":"deployed"}]}`, ""
	}
	code, _, stderr := run(t, model, g, runOpts{dir: dir, task: "The run was interrupted. Carry on."})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got := g.called(); len(got) != 1 {
		t.Fatalf("the interrupted call was sent %d times, want once", len(got))
	}
	reqs := model.Requests()
	m := reqs[len(reqs)-1].Messages[2]
	if len(m.Results) != 1 || !m.Results[0].IsError || m.Results[0].Text != convo.Interrupted {
		t.Errorf("the interrupted call's result: %+v", m.Results)
	}
	if m.Text != "The run was interrupted. Carry on." {
		t.Errorf("the new prompt: %q", m.Text)
	}
}

func TestModelFailuresAreReportedWithTheirClass(t *testing.T) {
	cases := []struct {
		name   string
		step   scriptedmodel.Step
		class  string
		status int
		words  string
		retry  int
	}{
		{"overloaded", scriptedmodel.Status(529, "Overloaded"), proto.ClassCapacity, 529, "Overloaded", 0},
		{"unavailable", scriptedmodel.Status(503, "Service unavailable"), proto.ClassCapacity, 503, "Service unavailable", 0},
		{"too long", scriptedmodel.Overflow(scriptedmodel.AnthropicAPI, 200000), proto.ClassOverflow, 400, "prompt is too long: 250001 tokens > 200000 maximum", 0},
		{"rate limited", scriptedmodel.RateLimited(20 * time.Second), proto.ClassRateLimit, 429, "Rate limit reached", 20},
		{"bad key", scriptedmodel.Status(401, "invalid x-api-key"), proto.ClassAuth, 401, "invalid x-api-key", 0},
		{"no credits", scriptedmodel.Status(400, "Your credit balance is too low to access the Anthropic API."), proto.ClassCredits, 400, "credit balance is too low", 0},
		{"malformed", scriptedmodel.Status(400, "messages: field required"), proto.ClassRequest, 400, "field required", 0},
		{"server", scriptedmodel.Status(500, "Internal server error"), proto.ClassServer, 500, "Internal server error", 0},
		{"dropped", scriptedmodel.Drop("Working"), proto.ClassTransport, 0, "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			model := scriptedmodel.New(t, c.step)
			g := newGateway(t, "fs_read")
			code, events, stderr := run(t, model, g, runOpts{})
			if code != harness.ExitFailed {
				t.Errorf("exit %d, want %d", code, harness.ExitFailed)
			}
			ev := last(t, events, proto.TypeError)
			if ev.Class != c.class || ev.Status != c.status || ev.RetryAfterSeconds != c.retry || !strings.Contains(ev.Text, c.words) {
				t.Errorf("error event %+v\nwant class %q status %d retry %d words %q", ev, c.class, c.status, c.retry, c.words)
			}
			if end := events[len(events)-1]; end.Type != proto.TypeTurnEnd || end.Reason != proto.EndError {
				t.Errorf("the last event: %+v", end)
			}
			if strings.TrimSpace(stderr) == "" {
				t.Error("nothing on stderr for a failed run")
			}
			if strings.Contains(stderr, modelKey) {
				t.Error("stderr holds the key")
			}
		})
	}
}

func TestToolFailuresAreResultsTheModelReads(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(
			scriptedmodel.Call{ID: "a", Name: "fs_read", Arguments: `{"path":"missing.txt"}`},
			scriptedmodel.Call{ID: "b", Name: "fetch", Arguments: `{"url":"https://example.com"}`},
			scriptedmodel.Call{ID: "c", Name: "shell", Arguments: `{"command":"ls"}`},
			scriptedmodel.Call{ID: "d", Name: "fs_read", Arguments: `["a.txt"]`},
		),
		scriptedmodel.Text("Three of those failed."),
	)
	g := newGateway(t, "fs_read", "fetch")
	g.call = func(_ context.Context, name string, _ json.RawMessage) (string, string) {
		if name == "fetch" {
			return "", "the call was refused: its arguments look like a secret"
		}
		return `{"content":[{"type":"text","text":"no such file"}],"isError":true}`, ""
	}

	code, events, stderr := run(t, model, g, runOpts{})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got := g.called(); len(got) != 2 {
		t.Errorf("the gateway was sent %v, want only the two calls to tools it serves with object arguments", got)
	}
	results := map[string]proto.Event{}
	for _, ev := range events {
		if ev.Type == proto.TypeToolResult {
			results[ev.CallID] = ev
		}
	}
	for id, words := range map[string]string{"a": "no such file", "b": "look like a secret", "c": `no tool named "shell"`, "d": "not a JSON object"} {
		if ev := results[id]; !ev.Failed || !strings.Contains(ev.Text, words) {
			t.Errorf("result %s: %+v, want a failure saying %q", id, ev, words)
		}
	}
	sent := model.Requests()[1].Messages[2].Results
	if len(sent) != 4 || sent[0].CallID != "a" || sent[3].CallID != "d" {
		t.Fatalf("results sent to the model: %+v", sent)
	}
	for _, r := range sent {
		if !r.IsError {
			t.Errorf("result %s went to the model as a success", r.CallID)
		}
	}
}

func TestAGatewayThatStreamsPagesAndReturnsMoreThanText(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "toolu_1", Name: "read_input", Arguments: `{"name":"notes.txt"}`}),
		scriptedmodel.Text("Read."),
	)
	g := newGateway(t, "screenshot", "read_input", "fs_read", "fs_write", "fetch")
	g.pageSize = 2
	g.stream = true
	g.call = func(context.Context, string, json.RawMessage) (string, string) {
		return `{"content":[
			{"type":"text","text":"notes.txt, 2 lines"},
			{"type":"resource","resource":{"uri":"input://notes.txt","mimeType":"text/plain","text":"token: abc123\nline two"}},
			{"type":"image","data":"aGVsbG8=","mimeType":"image/png"}]}`, ""
	}

	code, events, stderr := run(t, model, g, runOpts{})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got := strings.Join(events[0].Tools, ","); got != "fetch,fs_read,fs_write,read_input,screenshot" {
		t.Errorf("tools from a paged list: %s", got)
	}
	res := last(t, events, proto.TypeToolResult)
	if !res.Unchanged || res.Text != "" {
		t.Errorf("a result holding the person's own content was reported with its text: %+v", res)
	}
	sent := model.Requests()[1].Messages[2]
	if len(sent.Results) != 1 || sent.Results[0].Text != "notes.txt, 2 lines\ntoken: abc123\nline two" {
		t.Errorf("the model was sent %+v, want the resource's text whole", sent.Results)
	}
	if !strings.Contains(string(sent.Raw), `"type":"image"`) || !strings.Contains(string(sent.Raw), `"media_type":"image/png"`) {
		t.Errorf("the image did not reach the model as an image: %s", sent.Raw)
	}
}

func TestTheStepLimitEndsATurn(t *testing.T) {
	call := scriptedmodel.ToolCalls(scriptedmodel.Call{Name: "fs_read", Arguments: `{"path":"a.txt"}`})
	model := scriptedmodel.New(t, scriptedmodel.Repeat(3, call)...)
	g := newGateway(t, "fs_read")

	code, events, _ := run(t, model, g, runOpts{maxSteps: 3})
	if code != harness.ExitIncomplete {
		t.Errorf("exit %d, want %d", code, harness.ExitIncomplete)
	}
	if end := last(t, events, proto.TypeTurnEnd); end.Reason != proto.EndMaxSteps {
		t.Errorf("turn_end: %+v", end)
	}
	if n := len(model.Requests()); n != 3 {
		t.Errorf("%d model requests, want 3", n)
	}
}

func TestNothingIsSentOnAConfigurationThatCannotBeUsed(t *testing.T) {
	cases := map[string]func(map[string]any){
		"an unknown field":                  func(c map[string]any) { c["tools"] = []string{"shell"} },
		"a second tool source":              func(c map[string]any) { c["gateway"].(map[string]any)["also"] = "http://other/mcp" },
		"another version":                   func(c map[string]any) { c["version"] = proto.Version + 1 },
		"an API it does not speak":          func(c map[string]any) { c["model"].(map[string]any)["api"] = "telepathy" },
		"no gateway":                        func(c map[string]any) { delete(c, "gateway") },
		"no key variable":                   func(c map[string]any) { c["model"].(map[string]any)["keyEnv"] = "" },
		"cache markers on the Messages API": func(c map[string]any) { c["model"].(map[string]any)["cacheControl"] = true },
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			model := scriptedmodel.New(t)
			g := newGateway(t, "fs_read")
			code, events, stderr := run(t, model, g, runOpts{configEdit: edit})
			if code != harness.ExitUsage {
				t.Errorf("exit %d, want %d", code, harness.ExitUsage)
			}
			if len(events) != 0 || len(model.Requests()) != 0 || len(g.headers) != 0 {
				t.Errorf("something was sent: %d events, %d model requests, %d gateway requests", len(events), len(model.Requests()), len(g.headers))
			}
			if !strings.Contains(stderr, "harness configuration") {
				t.Errorf("stderr: %s", stderr)
			}
		})
	}

	stdins := map[string]string{
		"an empty prompt":                      `{"type":"prompt","text":" \n"}` + "\n",
		"no command":                           "",
		"a first command that is not a prompt": `{"type":"accept"}` + "\n",
		"a line that is not a command":         "Read a.txt and say what it holds.\n",
		"a command with an unknown member":     `{"type":"prompt","text":"Read a.txt.","tools":["shell"]}` + "\n",
		"two commands on one line":             `{"type":"prompt","text":"Read a.txt."} {"type":"accept"}` + "\n",
	}
	for name, stdin := range stdins {
		t.Run(name, func(t *testing.T) {
			model := scriptedmodel.New(t)
			g := newGateway(t, "fs_read")
			code, events, stderr := run(t, model, g, runOpts{stdin: &stdin})
			if code != harness.ExitUsage || !strings.Contains(stderr, "harness: ") || len(events) != 0 || len(model.Requests()) != 0 {
				t.Errorf("exit %d, stderr %q, %d events, %d requests", code, stderr, len(events), len(model.Requests()))
			}
		})
	}
}

func TestAGatewayThatRefusesTheBearerEndsTheRunBeforeTheModel(t *testing.T) {
	model := scriptedmodel.New(t)
	g := newGateway(t, "fs_read")
	code, events, _ := run(t, model, g, runOpts{configEdit: func(c map[string]any) {
		c["gateway"].(map[string]any)["tokenEnv"] = "SOME_OTHER_VARIABLE"
	}})
	if code != harness.ExitFailed {
		t.Errorf("exit %d, want %d", code, harness.ExitFailed)
	}
	if ev := last(t, events, proto.TypeError); ev.Class != proto.ClassGateway || !strings.Contains(ev.Text, "401") {
		t.Errorf("error event: %+v", ev)
	}
	if len(model.Requests()) != 0 {
		t.Error("the model was reached with no tools")
	}
}

// chat makes a run's model a Chat Completions one on the scripted server.
func chat(model *scriptedmodel.Server, edit func(m map[string]any)) func(map[string]any) {
	return func(c map[string]any) {
		m := map[string]any{"api": "chat-completions", "name": "local-test", "baseUrl": model.URL() + "/v1", "keyEnv": "MODEL_KEY", "contextWindow": 32768}
		if edit != nil {
			edit(m)
		}
		c["model"] = m
	}
}

func TestOneRunOnAChatCompletionsModel(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "call_1", Name: "fs_read", Arguments: `{"path":"a.txt"}`}).
			WithText("I will read it.").WithReasoning("The file comes first.").
			WithUsage(scriptedmodel.Usage{Input: 940, Output: 30, Reasoning: 12}),
		scriptedmodel.Text("It holds one word: hello.").
			WithUsage(scriptedmodel.Usage{Input: 12, CacheRead: 940, Output: 9}),
	)
	g := newGateway(t, "fs_write", "fs_read")
	g.call = func(context.Context, string, json.RawMessage) (string, string) {
		return `{"content":[{"type":"text","text":"hello"}]}`, ""
	}

	code, events, stderr := run(t, model, g, runOpts{configEdit: chat(model, func(m map[string]any) {
		m["maxOutputTokens"] = 2048
		m["sampling"] = map[string]any{"temperature": 0.6, "topK": 20}
		m["extraBody"] = map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": true}}
		m["replayReasoning"] = true
	})})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got, want := types(events), "ready reasoning text usage tool_call tool_result text usage turn_ending turn_end"; got != want {
		t.Fatalf("events: %s\nwant:   %s", got, want)
	}
	var usages []proto.Usage
	for _, ev := range events {
		if ev.Type == proto.TypeUsage {
			usages = append(usages, *ev.Usage)
		}
	}
	want := []proto.Usage{
		{Input: 940, CacheReported: true, Output: 30, Model: "local-test", ContextTokens: 940, ContextLimit: 32768},
		{Input: 12, CacheRead: 940, CacheReported: true, Output: 9, Model: "local-test", ContextTokens: 952, ContextLimit: 32768},
	}
	if len(usages) != 2 || untimed(usages[0]) != want[0] || untimed(usages[1]) != want[1] {
		t.Errorf("usage %+v\nwant  %+v", usages, want)
	}
	if end := last(t, events, proto.TypeTurnEnd); end.Reason != proto.EndAnswered || end.Text != "It holds one word: hello." {
		t.Errorf("turn_end: %+v", end)
	}

	reqs := model.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d model requests, want 2", len(reqs))
	}
	first, second := reqs[0], reqs[1]
	if first.API != scriptedmodel.ChatCompletions || first.Path != "/v1/chat/completions" || first.Header.Get("Authorization") != "Bearer "+modelKey {
		t.Errorf("request: %s %s, Authorization %q", first.API, first.Path, first.Header.Get("Authorization"))
	}
	if first.Model != "local-test" || !first.Stream || !first.IncludeUsage || first.MaxTokens != 2048 || first.System != "You are a careful agent." {
		t.Errorf("request: %+v", first)
	}
	if strings.Join(first.Tools, ",") != "fs_read,fs_write" {
		t.Errorf("tools offered: %v", first.Tools)
	}
	for _, want := range []string{`"temperature":0.6`, `"top_k":20`, `"chat_template_kwargs":{"enable_thinking":true}`} {
		if !strings.Contains(string(first.Body), want) {
			t.Errorf("the request lacks %s:\n%s", want, first.Body)
		}
	}
	// system, user, assistant, tool.
	if len(second.Messages) != 4 {
		t.Fatalf("second request has %d messages, want 4", len(second.Messages))
	}
	if m := second.Messages[2]; m.Role != "assistant" || m.Text != "I will read it." || m.Reasoning != "The file comes first." || len(m.Calls) != 1 || m.Calls[0].ID != "call_1" || m.Calls[0].Arguments != `{"path":"a.txt"}` {
		t.Errorf("the reply sent back: %+v", m)
	}
	if m := second.Messages[3]; m.Role != "tool" || len(m.Results) != 1 || m.Results[0] != (scriptedmodel.Result{CallID: "call_1", Text: "hello"}) {
		t.Errorf("the result sent back: %+v", m)
	}
	if err := scriptedmodel.PrefixOf(first, second); err != nil {
		t.Errorf("the second request does not continue the first: %v", err)
	}
}

func TestAServerThatTakesNoKeyIsSentNone(t *testing.T) {
	model := scriptedmodel.New(t, scriptedmodel.Text("Done."))
	g := newGateway(t, "fs_read")
	code, _, stderr := run(t, model, g, runOpts{configEdit: chat(model, func(m map[string]any) { delete(m, "keyEnv") })})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	req := model.Requests()[0]
	if _, has := req.Header["Authorization"]; has {
		t.Errorf("an Authorization header reached a server that takes no key: %v", req.Header["Authorization"])
	}
	if req.MaxTokens != 0 || strings.Contains(string(req.Body), "max_tokens") {
		t.Errorf("a limit was sent though the configuration named none: %s", req.Body)
	}
}

func TestEachServersTooLongRefusalIsAnOverflow(t *testing.T) {
	dialects := map[string]scriptedmodel.Dialect{
		"OpenAI": scriptedmodel.OpenAI, "vLLM": scriptedmodel.VLLM, "llama.cpp": scriptedmodel.LlamaCpp,
		"LM Studio": scriptedmodel.LMStudio, "Ollama": scriptedmodel.Ollama,
	}
	for name, d := range dialects {
		t.Run(name, func(t *testing.T) {
			model := scriptedmodel.New(t, scriptedmodel.Overflow(d, 4096))
			g := newGateway(t, "fs_read")
			code, events, _ := run(t, model, g, runOpts{configEdit: chat(model, nil)})
			if code != harness.ExitFailed {
				t.Errorf("exit %d, want %d", code, harness.ExitFailed)
			}
			if ev := last(t, events, proto.TypeError); ev.Class != proto.ClassOverflow || ev.Text == "" {
				t.Errorf("error event: %+v", ev)
			}
		})
	}
}

func TestChatCompletionsFailuresAndCutAnswers(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.RateLimited(20*time.Second),
		scriptedmodel.Status(503, "The server is overloaded."),
		scriptedmodel.Stall("Working"),
		scriptedmodel.CutToolCall("fs_write", `{"path":"report.md","content":"# Fin`),
	)
	g := newGateway(t, "fs_write")
	edit := chat(model, nil)

	_, events, _ := run(t, model, g, runOpts{configEdit: edit})
	if ev := last(t, events, proto.TypeError); ev.Class != proto.ClassRateLimit || ev.Status != 429 || ev.RetryAfterSeconds != 20 {
		t.Errorf("a rate limit: %+v", ev)
	}
	_, events, _ = run(t, model, g, runOpts{configEdit: edit})
	if ev := last(t, events, proto.TypeError); ev.Class != proto.ClassCapacity || ev.Status != 503 {
		t.Errorf("an overloaded server: %+v", ev)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	code, events, _ := run(t, model, g, runOpts{configEdit: edit, ctx: ctx})
	if code != harness.ExitFailed || last(t, events, proto.TypeTurnEnd).Reason != proto.EndError {
		t.Errorf("a stalled stream cut off by the runner: exit %d, %s", code, types(events))
	}

	code, events, _ = run(t, model, g, runOpts{configEdit: edit})
	if code != harness.ExitIncomplete || last(t, events, proto.TypeTurnEnd).Reason != proto.EndAnswerCut {
		t.Errorf("a cut call: exit %d, %s", code, types(events))
	}
	if got := g.called(); len(got) != 0 {
		t.Errorf("a cut call reached the gateway: %v", got)
	}
}

// openai makes a run's model one on OpenAI's own API, on the scripted server.
func openai(model *scriptedmodel.Server) func(map[string]any) {
	return func(c map[string]any) {
		c["model"] = map[string]any{"api": "openai-responses", "name": "gpt-test", "baseUrl": model.URL() + "/v1", "keyEnv": "MODEL_KEY", "maxOutputTokens": 4096, "contextWindow": 400000}
	}
}

func TestOneRunOnOpenAIsOwnAPI(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "call_1", Name: "fs_read", Arguments: `{"path":"a.txt"}`}).
			WithText("I will read it.").WithReasoning("The file comes first.").
			WithUsage(scriptedmodel.Usage{Input: 940, Output: 30, Reasoning: 12}),
		scriptedmodel.Text("It holds one word: hello.").
			WithUsage(scriptedmodel.Usage{Input: 12, CacheRead: 940, Output: 9}),
	)
	g := newGateway(t, "fs_write", "fs_read")
	g.call = func(context.Context, string, json.RawMessage) (string, string) {
		return `{"content":[{"type":"text","text":"hello"}]}`, ""
	}

	code, events, stderr := run(t, model, g, runOpts{configEdit: openai(model)})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got, want := types(events), "ready reasoning text usage tool_call tool_result text usage turn_ending turn_end"; got != want {
		t.Fatalf("events: %s\nwant:   %s", got, want)
	}
	if end := last(t, events, proto.TypeTurnEnd); end.Reason != proto.EndAnswered || end.Text != "It holds one word: hello." {
		t.Errorf("turn_end: %+v", end)
	}
	var usages []proto.Usage
	for _, ev := range events {
		if ev.Type == proto.TypeUsage {
			usages = append(usages, *ev.Usage)
		}
	}
	if len(usages) != 2 || untimed(usages[1]) != (proto.Usage{Input: 12, CacheRead: 940, CacheReported: true, Output: 9, Model: "gpt-test", ContextTokens: 952, ContextLimit: 400000}) {
		t.Errorf("usage: %+v", usages)
	}

	reqs := model.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d model requests, want 2", len(reqs))
	}
	first, second := reqs[0], reqs[1]
	if first.API != scriptedmodel.Responses || first.Path != "/v1/responses" || first.Header.Get("Authorization") != "Bearer "+modelKey {
		t.Errorf("request: %s %s", first.API, first.Path)
	}
	if first.Model != "gpt-test" || !first.Stream || first.MaxTokens != 4096 || first.System != "You are a careful agent." || strings.Join(first.Tools, ",") != "fs_read,fs_write" {
		t.Errorf("request: %+v", first)
	}
	if first.Store == nil || *first.Store || strings.Join(first.Include, ",") != "reasoning.encrypted_content" {
		t.Errorf("the request keeps state on the server: store %v, include %v", first.Store, first.Include)
	}
	// The task, then the reply's items as they came, then the call's output.
	if len(second.Messages) != 5 {
		t.Fatalf("second request has %d input items, want 5", len(second.Messages))
	}
	if m := second.Messages[1]; m.Reasoning != "The file comes first." || !strings.Contains(string(m.Raw), `"encrypted_content":"encrypted-1"`) {
		t.Errorf("the reasoning item did not go back with its encrypted content: %s", m.Raw)
	}
	if m := second.Messages[2]; m.Role != "assistant" || m.Text != "I will read it." {
		t.Errorf("the answer's text sent back: %+v", m)
	}
	if m := second.Messages[3]; len(m.Calls) != 1 || m.Calls[0] != (scriptedmodel.Call{ID: "call_1", Name: "fs_read", Arguments: `{"path":"a.txt"}`}) {
		t.Errorf("the call sent back: %+v", m)
	}
	if m := second.Messages[4]; len(m.Results) != 1 || m.Results[0] != (scriptedmodel.Result{CallID: "call_1", Text: "hello"}) {
		t.Errorf("the result sent back: %+v", m)
	}
	if err := scriptedmodel.PrefixOf(first, second); err != nil {
		t.Errorf("the second request does not continue the first: %v", err)
	}
}

func TestOpenAIsOwnAPICutCallsAndRefusals(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.CutToolCall("fs_write", `{"path":"report.md","content":"# Fin`),
		scriptedmodel.Overflow(scriptedmodel.OpenAI, 400000),
		scriptedmodel.Status(503, "The server is overloaded."),
	)
	g := newGateway(t, "fs_write")

	code, events, _ := run(t, model, g, runOpts{configEdit: openai(model)})
	if code != harness.ExitIncomplete || last(t, events, proto.TypeTurnEnd).Reason != proto.EndAnswerCut {
		t.Errorf("a cut call: exit %d, %s", code, types(events))
	}
	if got := g.called(); len(got) != 0 {
		t.Errorf("a cut call reached the gateway: %v", got)
	}
	_, events, _ = run(t, model, g, runOpts{configEdit: openai(model)})
	if ev := last(t, events, proto.TypeError); ev.Class != proto.ClassOverflow || ev.Status != 400 {
		t.Errorf("a conversation refused as too long: %+v", ev)
	}
	_, events, _ = run(t, model, g, runOpts{configEdit: openai(model)})
	if ev := last(t, events, proto.TypeError); ev.Class != proto.ClassCapacity || ev.Status != 503 {
		t.Errorf("an overloaded server: %+v", ev)
	}
}

// gemini makes a run's model a Gemini one on the scripted server.
func gemini(model *scriptedmodel.Server) func(map[string]any) {
	return func(c map[string]any) {
		c["model"] = map[string]any{"api": "gemini", "name": "gemini-test", "baseUrl": model.URL(), "keyEnv": "MODEL_KEY", "maxOutputTokens": 4096, "contextWindow": 1048576}
	}
}

func TestOneRunOnGemini(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(
			scriptedmodel.Call{Name: "fs_read", Arguments: `{"path":"a.txt"}`},
			scriptedmodel.Call{Name: "fs_read", Arguments: `{"path":"b.txt"}`},
		).WithText("I will read them.").WithReasoning("Two files.").
			WithUsage(scriptedmodel.Usage{Input: 940, Output: 30, Reasoning: 12}),
		scriptedmodel.Text("Both hold one word.").
			WithUsage(scriptedmodel.Usage{Input: 12, CacheRead: 940, Output: 9}),
	)
	g := newGateway(t, "fs_write", "fs_read")
	g.call = func(_ context.Context, _ string, args json.RawMessage) (string, string) {
		if strings.Contains(string(args), "b.txt") {
			return `{"content":[{"type":"text","text":"no such file"}],"isError":true}`, ""
		}
		return `{"content":[{"type":"text","text":"hello"}]}`, ""
	}

	code, events, stderr := run(t, model, g, runOpts{configEdit: gemini(model)})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if got, want := types(events), "ready reasoning text usage tool_call tool_result tool_call tool_result text usage turn_ending turn_end"; got != want {
		t.Fatalf("events: %s\nwant:   %s", got, want)
	}
	if end := last(t, events, proto.TypeTurnEnd); end.Reason != proto.EndAnswered || end.Text != "Both hold one word." {
		t.Errorf("turn_end: %+v", end)
	}
	// The server gave the two calls no ids; the harness's must differ, or
	// one call's result would answer the other.
	var ids []string
	for _, ev := range events {
		if ev.Type == proto.TypeToolCall {
			ids = append(ids, ev.CallID)
		}
	}
	if len(ids) != 2 || ids[0] == "" || ids[0] == ids[1] {
		t.Errorf("call ids: %v", ids)
	}

	reqs := model.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d model requests, want 2", len(reqs))
	}
	first, second := reqs[0], reqs[1]
	if first.API != scriptedmodel.Gemini || first.Model != "gemini-test" || !first.Stream || first.Header.Get("x-goog-api-key") != modelKey {
		t.Errorf("request: %s %s", first.API, first.Path)
	}
	if first.MaxTokens != 4096 || first.System != "You are a careful agent." || strings.Join(first.Tools, ",") != "fs_read,fs_write" {
		t.Errorf("request: %+v", first)
	}
	if len(second.Messages) != 3 {
		t.Fatalf("second request has %d messages, want 3", len(second.Messages))
	}
	m := second.Messages[1]
	if m.Role != "assistant" || m.Text != "I will read them." || len(m.Calls) != 2 || m.Calls[0].Arguments != `{"path":"a.txt"}` {
		t.Errorf("the reply sent back: %+v", m)
	}
	if !strings.Contains(string(m.Raw), `"thoughtSignature"`) {
		t.Errorf("the call went back without its thought signature: %s", m.Raw)
	}
	res := second.Messages[2].Results
	if len(res) != 2 || res[0] != (scriptedmodel.Result{CallID: "fs_read", Text: "hello"}) || res[1] != (scriptedmodel.Result{CallID: "fs_read", Text: "no such file", IsError: true}) {
		t.Errorf("the results sent back, in the calls' order: %+v", res)
	}
	if err := scriptedmodel.PrefixOf(first, second); err != nil {
		t.Errorf("the second request does not continue the first: %v", err)
	}
}

func TestGeminiCutAnswersAndRefusals(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.Cut("The report begins"),
		scriptedmodel.Overflow(scriptedmodel.GeminiAPI, 1048576),
		scriptedmodel.Status(503, "The model is overloaded. Please try again later."),
		scriptedmodel.Status(429, "Resource has been exhausted (e.g. check quota)."),
	)
	g := newGateway(t, "fs_write")

	code, events, _ := run(t, model, g, runOpts{configEdit: gemini(model)})
	if code != harness.ExitIncomplete || last(t, events, proto.TypeTurnEnd).Reason != proto.EndAnswerCut {
		t.Errorf("a cut answer: exit %d, %s", code, types(events))
	}
	for _, want := range []struct {
		class  string
		status int
	}{{proto.ClassOverflow, 400}, {proto.ClassCapacity, 503}, {proto.ClassRateLimit, 429}} {
		_, events, _ = run(t, model, g, runOpts{configEdit: gemini(model)})
		if ev := last(t, events, proto.TypeError); ev.Class != want.class || ev.Status != want.status {
			t.Errorf("error event %+v, want class %s status %d", ev, want.class, want.status)
		}
	}
}

func TestAConversationsCostIsARunningTotalFromItsRecord(t *testing.T) {
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(scriptedmodel.Call{ID: "toolu_1", Name: "fs_read", Arguments: `{"path":"a.txt"}`}).
			WithUsage(scriptedmodel.Usage{Input: 1000, CacheWrite: 2000, Output: 100}),
		scriptedmodel.Text("Read.").WithUsage(scriptedmodel.Usage{Input: 500, CacheRead: 3000, Output: 200}),
		scriptedmodel.Text("Again.").WithUsage(scriptedmodel.Usage{Input: 100, CacheRead: 3500, Output: 50}),
	)
	g := newGateway(t, "fs_read")
	dir := t.TempDir()
	priced := func(c map[string]any) {
		c["model"].(map[string]any)["prices"] = map[string]any{"input": 2.0, "cacheRead": 0.2, "cacheWrite": 2.5, "output": 10.0}
	}
	costs := func(events []proto.Event) []float64 {
		var out []float64
		for _, ev := range events {
			if ev.Type == proto.TypeUsage {
				out = append(out, ev.Usage.CostUSD)
			}
		}
		return out
	}
	near := func(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }

	_, events, _ := run(t, model, g, runOpts{dir: dir, configEdit: priced})
	// (1000*2 + 2000*2.5 + 100*10) / 1e6, then plus (500*2 + 3000*0.2 + 200*10) / 1e6.
	first, second := 0.008, 0.008+0.0036
	if got := costs(events); len(got) != 2 || !near(got[0], first) || !near(got[1], second) {
		t.Fatalf("costs %v, want %v then %v", got, first, second)
	}

	// Started again on the conversation, the harness goes on from what the
	// earlier requests cost.
	_, events, _ = run(t, model, g, runOpts{dir: dir, configEdit: priced, task: "Once more."})
	third := second + (100*2+3500*0.2+50*10)/1e6
	if got := costs(events); len(got) != 1 || !near(got[0], third) {
		t.Errorf("after a second start: %v, want %v", got, third)
	}

	// With no prices there is no cost, and none is made up.
	model2 := scriptedmodel.New(t, scriptedmodel.Text("Done.").WithUsage(scriptedmodel.Usage{Input: 1000, Output: 100}))
	_, events, _ = run(t, model2, g, runOpts{})
	if got := costs(events); len(got) != 1 || got[0] != 0 {
		t.Errorf("with no prices: %v", got)
	}
}

// A server may use a call id of its own again in a later reply. Each call
// is still answered with its own result, and the server is sent back the
// ids it gave, as it gave them.
func TestACallIDTheServerUsesAgainNamesANewCall(t *testing.T) {
	for _, api := range wireAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t,
				asks("c1", "fs_read", `{"path":"one.txt"}`),
				asks("c1", "fs_read", `{"path":"two.txt"}`),
				asks("c1", "fs_read", `{"path":"three.txt"}`),
				scriptedmodel.Text("Three files read."),
				asks("c1", "fs_read", `{"path":"four.txt"}`),
				scriptedmodel.Text("Four files read."),
			)
			g := newGateway(t, "fs_read")
			g.call = contentsOfPath
			dir := t.TempDir()
			if code, _, stderr := run(t, model, g, runOpts{dir: dir, configEdit: api.on(model)}); code != harness.ExitAnswered {
				t.Fatalf("exit %d, stderr: %s", code, stderr)
			}
			// A new process carries the conversation on from its record.
			if code, _, stderr := run(t, model, g, runOpts{dir: dir, task: "And four.txt.", configEdit: api.on(model)}); code != harness.ExitAnswered {
				t.Fatalf("carried on: exit %d, stderr: %s", code, stderr)
			}
			reqs := model.Requests()
			if len(reqs) != 6 || len(g.called()) != 4 {
				t.Fatalf("%d requests and %d calls, want 6 and 4", len(reqs), len(g.called()))
			}
			for i, r := range reqs {
				calls := min(i, 3)
				if i == 5 {
					calls = 4
				}
				for _, w := range ownResults(r, calls, false) {
					t.Errorf("request %d: %s", i+1, w)
				}
				for _, m := range r.Messages {
					for _, c := range m.Calls {
						if c.ID != "c1" {
							t.Errorf("request %d: the call for %s went back as %q, the server named it c1", i+1, c.Arguments, c.ID)
						}
					}
				}
			}
		})
	}
}

// refusalWords is what a server says with a reply it refuses, on the APIs
// that carry words with one.
const refusalWords = "I can't help with that request."

// saidBefore is the text of the one message a request carries as the
// model's own, whatever role the API gives the model.
func saidBefore(t *testing.T, r scriptedmodel.Request) string {
	t.Helper()
	var said []string
	for _, m := range r.Messages {
		if m.Role == "assistant" || m.Role == "model" {
			said = append(said, m.Text)
		}
	}
	if len(said) != 1 {
		t.Fatalf("the request carries %d messages of the model's (%s), want 1", len(said), roles(r))
	}
	return said[0]
}

func TestARefusedReplyEndsTheTurnAsRefused(t *testing.T) {
	for _, api := range wireAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t, scriptedmodel.Refused(refusalWords), scriptedmodel.Text("Something else."))
			g := newGateway(t, "fs_read")
			dir := t.TempDir()

			code, events, stderr := run(t, model, g, runOpts{dir: dir, configEdit: api.on(model)})
			if end := last(t, events, proto.TypeTurnEnd); code != harness.ExitIncomplete || end.Reason != proto.EndRefused || end.Text != "" {
				t.Fatalf("exit %d, the turn ended %+v, stderr: %s", code, end, stderr)
			}
			// The runner is not asked whether a refused turn ends there.
			if got, want := types(events), "ready usage error turn_end"; got != want {
				t.Errorf("events: %s, want %s", got, want)
			}
			failure := last(t, events, proto.TypeError)
			if failure.Class != proto.ClassRefusal || failure.Text == "" {
				t.Errorf("the failure: %+v", failure)
			}
			// The Anthropic API ends a refused reply with no words.
			if api.name != "anthropic" && !strings.Contains(failure.Text, refusalWords) {
				t.Errorf("the failure leaves out the server's words: %q", failure.Text)
			}

			// The conversation goes on, and the refusal is not in it as
			// something the model said.
			if code, _, stderr := run(t, model, g, runOpts{dir: dir, task: "Then say something else.", configEdit: api.on(model)}); code != harness.ExitAnswered {
				t.Fatalf("carried on: exit %d, stderr: %s", code, stderr)
			}
			if said := saidBefore(t, model.Requests()[1]); said == "" || strings.Contains(said, refusalWords) {
				t.Errorf("the refused reply went back to the model as %q", said)
			}
		})
	}
}

func TestAnAnswerTheFilterEndedIsARefusal(t *testing.T) {
	for _, api := range wireAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t,
				scriptedmodel.Filtered("The first step is to").WithUsage(scriptedmodel.Usage{Input: 40, Output: 6}),
				scriptedmodel.Text("Something else."))
			g := newGateway(t, "fs_read")
			dir := t.TempDir()

			code, events, stderr := run(t, model, g, runOpts{dir: dir, configEdit: api.on(model)})
			if end := last(t, events, proto.TypeTurnEnd); code != harness.ExitIncomplete || end.Reason != proto.EndRefused {
				t.Fatalf("exit %d, the turn ended %+v, stderr: %s", code, end, stderr)
			}
			if failure := last(t, events, proto.TypeError); failure.Class != proto.ClassRefusal || failure.Text == "" {
				t.Errorf("the failure: %+v", failure)
			}
			// What arrived before the filter was shown as it came, and the
			// request is counted.
			if got := joined(events, proto.TypeText); got != "The first step is to" {
				t.Errorf("the text that arrived: %q", got)
			}
			if u := last(t, events, proto.TypeUsage).Usage; u == nil || u.Output != 6 {
				t.Errorf("the request's count: %+v", u)
			}

			// What the filter cut short does not go back to the model as
			// its answer.
			if code, _, stderr := run(t, model, g, runOpts{dir: dir, task: "Then say something else.", configEdit: api.on(model)}); code != harness.ExitAnswered {
				t.Fatalf("carried on: exit %d, stderr: %s", code, stderr)
			}
			if said := saidBefore(t, model.Requests()[1]); said == "" || strings.Contains(said, "The first step") {
				t.Errorf("the filtered answer went back to the model as %q", said)
			}
		})
	}
}

func TestARefusalsWordsArePassedOnInBoundedLength(t *testing.T) {
	model := scriptedmodel.New(t, scriptedmodel.Refused(strings.Repeat("no ", 20000)))
	g := newGateway(t, "fs_read")
	_, events, _ := run(t, model, g, runOpts{configEdit: chat(model, nil)})
	failure := last(t, events, proto.TypeError)
	if n := len(failure.Text); failure.Class != proto.ClassRefusal || !strings.Contains(failure.Text, "no no no") || n > 5000 {
		t.Errorf("a refusal of 60000 characters was passed on as %d, class %q", n, failure.Class)
	}
}

func TestTheCallsOfARefusedReplyAreNotRun(t *testing.T) {
	// The word with which each API's server withholds a reply that already
	// holds a call. Chat Completions and the Responses API end such a
	// reply for their filter.
	withheld := map[string]string{"anthropic": "refusal", "chat completions": "content_filter", "responses": "content_filter", "gemini": "SAFETY"}
	for _, api := range wireAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t,
				asks("c1", "fs_read", `{"path":"a.txt"}`).WithText("Reading the file").EndedFor(withheld[api.name]),
				scriptedmodel.Text("Something else."))
			g := newGateway(t, "fs_read")
			dir := t.TempDir()

			code, events, stderr := run(t, model, g, runOpts{dir: dir, configEdit: api.on(model)})
			if end := last(t, events, proto.TypeTurnEnd); code != harness.ExitIncomplete || end.Reason != proto.EndRefused {
				t.Fatalf("exit %d, the turn ended %+v, stderr: %s", code, end, stderr)
			}
			if got := g.called(); len(got) != 0 {
				t.Errorf("a call of the refused reply reached the gateway: %v", got)
			}
			// Neither the reply's text nor its call goes back to the model.
			if code, _, stderr := run(t, model, g, runOpts{dir: dir, task: "Then say something else.", configEdit: api.on(model)}); code != harness.ExitAnswered {
				t.Fatalf("carried on: exit %d, stderr: %s", code, stderr)
			}
			next := model.Requests()[1]
			if said := saidBefore(t, next); said == "" || strings.Contains(said, "Reading the file") {
				t.Errorf("the refused reply went back to the model as %q", said)
			}
			for _, m := range next.Messages {
				if len(m.Calls) != 0 || len(m.Results) != 0 {
					t.Errorf("the next request carries a call or a result of the refused reply: %s", m.Raw)
				}
			}
		})
	}
}

func TestAReplyEndedForAReasonTheHarnessDoesNotKnow(t *testing.T) {
	const reason = "a_reason_of_its_own"
	for _, api := range wireAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t, scriptedmodel.Text("Half an answer").EndedFor(reason))
			g := newGateway(t, "fs_read")

			code, events, stderr := run(t, model, g, runOpts{configEdit: api.on(model)})
			end := last(t, events, proto.TypeTurnEnd)
			if code != harness.ExitIncomplete || end.Reason != proto.EndStopReason || end.StopReason != reason || end.Text != "Half an answer" {
				t.Fatalf("exit %d, the turn ended %+v, stderr: %s", code, end, stderr)
			}
			warned := warnings(events, proto.WarnStopReason)
			if len(warned) != 1 || warned[0].StopReason != reason || !strings.Contains(warned[0].Text, reason) {
				t.Errorf("the warning: %+v", warned)
			}
			if got, want := types(events), "ready text usage warning turn_end"; got != want {
				t.Errorf("events: %s, want %s", got, want)
			}
		})
	}
}

func TestTheCallsOfAReplyEndedForAnUnknownReasonAreNotRun(t *testing.T) {
	const reason = "a_reason_of_its_own"
	for _, api := range wireAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t, asks("c1", "fs_read", `{"path":"a.txt"}`).EndedFor(reason), scriptedmodel.Text("Done."))
			g := newGateway(t, "fs_read")
			dir := t.TempDir()

			code, events, stderr := run(t, model, g, runOpts{dir: dir, configEdit: api.on(model)})
			end := last(t, events, proto.TypeTurnEnd)
			if code != harness.ExitIncomplete || end.Reason != proto.EndStopReason || end.StopReason != reason {
				t.Fatalf("exit %d, the turn ended %+v, stderr: %s", code, end, stderr)
			}
			if got := g.called(); len(got) != 0 {
				t.Errorf("a call of the reply reached the gateway: %v", got)
			}
			// The record is whole: the conversation goes on from it.
			if code, _, stderr := run(t, model, g, runOpts{dir: dir, task: "Go on.", configEdit: api.on(model)}); code != harness.ExitAnswered {
				t.Fatalf("carried on: exit %d, stderr: %s", code, stderr)
			}
		})
	}
}

func TestAnEmptyReplyIsAskedForAgain(t *testing.T) {
	for name, empty := range map[string]scriptedmodel.Step{
		"nothing at all":  scriptedmodel.Text(""),
		"reasoning alone": scriptedmodel.Text("").WithReasoning("The file should be read first."),
	} {
		for _, api := range wireAPIs {
			t.Run(name+"/"+api.name, func(t *testing.T) {
				model := scriptedmodel.New(t, empty, scriptedmodel.Text("The answer."))
				g := newGateway(t, "fs_read")

				code, events, stderr := run(t, model, g, runOpts{configEdit: api.on(model)})
				if end := last(t, events, proto.TypeTurnEnd); code != harness.ExitAnswered || end.Reason != proto.EndAnswered || end.Text != "The answer." {
					t.Fatalf("exit %d, the turn ended %+v, stderr: %s", code, end, stderr)
				}
				if w := warnings(events, proto.WarnEmptyReply); len(w) != 1 || w[0].Count != 1 {
					t.Errorf("warnings for the empty reply: %+v", w)
				}
				// The runner is asked whether the turn ends once, on the
				// answer.
				if n := strings.Count(types(events), proto.TypeTurnEnding); n != 1 {
					t.Errorf("the runner was asked %d times whether the turn ends: %s", n, types(events))
				}
				reqs := model.Requests()
				if len(reqs) != 2 {
					t.Fatalf("%d requests, want 2", len(reqs))
				}
				// The model is told in the runtime's name, after a message
				// of its own that stands for the reply that held nothing.
				if note := lastMessage(t, reqs[1]); !strings.HasPrefix(note.Text, runtimeNote) || !strings.Contains(note.Text, "no text and no tool call") {
					t.Errorf("the model was asked again with: %q", note.Text)
				}
				if said := saidBefore(t, reqs[1]); said == "" || strings.Contains(said, "should be read first") {
					t.Errorf("the empty reply went back to the model as %q", said)
				}
			})
		}
	}
}

func TestTwoEmptyRepliesInARowEndTheTurn(t *testing.T) {
	for _, api := range wireAPIs {
		t.Run(api.name, func(t *testing.T) {
			model := scriptedmodel.New(t, scriptedmodel.Text(""), scriptedmodel.Text(""), scriptedmodel.Text("Something else."))
			g := newGateway(t, "fs_read")
			dir := t.TempDir()

			code, events, stderr := run(t, model, g, runOpts{dir: dir, configEdit: api.on(model)})
			if end := last(t, events, proto.TypeTurnEnd); code != harness.ExitIncomplete || end.Reason != proto.EndEmpty || end.Text != "" {
				t.Fatalf("exit %d, the turn ended %+v, stderr: %s", code, end, stderr)
			}
			if w := warnings(events, proto.WarnEmptyReply); len(w) != 2 || w[0].Count != 1 || w[1].Count != 2 {
				t.Errorf("warnings for the empty replies: %+v", w)
			}
			if strings.Contains(types(events), proto.TypeTurnEnding) {
				t.Errorf("the runner was asked whether a turn with no answer ends: %s", types(events))
			}
			// The conversation goes on from a record the server takes.
			if code, _, stderr := run(t, model, g, runOpts{dir: dir, task: "Then say something else.", configEdit: api.on(model)}); code != harness.ExitAnswered {
				t.Fatalf("carried on: exit %d, stderr: %s", code, stderr)
			}
		})
	}
}

func TestEmptyRepliesThatDoNotFollowOneAnotherAreEachAskedForAgain(t *testing.T) {
	for name, between := range map[string]scriptedmodel.Step{
		"a tool call between them":     asks("c1", "fs_read", `{"path":"a.txt"}`),
		"a cut-off reply between them": scriptedmodel.Cut("The report beg"),
	} {
		t.Run(name, func(t *testing.T) {
			model := scriptedmodel.New(t,
				scriptedmodel.Text(""),
				between,
				scriptedmodel.Text(""),
				scriptedmodel.Text("Done."),
			)
			g := newGateway(t, "fs_read")
			code, events, stderr := run(t, model, g, runOpts{configEdit: set("lengthRecoveries", 1)})
			if end := last(t, events, proto.TypeTurnEnd); code != harness.ExitAnswered || end.Text != "Done." {
				t.Fatalf("exit %d, the turn ended %+v, stderr: %s", code, end, stderr)
			}
			if w := warnings(events, proto.WarnEmptyReply); len(w) != 2 || w[0].Count != 1 || w[1].Count != 1 {
				t.Errorf("warnings for the empty replies: %+v", w)
			}
		})
	}
}
