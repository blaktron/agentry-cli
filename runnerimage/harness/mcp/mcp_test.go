package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// server is a small scripted MCP server over streamable HTTP. Each method
// is answered by its handler, which gets the request and returns the result
// as JSON, or an error. It keeps every request it was sent.
type server struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	got      []request
	sessions int
	// live is the session the server knows; a request naming another is
	// answered 404.
	live string
	// version is the protocol revision the server answers initialize with.
	version string
	// stream answers requests as an event stream, with events before the
	// answer when before is set.
	stream bool
	before []string
	// noTrailingBlank ends a streamed answer with no blank line after it.
	noTrailingBlank bool
	// callsLost answers every tools/call 404, as a server that forgets
	// each session before a call reaches it.
	callsLost bool
	// quiet says nothing of telling its clients of a changed tool list.
	quiet bool
	// cut ends a streamed answer before the answer, after writing cut.
	cut string
	// notices answers a GET, which opens a stream of the server's own
	// messages or takes up a stream that ended after lastEvent; with none,
	// a GET is answered 405. gets is the Last-Event-ID of each GET.
	notices func(w http.ResponseWriter, r *http.Request, lastEvent string)
	gets    []string
	handle  map[string]func(request) (string, *rpcErr)
}

type request struct {
	ID      *int64          `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Session string          `json:"-"`
	Version string          `json:"-"`
	Bearer  string          `json:"-"`
}

type rpcErr struct {
	Code    int
	Message string
}

func newServer(t *testing.T) *server {
	s := &server{t: t, version: protocolVersion, handle: map[string]func(request) (string, *rpcErr){}}
	s.handle["tools/list"] = func(request) (string, *rpcErr) {
		return `{"tools":[{"name":"fs_read","description":"Reads a file.","inputSchema":{"type":"object"}}]}`, nil
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *server) client() *Client {
	return &Client{URL: s.srv.URL + "/mcp", Token: func() string { return "bearer-1" }, HTTP: s.srv.Client(), Name: "test", Version: "1"}
}

func (s *server) requests() []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]request(nil), s.got...)
}

// methods is the methods the server was sent, in order.
func (s *server) methods() string {
	var m []string
	for _, r := range s.requests() {
		m = append(m, r.Method)
	}
	return strings.Join(m, " ")
}

// count is how many times the server was sent method.
func (s *server) count(method string) int {
	n := 0
	for _, r := range s.requests() {
		if r.Method == method {
			n++
		}
	}
	return n
}

// forget ends the session the server knows, as a server that restarted.
func (s *server) forget() {
	s.mu.Lock()
	s.live = "forgotten"
	s.mu.Unlock()
}

// getsMade is how many GETs the server was sent.
func (s *server) getsMade() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.gets...)
}

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.mu.Lock()
		last := r.Header.Get("Last-Event-ID")
		s.gets = append(s.gets, last)
		notices, live := s.notices, s.live
		s.mu.Unlock()
		switch {
		case r.Header.Get("Mcp-Session-Id") != live:
			http.Error(w, "no such session", http.StatusNotFound)
		case notices == nil:
			http.Error(w, "no stream", http.StatusMethodNotAllowed)
		default:
			w.Header().Set("Content-Type", "text/event-stream")
			notices(w, r, last)
		}
		return
	}
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Session, req.Version = r.Header.Get("Mcp-Session-Id"), r.Header.Get("MCP-Protocol-Version")
	req.Bearer = r.Header.Get("Authorization")
	s.mu.Lock()
	s.got = append(s.got, req)
	if req.Method == "initialize" {
		// A new session is asked for in no session and no revision yet:
		// the revision is agreed by the answer.
		if req.Session != "" || req.Version != "" {
			s.mu.Unlock()
			http.Error(w, "initialize names no session and no revision", http.StatusBadRequest)
			return
		}
		s.sessions++
		s.live = fmt.Sprintf("session-%d", s.sessions)
		w.Header().Set("Mcp-Session-Id", s.live)
	} else if req.Session != s.live || s.callsLost && req.Method == "tools/call" {
		s.mu.Unlock()
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	stream, before, bare, cut := s.stream, s.before, s.noTrailingBlank, s.cut
	handle := s.handle[req.Method]
	version, quiet := s.version, s.quiet
	s.mu.Unlock()

	if req.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result string
	var fail *rpcErr
	switch {
	case req.Method == "initialize":
		caps := `{"tools":{"listChanged":true}}`
		if quiet {
			caps = `{"tools":{}}`
		}
		result = fmt.Sprintf(`{"protocolVersion":%q,"capabilities":%s,"serverInfo":{"name":"scripted","version":"1"}}`, version, caps)
	case handle != nil:
		result, fail = handle(req)
	default:
		fail = &rpcErr{Code: -32601, Message: "no such method"}
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, *req.ID, result)
	if fail != nil {
		body = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":%d,"message":%q}}`, *req.ID, fail.Code, fail.Message)
	}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range before {
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", ev)
	}
	if cut != "" && req.Method != "initialize" {
		_, _ = io.WriteString(w, cut)
		return
	}
	end := "\n\n"
	if bare {
		end = "\n"
	}
	_, _ = fmt.Fprintf(w, "event: message\ndata: %s%s", body, end)
}

