package scriptedservice

import (
	"bufio"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
)

// markerRE finds the marker that names a script.
var markerRE = regexp.MustCompile(`scripted-model:([A-Za-z0-9][A-Za-z0-9._-]{0,63})`)

// maxBody is the largest request body the service reads.
const maxBody = 32 << 20

// Upstream is the real model server that unmarked requests pass through to.
type Upstream struct {
	// BaseURL is the server's base address, such as http://host:8000/v1. A
	// request's path has its leading /v1 replaced by it.
	BaseURL string
	// Model, when set, replaces the model a passed-through request names.
	Model string
	// Key is the server's key. The client's own key is never passed on.
	Key string
	// APIs are the wire APIs the server serves, of Chat Completions, the
	// Responses API and Anthropic Messages. A request in any other is
	// answered 501. Gemini is never passed through: it names its model in a
	// path outside the base address.
	APIs []scriptedmodel.API
}

// Config is what a Service serves.
type Config struct {
	// Scripts are the scripts a marker can name.
	Scripts map[string]*Script
	// Key, when set, is the key every client must present (as a bearer
	// token, x-api-key or x-goog-api-key). Without it the endpoint would
	// spend the upstream's key for anyone who can reach it.
	Key string
	// Upstream is where unmarked requests go. Nil answers them 502.
	Upstream *Upstream
	// RecordSize is how many requests the record keeps; 0 keeps
	// DefaultRecordSize.
	RecordSize int
	// KeepAliveEvery is how often a held, streamed reply sends a
	// keep-alive delta; 0 is DefaultKeepAliveEvery.
	KeepAliveEvery time.Duration
}

const (
	// DefaultRecordSize is how many requests the record keeps by default.
	DefaultRecordSize = 500
	// DefaultKeepAliveEvery is how often a held, streamed reply sends a
	// keep-alive delta by default: well inside the few minutes a client
	// waits on a silent stream.
	DefaultKeepAliveEvery = 20 * time.Second
)

// defaultUsage is the token count a scripted reply reports unless its step
// says otherwise.
var defaultUsage = scriptedmodel.Usage{Input: 100, Output: 10}

// toolSeparators are what a runner may put between a server's prefix and a
// tool's own name.
var toolSeparators = []string{"__", "_", ".", "/", ":", "-"}

// Service is the model endpoint.
type Service struct {
	cfg    Config
	client *http.Client
	quit   chan struct{}
	once   sync.Once
	n      atomic.Int64
	rec    *record
}

// New makes a Service.
func New(cfg Config) *Service {
	size := cfg.RecordSize
	if size <= 0 {
		size = DefaultRecordSize
	}
	// No overall timeout: a passed-through stream may run for many minutes.
	// No redirect is followed, so the upstream's key is never sent to
	// another address.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}}
	if cfg.KeepAliveEvery <= 0 {
		cfg.KeepAliveEvery = DefaultKeepAliveEvery
	}
	return &Service{cfg: cfg, client: client, quit: make(chan struct{}), rec: newRecord(size)}
}

// Close ends every reply the service is holding open.
func (s *Service) Close() { s.once.Do(func() { close(s.quit) }) }

// ServeHTTP answers one model request.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	entry := Entry{Time: start.UTC()}
	defer func() {
		entry.Status = sw.status
		entry.DurationMs = time.Since(start).Milliseconds()
		s.rec.add(entry)
	}()

	if p := r.URL.Path; p == "" || path.Clean(p) != p || strings.ContainsRune(r.URL.EscapedPath(), '%') {
		// A path that is not in its clean form could name somewhere
		// outside the upstream's base address once it is passed on.
		entry.Outcome = outcomeRefused
		writeError(sw, http.StatusNotFound, "the path is not in its clean form")
		return
	}
	if s.cfg.Key != "" && !s.keyOK(r) {
		entry.Outcome = outcomeRefused
		writeError(sw, http.StatusUnauthorized, "the key presented is not this endpoint's key")
		return
	}
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		entry.Outcome = outcomeModels
		s.models(sw, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		entry.Outcome = outcomeRefused
		writeError(sw, http.StatusBadRequest, "the request body could not be read")
		return
	}
	if len(body) > maxBody {
		entry.Outcome = outcomeRefused
		writeError(sw, http.StatusRequestEntityTooLarge, "the request body is too large")
		return
	}
	req := scriptedmodel.ParseRequest(r, body)
	entry.API, entry.Model, entry.Tools = req.API.String(), clip(req.Model), clipAll(req.Tools)
	if req.API == scriptedmodel.Unknown {
		entry.Outcome = outcomeRefused
		writeError(sw, http.StatusNotFound, "no model API is served at "+r.URL.Path)
		return
	}
	n := int(s.n.Add(1))

	name, marked := Marker(req)
	if !marked {
		entry.Outcome, entry.Turn = outcomeForwarded, Turn(req)
		s.forward(sw, r, body, req, n)
		return
	}
	entry.Script = name
	script, ok := s.cfg.Scripts[name]
	if !ok {
		entry.Outcome = outcomeRefused
		scriptedmodel.Status(http.StatusBadRequest, "scripted-model: there is no script named "+name).Answer(sw, r, req, n, s.quit)
		return
	}
	turn := Turn(req)
	entry.Turn, entry.Outcome = turn, outcomeScripted
	script.stepAt(turn, req.Tools, s.cfg.KeepAliveEvery).Answer(sw, r, req, n, s.quit)
}

