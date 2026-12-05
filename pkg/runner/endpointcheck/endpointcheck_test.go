package endpointcheck

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sm "github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

var (
	red  = sm.Call{Name: "note", Arguments: `{"word":"red"}`}
	blue = sm.Call{Name: "note", Arguments: `{"word":"blue"}`}
)

// counting is an answer to the request with no limit that the model
// finishes, so the server's limit is not seen.
var counting = sm.Text("1\n2\n3")

// keeper answers a request for an answer in a schema's shape in the shape:
// the one word the schema allows.
var keeper = sm.Chosen(func(r sm.Request) sm.Step {
	if word, ok := shapeWord(r); ok {
		return sm.Text(`{"word":"` + word + `"}`)
	}
	return sm.Text("hello")
})

// overfiller answers with the schema's word and a member the schema does
// not name: it did not keep to the schema.
var overfiller = sm.Chosen(func(r sm.Request) sm.Step {
	if word, ok := shapeWord(r); ok {
		return sm.Text(`{"word":"` + word + `","more":"hello"}`)
	}
	return sm.Text("hello")
})

// shapeWord is the one word a request's response schema allows, if it has
// one.
func shapeWord(r sm.Request) (string, bool) {
	var body struct {
		Format struct {
			Schema struct {
				Schema struct {
					Properties struct {
						Word struct {
							Enum []string `json:"enum"`
						} `json:"word"`
					} `json:"properties"`
				} `json:"schema"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	if json.Unmarshal(r.Body, &body) != nil || len(body.Format.Schema.Schema.Properties.Word.Enum) != 1 {
		return "", false
	}
	return body.Format.Schema.Schema.Properties.Word.Enum[0], true
}

// ignorer answers the words of the same request and not its schema.
var ignorer = sm.Text("hello")

func check(t *testing.T, s *sm.Server) Findings {
	t.Helper()
	f, err := Check(context.Background(), Endpoint{BaseURL: s.URL() + "/v1", Model: "m"})
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	return f
}

func TestTheCheckReadsEachThingAServerDoes(t *testing.T) {
	cases := []struct {
		name  string
		steps []sm.Step
		want  Findings
	}{
		{
			name:  "a server that does it all",
			steps: []sm.Step{sm.ToolCalls(red, blue).WithReasoning("two notes"), sm.Recall("reasoning_content"), counting, ignorer},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, ReasoningField: "reasoning_content", Replay: ReplayTaken, ReplayField: "reasoning_content"},
		},
		{
			name:  "calls written as text",
			steps: []sm.Step{sm.ToolCalls(red, blue).CallsAsText(), counting, ignorer},
			want:  Findings{ToolCalls: CallsText, Replay: ReplayNotAsked},
		},
		{
			name:  "one call a reply, asked twice",
			steps: []sm.Step{sm.ToolCalls(red), sm.ToolCalls(blue), counting, ignorer},
			want:  Findings{ToolCalls: CallsParsed, CallIDs: true, Replay: ReplayNotAsked},
		},
		{
			name:  "a model that chose one call once",
			steps: []sm.Step{sm.ToolCalls(red), sm.ToolCalls(red, blue), counting, ignorer},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, Replay: ReplayNotAsked},
		},
		{
			name:  "calls without ids",
			steps: []sm.Step{sm.ToolCalls(red, blue).WithoutCallIDs(), counting, ignorer},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, Replay: ReplayNotAsked},
		},
		{
			name:  "no call made",
			steps: []sm.Step{sm.Text("I will not."), counting, ignorer},
			want:  Findings{ToolCalls: CallsNone, Replay: ReplayNotAsked},
		},
		{
			name:  "tools refused",
			steps: []sm.Step{sm.Status(http.StatusInternalServerError, "tools param requires --jinja flag"), sm.Text("ready"), counting, ignorer},
			want:  Findings{ToolCalls: CallsRefused, Replay: ReplayNotAsked},
		},
		{
			name:  "reasoning sent in one member and read from another",
			steps: []sm.Step{sm.ToolCalls(red, blue).WithReasoning("two notes").ReasoningIn("reasoning"), sm.Recall("reasoning_content"), sm.Recall("reasoning_content"), counting, ignorer},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, ReasoningField: "reasoning", Replay: ReplayTaken, ReplayField: "reasoning_content"},
		},
		{
			name:  "a reasoning member the server refuses, and one it reads",
			steps: []sm.Step{sm.ToolCalls(red, blue).WithReasoning("two notes").ReasoningIn("reasoning"), sm.Status(http.StatusBadRequest, "unknown member reasoning"), sm.Recall("reasoning_content"), counting, ignorer},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, ReasoningField: "reasoning", Replay: ReplayTaken, ReplayField: "reasoning_content"},
		},
		{
			name:  "every reasoning member refused",
			steps: append(append([]sm.Step{sm.ToolCalls(red, blue).WithReasoning("two notes")}, sm.Repeat(4, sm.Status(http.StatusBadRequest, "no such member"))...), counting, ignorer),
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, ReasoningField: "reasoning_content", Replay: ReplayNotAsked},
		},
		{
			name:  "reasoning dropped",
			steps: append(append([]sm.Step{sm.ToolCalls(red, blue).WithReasoning("two notes")}, sm.Repeat(4, sm.Recall(""))...), counting, ignorer),
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, ReasoningField: "reasoning_content", Replay: ReplayDropped},
		},
		{
			name:  "a low default output limit",
			steps: []sm.Step{sm.ToolCalls(red, blue), sm.Cut("1\n2\n3").WithUsage(sm.Usage{Input: 20, Output: 256}), ignorer},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, Replay: ReplayNotAsked, DefaultOutputLimit: 256},
		},
		{
			name:  "a server that keeps to a response schema",
			steps: []sm.Step{sm.ToolCalls(red, blue), counting, keeper},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, Replay: ReplayNotAsked, StructuredOutput: true},
		},
		{
			name:  "a server that refuses a response schema",
			steps: []sm.Step{sm.ToolCalls(red, blue), counting, sm.Status(http.StatusBadRequest, "response_format is not supported")},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, Replay: ReplayNotAsked},
		},
		{
			name:  "a model that adds a member the schema does not name",
			steps: []sm.Step{sm.ToolCalls(red, blue), counting, overfiller},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, Replay: ReplayNotAsked},
		},
		{
			name:  "a model that answers in JSON of its own",
			steps: []sm.Step{sm.ToolCalls(red, blue), counting, sm.Text(`{"word":"hello"}`)},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, Replay: ReplayNotAsked},
		},
	}
	for _, field := range ReasoningFields {
		cases = append(cases, struct {
			name  string
			steps []sm.Step
			want  Findings
		}{
			name:  "reasoning in " + field,
			steps: []sm.Step{sm.ToolCalls(red, blue).WithReasoning("two notes").ReasoningIn(field), sm.Recall(field), counting, ignorer},
			want:  Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, ReasoningField: field, Replay: ReplayTaken, ReplayField: field},
		})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := sm.New(t, c.steps...)
			got := check(t, s)
			if got.Checked.IsZero() {
				t.Error("the check is not dated")
			}
			got.Checked = time.Time{}
			if got != c.want {
				t.Errorf("findings:\n got %+v\nwant %+v", got, c.want)
			}
			if s.Remaining() != 0 {
				t.Errorf("%d scripted answers were not asked for", s.Remaining())
			}
		})
	}
}

func TestTheCheckSendsOnlyItsOwnSmallRequests(t *testing.T) {
	s := sm.New(t, append(append([]sm.Step{sm.ToolCalls(red, blue).WithReasoning("two notes")}, sm.Repeat(4, sm.Recall(""))...), counting, keeper)...)
	extra := json.RawMessage(`{"chat_template_kwargs":{"enable_thinking":true},"parallel_tool_calls":null}`)
	if _, err := Check(context.Background(), Endpoint{BaseURL: s.URL() + "/v1", Model: "m", Key: "sk-local", ExtraBody: extra}); err != nil {
		t.Fatal(err)
	}
	reqs := s.Requests()
	var chats []sm.Request
	for _, r := range reqs {
		if r.API == sm.ChatCompletions {
			chats = append(chats, r)
		}
	}
	// One request for the calls, one for each reasoning member, one with
	// no limit, one for an answer in a schema's shape.
	if len(chats) != 1+len(ReasoningFields)+2 {
		t.Fatalf("%d chat requests, want %d", len(chats), 1+len(ReasoningFields)+2)
	}
	for i, r := range chats {
		if r.Model != "m" || r.Header.Get("Authorization") != "Bearer sk-local" {
			t.Errorf("request %d: model %q, authorization %q", i, r.Model, r.Header.Get("Authorization"))
		}
		var body map[string]json.RawMessage
		_ = json.Unmarshal(r.Body, &body)
		if string(body["chat_template_kwargs"]) != `{"enable_thinking":true}` {
			t.Errorf("request %d does not carry the run's extra body: %s", i, r.Body)
		}
		unlimited, shape := i == len(chats)-2, i == len(chats)-1
		switch {
		case unlimited && (r.MaxTokens != 0 || !r.Stream):
			t.Errorf("the request with no limit: max_tokens %d, stream %v", r.MaxTokens, r.Stream)
		case !unlimited && (r.MaxTokens <= 0 || r.MaxTokens > AnswerTokens || r.Stream):
			t.Errorf("request %d: max_tokens %d, stream %v", i, r.MaxTokens, r.Stream)
		}
		switch {
		case shape && len(r.Tools) != 0:
			t.Errorf("the request for an answer in a schema's shape offers %v", r.Tools)
		case !shape && !unlimited && (len(r.Tools) != 1 || r.Tools[0] != "note"):
			t.Errorf("request %d offers %v", i, r.Tools)
		}
		for _, m := range r.Messages {
			if m.Role == "user" && !strings.Contains(m.Text, "note") && !strings.Contains(m.Text, "numbers from 1 to 3000") && m.Text != askShape {
				t.Errorf("request %d asks something of its own: %q", i, m.Text)
			}
		}
	}
	if got := string(func() json.RawMessage {
		var body map[string]json.RawMessage
		_ = json.Unmarshal(chats[0].Body, &body)
		return body["parallel_tool_calls"]
	}()); got != "true" {
		t.Errorf("the request for two calls asks for them together as %q", got)
	}
	// Each reasoning member is sent back once, each with a word of its own.
	words := map[string]bool{}
	for i, r := range chats[1 : 1+len(ReasoningFields)] {
		m := r.Messages[1]
		if m.ReasoningField != ReasoningFields[i] || !strings.Contains(m.Reasoning, "plover-") {
			t.Errorf("replay %d sends %q in %q", i, m.Reasoning, m.ReasoningField)
		}
		words[m.Reasoning] = true
	}
	if len(words) != len(ReasoningFields) {
		t.Errorf("the replays share a word: %v", words)
	}
}

func TestAHarnessFollowsOnlyWhatChangesItsConfiguration(t *testing.T) {
	all := Findings{ToolCalls: CallsParsed, CallsTogether: true, CallIDs: true, ReasoningField: "reasoning_content", Replay: ReplayTaken, ReplayField: "reasoning_content"}
	if got := ForHarness(all); got != nil {
		t.Errorf("a server that does it all: %+v", got)
	}
	cases := []struct {
		f    Findings
		want spec.EndpointSpec
	}{
		{Findings{ToolCalls: CallsParsed, CallsTogether: true, Replay: ReplayTaken, ReplayField: "thinking"}, spec.EndpointSpec{ReplayField: "thinking"}},
		{Findings{ToolCalls: CallsParsed, CallsTogether: true, Replay: ReplayDropped}, spec.EndpointSpec{}},
		{Findings{ToolCalls: CallsParsed, Replay: ReplayNotAsked}, spec.EndpointSpec{OneCallAReply: true}},
		{Findings{ToolCalls: CallsText, Replay: ReplayNotAsked}, spec.EndpointSpec{}},
		{Findings{ToolCalls: CallsParsed, CallsTogether: true, Replay: ReplayNotAsked, DefaultOutputLimit: 300}, spec.EndpointSpec{DefaultOutputLimit: 300}},
		{Findings{ToolCalls: CallsParsed, CallsTogether: true, Replay: ReplayNotAsked, StructuredOutput: true}, spec.EndpointSpec{StructuredOutput: true}},
	}
	for _, c := range cases {
		got := ForHarness(c.f)
		if c.want == (spec.EndpointSpec{}) {
			if got != nil {
				t.Errorf("%+v: %+v", c.f, got)
			}
			continue
		}
		if got == nil || *got != c.want {
			t.Errorf("%+v: %+v, want %+v", c.f, got, c.want)
		}
	}
}

// A server that refuses the request without the tool too refused something
// else than tools, and the check says it could not ask.
func TestARefusalOfMoreThanToolsIsNotReadAsRefusedTools(t *testing.T) {
	s := sm.New(t, sm.Status(http.StatusBadRequest, "max_tokens is too large"), sm.Status(http.StatusBadRequest, "max_tokens is too large"))
	if _, err := Check(context.Background(), Endpoint{BaseURL: s.URL() + "/v1", Model: "m"}); err == nil || !strings.Contains(err.Error(), "max_tokens is too large") {
		t.Fatalf("a refusal of the limit: %v", err)
	}
}

// What a server says reaches the terminal without control or format
// characters, and an address's user information and query stay out of an
// error.
func TestAServersWordsReachTheTerminalPrintable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			_, _ = w.Write([]byte(`{"build_info":"b1\u001b]0;title\u0007 \u202ex\u009b2J"}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"no\u001b[31m red\u202e\u0085"}}`))
	}))
	defer srv.Close()
	clean := func(s string) bool {
		return !strings.ContainsAny(s, "\x1b\x07\u202e\u009b\u0085")
	}
	if b := Build(context.Background(), srv.URL+"/v1", ""); !clean(b) || !strings.HasPrefix(b, "b1") {
		t.Errorf("the build: %q", b)
	}
	_, err := Check(context.Background(), Endpoint{BaseURL: srv.URL + "/v1", Model: "m"})
	if err == nil || !clean(err.Error()) || !strings.Contains(err.Error(), "red") {
		t.Errorf("the error: %q", err)
	}
	gone := strings.Replace(srv.URL, "127.0.0.1", "user:pw@127.0.0.1", 1)
	srv.Close()
	_, err = Check(context.Background(), Endpoint{BaseURL: gone + "/v1?token=abc", Model: "m"})
	if err == nil || strings.Contains(err.Error(), "pw") || strings.Contains(err.Error(), "abc") {
		t.Errorf("an unreachable address: %v", err)
	}
}

func TestACheckThatCannotAskSaysSoWithoutTheKey(t *testing.T) {
	_, err := Check(context.Background(), Endpoint{BaseURL: "ftp://example.test/v1", Model: "m"})
	if err == nil {
		t.Fatal("an ftp address was asked")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"bad key sk-secret-1"}}`, http.StatusUnauthorized)
	}))
	defer srv.Close()
	_, err = Check(context.Background(), Endpoint{BaseURL: srv.URL + "/v1", Model: "m", Key: "sk-secret-1"})
	if err == nil || strings.Contains(err.Error(), "sk-secret-1") || !strings.Contains(err.Error(), "401") {
		t.Errorf("a refused key: %v", err)
	}
}

func TestTheBuildIsWhatTheServerReports(t *testing.T) {
	cases := []struct {
		name string
		h    http.HandlerFunc
		want string
	}{
		{"vLLM", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/version" {
				_, _ = w.Write([]byte(`{"version":"0.13.1"}`))
				return
			}
			http.NotFound(w, r)
		}, "0.13.1 (/version)"},
		{"llama.cpp", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/props" {
				_, _ = w.Write([]byte(`{"build_info":"b7012-4f1c2a\n"}`))
				return
			}
			http.NotFound(w, r)
		}, "b7012-4f1c2a (/props)"},
		{"a Server header", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				w.Header().Set("Server", "oMLX/2.1")
				_, _ = w.Write([]byte(`{"data":[]}`))
				return
			}
			http.NotFound(w, r)
		}, "oMLX/2.1 (Server header)"},
		{"nothing said", http.NotFound, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(c.h)
			defer srv.Close()
			if got := Build(context.Background(), srv.URL+"/v1", ""); got != c.want {
				t.Errorf("build %q, want %q", got, c.want)
			}
		})
	}
}
