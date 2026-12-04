package llm

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// parallelMember is a request body's parallel_tool_calls member, as sent:
// absent, or its JSON.
func parallelMember(t *testing.T, body []byte) (string, bool) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("request body: %v", err)
	}
	v, ok := m["parallel_tool_calls"]
	return string(v), ok
}

var oneTool = []Tool{{Name: "fs_read", Schema: json.RawMessage(`{"type":"object"}`)}}

// A request that offers tools tells the model it may make several calls in
// one reply, on the two APIs that take the member.
func TestARequestWithToolsLetsTheModelMakeSeveralCalls(t *testing.T) {
	t.Run("chat completions", func(t *testing.T) {
		c, _, got := chatServer(t, 200, "text/event-stream", chunks(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`))
		for _, tc := range []struct {
			name, extra, want string
			tools             []Tool
			sent              bool
		}{
			{name: "with tools", tools: oneTool, want: "true", sent: true},
			{name: "without tools"},
			{name: "the extra body's value", extra: `{"parallel_tool_calls":false}`, tools: oneTool, want: "false", sent: true},
			{name: "a null in the extra body", extra: `{"parallel_tool_calls":null}`, tools: oneTool},
			{name: "a null in the extra body, without tools", extra: `{"parallel_tool_calls":null}`},
		} {
			c.ExtraBody = json.RawMessage(tc.extra)
			if _, err := c.Stream(context.Background(), Request{Tools: tc.tools, Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}}, nil); err != nil {
				t.Fatal(err)
			}
			if v, sent := parallelMember(t, *got); sent != tc.sent || v != tc.want {
				t.Errorf("%s: parallel_tool_calls %q, sent %v", tc.name, v, sent)
			}
		}
	})
	t.Run("responses", func(t *testing.T) {
		c, _, got := responsesServer(t, 200, chunks(responsesDone))
		for _, tc := range []struct {
			tools []Tool
			want  string
			sent  bool
		}{{tools: oneTool, want: "true", sent: true}, {}} {
			if _, err := c.Stream(context.Background(), Request{Tools: tc.tools, Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}}, nil); err != nil {
				t.Fatal(err)
			}
			if v, sent := parallelMember(t, *got); sent != tc.sent || v != tc.want {
				t.Errorf("%d tools: parallel_tool_calls %q, sent %v", len(tc.tools), v, sent)
			}
		}
	})
	t.Run("anthropic and gemini need nothing", func(t *testing.T) {
		a, got := server(t, 200, sse(
			`{"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":1,"output_tokens":1}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
			`{"type":"message_stop"}`,
		))
		if _, err := a.Stream(context.Background(), Request{Tools: oneTool, MaxTokens: 10, Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}}, nil); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(*got), "parallel") {
			t.Errorf("anthropic request: %s", *got)
		}
		g, _, gotG := geminiServer(t, 200, chunks(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`))
		if _, err := g.Stream(context.Background(), Request{Tools: oneTool, Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}}, nil); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(*gotG), "parallel") {
			t.Errorf("gemini request: %s", *gotG)
		}
	})
}
