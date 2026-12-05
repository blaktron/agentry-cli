package scriptedservice

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
)

const triage = `
steps:
  - tool_calls:
      - name: write_report
        arguments: {path: "report.md", content: "fixed"}
  - text: "done"
then: "nothing more"
`

const held = `
steps:
  - text: "after the wait"
    hold: 120ms
`

func newService(t *testing.T, cfg Config) (*httptest.Server, *Service) {
	t.Helper()
	if cfg.Scripts == nil {
		cfg.Scripts = map[string]*Script{}
		for name, src := range map[string]string{"triage": triage, "held": held} {
			s, err := ParseScript(name, []byte(src))
			if err != nil {
				t.Fatal(err)
			}
			cfg.Scripts[name] = s
		}
	}
	svc := New(cfg)
	srv := httptest.NewServer(svc)
	t.Cleanup(func() { svc.Close(); srv.Close() })
	return srv, svc
}

// chat builds a Chat Completions request: system text, a first user message,
// then turns assistant turns, each a call and its result.
func chat(system, user string, turns int, stream bool) string {
	msgs := []map[string]any{}
	if system != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": system})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": user})
	for i := range turns {
		id := "call_" + string(rune('a'+i))
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "tools__write_report", "arguments": "{}"}}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": "ok"})
	}
	b, _ := json.Marshal(map[string]any{
		"model": "asked-model", "stream": stream, "messages": msgs,
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "tools__write_report"}}},
	})
	return string(b)
}

func post(t *testing.T, url, key, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

type completion struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
}

func decode(t *testing.T, resp *http.Response) completion {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var c completion
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAMarkedConversationIsAnsweredTurnByTurnWhateverElseIsInFlight(t *testing.T) {
	srv, _ := newService(t, Config{})
	// Two conversations of the same script, their turns interleaved: each
	// is answered by its own turn, not by a shared cursor.
	first0 := decode(t, post(t, srv.URL, "", chat("", "work. scripted-model:triage", 0, false)))
	second0 := decode(t, post(t, srv.URL, "", chat("", "other work. scripted-model:triage", 0, false)))
	first1 := decode(t, post(t, srv.URL, "", chat("", "work. scripted-model:triage", 1, false)))
	first2 := decode(t, post(t, srv.URL, "", chat("", "work. scripted-model:triage", 2, false)))
	second1 := decode(t, post(t, srv.URL, "", chat("", "other work. scripted-model:triage", 1, false)))

	for _, c := range []completion{first0, second0} {
		calls := c.Choices[0].Message.ToolCalls
		if len(calls) != 1 || calls[0].Function.Name != "tools__write_report" || calls[0].Function.Arguments != `{"content":"fixed","path":"report.md"}` {
			t.Fatalf("the first turn is not the script's call under the offered name: %+v", c.Choices[0].Message)
		}
		if c.Model != "scripted-model/triage" {
			t.Fatalf("a scripted reply names model %q", c.Model)
		}
	}
	for _, c := range []completion{first1, second1} {
		if got := c.Choices[0].Message.Content; got != "done" {
			t.Fatalf("the second turn = %q, want the script's text", got)
		}
	}
	if got := first2.Choices[0].Message.Content; got != "nothing more" {
		t.Fatalf("a turn past the script's end = %q, want its then text", got)
	}
}

func TestAnAnthropicRequestMarkedInItsSystemTextIsScripted(t *testing.T) {
	srv, _ := newService(t, Config{})
	body := `{"model":"m","max_tokens":100,"system":"You are a test. scripted-model:triage","messages":[{"role":"user","content":"go"}],"tools":[{"name":"write_report","input_schema":{"type":"object"}}]}`
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"type":"tool_use"`) || !strings.Contains(string(b), `"name":"write_report"`) {
		t.Fatalf("an Anthropic request marked in its system text was not scripted: %d %s", resp.StatusCode, b)
	}
}

func TestARequestWithoutAMarkerIsPassedThroughEvenWhenItLooksLikeABuiltIn(t *testing.T) {
	var seen struct {
		sync.Mutex
		auth, model, path string
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		seen.Lock()
		seen.auth, seen.model, seen.path = r.Header.Get("Authorization"), body.Model, r.URL.Path
		seen.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream", "yes")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"busy"}}`)
	}))
	defer up.Close()
	srv, _ := newService(t, Config{Key: "client-key", Upstream: &Upstream{BaseURL: up.URL + "/v1", Model: "real-model", Key: "upstream-key", APIs: []scriptedmodel.API{scriptedmodel.ChatCompletions}}})

	resp := post(t, srv.URL, "client-key", chat("# The Drafter\nYou draft QuickAgents.", "a description with no marker", 0, false))
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("X-Upstream") != "yes" || string(b) != `{"error":{"message":"busy"}}` {
		t.Fatalf("the upstream's answer did not come back as it was: %d %v %s", resp.StatusCode, resp.Header, b)
	}
	seen.Lock()
	defer seen.Unlock()
	if seen.auth != "Bearer upstream-key" {
		t.Fatalf("the upstream was sent authorization %q, want its own key and never the client's", seen.auth)
	}
	if seen.model != "real-model" || seen.path != "/v1/chat/completions" {
		t.Fatalf("the upstream saw model %q at %q", seen.model, seen.path)
	}
}

