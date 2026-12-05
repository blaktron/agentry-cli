package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// toServer sends every request to srv, whatever host it names, so a client
// configured for OpenAI's own address can be read by a test.
type toServer struct{ srv *httptest.Server }

func (s toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	u, _ := url.Parse(s.srv.URL)
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = u.Scheme, u.Host
	return s.srv.Client().Transport.RoundTrip(r)
}

// openAIServer is a Responses client for model on OpenAI's own address
// (base, which may be empty), whose requests reach a test server.
func openAIServer(t *testing.T, base, model string) (*Responses, *[]byte) {
	t.Helper()
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse(responsesDone))
	}))
	t.Cleanup(srv.Close)
	return &Responses{BaseURL: base, Model: model, Key: func() string { return "k" }, HTTP: &http.Client{Transport: toServer{srv}}}, &got
}

var cachedTask = Request{
	System:    "Be brief.",
	MaxTokens: 64,
	Tools:     []Tool{{Name: "fs_read", Schema: json.RawMessage(`{"type":"object"}`)}},
	Messages:  []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "task"}}}},
}

// On OpenAI's own API, a model that takes explicit cache breakpoints gets
// the system prompt as the input's first message with a breakpoint at its
// end; any other model, and any other server, gets the instructions member
// and no breakpoint.
func TestResponsesMarksTheSystemPromptOnlyForAModelThatTakesBreakpoints(t *testing.T) {
	for _, tc := range []struct {
		base, model string
		marked      bool
	}{
		{"", "gpt-5.6", true},
		{"", "gpt-5.6-terra", true},
		{OpenAIBaseURL, "gpt-5.7", true},
		{OpenAIBaseURL + "/", "gpt-6-sol", true},
		{"", "gpt-6.2", true},
		{"", "gpt-10", true},
		{"", "gpt-5.5", false},
		{"", "gpt-5", false},
		{"", "gpt-5-mini", false},
		{"", "gpt-4.1", false},
		{"", "o3", false},
		{"", "gpt-5.6x", false},
		{"", "openai/gpt-6", false},
		{"https://openrouter.ai/api/v1", "gpt-6", false},
		{"http://localhost:8080/v1", "gpt-5.6", false},
	} {
		t.Run(tc.base+" "+tc.model, func(t *testing.T) {
			c, got := openAIServer(t, tc.base, tc.model)
			if _, err := c.Stream(context.Background(), cachedTask, nil); err != nil {
				t.Fatal(err)
			}
			var body struct {
				Instructions *string           `json:"instructions"`
				Input        []json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(*got, &body); err != nil {
				t.Fatal(err)
			}
			if !tc.marked {
				if body.Instructions == nil || *body.Instructions != "Be brief." || len(body.Input) != 1 || strings.Contains(string(*got), "prompt_cache_breakpoint") {
					t.Errorf("a model that takes no breakpoint was sent %s", *got)
				}
				return
			}
			want := `{"type":"message","role":"developer","content":[{"type":"input_text","text":"Be brief.","prompt_cache_breakpoint":{"mode":"explicit"}}]}`
			if body.Instructions != nil || len(body.Input) != 2 || string(body.Input[0]) != want {
				t.Errorf("the system prompt is not the first input with a breakpoint: %s", *got)
			}
			if strings.Count(string(*got), "prompt_cache_breakpoint") != 1 {
				t.Errorf("more than the one breakpoint: %s", *got)
			}
		})
	}
	t.Run("no system prompt", func(t *testing.T) {
		c, got := openAIServer(t, "", "gpt-6-sol")
		req := cachedTask
		req.System = ""
		if _, err := c.Stream(context.Background(), req, nil); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(*got), "developer") || strings.Contains(string(*got), "prompt_cache_breakpoint") {
			t.Errorf("an empty system prompt was sent: %s", *got)
		}
	})
}

