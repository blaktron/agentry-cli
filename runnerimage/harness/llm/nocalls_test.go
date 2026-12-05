package llm

import (
	"context"
	"encoding/json"
	"testing"
)

// member is one top-level member of a request body, as sent: absent, or its
// JSON with the spaces taken out.
func member(t *testing.T, body []byte, name string) (string, bool) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("request body: %v", err)
	}
	v, ok := m[name]
	if !ok {
		return "", false
	}
	var decoded any
	if err := json.Unmarshal(v, &decoded); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(decoded)
	return string(out), true
}

// A request that asks for an answer in words keeps its tools declared and
// tells each API that no call may be made; any other request says nothing
// of the choice.
func TestARequestForWordsOnlyKeepsTheToolsAndForbidsCalls(t *testing.T) {
	hello := []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}
	a, gotA := server(t, 200, sse(
		`{"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":1,"output_tokens":1}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
		`{"type":"message_stop"}`,
	))
	c, _, gotC := chatServer(t, 200, "text/event-stream", chunks(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`))
	r, _, gotR := responsesServer(t, 200, chunks(responsesDone))
	g, _, gotG := geminiServer(t, 200, chunks(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`))
	for _, api := range []struct {
		name, choice, tools, none string
		client                    Client
		got                       *[]byte
	}{
		{name: "anthropic", choice: "tool_choice", tools: "tools", none: `{"type":"none"}`, client: a, got: gotA},
		{name: "chat completions", choice: "tool_choice", tools: "tools", none: `"none"`, client: c, got: gotC},
		{name: "responses", choice: "tool_choice", tools: "tools", none: `"none"`, client: r, got: gotR},
		{name: "gemini", choice: "toolConfig", tools: "tools", none: `{"functionCallingConfig":{"mode":"NONE"}}`, client: g, got: gotG},
	} {
		for _, tc := range []struct {
			noCalls bool
			tools   []Tool
			want    string
		}{
			{noCalls: true, tools: oneTool, want: api.none},
			{tools: oneTool},
			{noCalls: true},
		} {
			if _, err := api.client.Stream(context.Background(), Request{Tools: tc.tools, NoCalls: tc.noCalls, MaxTokens: 10, Messages: hello}, nil); err != nil {
				t.Fatal(err)
			}
			v, sent := member(t, *api.got, api.choice)
			if v != tc.want || sent != (tc.want != "") {
				t.Errorf("%s, words only %v, %d tools: %s %s, sent %v", api.name, tc.noCalls, len(tc.tools), api.choice, v, sent)
			}
			if _, declared := member(t, *api.got, api.tools); declared != (len(tc.tools) > 0) {
				t.Errorf("%s, words only %v, %d tools: tools declared %v", api.name, tc.noCalls, len(tc.tools), declared)
			}
		}
	}
}