func open(t *testing.T, s *server) *Client {
	t.Helper()
	c := s.client()
	if err := c.Initialize(t.Context()); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	return c
}

func TestASessionIsOpenedAndNamedOnEveryRequest(t *testing.T) {
	s := newServer(t)
	c := open(t, s)
	if _, err := c.ListTools(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := s.requests()
	if s.methods() != "initialize notifications/initialized tools/list" {
		t.Fatalf("the server was sent %s", s.methods())
	}
	for _, r := range got[1:] {
		if r.Session != "session-1" || r.Version != protocolVersion || r.Bearer != "Bearer bearer-1" {
			t.Errorf("%s was sent with session %q, version %q, %q", r.Method, r.Session, r.Version, r.Bearer)
		}
	}
	if got[0].Session != "" || got[0].Version != "" {
		t.Errorf("initialize named session %q, revision %q", got[0].Session, got[0].Version)
	}
}

// A server that no longer knows the session answers 404, and the client
// opens a new one and sends the request again in it, once.
func TestASessionTheServerForgotIsOpenedAgain(t *testing.T) {
	s := newServer(t)
	s.handle["tools/call"] = func(request) (string, *rpcErr) {
		return `{"content":[{"type":"text","text":"the file's text"}]}`, nil
	}
	c := open(t, s)
	s.forget()
	res, err := c.CallTool(t.Context(), "fs_read", json.RawMessage(`{"path":"a.txt"}`))
	if err != nil {
		t.Fatalf("the call after the server forgot the session: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "the file's text" {
		t.Errorf("result %+v", res)
	}
	if want := "initialize notifications/initialized tools/call initialize notifications/initialized tools/call"; s.methods() != want {
		t.Errorf("the server was sent %s\nwant %s", s.methods(), want)
	}
	if last := s.requests()[5]; last.Session != "session-2" {
		t.Errorf("the call was sent again in session %q", last.Session)
	}
	// A call the new session does not take either is not sent a third time.
	s.mu.Lock()
	s.callsLost = true
	s.mu.Unlock()
	_, err = c.CallTool(t.Context(), "fs_read", json.RawMessage(`{}`))
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusNotFound {
		t.Errorf("a second 404 in a row: %v", err)
	}
	if s.count("initialize") != 3 || s.count("tools/call") != 4 {
		t.Errorf("the session was opened %d times and the call sent %d: %s", s.count("initialize"), s.count("tools/call"), s.methods())
	}
}

// Calls that meet a forgotten session together open one new session.
func TestCallsThatMeetAForgottenSessionTogetherOpenOne(t *testing.T) {
	s := newServer(t)
	s.handle["tools/call"] = func(request) (string, *rpcErr) {
		return `{"content":[{"type":"text","text":"ok"}]}`, nil
	}
	c := open(t, s)
	s.forget()
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.CallTool(context.Background(), "fs_read", nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("a call: %v", err)
		}
	}
	if n := s.count("initialize"); n != 2 {
		t.Errorf("the session was opened %d times, want 2 (the first and one more): %s", n, s.methods())
	}
}

func TestTheNewestRevisionIsOfferedAndAnOlderOneSpokenWhenTheServerAnswersIt(t *testing.T) {
	for _, version := range []string{"2025-11-25", "2025-06-18", "2025-03-26"} {
		s := newServer(t)
		s.version = version
		c := open(t, s)
		if _, err := c.ListTools(t.Context()); err != nil {
			t.Fatal(err)
		}
		if r := s.requests()[0]; !strings.Contains(string(r.Params), `"protocolVersion":"2025-11-25"`) {
			t.Errorf("initialize asked for %s", r.Params)
		}
		for _, r := range s.requests()[1:] {
			if r.Version != version {
				t.Errorf("answered in %s, %s was sent as revision %q", version, r.Method, r.Version)
			}
		}
	}
}

func TestAServerThatNamesNoRevisionIsSpokenToInTheClients(t *testing.T) {
	s := newServer(t)
	s.version = ""
	c := open(t, s)
	if _, err := c.ListTools(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r := s.requests()[2]; r.Version != protocolVersion {
		t.Errorf("tools/list was sent as revision %q", r.Version)
	}
}

func TestTheToolListIsReadPageByPage(t *testing.T) {
	s := newServer(t)
	s.handle["tools/list"] = func(r request) (string, *rpcErr) {
		var p struct{ Cursor string }
		_ = json.Unmarshal(r.Params, &p)
		switch p.Cursor {
		case "":
			return `{"tools":[{"name":"a"},{"name":"b"}],"nextCursor":"page-2"}`, nil
		case "page-2":
			return `{"tools":[{"name":"c"}],"nextCursor":"page-3"}`, nil
		case "page-3":
			return `{"tools":[{"name":"d"}]}`, nil
		}
		return "", &rpcErr{Code: -32602, Message: "no such cursor"}
	}
	tools, err := open(t, s).ListTools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "a,b,c,d" || strings.Count(s.methods(), "tools/list") != 3 {
		t.Errorf("tools %v after %s", names, s.methods())
	}
}

func TestAToolListThatNeverEndsIsRefused(t *testing.T) {
	s := newServer(t)
	s.handle["tools/list"] = func(request) (string, *rpcErr) {
		return `{"tools":[{"name":"a"}],"nextCursor":"again"}`, nil
	}
	_, err := open(t, s).ListTools(t.Context())
	if err == nil || !strings.Contains(err.Error(), "did not end") {
		t.Errorf("a list with no last page: %v", err)
	}
}

// The tools are read each time they are asked for.
func TestTheToolListIsReadEachTimeItIsAskedFor(t *testing.T) {
	s := newServer(t)
	c := open(t, s)
	first, err := c.ListTools(t.Context())
	if err != nil || len(first) != 1 {
		t.Fatalf("%v %v", first, err)
	}
	s.mu.Lock()
	s.handle["tools/list"] = func(request) (string, *rpcErr) {
		return `{"tools":[{"name":"fs_read"},{"name":"fs_write"}]}`, nil
	}
	s.mu.Unlock()
	second, err := c.ListTools(t.Context())
	if err != nil || len(second) != 2 || second[1].Name != "fs_write" {
		t.Errorf("the list after it changed: %v %v", second, err)
	}
}

// A streamed answer may come after notifications and other messages, and
// its last event may end the stream with no blank line after it.
func TestAStreamedAnswerIsFoundAmongOtherMessages(t *testing.T) {
	for _, bare := range []bool{false, true} {
		s := newServer(t)
		s.stream, s.noTrailingBlank = true, bare
		s.before = []string{
			`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":1,"progress":50}}`,
			`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`,
			`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"working"}}`,
			// An answer to another request is not this one's.
			`{"jsonrpc":"2.0","id":999,"result":{"content":[{"type":"text","text":"not this"}]}}`,
		}
		s.handle["tools/call"] = func(request) (string, *rpcErr) {
			return `{"content":[{"type":"text","text":"line one\nline two"}]}`, nil
		}
		res, err := open(t, s).CallTool(t.Context(), "fs_read", nil)
		if err != nil {
			t.Errorf("no blank line at the end %v: %v", bare, err)
			continue
		}
		if len(res.Content) != 1 || res.Content[0].Text != "line one\nline two" {
			t.Errorf("no blank line at the end %v: %+v", bare, res)
		}
	}
}

func TestAStreamThatEndsWithNoAnswerIsAnError(t *testing.T) {
	s := newServer(t)
	s.quiet = true
	c := open(t, s)
	// A stream of a notification and an answer to no request of the
	// client's.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":4242,\"result\":{\"content\":[]}}\n\n")
	}))
	defer srv.Close()
	c.URL = srv.URL
	_, err := c.CallTool(t.Context(), "fs_read", nil)
	if err == nil || !strings.Contains(err.Error(), "ended with no answer") {
		t.Errorf("a stream with no answer: %v", err)
	}
}