// Marker finds the script a request names, in its system text or its first
// user message, and reports whether it names one. Nothing else selects a
// script: a request without a marker is never answered from one.
func Marker(req scriptedmodel.Request) (string, bool) {
	if m := markerRE.FindStringSubmatch(req.System); m != nil {
		return m[1], true
	}
	for _, msg := range req.Messages {
		if msg.Role != "user" {
			continue
		}
		if m := markerRE.FindStringSubmatch(msg.Text); m != nil {
			return m[1], true
		}
		break
	}
	return "", false
}

// Turn is the number of model turns the conversation already holds: each
// unbroken run of assistant messages is one turn, since the Responses API
// sends a turn's reasoning, text and calls as separate items.
func Turn(req scriptedmodel.Request) int {
	turns, inTurn := 0, false
	for _, m := range req.Messages {
		if m.Role == "assistant" {
			if !inTurn {
				turns++
			}
			inTurn = true
			continue
		}
		inTurn = false
	}
	return turns
}

// stepAt is the answer to the turn'th model turn, from 0. offered is the
// tool names the request offers, which a call's name is matched against.
func (sc *Script) stepAt(turn int, offered []string, keepAlive time.Duration) scriptedmodel.Step {
	model := "scripted-model/" + sc.Name
	if turn >= len(sc.Steps) {
		return scriptedmodel.Text(sc.Then).WithUsage(defaultUsage).AnsweredBy(model)
	}
	spec := sc.Steps[turn]
	var st scriptedmodel.Step
	if len(spec.ToolCalls) > 0 {
		calls := make([]scriptedmodel.Call, len(spec.ToolCalls))
		for i, c := range spec.ToolCalls {
			calls[i] = scriptedmodel.Call{Name: offeredName(c.Name, offered), Arguments: c.args}
		}
		st = scriptedmodel.ToolCalls(calls...)
		if spec.Text != "" {
			st = st.WithText(spec.Text)
		}
	} else {
		st = scriptedmodel.Text(spec.Text)
	}
	u := defaultUsage
	if spec.Usage != nil {
		u = scriptedmodel.Usage{Input: spec.Usage.Input, Output: spec.Usage.Output}
	}
	st = st.WithUsage(u)
	if spec.hold > 0 {
		st = st.HeldFor(spec.hold, keepAlive)
	}
	return st.AnsweredBy(model)
}

// offeredName is the offered tool whose name is name or ends in it after a
// separator, so a script can call "write_report" whatever prefix a runner
// gives it. When several match, the first offered wins. With none, name is
// used as written.
func offeredName(name string, offered []string) string {
	if slices.Contains(offered, name) {
		return name
	}
	for _, t := range offered {
		for _, sep := range toolSeparators {
			if strings.HasSuffix(t, sep+name) {
				return t
			}
		}
	}
	return name
}

// presentedAs is the API whose key header the client used, so a request that
// names no API in its path (a model listing) carries the upstream's key the
// same way.
func presentedAs(r *http.Request) scriptedmodel.API {
	if r.Header.Get("X-Api-Key") != "" {
		return scriptedmodel.Anthropic
	}
	return scriptedmodel.ChatCompletions
}