func TestAPassedThroughStreamArrivesChunkByChunk(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"first\":true}\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	defer close(release)
	srv, _ := newService(t, Config{Upstream: &Upstream{BaseURL: up.URL + "/v1", APIs: []scriptedmodel.API{scriptedmodel.ChatCompletions}}})

	resp := post(t, srv.URL, "", chat("", "no marker", 0, true))
	defer func() { _ = resp.Body.Close() }()
	line := make(chan string, 1)
	go func() {
		l, _ := bufio.NewReader(resp.Body).ReadString('\n')
		line <- l
	}()
	select {
	case l := <-line:
		if l != "data: {\"first\":true}\n" {
			t.Fatalf("first line = %q", l)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream's first chunk was held until the upstream finished")
	}
}

func TestAHeldStreamSendsKeepAlivesBeforeItsReply(t *testing.T) {
	srv, _ := newService(t, Config{KeepAliveEvery: 30 * time.Millisecond})
	start := time.Now()
	resp := post(t, srv.URL, "", chat("", "scripted-model:held", 0, true))
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if time.Since(start) < 120*time.Millisecond {
		t.Fatalf("the reply was not held: %s", time.Since(start))
	}
	spaces := strings.Count(string(b), `"delta":{"content":" "}`)
	if spaces < 2 {
		t.Fatalf("a held stream sent %d keep-alive deltas, want several: %s", spaces, b)
	}
	if !strings.Contains(string(b), `"content":"after t"`) || !strings.Contains(string(b), "[DONE]") {
		t.Fatalf("the reply did not follow the wait: %s", b)
	}
}

func TestTheRecordHoldsNoHeaderAndNoConversation(t *testing.T) {
	srv, svc := newService(t, Config{})
	resp := post(t, srv.URL, "a-secret-key", chat("system words", "private words scripted-model:triage", 0, false))
	_ = resp.Body.Close()
	resp = post(t, srv.URL, "a-secret-key", chat("", "private words, no marker", 0, false))
	_ = resp.Body.Close()

	rec := httptest.NewServer(svc.RecordHandler())
	defer rec.Close()
	r, err := http.Get(rec.URL + "/requests")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	for _, leak := range []string{"a-secret-key", "private words", "system words", "fixed"} {
		if strings.Contains(string(b), leak) {
			t.Fatalf("the record holds %q: %s", leak, b)
		}
	}
	var entries []Entry
	if err := json.Unmarshal(b, &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Outcome != "scripted" || entries[0].Script != "triage" || entries[0].Turn != 0 || entries[1].Outcome != "forwarded" || entries[1].Status != http.StatusBadGateway {
		t.Fatalf("the record = %+v", entries)
	}
}

func TestRefusals(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("nothing should reach the upstream") }))
	defer up.Close()
	srv, _ := newService(t, Config{Key: "k", Upstream: &Upstream{BaseURL: up.URL, APIs: []scriptedmodel.API{scriptedmodel.ChatCompletions}}})
	cases := []struct {
		name, path, key, body string
		want                  int
	}{
		{"the wrong key", "/v1/chat/completions", "wrong", chat("", "scripted-model:triage", 0, false), http.StatusUnauthorized},
		{"no script of that name", "/v1/chat/completions", "k", chat("", "scripted-model:nosuch", 0, false), http.StatusBadRequest},
		{"an API the upstream does not serve", "/v1/messages", "k", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, http.StatusNotImplemented},
		{"no model API at the path", "/v1/embeddings", "k", `{}`, http.StatusNotFound},
		{"a path that climbs out of the base", "/v1/../../admin/chat/completions", "k", chat("", "no marker", 0, false), http.StatusNotFound},
		{"a path outside the passed APIs", "/v1/admin/chat/completions", "k", chat("", "no marker", 0, false), http.StatusNotFound},
		{"Gemini, which is never passed through", "/v1beta/models/m:generateContent", "k", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, http.StatusNotImplemented},
		{"an encoded path", "/v1/%2e%2e/chat/completions", "k", chat("", "no marker", 0, false), http.StatusNotFound},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+c.path, strings.NewReader(c.body))
		req.Header.Set("Authorization", "Bearer "+c.key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("%s: status %d, want %d", c.name, resp.StatusCode, c.want)
		}
	}
}