func TestAResultIsReadInEachOfItsForms(t *testing.T) {
	s := newServer(t)
	s.handle["tools/call"] = func(request) (string, *rpcErr) {
		return `{"content":[
			{"type":"text","text":"two files"},
			{"type":"image","data":"aGVsbG8=","mimeType":"image/png"},
			{"type":"audio","data":"UklGRg==","mimeType":"audio/wav"},
			{"type":"resource_link","uri":"file:///work/b.txt","name":"b.txt","mimeType":"text/plain","description":"The second file."},
			{"type":"resource","resource":{"uri":"file:///work/a.txt","mimeType":"text/plain","text":"a's text"}},
			{"type":"resource","resource":{"uri":"file:///work/c.bin","mimeType":"application/octet-stream","blob":"AAEC"}},
			{"type":"a kind of a later revision","text":"?"}
		],"structuredContent":{"files":["a.txt","b.txt"]},"isError":false}`, nil
	}
	res, err := open(t, s).CallTool(t.Context(), "fs_list", nil)
	if err != nil {
		t.Fatal(err)
	}
	c := res.Content
	if len(c) != 7 {
		t.Fatalf("%d items, want 7: %+v", len(c), c)
	}
	if c[0].Type != "text" || c[0].Text != "two files" {
		t.Errorf("text: %+v", c[0])
	}
	if c[1].Type != "image" || c[1].Data != "aGVsbG8=" || c[1].MimeType != "image/png" {
		t.Errorf("image: %+v", c[1])
	}
	if c[2].Type != "audio" || c[2].Data != "UklGRg==" || c[2].MimeType != "audio/wav" {
		t.Errorf("audio: %+v", c[2])
	}
	if c[3].Type != "resource_link" || c[3].URI != "file:///work/b.txt" || c[3].Name != "b.txt" || c[3].MimeType != "text/plain" || c[3].Description != "The second file." {
		t.Errorf("resource link: %+v", c[3])
	}
	if c[4].Resource == nil || c[4].Resource.URI != "file:///work/a.txt" || c[4].Resource.Text != "a's text" {
		t.Errorf("embedded resource: %+v", c[4])
	}
	if c[5].Resource == nil || c[5].Resource.Blob != "AAEC" || c[5].Resource.MimeType != "application/octet-stream" {
		t.Errorf("embedded binary resource: %+v", c[5])
	}
	if string(res.StructuredContent) != `{"files":["a.txt","b.txt"]}` {
		t.Errorf("structured content: %s", res.StructuredContent)
	}
}

