package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/mcp"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// oneCall is a model that asks for one call and then answers.
type oneCall struct{ asked int }

func (m *oneCall) Stream(context.Context, llm.Request, func(llm.Delta)) (*llm.Response, error) {
	m.asked++
	if m.asked == 1 {
		return &llm.Response{
			Parts:  []llm.Part{{Kind: llm.Call, CallID: "c1", Name: "wait", Arguments: "{}"}},
			Finish: llm.FinishToolCalls,
		}, nil
	}
	return &llm.Response{Parts: []llm.Part{{Kind: llm.Text, Text: "done"}}, Finish: llm.FinishStop}, nil
}

// slowSource is a tool source whose one tool answers only once the wait
// for it is over, with the error it is given.
type slowSource struct{ answer error }

func (*slowSource) Initialize(context.Context) error { return nil }

func (*slowSource) ListTools(context.Context) ([]mcp.Tool, error) {
	return []mcp.Tool{{Name: "wait", InputSchema: json.RawMessage(`{"type":"object"}`)}}, nil
}

func (s *slowSource) CallTool(ctx context.Context, _ string, _ json.RawMessage) (*mcp.Result, error) {
	<-ctx.Done()
	if s.answer != nil {
		return nil, s.answer
	}
	return nil, ctx.Err()
}

// resultOf runs one turn against the source with a one-second call limit
// and returns the result the conversation holds for the call.
func resultOf(t *testing.T, src ToolSource) llm.Part {
	t.Helper()
	dir := t.TempDir()
	var out bytes.Buffer
	h := New(proto.Config{
		Version: proto.Version, SessionDir: dir, CallTimeoutSeconds: 1,
		Model: proto.Model{API: proto.APIChat, Name: "m"},
	}, &oneCall{}, src, &out)
	if err := h.Start(t.Context(), "c"); err != nil {
		t.Fatalf("start: %v\n%s", err, out.String())
	}
	if _, err := h.Prompt(t.Context(), "go"); err != nil {
		t.Fatalf("prompt: %v\n%s", err, out.String())
	}
	log, _, err := convo.Open(dir, "c")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	for _, m := range log.Messages() {
		for _, p := range m.Parts {
			if p.Kind == llm.Result && p.CallID == "c1" {
				return p
			}
		}
	}
	t.Fatalf("the conversation holds no result for the call\n%s", out.String())
	return llm.Part{}
}

func TestACallPastItsLimitIsAnsweredAsTimedOut(t *testing.T) {
	got := resultOf(t, &slowSource{})
	if !got.Failed || !strings.HasPrefix(got.Text, "Timed out: the tool gave no result within 1 second") {
		t.Errorf("the result of a call past its limit is %+v", got)
	}
}

func TestAnErrorGivenAsTheLimitPassesIsStillTheGatewaysError(t *testing.T) {
	got := resultOf(t, &slowSource{answer: errors.New("the server refused the call")})
	if !got.Failed || got.Text != "the server refused the call" {
		t.Errorf("the gateway's own error was replaced: %+v", got)
	}
}