func TestScriptsLoadFromADirectoryAndBadOnesFailTheLoad(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "good.yaml"), []byte(triage), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignored"), 0o600); err != nil {
		t.Fatal(err)
	}
	scripts, err := LoadScripts(dir)
	if err != nil || len(scripts) != 1 || scripts["good"] == nil {
		t.Fatalf("LoadScripts = %v, %v", scripts, err)
	}
	for name, src := range map[string]string{
		"no steps":      "then: x\n",
		"unknown field": "steps:\n  - text: x\n    colour: red\n",
		"empty step":    "steps:\n  - hold: 1s\n",
		"bad hold":      "steps:\n  - text: x\n    hold: soon\n",
		"nameless call": "steps:\n  - tool_calls:\n      - arguments: {a: 1}\n",
	} {
		if _, err := ParseScript("x", []byte(src)); err == nil {
			t.Errorf("%s: the script parsed", name)
		}
	}
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, "has space.yaml"), []byte(triage), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadScripts(bad); err == nil {
		t.Error("a script whose name a marker cannot carry loaded")
	}
}

func TestAHeldReplyThatIsNotStreamedHoldsItsFirstByte(t *testing.T) {
	srv, _ := newService(t, Config{})
	start := time.Now()
	c := decode(t, post(t, srv.URL, "", chat("", "scripted-model:held", 0, false)))
	if time.Since(start) < 120*time.Millisecond || c.Choices[0].Message.Content != "after the wait" {
		t.Fatalf("after %s: %+v", time.Since(start), c)
	}
}

