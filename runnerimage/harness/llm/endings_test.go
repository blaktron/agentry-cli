package llm

import (
	"context"
	"net/http"
	"testing"
)

// A reply the model declined to give, or the server's filter stopped, is a
// refusal on every API. The words a server gives with one are kept apart
// from the reply's text.
func TestARefusalIsReadOnEachAPI(t *testing.T) {
	anthropic := func(body string) Client { c, _ := server(t, http.StatusOK, body); return c }
	chat := func(body string) Client { c, _, _ := chatServer(t, 200, "text/event-stream", body); return c }
	responses := func(body string) Client { c, _, _ := responsesServer(t, 200, body); return c }
	gemini := func(body string) Client { c, _, _ := geminiServer(t, 200, body); return c }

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
	anthropic := func(body string) Client { c, _ := server(t, http.StatusOK, body); return c }
	chat := func(body string) Client { c, _, _ := chatServer(t, 200, "text/event-stream", body); return c }
	responses := func(body string) Client { c, _, _ := responsesServer(t, 200, body); return c }
	gemini := func(body string) Client { c, _, _ := geminiServer(t, 200, body); return c }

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

// Servers of Chat Completions name the end of an answer, and of a reply at
// its output limit, in more words than the API's own.
func TestChatReadsOtherServersWordsForAnOrdinaryEnding(t *testing.T) {
	for word, want := range map[string]Finish{
		"stop": FinishStop, "eos": FinishStop, "eos_token": FinishStop, "stop_sequence": FinishStop, "end_turn": FinishStop,
		"length": FinishLength, "model_length": FinishLength,
	} {
		c, _, _ := chatServer(t, 200, "text/event-stream", chunks(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"`+word+`"}]}`, `[DONE]`))
		if resp, err := c.Stream(context.Background(), Request{}, nil); err != nil || resp.Finish != want || resp.Stop != "" {
			t.Errorf("%s: %+v, %v", word, resp, err)
		}
	}
}