func TestAToolsErrorIsAResultAndTheServersRefusalIsAnError(t *testing.T) {
	s := newServer(t)
	s.handle["tools/call"] = func(r request) (string, *rpcErr) {
		if strings.Contains(string(r.Params), "missing") {
			return `{"content":[{"type":"text","text":"no such file"}],"isError":true}`, nil
		}
		return "", &rpcErr{Code: -32602, Message: "unknown tool: fs_burn"}
	}
	c := open(t, s)
	res, err := c.CallTool(t.Context(), "fs_read", json.RawMessage(`{"path":"missing"}`))
	if err != nil || !res.IsError || res.Content[0].Text != "no such file" {
		t.Errorf("a tool's error: %+v %v", res, err)
	}
	_, err = c.CallTool(t.Context(), "fs_burn", json.RawMessage(`{}`))
	var e *Error
	if !errors.As(err, &e) || e.Code != -32602 || !strings.Contains(err.Error(), "unknown tool: fs_burn") {
		t.Errorf("the server's refusal: %v", err)
	}
}

func TestACallWithNoArgumentsSendsAnEmptyObject(t *testing.T) {
	s := newServer(t)
	s.handle["tools/call"] = func(request) (string, *rpcErr) { return `{"content":[]}`, nil }
	c := open(t, s)
	for _, args := range []json.RawMessage{nil, json.RawMessage("  ")} {
		if _, err := c.CallTool(t.Context(), "fs_read", args); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range s.requests()[2:] {
		if !strings.Contains(string(r.Params), `"arguments":{}`) {
			t.Errorf("sent %s", r.Params)
		}
	}
}

// An answer larger than the client takes is refused with its size said,
// whether it comes whole or as an event of a stream.
func TestAnAnswerPastTheSizeCapIsRefused(t *testing.T) {
	old := maxAnswer
	maxAnswer = 4 << 10
	t.Cleanup(func() { maxAnswer = old })
	for _, stream := range []bool{false, true} {
		s := newServer(t)
		s.stream = stream
		big := strings.Repeat("x", 8<<10)
		s.handle["tools/call"] = func(request) (string, *rpcErr) {
			return `{"content":[{"type":"text","text":"` + big + `"}]}`, nil
		}
		_, err := open(t, s).CallTool(t.Context(), "fs_read", nil)
		if err == nil || !strings.Contains(err.Error(), "larger than 4 KiB") {
			t.Errorf("streamed %v: an answer past the cap: %v", stream, err)
		}
	}
}

func TestAnAnswerThatIsNotJSONIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "<html>gateway error</html>")
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, HTTP: srv.Client()}
	if err := c.Initialize(t.Context()); err == nil || !strings.Contains(err.Error(), "not JSON") {
		t.Errorf("an answer that is not JSON: %v", err)
	}
}