func (s *Service) keyOK(r *http.Request) bool {
	var got string
	switch {
	case strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "):
		got = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	case r.Header.Get("X-Api-Key") != "":
		got = r.Header.Get("X-Api-Key")
	case r.Header.Get("X-Goog-Api-Key") != "":
		got = r.Header.Get("X-Goog-Api-Key")
	default:
		got = r.URL.Query().Get("key")
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.Key)) == 1
}

// models lists the upstream's models when there is an upstream, and a single
// model otherwise, so a client that checks its model exists can start.
func (s *Service) models(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Upstream != nil {
		s.pass(w, r, nil, presentedAs(r))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"scripted-model","object":"model","owned_by":"scripted-model"}]}`)
}

// forward passes an unmarked request through to the upstream.
func (s *Service) forward(w http.ResponseWriter, r *http.Request, body []byte, req scriptedmodel.Request, n int) {
	up := s.cfg.Upstream
	if up == nil {
		scriptedmodel.Status(http.StatusBadGateway, "scripted-model: the request names no script and no upstream model server is configured").Answer(w, r, req, n, s.quit)
		return
	}
	if req.API == scriptedmodel.Gemini || !slices.Contains(up.APIs, req.API) {
		scriptedmodel.Status(http.StatusNotImplemented, "scripted-model: the upstream model server is not configured to serve "+req.API.String()+" requests").Answer(w, r, req, n, s.quit)
		return
	}
	if up.Model != "" {
		var top map[string]json.RawMessage
		if err := json.Unmarshal(body, &top); err == nil {
			m, _ := json.Marshal(up.Model)
			top["model"] = m
			if b, err := json.Marshal(top); err == nil {
				body = b
			}
		}
	}
	s.pass(w, r, body, req.API)
}

// passedPaths are the only paths passed through, relative to the
// upstream's base address.
var passedPaths = map[string]bool{"/chat/completions": true, "/responses": true, "/messages": true, "/models": true}

// passedHeader reports whether a client's request header is passed on.
// Only what describes the request is: a header the client might carry a
// key of its own in never is.
func passedHeader(name string) bool {
	switch name = http.CanonicalHeaderKey(name); {
	case name == "Content-Type", name == "Accept", name == "User-Agent":
		return true
	case strings.HasPrefix(name, "Anthropic-"), strings.HasPrefix(name, "Openai-"):
		return true
	}
	return false
}

// hopHeaders are the upstream's answer headers not copied back: they
// describe the upstream's connection, not the answer.
var hopHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Te": true,
	"Trailer": true, "Transfer-Encoding": true, "Upgrade": true, "Content-Length": true,
}

// pass sends the request to the upstream with the upstream's key and copies
// its answer back as it arrives. A nil body sends none.
func (s *Service) pass(w http.ResponseWriter, r *http.Request, body []byte, api scriptedmodel.API) {
	up := s.cfg.Upstream
	rel := r.URL.Path
	if rest, ok := strings.CutPrefix(rel, "/v1"); ok {
		rel = rest
	}
	if !passedPaths[rel] {
		writeError(w, http.StatusNotFound, "requests to "+r.URL.Path+" are not passed through")
		return
	}
	// No query is passed on: none of the passed APIs takes one, and a
	// client could put a key in it.
	target := strings.TrimSuffix(up.BaseURL, "/") + rel
	var rd io.Reader
	if body != nil {
		rd = strings.NewReader(string(body))
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, target, rd)
	if err != nil {
		writeError(w, http.StatusBadGateway, "the upstream address is not valid")
		return
	}
	for k, vs := range r.Header {
		if passedHeader(k) {
			out.Header[k] = append([]string(nil), vs...)
		}
	}
	out.Header.Set("Accept-Encoding", "identity")
	if up.Key != "" {
		if api == scriptedmodel.Anthropic {
			out.Header.Set("X-Api-Key", up.Key)
		} else {
			out.Header.Set("Authorization", "Bearer "+up.Key)
		}
	}
	resp, err := s.client.Do(out)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeError(w, http.StatusBadGateway, "the upstream model server did not answer")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for k, vs := range resp.Header {
		if hopHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		w.Header()[k] = append([]string(nil), vs...)
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		k, rerr := resp.Body.Read(buf)
		if k > 0 {
			if _, werr := w.Write(buf[:k]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			return
		}
	}
}

// writeError answers with an error body in the shape every one of the
// served APIs reads.
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": "scripted-model: " + message, "type": "scripted_model_error", "code": status}})
	_, _ = w.Write(b)
}

// statusWriter notes the status an answer was sent with.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("the response cannot be taken over")
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
