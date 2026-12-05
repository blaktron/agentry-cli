package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/mcp"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// A conversation of file reads whose every request and reply was counted
// by a tokenizer (testdata/sizes). A request's count is its system prompt's
// tokens and, for each part, the tokens of its text, name and arguments and
// four for its framing: what a server counts, short of its own framing.
type sizedConversation struct {
	Tokenizer, System, Task string
	Rounds                  []struct {
		Say, Path, Result string
		Input, Output     int64
	}
}

func sized(t *testing.T, name string) sizedConversation {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "sizes", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var c sizedConversation
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// sizedModel replays a sized conversation: each reply reads the next file,
// and the first counts of them report the request's count. Before it answers it
// notes the harness's estimate of the request it was sent, and the estimate
// the fixed rate alone gives.
type sizedModel struct {
	h      *Harness
	c      sizedConversation
	counts int
	// estimates, fixed and bytes are per request.
	estimates, fixed []int64
	bytes            []int
}

func (m *sizedModel) Stream(_ context.Context, req llm.Request, _ func(llm.Delta)) (*llm.Response, error) {
	k := len(m.estimates)
	size := len(req.System) + m.h.toolBytes + messagesBytes(req.Messages)
	m.estimates = append(m.estimates, m.h.contextTokens())
	m.fixed = append(m.fixed, int64(float64(size)/bytesPerToken))
	m.bytes = append(m.bytes, size)
	if k == len(m.c.Rounds) {
		return &llm.Response{Parts: []llm.Part{{Kind: llm.Text, Text: "Done."}}, Finish: llm.FinishStop}, nil
	}
	r := m.c.Rounds[k]
	reply := &llm.Response{Finish: llm.FinishToolCalls, Parts: []llm.Part{
		{Kind: llm.Text, Text: r.Say},
		{Kind: llm.Call, CallID: fmt.Sprintf("call-%d", k+1), Name: "fs_read", Arguments: fmt.Sprintf(`{"path":%q}`, r.Path)},
	}}
	if k < m.counts {
		reply.Usage = llm.Usage{Input: r.Input, Output: r.Output}
	}
	return reply, nil
}

// sizedFiles serves each read the file the conversation read.
type sizedFiles struct{ c sizedConversation }

func (*sizedFiles) Initialize(context.Context) error { return nil }

func (*sizedFiles) ListTools(context.Context) ([]mcp.Tool, error) {
	return []mcp.Tool{{Name: "fs_read", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}}, nil
}

func (f *sizedFiles) CallTool(_ context.Context, _ string, args json.RawMessage) (*mcp.Result, error) {
	var a struct{ Path string }
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	for _, r := range f.c.Rounds {
		if r.Path == a.Path {
			return &mcp.Result{Content: []mcp.Content{{Type: "text", Text: r.Result}}}, nil
		}
	}
	return nil, fmt.Errorf("no file %s", a.Path)
}

// playSized runs the conversation through one turn and returns its model.
func playSized(t *testing.T, c sizedConversation, counts int) *sizedModel {
	t.Helper()
	var out bytes.Buffer
	m := &sizedModel{c: c, counts: counts}
	h := New(proto.Config{
		Version: proto.Version, SessionDir: t.TempDir(), System: c.System,
		Model: proto.Model{API: proto.APIChat, Name: "m"},
	}, m, &sizedFiles{c}, &out)
	m.h = h
	if err := h.Start(t.Context(), "c"); err != nil {
		t.Fatalf("start: %v\n%s", err, out.String())
	}
	if _, err := h.Prompt(t.Context(), c.Task); err != nil {
		t.Fatalf("prompt: %v\n%s", err, out.String())
	}
	if len(m.estimates) != len(c.Rounds)+1 {
		t.Fatalf("%d requests for %d rounds\n%s", len(m.estimates), len(c.Rounds), out.String())
	}
	return m
}

func off(estimate, count int64) float64 {
	return math.Abs(float64(estimate-count)) / float64(count)
}

// How far the estimate of a request may be from its count: after the first
// request of more than a few kilobytes has been counted, and after the
// second.
const (
	sizeMarginFirst = 0.06
	sizeMargin      = 0.03
)

// Once a sizeable request has been counted, the estimate of each later one
// is the last count and the reply's, with only what was added since
// estimated, at the rate the counts have run at: within six hundredths of
// the count on code, on prose and on a conversation that turns from one to
// the other, and within three once two have been counted, where the fixed
// rate is a tenth to a fifth out.
func TestTheSizeEstimateFollowsTheCountsOfCodeAndProse(t *testing.T) {
	for _, name := range []string{"code", "prose", "mixed"} {
		t.Run(name, func(t *testing.T) {
			c := sized(t, name)
			m := playSized(t, c, len(c.Rounds))
			calibrated := 0
			worst, worstFixed := 0.0, 0.0
			for k, r := range c.Rounds {
				if calibrated > 0 {
					margin := sizeMarginFirst
					if calibrated > 1 {
						margin = sizeMargin
					}
					got := off(m.estimates[k], r.Input)
					if got > margin {
						t.Errorf("request %d: estimated %d, counted %d (%.1f%% out)", k+1, m.estimates[k], r.Input, 100*got)
					}
					worst, worstFixed = max(worst, got), max(worstFixed, off(m.fixed[k], r.Input))
				}
				// A count calibrates only a request large enough to say
				// how its text runs.
				if m.bytes[k] > 4096 {
					calibrated++
				}
			}
			if worstFixed < 2*worst {
				t.Errorf("the fixed rate is at most %.1f%% out on these %s counts, the estimate %.1f%%: the counts show nothing the calibration corrects",
					100*worstFixed, c.Tokenizer, 100*worst)
			}
		})
	}
}

// A server that reports no count leaves the estimate where the fixed rate
// puts it, request after request.
func TestWithNoCountsTheEstimateIsTheFixedRate(t *testing.T) {
	m := playSized(t, sized(t, "code"), 0)
	for k := range m.estimates {
		if m.estimates[k] != m.fixed[k] {
			t.Errorf("request %d: estimated %d, the fixed rate gives %d", k+1, m.estimates[k], m.fixed[k])
		}
	}
}

// A server that stops reporting counts leaves the last count standing, and
// what was said and read after it, the replies with the rest, is estimated
// at the rate the counts ran at.
func TestAfterTheLastCountTheEstimateAddsEverythingSaidSince(t *testing.T) {
	c := sized(t, "code")
	m := playSized(t, c, 3)
	for k := 4; k < len(c.Rounds); k++ {
		if got := off(m.estimates[k], c.Rounds[k].Input); got > sizeMarginFirst {
			t.Errorf("request %d, %d after the last count: estimated %d, counted %d (%.1f%% out)",
				k+1, k-2, m.estimates[k], c.Rounds[k].Input, 100*got)
		}
	}

	// Long replies after the last count: each request's estimate grows by
	// what it added, its reply included, at the counted rate.
	for k := 3; k < len(c.Rounds); k++ {
		c.Rounds[k].Say = c.Rounds[k-3].Result
	}
	m = playSized(t, c, 3)
	rate := float64(m.bytes[2]) / float64(c.Rounds[2].Input)
	for k := 4; k <= len(c.Rounds); k++ {
		grew, want := m.estimates[k]-m.estimates[k-1], float64(m.bytes[k]-m.bytes[k-1])/rate
		if math.Abs(float64(grew)-want) > 2 {
			t.Errorf("request %d grew by %d bytes and its estimate by %d tokens, not %.0f", k+1, m.bytes[k]-m.bytes[k-1], grew, want)
		}
	}
}

// The size at which a conversation is summarised is the configuration's and
// the window's: what the counts teach of the rate moves the estimate, never
// the point it is held to.
func TestTheRateNeverMovesTheSizeAConversationIsSummarisedAt(t *testing.T) {
	for _, cfg := range []proto.Config{
		{Model: proto.Model{ContextWindow: 200000, MaxOutputTokens: 16000}, Compaction: &proto.Compaction{Threshold: 0.8}},
		{Model: proto.Model{ContextWindow: 32000, MaxOutputTokens: 8000}, Compaction: &proto.Compaction{Threshold: 0.9}},
		{Model: proto.Model{MaxOutputTokens: 4000}, Compaction: &proto.Compaction{MaxTokens: 50000}},
		{Model: proto.Model{ContextWindow: 128000}, Compaction: &proto.Compaction{Threshold: 0.75, MaxTokens: 90000}},
	} {
		h := New(cfg, nil, nil, &bytes.Buffer{})
		want := h.summariseAt()
		if want <= 0 {
			t.Fatalf("%+v: no size to summarise at", cfg)
		}
		for _, rate := range []float64{0, 1, 2, 3.5, 4.4, 6, 9} {
			h.bytesPerToken = rate
			if got := h.summariseAt(); got != want {
				t.Errorf("%+v at %.1f bytes a token: summarised at %.0f, not %.0f", cfg.Model, rate, got, want)
			}
		}
	}
}
