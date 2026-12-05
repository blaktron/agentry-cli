package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// A request two models declined in turn names both, each with what the
// server named for its decline and its own count, and the reply is the
// third model's, with its count.
func TestAnthropicReadsEachDeclinedAttemptOfAFallback(t *testing.T) {
	a, _ := server(t, http.StatusOK, sse(
		`{"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":900,"cache_read_input_tokens":0,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"fallback","from":{"model":"claude-x"},"to":{"model":"claude-y"},"trigger":{"type":"refusal","category":"cyber"}}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"fallback","from":{"model":"claude-y"},"to":{"model":"claude-z"},"trigger":{"type":"refusal","category":null}}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Here."}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_details":null},"usage":{"output_tokens":3,"iterations":[`+
			`{"type":"message","model":"claude-x","input_tokens":900,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":0},`+
			`{"type":"compaction","model":"claude-y","input_tokens":1,"output_tokens":1},`+
			`{"type":"message","model":"claude-y","input_tokens":800,"cache_read_input_tokens":100,"cache_creation_input_tokens":0,"output_tokens":0},`+
			`{"type":"fallback_message","model":"claude-z","input_tokens":700,"cache_read_input_tokens":0,"cache_creation_input_tokens":200,"output_tokens":3}]}}`,
		`{"type":"message_stop"}`,
	))
	resp, err := a.Stream(context.Background(), Request{MaxTokens: 10, Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []Attempt{
		{Model: "claude-x", Category: "cyber", Usage: Usage{Input: 900, CacheReported: true}},
		{Model: "claude-y", Usage: Usage{Input: 800, CacheRead: 100, CacheReported: true}},
	}
	if !reflect.DeepEqual(resp.Declined, want) {
		t.Errorf("declined %+v\nwant     %+v", resp.Declined, want)
	}
	if resp.Model != "claude-z" || resp.Usage != (Usage{Input: 700, CacheWrite: 200, Output: 3, CacheReported: true}) || resp.Finish != FinishStop {
		t.Errorf("the answer: model %q, usage %+v, finish %s", resp.Model, resp.Usage, resp.Finish)
	}
	var kinds []string
	for _, p := range resp.Parts {
		kinds = append(kinds, string(p.Kind))
	}
	if got := strings.Join(kinds, " "); got != "fallback fallback text" {
		t.Errorf("parts: %s", got)
	}
}

// Before the last fallback, only the declining model's text is kept: its
// thinking and its calls were never the answer, and the server refuses them
// sent back ahead of a fallback.
func TestAnthropicKeepsOnlyTheTextADecliningModelWrote(t *testing.T) {
	a, _ := server(t, http.StatusOK, sse(
		`{"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":5}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Weighing it."}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"opaque"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":"Partly "}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"t1","name":"fs_read","input":{}}}`,
		`{"type":"content_block_stop","index":3}`,
		`{"type":"content_block_start","index":4,"content_block":{"type":"fallback","from":{"model":"claude-x"},"to":{"model":"claude-y"},"trigger":{"type":"refusal","category":"cyber"}}}`,
		`{"type":"content_block_stop","index":4}`,
		`{"type":"content_block_start","index":5,"content_block":{"type":"tool_use","id":"t2","name":"fs_read","input":{}}}`,
		`{"type":"content_block_delta","index":5,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a\"}"}}`,
		`{"type":"content_block_stop","index":5}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}`,
		`{"type":"message_stop"}`,
	))
	resp, err := a.Stream(context.Background(), Request{MaxTokens: 10, Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range resp.Parts {
		got = append(got, string(p.Kind)+":"+p.Text+p.CallID)
	}
	if want := "text:Partly  fallback: call:t2"; strings.Join(got, " ") != want {
		t.Errorf("parts %q, want %q", strings.Join(got, " "), want)
	}
}

// An attempt by a model no fallback names is no decline: each fallback's
// count is its own model's.
func TestAnthropicMatchesEachDeclineToItsModelsAttempt(t *testing.T) {
	a, _ := server(t, http.StatusOK, sse(
		`{"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":5}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"fallback","from":{"model":"claude-x"},"to":{"model":"claude-y"},"trigger":{"type":"refusal","category":"bio"}}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"Here."}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2,"iterations":[`+
			`{"type":"message","model":"claude-q","input_tokens":11,"output_tokens":1},`+
			`{"type":"message","model":"claude-x","input_tokens":22,"output_tokens":0},`+
			`{"type":"fallback_message","model":"claude-y","input_tokens":33,"output_tokens":2}]}}`,
		`{"type":"message_stop"}`,
	))
	resp, err := a.Stream(context.Background(), Request{MaxTokens: 10, Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []Attempt{{Model: "claude-x", Category: "bio", Usage: Usage{Input: 22}}}
	if !reflect.DeepEqual(resp.Declined, want) || resp.Usage.Input != 33 || resp.Model != "claude-y" {
		t.Errorf("declined %+v, usage %+v, model %q", resp.Declined, resp.Usage, resp.Model)
	}
}

// Iterations with no fallback in them change nothing of the reply.
func TestAnthropicIterationsWithNoFallbackAreTheReplysOwn(t *testing.T) {
	a, _ := server(t, http.StatusOK, sse(
		`{"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":50,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"Hi."}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2,"iterations":[{"type":"compaction","model":"claude-x","input_tokens":9000,"output_tokens":300},{"type":"message","model":"claude-x","input_tokens":50,"output_tokens":2}]}}`,
		`{"type":"message_stop"}`,
	))
	resp, err := a.Stream(context.Background(), Request{MaxTokens: 10, Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}}, nil)
	if err != nil || len(resp.Declined) != 0 || resp.Usage.Input != 50 || resp.Usage.Output != 2 || resp.Model != "claude-x" {
		t.Errorf("%+v, %v", resp, err)
	}
}

// The server's record of a fallback goes back as it came, and carries no
// cache marker; a fallback part this client did not read goes back as
// nothing.
func TestAnthropicSendsAFallbackBackAsItCame(t *testing.T) {
	a, got := server(t, http.StatusOK, sse(`{"type":"message_start","message":{"usage":{"input_tokens":1}}}`, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`, `{"type":"message_stop"}`))
	block := json.RawMessage(`{"type":"fallback","from":{"model":"claude-x"},"to":{"model":"claude-y"},"trigger":{"type":"refusal","category":"cyber"}}`)
	_, err := a.Stream(context.Background(), Request{MaxTokens: 10, Messages: []Message{
		{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}},
		{Role: Assistant, Parts: []Part{
			{Kind: Text, Text: "<partial>"},
			{Kind: Fallback, Meta: block},
			{Kind: Fallback, Meta: json.RawMessage(`{"type":"text","text":"not a fallback"}`)},
			{Kind: Fallback},
		}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Messages []struct {
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(*got, &body); err != nil {
		t.Fatal(err)
	}
	said := body.Messages[1].Content
	if len(said) != 2 || string(said[1]) != string(block) {
		t.Fatalf("the reply went back as %s", said)
	}
	if !strings.Contains(string(said[0]), `"cache_control"`) || !strings.Contains(string(said[0]), `"<partial>"`) {
		t.Errorf("the marker is not on the text before the fallback: %s", said[0])
	}
}

func TestAnthropicAsksForItsFallbackOnlyWhenTold(t *testing.T) {
	stream := sse(`{"type":"message_start","message":{"usage":{"input_tokens":1}}}`, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`, `{"type":"message_stop"}`)
	for _, on := range []bool{true, false} {
		a, got := server(t, http.StatusOK, stream)
		a.Fallback = on
		if _, err := a.Stream(context.Background(), Request{MaxTokens: 10, Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}}, nil); err != nil {
			t.Fatal(err)
		}
		if asked := strings.Contains(string(*got), `"fallbacks":"default"`); asked != on {
			t.Errorf("fallback %v: the body %s", on, *got)
		}
	}
}

// A refusal's stop details give its category and its words.
func TestAnthropicReadsARefusalsDetails(t *testing.T) {
	a, _ := server(t, http.StatusOK, sse(
		`{"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":5}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"Reasoning_Extraction","explanation":"  Declined.  ","recommended_model":null}},"usage":{"output_tokens":0}}`,
		`{"type":"message_stop"}`,
	))
	resp, err := a.Stream(context.Background(), Request{MaxTokens: 10, Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "go"}}}}}, nil)
	if err != nil || resp.Finish != FinishRefusal || resp.Category != "reasoning_extraction" || resp.Refusal != "Declined." {
		t.Errorf("%+v, %v", resp, err)
	}
}

func TestGeminiNamesTheCategoryItWithheldAReplyFor(t *testing.T) {
	blocked := []gSafetyRating{{Category: "HARM_CATEGORY_HARASSMENT"}, {Category: "HARM_CATEGORY_DANGEROUS_CONTENT", Blocked: true}}
	for _, tc := range []struct {
		reason  string
		ratings []gSafetyRating
		want    string
	}{
		{"SAFETY", blocked, "dangerous_content"},
		{"PROHIBITED_CONTENT", blocked, "dangerous_content"},
		{"SAFETY", blocked[:1], ""},
		{"SAFETY", nil, ""},
		{"OTHER", nil, ""},
		{"BLOCK_REASON_UNSPECIFIED", nil, ""},
		{"PROHIBITED_CONTENT", nil, "prohibited_content"},
		{"SPII", nil, "spii"},
		{"IMAGE_RECITATION", nil, "image_recitation"},
	} {
		if got := geminiCategory(tc.reason, tc.ratings); got != tc.want {
			t.Errorf("%s with %+v: %q, want %q", tc.reason, tc.ratings, got, tc.want)
		}
	}
}