func TestAnHTTPFailureCarriesTheStatusAndTheServersWords(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bearer refused", http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, HTTP: srv.Client(), Token: func() string { return "wrong" }}
	err := c.Initialize(t.Context())
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusUnauthorized || !strings.Contains(err.Error(), "bearer refused") {
		t.Errorf("a refused bearer: %v", err)
	}
}

// A call whose wait ends first is cancelled at the server by its request's
// id, and one that is over before it is sent is not sent.
func TestACallGivenUpIsCancelledAtTheServer(t *testing.T) {
	s := newServer(t)
	arrived, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	s.handle["tools/call"] = func(request) (string, *rpcErr) {
		close(arrived)
		<-release
		return `{"content":[]}`, nil
	}
	c := open(t, s)
	ctx, cancel := context.WithCancelCause(t.Context())
	go func() {
		<-arrived
		cancel(errors.New("the turn was stopped"))
	}()
	if _, err := c.CallTool(ctx, "fs_read", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("the call: %v", err)
	}
	got := s.requests()
	last := got[len(got)-1]
	var p struct {
		RequestID int64  `json:"requestId"`
		Reason    string `json:"reason"`
	}
	_ = json.Unmarshal(last.Params, &p)
	if last.Method != "notifications/cancelled" || last.ID != nil || p.RequestID != *got[len(got)-2].ID || p.Reason != "the turn was stopped" {
		t.Errorf("the server was told %s %s", last.Method, last.Params)
	}
	before := len(s.requests())
	if _, err := c.CallTool(ctx, "fs_read", nil); !errors.Is(err, context.Canceled) || len(s.requests()) != before {
		t.Errorf("a call over before it was sent: %v, %d requests sent", err, len(s.requests())-before)
	}
}

