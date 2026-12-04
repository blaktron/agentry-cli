package scriptedservice

import (
	"bufio"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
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
	// It applies to the APIs that name the model in the body (Chat
	// Completions, the Responses API, Anthropic Messages), not to Gemini,
	// which names it in the path.
	Model string
	// Key is the server's key. The client's own key is never passed on.
	Key string
	// APIs are the wire APIs the server serves. A request in any other is
	// answered 501.
	APIs []scriptedmodel.API
	// Client makes the requests. Nil uses a client with no overall timeout,
	// since a stream may run for many minutes.
	Client *http.Client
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
	// RecordSize is how many requests the record keeps; 0 keeps 500.
	RecordSize int
	// KeepAliveEvery is how often a held, streamed reply sends a
	// keep-alive delta; 0 is every 20 seconds.
	KeepAliveEvery time.Duration
}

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
		size = 500
	}
	client := &http.Client{Transport: &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}}
	if cfg.KeepAliveEvery <= 0 {
		cfg.KeepAliveEvery = 20 * time.Second
	}
	if cfg.Upstream != nil && cfg.Upstream.Client != nil {
		client = cfg.Upstream.Client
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

	if s.cfg.Key != "" && !s.keyOK(r) {
		entry.Outcome = "refused"
		writeError(sw, http.StatusUnauthorized, "the key presented is not this endpoint's key")
		return
	}
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		entry.Outcome = "models"
		s.models(sw, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		entry.Outcome = "refused"
		writeError(sw, http.StatusBadRequest, "the request body could not be read")
		return
	}
	if len(body) > maxBody {
		entry.Outcome = "refused"
		writeError(sw, http.StatusRequestEntityTooLarge, "the request body is too large")
		return
	}
	req := scriptedmodel.ParseRequest(r, body)
	entry.API, entry.Model, entry.Tools = req.API.String(), req.Model, req.Tools
	if req.API == scriptedmodel.Unknown {
		entry.Outcome = "refused"
		writeError(sw, http.StatusNotFound, "no model API is served at "+r.URL.Path)
		return
	}
	n := int(s.n.Add(1))

	name, marked := Marker(req)
	if !marked {
		entry.Outcome = "forwarded"
		s.forward(sw, r, body, req, n)
		return
	}
	entry.Script = name
	script, ok := s.cfg.Scripts[name]
	if !ok {
		entry.Outcome = "refused"
		scriptedmodel.Status(http.StatusBadRequest, "scripted-model: there is no script named "+name).Answer(sw, r, req, n, s.quit)
		return
	}
	turn := Turn(req)
	entry.Turn, entry.Outcome = turn, "scripted"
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
		return scriptedmodel.Text(sc.Then).WithUsage(scriptedmodel.Usage{Input: 100, Output: 10}).AnsweredBy(model)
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
	u := scriptedmodel.Usage{Input: 100, Output: 10}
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
// gives it. With no such tool, name is used as written.
func offeredName(name string, offered []string) string {
	if slices.Contains(offered, name) {
		return name
	}
	for _, t := range offered {
		for _, sep := range []string{"__", "_", ".", "/", ":", "-"} {
			if strings.HasSuffix(t, sep+name) {
				return t
			}
		}
	}
	return name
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
		s.pass(w, r, nil, scriptedmodel.ChatCompletions)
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
	if !slices.Contains(up.APIs, req.API) {
		scriptedmodel.Status(http.StatusNotImplemented, "scripted-model: the upstream model server is not configured to serve "+req.API.String()+" requests").Answer(w, r, req, n, s.quit)
		return
	}
	if up.Model != "" && req.API != scriptedmodel.Gemini {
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

// hopHeaders are not passed in either direction: they describe one
// connection, or carry a key that is not passed on.
var hopHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	"Authorization": true, "X-Api-Key": true, "X-Goog-Api-Key": true,
	"Content-Length": true, "Accept-Encoding": true, "Host": true,
}

// pass sends the request to the upstream with the upstream's key and copies
// its answer back as it arrives. A nil body sends none.
func (s *Service) pass(w http.ResponseWriter, r *http.Request, body []byte, api scriptedmodel.API) {
	up := s.cfg.Upstream
	path := r.URL.Path
	if rest, ok := strings.CutPrefix(path, "/v1"); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		path = rest
	}
	q := r.URL.Query()
	q.Del("key")
	target := strings.TrimSuffix(up.BaseURL, "/") + path
	if enc := q.Encode(); enc != "" {
		target += "?" + enc
	}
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
		if hopHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		out.Header[k] = append([]string(nil), vs...)
	}
	out.Header.Set("Accept-Encoding", "identity")
	if up.Key != "" {
		switch api {
		case scriptedmodel.Anthropic:
			out.Header.Set("X-Api-Key", up.Key)
		case scriptedmodel.Gemini:
			out.Header.Set("X-Goog-Api-Key", up.Key)
		default:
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
	defer resp.Body.Close()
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
