package toolsrv

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/blaktron/agentry-cli/runnerimage/webscan"
)

// A persistent agent's browser that AI Review reads. The browser server
// runs in a container of its own that holds no key, no share and no data
// volume, and answers MCP over HTTP on a network only this server shares
// with it. The browser tools are this server's: each call is forwarded to
// the browser server, and everything it answers with is read by AI Review
// before the agent sees it, withheld when flagged or not scanned, as a web
// page is. The agent never reaches the browser server directly.

// BrowserHub is the spec's browser hub.
type BrowserHub struct {
	// URL is the browser server's MCP endpoint (http://<name>:<port>/mcp):
	// the engine stamps it into the run's own copy of the spec.
	URL string `json:"url,omitempty"`
	// Dir is where the browser server's output folder is mounted
	// read-only: a snapshot a result names is read from it and given in the
	// result, so what AI Review reads is what the agent is given.
	Dir string `json:"dir"`
}

// BrowserHubTools are the browser tools a reviewed browser gives, named as
// @playwright/mcp 0.0.83 does. Every result is text AI Review can read: the
// tools whose results are an image or a file (browser_take_screenshot,
// browser_pdf_save) are not among them, and neither are the tools that run
// code in the page's origin beyond the page's own script (browser_run_code_unsafe)
// or take a file from this computer (browser_file_upload).
var BrowserHubTools = []string{
	"browser_click", "browser_close", "browser_console_messages", "browser_drag", "browser_drop",
	"browser_emulate_media", "browser_evaluate", "browser_fill_form", "browser_find",
	"browser_generate_locator", "browser_handle_dialog", "browser_hover", "browser_navigate",
	"browser_navigate_back", "browser_network_request", "browser_network_requests",
	"browser_press_key", "browser_resize", "browser_select_option", "browser_snapshot",
	"browser_tabs", "browser_type", "browser_verify_element_visible", "browser_verify_list_visible",
	"browser_verify_text_visible", "browser_verify_value", "browser_wait_for",
}

const (
	// browserCallTimeout bounds one forwarded call.
	browserCallTimeout = 3 * time.Minute
	// maxBrowserBody bounds a response read from the browser server.
	maxBrowserBody = 8 << 20
	// browserProtocol is the MCP revision the hub speaks to the browser server.
	browserProtocol = "2025-06-18"
)

// browserSnapshotLink is the line a result names its snapshot file in.
var browserSnapshotLink = regexp.MustCompile(`(?m)^- \[Snapshot\]\(\./([A-Za-z0-9._-]+\.yml)\)$`)

// browserHubClient is the MCP client of the browser server.
type browserHubClient struct {
	url  string
	http *http.Client

	openMu  sync.Mutex
	mu      sync.Mutex
	session string
	nextID  int
}

func newBrowserHubClient(url string) *browserHubClient {
	return &browserHubClient{url: url, http: &http.Client{
		Transport: &http.Transport{Proxy: nil, DisableCompression: true, MaxIdleConns: 2, IdleConnTimeout: 30 * time.Second},
	}}
}

// hubTool is a tool as the browser server lists it.
type hubTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// hubContent is one item of a tool result.
type hubContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// hubResult is a tool result.
type hubResult struct {
	Content []hubContent `json:"content"`
	IsError bool         `json:"isError"`
}

var errNoSession = errors.New("the browser server has no such session")

// post sends one JSON-RPC message and, for a request, returns its result.
func (c *browserHubClient) post(ctx context.Context, msg map[string]any, wantID int) (json.RawMessage, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	c.mu.Lock()
	sid := c.session
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if id := resp.Header.Get("Mcp-Session-Id"); id != "" && wantID != 0 {
		c.mu.Lock()
		if c.session == "" {
			c.session = id
		}
		c.mu.Unlock()
	}
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest && sid != "":
		return nil, errNoSession
	case resp.StatusCode/100 != 2:
		return nil, fmt.Errorf("the browser server answered %d", resp.StatusCode)
	case wantID == 0:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil, nil
	}
	return readHubReply(io.LimitReader(resp.Body, maxBrowserBody+1), wantID)
}