// eventually waits up to two seconds for ok.
func eventually(t *testing.T, ok func() bool) bool {
	t.Helper()
	for range 200 {
		if ok() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return ok()
}

func TestAChangedToolListIsNoticedOnACallsStream(t *testing.T) {
	s := newServer(t)
	s.stream = true
	s.handle["tools/call"] = func(request) (string, *rpcErr) { return `{"content":[]}`, nil }
	c := open(t, s)
	s.mu.Lock()
	s.before = []string{`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`}
	s.mu.Unlock()
	if c.ToolsChanged() {
		t.Fatal("a change was noticed before any was sent")
	}
	if _, err := c.CallTool(t.Context(), "fs_read", nil); err != nil {
		t.Fatal(err)
	}
	if !c.ToolsChanged() {
		t.Error("the change sent among a call's messages was not noticed")
	}
	if c.ToolsChanged() {
		t.Error("a change was reported twice")
	}
}

func TestAChangedToolListIsNoticedOnTheServersOwnStream(t *testing.T) {
	s := newServer(t)
	s.notices = func(w http.ResponseWriter, r *http.Request, _ string) {
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	c := s.client()
	if err := c.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if !eventually(t, c.ToolsChanged) {
		t.Errorf("the change the server sent of its own accord was not noticed (GETs %q)", s.getsMade())
	}
}

func TestNoStreamIsOpenedWhenTheServerSaysNothingOfChanges(t *testing.T) {
	s := newServer(t)
	s.quiet = true
	c := open(t, s)
	if _, err := c.ListTools(t.Context()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(s.getsMade()); n != 0 {
		t.Errorf("%d streams were opened", n)
	}
}

func TestAServerWithNoStreamOfItsOwnIsNotAskedAgainAndAFailingOneIs(t *testing.T) {
	// openSoon opens a client that waits at most 5ms between attempts.
	openSoon := func(s *server) {
		c := s.client()
		c.longestWait = 5 * time.Millisecond
		if err := c.Initialize(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	s := newServer(t)
	openSoon(s)
	time.Sleep(150 * time.Millisecond)
	if n := len(s.getsMade()); n != 1 {
		t.Errorf("a server that answered 405 was asked %d times", n)
	}

	s = newServer(t)
	s.notices = func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.WriteHeader(http.StatusInternalServerError)
	}
	openSoon(s)
	if !eventually(t, func() bool { return len(s.getsMade()) >= 3 }) {
		t.Errorf("a server that failed was asked %d times", len(s.getsMade()))
	}
}

// A stream that ends after an event with an id and before the answer is
// taken up where it ended, after the wait the server asked for.
func TestAStreamThatEndsBeforeItsAnswerIsTakenUpWhereItEnded(t *testing.T) {
	s := newServer(t)
	s.stream = true
	s.cut = "id: 7\nretry: 10\ndata: \n\n"
	s.quiet = true
	s.handle["tools/call"] = func(request) (string, *rpcErr) { return `{"content":[]}`, nil }
	c := open(t, s)
	var callID int64
	s.notices = func(w http.ResponseWriter, _ *http.Request, last string) {
		if last != "7" {
			return
		}
		_, _ = fmt.Fprintf(w, "id: 8\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"taken up\"}]}}\n\n", callID)
	}
	callID = 2 // initialize is 1
	res, err := c.CallTool(t.Context(), "fs_read", nil)
	if err != nil {
		t.Fatalf("%v (GETs %q)", err, s.getsMade())
	}
	if len(res.Content) != 1 || res.Content[0].Text != "taken up" {
		t.Errorf("the answer read: %+v", res)
	}
	if got := s.getsMade(); len(got) != 1 || got[0] != "7" {
		t.Errorf("the stream was taken up with %q", got)
	}
}

func TestAStreamThatNeverAnswersIsTakenUpAFewTimesThenGivenUp(t *testing.T) {
	s := newServer(t)
	s.stream = true
	s.cut = "id: 1\nretry: 1\ndata: \n\n"
	s.notices = func(w http.ResponseWriter, _ *http.Request, last string) {
		_, _ = fmt.Fprintf(w, "id: %s0\nretry: 1\ndata: \n\n", last)
	}
	s.handle["tools/call"] = func(request) (string, *rpcErr) { return `{"content":[]}`, nil }
	s.quiet = true
	_, err := open(t, s).CallTool(t.Context(), "fs_read", nil)
	if err == nil || !strings.Contains(err.Error(), "ended with no answer") {
		t.Errorf("a stream that never answers: %v", err)
	}
	if got := s.getsMade(); strings.Join(got, ",") != "1,10,100" {
		t.Errorf("the stream was taken up with %q", got)
	}
}
