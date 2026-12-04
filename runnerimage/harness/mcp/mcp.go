// Package mcp is the harness's client of its one tool source: an MCP server
// reached over streamable HTTP with a bearer token. It lists the server's
// tools and calls them, and does nothing else the protocol offers.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// maxAnswer is the largest answer the client reads: a whole JSON body, or
// one event of a stream.
var maxAnswer = 64 << 20

// protocolVersion is the MCP revision the client asks for. The server may
// answer with another it speaks, which the client then uses.
const protocolVersion = "2025-06-18"

// Client is a connection to one MCP server.
type Client struct {
	// URL is the server's streamable HTTP endpoint.
	URL string
	// Token returns the bearer token. It is called for every request.
	Token func() string
	// HTTP sends the requests.
	HTTP *http.Client
	// Name and Version identify the client to the server.
	Name, Version string

	mu       sync.Mutex
	nextID   int64
	session  string
	protocol string
	// reopen is held while a session the server forgot is opened again,
	// so that calls which meet it together open one.
	reopen sync.Mutex
}

// Tool is a tool the server offers.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	// Annotations are what the server says of the tool's behaviour. They
	// are hints, which a server may get wrong.
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// ToolAnnotations are the hints a tool's listing may carry.
type ToolAnnotations struct {
	// ReadOnlyHint says the tool changes nothing.
	ReadOnlyHint bool `json:"readOnlyHint"`
}

// ReadOnly says the tool's listing marks it as changing nothing.
func (t Tool) ReadOnly() bool { return t.Annotations != nil && t.Annotations.ReadOnlyHint }

// Content is one item of a tool's result.
type Content struct {
	// Type is text, image, audio, resource_link, resource, or a type of a
	// later revision.
	Type string `json:"type"`
	Text string `json:"text"`
	// Data and MimeType hold an image or audio, base64-encoded. MimeType
	// is also a linked resource's.
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
	// URI, Name and Description describe a linked resource: one the
	// server names and does not send.
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Resource is an embedded resource: its text, or its bytes
	// base64-encoded in Blob. Its text is content the server marked as its
	// own to pass on whole.
	Resource *struct {
		URI      string `json:"uri"`
		MimeType string `json:"mimeType"`
		Text     string `json:"text"`
		Blob     string `json:"blob"`
	} `json:"resource"`
}

// Result is a tool call's result.
type Result struct {
	Content []Content `json:"content"`
	// StructuredContent is the result as a JSON object, for a tool that
	// declares the shape of its output. Empty when the tool gave none.
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

// Error is a failure to reach the server, or the server's refusal.
type Error struct {
	// Status is the HTTP status, zero when there was none. Code is the
	// JSON-RPC error code, zero when the failure was not one.
	Status  int
	Code    int
	Message string
}

func (e *Error) Error() string {
	switch {
	case e.Code != 0:
		return fmt.Sprintf("tool gateway refused the request (%d): %s", e.Code, e.Message)
	case e.Status != 0:
		return fmt.Sprintf("tool gateway answered HTTP %d: %s", e.Status, e.Message)
	}
	return "tool gateway: " + e.Message
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	ID     *int64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Initialize opens the session. It must be called once before the others.
func (c *Client) Initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": c.Name, "version": c.Version},
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if _, err := c.call(ctx, "initialize", params, &res); err != nil {
		return err
	}
	c.mu.Lock()
	c.protocol = res.ProtocolVersion
	if c.protocol == "" {
		c.protocol = protocolVersion
	}
	c.mu.Unlock()
	return c.notify(ctx, "notifications/initialized", nil)
}

// ListTools returns every tool the server offers, following its pages.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	var all []Tool
	cursor := ""
	for page := 0; page < 1000; page++ {
		var params any
		if cursor != "" {
			params = map[string]string{"cursor": cursor}
		}
		var res struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if _, err := c.call(ctx, "tools/list", params, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			return all, nil
		}
		cursor = res.NextCursor
	}
	return nil, &Error{Message: "the tool list did not end"}
}

// CallTool runs one tool. arguments is the JSON object of its arguments. A
// tool that reports an error is a Result with IsError set; an *Error means
// the call did not reach the tool or the server refused it.
//
// When ctx ends before the answer arrives, the server is told the call is
// cancelled, with ctx's cause as the reason: closing the connection does
// not say so by itself. The error is then ctx's.
func (c *Client) CallTool(ctx context.Context, name string, arguments json.RawMessage) (*Result, error) {
	if len(bytes.TrimSpace(arguments)) == 0 {
		arguments = json.RawMessage(`{}`)
	}
	// A call whose wait is over before it is sent is not sent.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	params := map[string]any{"name": name, "arguments": arguments}
	var res Result
	id, err := c.call(ctx, "tools/call", params, &res)
	if err != nil {
		// An answer that says the call failed needs no cancel.
		if ended := ctx.Err(); ended != nil && errors.Is(err, ended) {
			c.cancel(ctx, id)
		}
		return nil, err
	}
	return &res, nil
}

// cancelWait bounds the notice that a call is cancelled: the call's own
// context has ended by then, and its caller is waiting.
const cancelWait = 3 * time.Second

