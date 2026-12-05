package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

var anthropicDone = []string{
	`{"type":"message_start","message":{"usage":{"input_tokens":1}}}`,
	`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
	`{"type":"message_stop"}`,
}

// sentBody decodes a request body into its top-level members.
func sentBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("the request body is not JSON: %v", err)
	}
	return m
}

func TestAnthropicAsksForAdaptiveThinkingAtTheEffortItIsGiven(t *testing.T) {
	for _, tc := range []struct {
		name          string
		effort        string
		show          bool
		thinking, out any
	}{
		{"no effort", "", false, nil, nil},
		{"no effort, words asked for", "", true, nil, nil},
		{"an effort", "medium", false,
			map[string]any{"type": "adaptive"}, map[string]any{"effort": "medium"}},
		{"an effort, with the words", "max", true,
			map[string]any{"type": "adaptive", "display": "summarized"}, map[string]any{"effort": "max"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, got := server(t, http.StatusOK, sse(anthropicDone...))
			a.Effort, a.ShowReasoning = tc.effort, tc.show
			if _, err := a.Stream(context.Background(), cachedTask, nil); err != nil {
				t.Fatal(err)
			}
			body := sentBody(t, *got)
			if !reflect.DeepEqual(body["thinking"], tc.thinking) || !reflect.DeepEqual(body["output_config"], tc.out) {
				t.Errorf("thinking %v, output_config %v", body["thinking"], body["output_config"])
			}
		})
	}
}

func TestAnthropicNamesTheAPIVersionItIsWrittenAgainst(t *testing.T) {
	var version string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version = r.Header.Get("anthropic-version")
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse(anthropicDone...))
	}))
	t.Cleanup(srv.Close)
	a := &Anthropic{BaseURL: srv.URL, Model: "claude-x", Key: func() string { return "k" }, HTTP: srv.Client()}
	if _, err := a.Stream(context.Background(), cachedTask, nil); err != nil {
		t.Fatal(err)
	}
	if version != "2026-10-21" {
		t.Errorf("anthropic-version %q", version)
	}
}

func TestResponsesAsksForTheEffortItIsGiven(t *testing.T) {
	for _, tc := range []struct {
		effort string
		want   any
	}{
		{"", nil},
		{"low", map[string]any{"effort": "low"}},
		{"xhigh", map[string]any{"effort": "xhigh"}},
	} {
		t.Run(tc.effort, func(t *testing.T) {
			c, _, got := responsesServer(t, http.StatusOK, sse(responsesDone))
			c.Effort = tc.effort
			if _, err := c.Stream(context.Background(), cachedTask, nil); err != nil {
				t.Fatal(err)
			}
			if r := sentBody(t, *got)["reasoning"]; !reflect.DeepEqual(r, tc.want) {
				t.Errorf("reasoning %v, want %v", r, tc.want)
			}
		})
	}
}

func TestGeminiAsksForTheThinkingLevelAndTheThoughtsItIsGiven(t *testing.T) {
	const done = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
	for _, tc := range []struct {
		name      string
		effort    string
		show      bool
		maxTokens int
		want      any
	}{
		{"nothing", "", false, 0, nil},
		{"a limit alone", "", false, 64, map[string]any{"maxOutputTokens": float64(64)}},
		{"a level", "high", false, 0, map[string]any{"thinkingConfig": map[string]any{"thinkingLevel": "high"}}},
		{"the thoughts", "", true, 0, map[string]any{"thinkingConfig": map[string]any{"includeThoughts": true}}},
		{"all three", "low", true, 64, map[string]any{"maxOutputTokens": float64(64),
			"thinkingConfig": map[string]any{"thinkingLevel": "low", "includeThoughts": true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, got := geminiServer(t, http.StatusOK, chunks(done))
			c.Effort, c.ShowReasoning = tc.effort, tc.show
			req := cachedTask
			req.MaxTokens = tc.maxTokens
			if _, err := c.Stream(context.Background(), req, nil); err != nil {
				t.Fatal(err)
			}
			if g := sentBody(t, *got)["generationConfig"]; !reflect.DeepEqual(g, tc.want) {
				t.Errorf("generationConfig %v, want %v", g, tc.want)
			}
		})
	}
}