// A request with the breakpoint begins with the bytes of the request before
// it, up to the end of that request's input: the breakpoint stays on the
// system prompt and nothing earlier changes as the conversation grows.
func TestResponsesBreakpointKeepsEachRequestsBeginning(t *testing.T) {
	c := &Responses{Model: "gpt-6-sol"}
	first := cachedTask
	second := cachedTask
	second.Messages = append(append([]Message(nil), cachedTask.Messages...),
		Message{Role: Assistant, Parts: []Part{{Kind: Call, CallID: "c1", Name: "fs_read", Arguments: `{"path":"a"}`}}},
		Message{Role: User, Parts: []Part{{Kind: Result, CallID: "c1", Text: "hello"}}},
	)
	a, err := c.body(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.body(second)
	if err != nil {
		t.Fatal(err)
	}
	// The first request's input ends with its task message.
	end := strings.Index(string(a), `"text":"task"}]}`) + len(`"text":"task"}]}`)
	if !strings.Contains(string(a), "prompt_cache_breakpoint") || end < len(`"text":"task"}]}`) {
		t.Fatalf("the first request: %s", a)
	}
	if string(b[:end]) != string(a[:end]) {
		t.Errorf("the second request does not begin with the first's input:\n%s\n%s", a, b)
	}
}

// A Chat Completions client set for a router's Claude model marks the
// system prompt's end and asks the router to mark the conversation's latest
// block; one that is not marks nothing.
func TestChatMarksTheRequestOnlyWhenSetTo(t *testing.T) {
	t.Run("set", func(t *testing.T) {
		c, _, got := chatServer(t, 200, "text/event-stream", chunks(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`))
		c.CacheControl = true
		if _, err := c.Stream(context.Background(), cachedTask, nil); err != nil {
			t.Fatal(err)
		}
		var body struct {
			CacheControl json.RawMessage   `json:"cache_control"`
			Messages     []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(*got, &body); err != nil {
			t.Fatal(err)
		}
		if string(body.CacheControl) != `{"type":"ephemeral"}` {
			t.Errorf("the request's cache_control is %s", body.CacheControl)
		}
		if want := `{"role":"system","content":[{"type":"text","text":"Be brief.","cache_control":{"type":"ephemeral"}}]}`; len(body.Messages) != 2 || string(body.Messages[0]) != want {
			t.Errorf("the system prompt is %s", body.Messages[0])
		}
		if n := strings.Count(string(*got), "cache_control"); n != 2 {
			t.Errorf("%d markers: %s", n, *got)
		}
	})
	t.Run("set, with the extra body's own", func(t *testing.T) {
		c, _, got := chatServer(t, 200, "text/event-stream", chunks(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`))
		c.CacheControl = true
		c.ExtraBody = json.RawMessage(`{"cache_control":{"type":"ephemeral","ttl":"1h"}}`)
		if _, err := c.Stream(context.Background(), cachedTask, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(*got), `"cache_control":{"type":"ephemeral","ttl":"1h"},`) || strings.Count(string(*got), "cache_control") != 1 ||
			!strings.Contains(string(*got), `{"role":"system","content":"Be brief."}`) {
			t.Errorf("the extra body's marker is not the only one: %s", *got)
		}
	})
	t.Run("not set", func(t *testing.T) {
		c, _, got := chatServer(t, 200, "text/event-stream", chunks(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`))
		if _, err := c.Stream(context.Background(), cachedTask, nil); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(*got), "cache_control") || !strings.Contains(string(*got), `{"role":"system","content":"Be brief."}`) {
			t.Errorf("an unmarked request was sent %s", *got)
		}
	})
}

// What a server says it wrote to its cache is counted apart from the fresh
// input and from what it read.
func TestCacheWritesAreCountedApart(t *testing.T) {
	ask := func(t *testing.T, c Client) Usage {
		t.Helper()
		resp, err := c.Stream(context.Background(), Request{MaxTokens: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return resp.Usage
	}
	want := Usage{Input: 100, CacheRead: 600, CacheWrite: 300, Output: 5, CacheReported: true}
	t.Run("Responses", func(t *testing.T) {
		c, _, _ := responsesServer(t, 200, sse(
			`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":600,"cache_write_tokens":300},"output_tokens":5}}}`,
		))
		if got := ask(t, c); got != want {
			t.Errorf("usage %+v", got)
		}
	})
	t.Run("Chat Completions", func(t *testing.T) {
		c, _, _ := chatServer(t, 200, "text/event-stream", chunks(
			`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":600,"cache_write_tokens":300}}}`,
			`[DONE]`,
		))
		if got := ask(t, c); got != want {
			t.Errorf("usage %+v", got)
		}
	})
	t.Run("Chat Completions, writes only", func(t *testing.T) {
		c, _, _ := chatServer(t, 200, "text/event-stream", chunks(
			`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":5,"prompt_tokens_details":{"cache_write_tokens":300}}}`,
			`[DONE]`,
		))
		if got := ask(t, c); got != (Usage{Input: 700, CacheWrite: 300, Output: 5}) {
			t.Errorf("usage %+v", got)
		}
	})
}