func TestATurnIsARunOfAssistantItems(t *testing.T) {
	// The Responses API sends one turn's reasoning, message and calls as
	// separate items: they are one turn.
	body := `{"model":"m","input":[
		{"role":"user","content":"scripted-model:triage"},
		{"type":"reasoning","summary":[]},
		{"type":"function_call","call_id":"c1","name":"write_report","arguments":"{}"},
		{"type":"function_call","call_id":"c2","name":"write_report","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"ok"},
		{"type":"function_call_output","call_id":"c2","output":"ok"}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req := scriptedmodel.ParseRequest(r, []byte(body))
	if got := Turn(req); got != 1 {
		t.Fatalf("Turn = %d, want 1", got)
	}
	if name, ok := Marker(req); !ok || name != "triage" {
		t.Fatalf("Marker = %q, %v", name, ok)
	}
}

func TestAResponsesRequestIsScriptedByAMarkerInItsStringInputOrASystemItem(t *testing.T) {
	srv, _ := newService(t, Config{})
	for _, body := range []string{
		`{"model":"m","input":"go. scripted-model:triage","tools":[{"type":"function","name":"write_report"}]}`,
		`{"model":"m","input":[{"role":"developer","content":"scripted-model:triage"},{"role":"user","content":"go"}],"tools":[{"type":"function","name":"write_report"}]}`,
	} {
		resp, err := http.Post(srv.URL+"/v1/responses", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), `"type":"function_call"`) || !strings.Contains(string(b), `"name":"write_report"`) {
			t.Fatalf("a marked Responses request was not scripted: %d %s", resp.StatusCode, b)
		}
	}
}

func TestThePassThroughSendsOnlyTheUpstreamsKeyAndNoQuery(t *testing.T) {
	type seen struct {
		header http.Header
		query  string
		model  string
	}
	got := make(chan seen, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		got <- seen{r.Header.Clone(), r.URL.RawQuery, body.Model}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"message"}`)
	}))
	defer up.Close()
	srv, _ := newService(t, Config{Key: "client-key", Upstream: &Upstream{BaseURL: up.URL + "/v1", Model: "real-model", Key: "upstream-key", APIs: []scriptedmodel.API{scriptedmodel.Anthropic}}})

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages?key=client-key&x=1", strings.NewReader(`{"model":"asked","max_tokens":10,"messages":[{"role":"user","content":"no marker"}]}`))
	req.Header.Set("X-Api-Key", "client-key")
	req.Header.Set("Api-Key", "client-key")
	req.Header.Set("X-Auth-Token", "client-key")
	req.Header.Set("Cookie", "session=client-key")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	s := <-got
	if s.header.Get("X-Api-Key") != "upstream-key" || s.header.Get("Authorization") != "" {
		t.Fatalf("the upstream was sent x-api-key %q and authorization %q", s.header.Get("X-Api-Key"), s.header.Get("Authorization"))
	}
	for k, vs := range s.header {
		for _, v := range vs {
			if strings.Contains(v, "client-key") {
				t.Fatalf("the client's key reached the upstream in %s", k)
			}
		}
	}
	if s.header.Get("Anthropic-Version") != "2023-06-01" || s.query != "" || s.model != "real-model" {
		t.Fatalf("the upstream saw version %q, query %q, model %q", s.header.Get("Anthropic-Version"), s.query, s.model)
	}
}

func TestTheUpstreamsRedirectIsNotFollowed(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a redirect was followed, with x-api-key %q", r.Header.Get("X-Api-Key"))
	}))
	defer elsewhere.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/v1/messages", http.StatusTemporaryRedirect)
	}))
	defer up.Close()
	srv, _ := newService(t, Config{Upstream: &Upstream{BaseURL: up.URL + "/v1", Key: "upstream-key", APIs: []scriptedmodel.API{scriptedmodel.Anthropic}}})
	// The test's own client must not follow the redirect either, or it
	// would be the one reaching the other address.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("status %d, want the upstream's redirect passed back", resp.StatusCode)
	}
}

func TestAPathThatClimbsIsRefusedAsSentOnTheWire(t *testing.T) {
	srv, _ := newService(t, Config{Upstream: &Upstream{BaseURL: "http://127.0.0.1:1/v1", APIs: []scriptedmodel.API{scriptedmodel.ChatCompletions}}})
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	body := chat("", "no marker", 0, false)
	_, _ = fmt.Fprintf(conn, "POST /v1/../admin/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.Contains(status, " 404 ") {
		t.Fatalf("status line %q, %v; want 404", status, err)
	}
}
