package llm

import (
	"context"
	"net/http"
	"testing"
)

// streamers makes, for each API, a client of a server that answers every
// request with the stream it is given.
func streamers(t *testing.T) (anthropic, chat, responses, gemini func(body string) Client) {
	t.Helper()
	anthropic = func(body string) Client { c, _ := server(t, http.StatusOK, body); return c }
	chat = func(body string) Client { c, _, _ := chatServer(t, 200, "text/event-stream", body); return c }
	responses = func(body string) Client { c, _, _ := responsesServer(t, 200, body); return c }
	gemini = func(body string) Client { c, _, _ := geminiServer(t, 200, body); return c }
	return anthropic, chat, responses, gemini
}

// A reply the model declined to give, or the server's filter stopped, is a
// refusal on every API. The words a server gives with one are kept apart
// from the reply's text.
func TestARefusalIsReadOnEachAPI(t *testing.T) {
	anthropic, chat, responses, gemini := streamers(t)

	for _, tc := range []struct {
		name   string
		client Client
		// stop is the server's word, words what it said with the refusal,
		// text what the reply held of the model's own.
		stop, words, text string
	}{
		{name: "anthropic", client: anthropic(sse(
			`{"type":"message_start","message":{"usage":{"input_tokens":5}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"The first"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		)), stop: "refusal", text: "The first"},
		{name: "chat completions, words in place of an answer", client: chat(chunks(
			`{"choices":[{"delta":{"role":"assistant","content":null,"refusal":""}}]}`,
			`{"choices":[{"delta":{"refusal":"I can't "}}]}`,
			`{"choices":[{"delta":{"refusal":"help with that."}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
			`[DONE]`,
		)), words: "I can't help with that."},
		{name: "chat completions, the filter", client: chat(chunks(
			`{"choices":[{"delta":{"content":"The first"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"content_filter"}]}`,
			`[DONE]`,
		)), stop: "content_filter", text: "The first"},
		{name: "responses, words in place of an answer", client: responses(sse(
			`{"type":"response.refusal.delta","delta":"I can't help with that."}`,
			`{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"refusal","refusal":"I can't help with that."}]}}`,
			`{"type":"response.completed","response":{"status":"completed"}}`,
		)), words: "I can't help with that."},
		{name: "responses, the filter", client: responses(sse(
			`{"type":"response.output_text.delta","delta":"The first"}`,
			`{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"The first"}]}}`,
			`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}}`,
		)), stop: "content_filter", text: "The first"},
		{name: "gemini, a request it refused", client: gemini(chunks(
			`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT","blockReasonMessage":"The prompt was blocked."},"usageMetadata":{"promptTokenCount":5}}`,
		)), stop: "PROHIBITED_CONTENT", words: "The prompt was blocked."},
		{name: "gemini, the filter", client: gemini(chunks(
			`{"candidates":[{"content":{"parts":[{"text":"The first"}]}}]}`,
			`{"candidates":[{"content":{"parts":[]},"finishReason":"SAFETY"}]}`,
		)), stop: "SAFETY", text: "The first"},
		{name: "gemini, a reply it would not recite", client: gemini(chunks(
			`{"candidates":[{"content":{"parts":[]},"finishReason":"RECITATION"}]}`,
		)), stop: "RECITATION"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var streamed string
			resp, err := tc.client.Stream(context.Background(), Request{}, func(d Delta) { streamed += d.Text })
			if err != nil {
				t.Fatal(err)
			}
			if resp.Finish != FinishRefusal || resp.Stop != tc.stop || resp.Refusal != tc.words {
				t.Errorf("finish %q, stop %q, refusal %q", resp.Finish, resp.Stop, resp.Refusal)
			}
			var text string
			for _, p := range resp.Parts {
				text += p.Text
			}
			// The server's words are no part of the reply and are not
			// streamed as the model's.
			if text != tc.text || streamed != tc.text {
				t.Errorf("the reply's text %q, streamed %q, want %q", text, streamed, tc.text)
			}
		})
	}
}

// A reason for ending a reply that a client does not know is kept in the
// server's own word.
func TestAStopReasonNoClientKnowsKeepsItsWord(t *testing.T) {
	anthropic, chat, responses, gemini := streamers(t)

	for name, client := range map[string]Client{
		"anthropic": anthropic(sse(
			`{"type":"message_start","message":{"usage":{"input_tokens":5}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"a_new_reason"},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		)),
		"chat completions": chat(chunks(`{"choices":[{"delta":{"content":"Half"},"finish_reason":"a_new_reason"}]}`, `[DONE]`)),
		"responses":        responses(sse(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"a_new_reason"}}}`)),
		"gemini":           gemini(chunks(`{"candidates":[{"content":{"parts":[]},"finishReason":"a_new_reason"}]}`)),
	} {
		resp, err := client.Stream(context.Background(), Request{}, nil)
		if err != nil || resp.Finish != FinishOther || resp.Stop != "a_new_reason" || resp.Refusal != "" {
			t.Errorf("%s: %+v, %v", name, resp, err)
		}
	}
}

// Servers of Chat Completions name the end of an answer in more words than
// the API's own, and an answer says in each piece that it is no refusal.
func TestChatReadsAnOrdinaryEndingHoweverItsServerNamesIt(t *testing.T) {
	for _, word := range []string{"stop", "eos", "eos_token", "stop_sequence", "end_turn"} {
		c, _, _ := chatServer(t, 200, "text/event-stream", chunks(
			`{"choices":[{"delta":{"role":"assistant","content":"","refusal":null}}]}`,
			`{"choices":[{"delta":{"content":"ok","refusal":null},"finish_reason":"`+word+`"}]}`, `[DONE]`))
		if resp, err := c.Stream(context.Background(), Request{}, nil); err != nil || resp.Finish != FinishStop || resp.Stop != "" || resp.Refusal != "" {
			t.Errorf("%s: %+v, %v", word, resp, err)
		}
	}
}

// A server of the Anthropic API that names no stop reason ended its reply
// as an answer ends.
func TestAnthropicReadsAReplyWithNoStopReasonAsAnAnswer(t *testing.T) {
	for name, delta := range map[string]string{
		"none":     `{"type":"message_delta","delta":{},"usage":{"output_tokens":2}}`,
		"an empty": `{"type":"message_delta","delta":{"stop_reason":""},"usage":{"output_tokens":2}}`,
		"a null":   `{"type":"message_delta","delta":{"stop_reason":null},"usage":{"output_tokens":2}}`,
	} {
		c, _ := server(t, http.StatusOK, sse(
			`{"type":"message_start","message":{"usage":{"input_tokens":5}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Done."}}`,
			`{"type":"content_block_stop","index":0}`,
			delta,
			`{"type":"message_stop"}`,
		))
		if resp, err := c.Stream(context.Background(), Request{}, nil); err != nil || resp.Finish != FinishStop || resp.Stop != "" {
			t.Errorf("%s stop reason: %+v, %v", name, resp, err)
		}
	}
}