// cancel tells the server that request id is cancelled. Nothing can be
// done about a notice that does not arrive, so its failure is not reported.
func (c *Client) cancel(ended context.Context, id int64) {
	ctx, done := context.WithTimeout(context.WithoutCancel(ended), cancelWait)
	defer done()
	params := map[string]any{"requestId": id}
	if cause := context.Cause(ended); cause != nil {
		params["reason"] = cause.Error()
	}
	_ = c.notify(ctx, "notifications/cancelled", params)
}

// call sends one request and reads its answer into out. It returns the
// request's id with any error.
//
// A server that no longer knows the session answers 404, which says the
// request was not taken: the client opens a new session, as the protocol
// asks, and sends the request again in it, once.
func (c *Client) call(ctx context.Context, method string, params, out any) (int64, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	session := c.session
	c.mu.Unlock()

	res, err := c.post(ctx, rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params})
	var e *Error
	if err != nil && errors.As(err, &e) && e.Status == http.StatusNotFound && session != "" && method != "initialize" {
		if rerr := c.reopenSession(ctx, session); rerr != nil {
			return id, rerr
		}
		c.mu.Lock()
		c.nextID++
		id = c.nextID
		c.mu.Unlock()
		res, err = c.post(ctx, rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params})
	}
	if err != nil {
		return id, err
	}
	defer func() { _ = res.Body.Close() }()

	answer, err := readAnswer(res, id)
	if err != nil {
		if ctx.Err() != nil {
			return id, ctx.Err()
		}
		return id, err
	}
	if answer.Error != nil {
		return id, &Error{Code: answer.Error.Code, Message: answer.Error.Message}
	}
	if out == nil {
		return id, nil
	}
	if err := json.Unmarshal(answer.Result, out); err != nil {
		return id, &Error{Message: "the answer to " + method + " is not what the protocol describes: " + err.Error()}
	}
	return id, nil
}

// reopenSession opens a new session in place of forgotten, unless another
// call already has. The forgotten one stays the client's until the new one
// is open, so a call made meanwhile meets the same 404 and waits for it.
func (c *Client) reopenSession(ctx context.Context, forgotten string) error {
	c.reopen.Lock()
	defer c.reopen.Unlock()
	c.mu.Lock()
	current := c.session
	c.mu.Unlock()
	if current != forgotten {
		return nil
	}
	return c.Initialize(ctx)
}

func (c *Client) notify(ctx context.Context, method string, params any) error {
	res, err := c.post(ctx, rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	return res.Body.Close()
}

func (c *Client) post(ctx context.Context, msg rpcRequest) (*http.Response, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, &Error{Message: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Message: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.Token != nil {
		if t := c.Token(); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
	}
	c.mu.Lock()
	session, protocol := c.session, c.protocol
	c.mu.Unlock()
	// A new session is asked for with none named, and in no revision: the
	// answer agrees one, which may not be the forgotten session's.
	if msg.Method != "initialize" {
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		if protocol != "" {
			req.Header.Set("MCP-Protocol-Version", protocol)
		}
	}

	res, err := c.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &Error{Message: err.Error()}
	}
	if s := res.Header.Get("Mcp-Session-Id"); s != "" {
		c.mu.Lock()
		c.session = s
		c.mu.Unlock()
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
		_ = res.Body.Close()
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = res.Status
		}
		return nil, &Error{Status: res.StatusCode, Message: msg}
	}
	return res, nil
}

// readAnswer reads the response to request id from a JSON body, or from an
// event stream in which it is one of the messages.
func readAnswer(res *http.Response, id int64) (*rpcResponse, error) {
	tooLarge := &Error{Message: fmt.Sprintf("the answer is larger than %s, the most the harness reads", size(maxAnswer))}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		raw, err := io.ReadAll(io.LimitReader(res.Body, int64(maxAnswer)+1))
		if err != nil {
			return nil, &Error{Message: err.Error()}
		}
		if len(raw) > maxAnswer {
			return nil, tooLarge
		}
		var answer rpcResponse
		if err := json.Unmarshal(raw, &answer); err != nil {
			return nil, &Error{Message: "the answer is not JSON: " + err.Error()}
		}
		return &answer, nil
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 0, min(64<<10, maxAnswer)), maxAnswer)
	var data bytes.Buffer
	// ours says whether the event read so far is the answer.
	ours := func() *rpcResponse {
		defer data.Reset()
		var answer rpcResponse
		if json.Unmarshal(data.Bytes(), &answer) == nil && answer.ID != nil && *answer.ID == id {
			return &answer
		}
		return nil
	}
	for sc.Scan() {
		line := sc.Bytes()
		switch {
		case bytes.HasPrefix(line, []byte("data:")):
			// An event's data lines are joined by newlines.
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.Write(bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("data:")), []byte(" ")))
			if data.Len() > maxAnswer {
				return nil, tooLarge
			}
		case len(line) == 0 && data.Len() > 0:
			if answer := ours(); answer != nil {
				return answer, nil
			}
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, tooLarge
		}
		return nil, &Error{Message: err.Error()}
	}
	// A stream may end with its last event and no blank line after it.
	if data.Len() > 0 {
		if answer := ours(); answer != nil {
			return answer, nil
		}
	}
	return nil, &Error{Message: "the stream ended with no answer"}
}

// size writes a count of bytes in whole KiB or MiB.
func size(n int) string {
	if n >= 1<<20 && n%(1<<20) == 0 {
		return fmt.Sprintf("%d MiB", n>>20)
	}
	return fmt.Sprintf("%d KiB", n>>10)
}
