package llm

import (
	"context"
	"net/http"
	"testing"
)

// A count of zero read from the cache is a count only when the server gave
// one. A server that says nothing of its cache leaves the whole input as
// fresh and the count unreported, and a reply that names no model has none.
func TestACacheCountIsReportedOnlyWhenTheServerGaveOne(t *testing.T) {
	ask := func(t *testing.T, c Client) *Response {
		t.Helper()
		resp, err := c.Stream(context.Background(), Request{MaxTokens: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	t.Run("a Messages server with no cache members", func(t *testing.T) {
		a, _ := server(t, http.StatusOK, sse(
			`{"type":"message_start","message":{"usage":{"input_tokens":70,"output_tokens":1}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
			`{"type":"message_stop"}`,
		))
		if resp := ask(t, a); resp.Usage != (Usage{Input: 70, Output: 5}) || resp.Model != "" {
			t.Errorf("usage %+v, model %q", resp.Usage, resp.Model)
		}
	})
	t.Run("a Messages server that read nothing from its cache", func(t *testing.T) {
		a, _ := server(t, http.StatusOK, sse(
			`{"type":"message_start","message":{"usage":{"input_tokens":70,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
			`{"type":"message_stop"}`,
		))
		if resp := ask(t, a); resp.Usage != (Usage{Input: 70, Output: 5, CacheReported: true}) {
			t.Errorf("usage %+v", resp.Usage)
		}
	})
	for name, usage := range map[string]string{
		"no details":        `{"prompt_tokens":70,"completion_tokens":5}`,
		"null details":      `{"prompt_tokens":70,"completion_tokens":5,"prompt_tokens_details":null}`,
		"details, no count": `{"prompt_tokens":70,"completion_tokens":5,"prompt_tokens_details":{"audio_tokens":0}}`,
	} {
		t.Run("a Chat Completions server with "+name, func(t *testing.T) {
			c, _, _ := chatServer(t, 200, "text/event-stream", chunks(
				`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
				`{"choices":[],"usage":`+usage+`}`,
				`[DONE]`,
			))
			if resp := ask(t, c); resp.Usage != (Usage{Input: 70, Output: 5}) || resp.Model != "" {
				t.Errorf("usage %+v, model %q", resp.Usage, resp.Model)
			}
		})
	}
	t.Run("a Chat Completions server that read nothing from its cache", func(t *testing.T) {
		c, _, _ := chatServer(t, 200, "text/event-stream", chunks(
			`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":70,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":0}}}`,
			`[DONE]`,
		))
		if resp := ask(t, c); resp.Usage != (Usage{Input: 70, Output: 5, CacheReported: true}) {
			t.Errorf("usage %+v", resp.Usage)
		}
	})
	t.Run("a Responses server with no details", func(t *testing.T) {
		c, _, _ := responsesServer(t, 200, sse(
			`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":70,"output_tokens":5}}}`,
		))
		if resp := ask(t, c); resp.Usage != (Usage{Input: 70, Output: 5}) || resp.Model != "" {
			t.Errorf("usage %+v, model %q", resp.Usage, resp.Model)
		}
	})
	t.Run("a Gemini reply with no cached member read nothing from the cache", func(t *testing.T) {
		g, _, _ := geminiServer(t, 200, sse(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":70,"candidatesTokenCount":5}}`,
		))
		if resp := ask(t, g); resp.Usage != (Usage{Input: 70, Output: 5, CacheReported: true}) || resp.Model != "" {
			t.Errorf("usage %+v, model %q", resp.Usage, resp.Model)
		}
	})
}