// readHubReply reads the response to request id from an event stream or a
// plain JSON body.
func readHubReply(r io.Reader, id int) (json.RawMessage, error) {
	type reply struct {
		ID     *int            `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	br := bufio.NewReaderSize(r, 64<<10)
	var data bytes.Buffer
	handle := func(b []byte) (json.RawMessage, bool, error) {
		var rp reply
		if err := json.Unmarshal(b, &rp); err != nil || rp.ID == nil || *rp.ID != id {
			return nil, false, nil
		}
		if rp.Error != nil {
			return nil, true, errors.New("the browser server refused the request")
		}
		return rp.Result, true, nil
	}
	for {
		line, err := br.ReadBytes('\n')
		if int64(data.Len()+len(line)) > maxBrowserBody {
			return nil, errors.New("the browser server's answer is too large")
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		switch {
		case bytes.HasPrefix(trimmed, []byte("data:")):
			data.Write(bytes.TrimPrefix(bytes.TrimPrefix(trimmed, []byte("data:")), []byte(" ")))
		case len(trimmed) == 0 && data.Len() > 0:
			if res, ok, herr := handle(data.Bytes()); ok {
				return res, herr
			}
			data.Reset()
		case len(trimmed) > 0 && trimmed[0] == '{' && data.Len() == 0:
			// A plain JSON body.
			data.Write(trimmed)
		}
		if err != nil {
			break
		}
	}
	if data.Len() > 0 {
		if res, ok, herr := handle(data.Bytes()); ok {
			return res, herr
		}
	}
	return nil, errors.New("the browser server did not answer")
}

// request sends a request, opening the session first when there is none,
// and again once if the server lost it.
func (c *browserHubClient) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	for attempt := 0; ; attempt++ {
		if err := c.open(ctx); err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.nextID++
		id := c.nextID
		c.mu.Unlock()
		res, err := c.post(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}, id)
		if errors.Is(err, errNoSession) && attempt == 0 {
			c.mu.Lock()
			c.session = ""
			c.mu.Unlock()
			continue
		}
		return res, err
	}
}

// open starts the session when there is none.
func (c *browserHubClient) open(ctx context.Context) error {
	c.openMu.Lock()
	defer c.openMu.Unlock()
	c.mu.Lock()
	have := c.session != ""
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	if have {
		return nil
	}
	init := map[string]any{"jsonrpc": "2.0", "id": id, "method": "initialize", "params": map[string]any{
		"protocolVersion": browserProtocol, "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "agentry-tools", "version": "1"},
	}}
	if _, err := c.post(ctx, init, id); err != nil {
		return err
	}
	c.mu.Lock()
	ok := c.session != ""
	c.mu.Unlock()
	if !ok {
		return errors.New("the browser server opened no session")
	}
	_, err := c.post(ctx, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, 0)
	return err
}

// listTools asks the browser server for its tools.
func (c *browserHubClient) listTools(ctx context.Context) (map[string]hubTool, error) {
	raw, err := c.request(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Tools []hubTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errors.New("the browser server's tool list is not one")
	}
	m := map[string]hubTool{}
	for _, t := range out.Tools {
		m[t.Name] = t
	}
	return m, nil
}

// callTool forwards one call.
func (c *browserHubClient) callTool(ctx context.Context, name string, args json.RawMessage) (hubResult, error) {
	var a any = map[string]any{}
	if len(bytes.TrimSpace(args)) > 0 && string(bytes.TrimSpace(args)) != "null" {
		a = args
	}
	raw, err := c.request(ctx, "tools/call", map[string]any{"name": name, "arguments": a})
	if err != nil {
		return hubResult{}, err
	}
	var res hubResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return hubResult{}, errors.New("the browser server's result is not one")
	}
	return res, nil
}

// hub is the server's browser hub, built on first use.
func (s *server) hub() *browserHubClient {
	s.hubOnce.Do(func() {
		if h := s.spec.BrowserHub; h != nil && s.hubClient == nil {
			s.hubClient = newBrowserHubClient(h.URL)
		}
	})
	return s.hubClient
}

// hubDefinitions are the browser tools' descriptions and schemas
// (browserhub_defs.go), decoded once.
var hubDefinitions = sync.OnceValue(func() map[string]hubTool {
	var raw map[string]hubTool
	if err := json.Unmarshal([]byte(browserHubDefinitions), &raw); err != nil {
		panic("toolsrv: the browser tools' definitions are not JSON: " + err.Error())
	}
	for name, t := range raw {
		t.Name = name
		raw[name] = t
	}
	return raw
})

// hubDefinition is a browser tool's description and schema.
func hubDefinition(name string) (string, map[string]any) {
	t, ok := hubDefinitions()[name]
	if !ok {
		return "A browser tool (" + name + ").", map[string]any{"type": "object"}
	}
	// A copy, since the server adds to a schema.
	schema := map[string]any{}
	b, _ := json.Marshal(t.InputSchema)
	_ = json.Unmarshal(b, &schema)
	desc := strings.TrimSpace(t.Description) + " Everything it brings back is read by AI Review before you see it; what it flags is withheld, and a screenshot or a saved file is not given."
	return desc, schema
}

// toolBrowser answers a browser tool: the call is forwarded to the browser
// server and its result read by AI Review.
func (s *server) toolBrowser(name string) func(*server, json.RawMessage) (string, bool) {
	return func(s *server, raw json.RawMessage) (string, bool) {
		h := s.hub()
		if h == nil {
			return name + ": the browser is not set up", true
		}
		var args map[string]json.RawMessage
		if len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
			if err := json.Unmarshal(raw, &args); err != nil {
				return name + ": the arguments are not an object", true
			}
		}
		if _, ok := args["filename"]; ok {
			// A saved file is not read by AI Review and is not reachable.
			return name + ": filename is not available: results come back in the answer, read by AI Review", true
		}
		ctx, cancel := context.WithTimeout(context.Background(), browserCallTimeout)
		defer cancel()
		res, err := h.callTool(ctx, name, raw)
		if err != nil {
			_, _ = fmt.Fprintf(s.logw, "browser: %s: %v\n", name, err)
			return name + ": the browser did not answer: " + err.Error(), true
		}
		return s.reviewBrowserResult(name, res)
	}
}

// reviewBrowserResult gives what a browser result carries, as text, once AI
// Review has read it. The text read is the text given: a snapshot file the
// result names is read from the output folder and put in its place, and
// anything that is not text is left out and said so.
func (s *server) reviewBrowserResult(name string, res hubResult) (string, bool) {
	var parts []string
	dropped := false
	for _, c := range res.Content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
			continue
		}
		dropped = true
	}
	text := strings.Join(parts, "\n")
	text = s.inlineSnapshots(text)
	if dropped {
		text += "\n[Part of this result was not text, and AI Review reads text alone: it is not given.]"
	}
	if limit := s.webText(); len(text) > limit {
		text = clipUTF8(text, int(limit)) + "\n[The rest of this result is cut: it is longer than one result.]"
	}
	if strings.TrimSpace(text) == "" {
		return text, res.IsError
	}
	r := s.scan(webscan.SourcePage, text)
	s.record(LedgerEntry{Tool: name, Source: webscan.SourcePage, Bytes: len(text), Result: r})
	if !r.Passed() {
		return fmt.Sprintf("withheld: this result of %s was not given to you, because %s.\nDo not use it, and do not guess at what the page said; say that the page was withheld.", name, r.Reason()), false
	}
	return text, res.IsError
}

// inlineSnapshots puts a result's snapshot file in its place. A file that
// cannot be read, is not a regular file in the output folder or is longer
// than the scanner takes is said so in its place.
func (s *server) inlineSnapshots(text string) string {
	h := s.spec.BrowserHub
	if h == nil || h.Dir == "" {
		return text
	}
	return browserSnapshotLink.ReplaceAllStringFunc(text, func(link string) string {
		m := browserSnapshotLink.FindStringSubmatch(link)
		data, err := readHubFile(h.Dir, m[1], webscan.MaxPartsText)
		if err != nil {
			return "- [The page's snapshot was not given: " + err.Error() + "]"
		}
		return "- Snapshot:\n```yaml\n" + data + "\n```"
	})
}

// readHubFile reads a regular file of the output folder by its name, which
// holds no path, at most max bytes.
func readHubFile(dir, name string, max int) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", errors.New("the output folder is not there")
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(name)
	if err != nil {
		return "", errors.New("the file is not there")
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return "", errors.New("it is not a regular file")
	}
	if st.Size() > int64(max) {
		return "", errors.New("it is longer than AI Review reads")
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil || len(b) > max {
		return "", errors.New("the file could not be read")
	}
	if !utf8.Valid(b) {
		return "", errors.New("it is not text")
	}
	return string(b), nil
}

// clipUTF8 cuts s to at most n bytes, never inside a character.
func clipUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
