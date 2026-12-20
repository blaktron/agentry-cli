package engine

import (
	"io"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
)

// overseerLines turns each line into the event it names: "run" a request of
// the run's model, "summary" and "own" the overseer's, "failed" the
// overseer's failure.
type overseerLines struct{ adapter.Adapter }

func (overseerLines) Events(line []byte) []adapter.Event {
	switch strings.TrimSpace(string(line)) {
	case "run":
		return []adapter.Event{{Kind: adapter.EventUsage, InputTokens: 100, OutputTokens: 10, ContextTokens: 5000, CostUSD: 0.10, CachedInputTokens: 40, CacheReported: true}}
	case "summary":
		return []adapter.Event{{Kind: adapter.EventUsage, Role: "overseer", Text: "summary", InputTokens: 900, OutputTokens: 50, ContextTokens: 90000, CostUSD: 0.30, RoleCostUSD: 0.20}}
	case "own":
		return []adapter.Event{{Kind: adapter.EventUsage, Role: "overseer", Text: "own", InputTokens: 800, OutputTokens: 60, CostUSD: 0.45, RoleCostUSD: 0.35}}
	case "failed":
		return []adapter.Event{{Kind: adapter.EventOverseerFailed, Text: "busy"}}
	}
	return nil
}

func TestTheEnvelopeGivesTheOverseersShareApartAndCountsItInTheRuns(t *testing.T) {
	c := &eventCollector{adapter: overseerLines{}, events: io.Discard}
	c.consume(strings.NewReader("run\nsummary\nown\nrun\nfailed\n"))
	u := c.usage()
	// The run's totals include the overseer's tokens and its cost.
	if u.InputTokens != 100+900+800+100 || u.OutputTokens != 10+50+60+10 || u.CostUSD != 0.45 {
		t.Errorf("totals: %d in, %d out, $%v", u.InputTokens, u.OutputTokens, u.CostUSD)
	}
	want := receipt.OverseerUsage{Requests: 2, InputTokens: 1700, OutputTokens: 110, CostUSD: 0.35, Summaries: 1, Views: 1, Failed: 1}
	if u.Overseer != want {
		t.Errorf("overseer share %+v, want %+v", u.Overseer, want)
	}
	// Its requests say nothing of the conversation's size or the run's
	// model's cache.
	if u.PeakContextTokens != 5000 || u.CachedInputTokens == nil || *u.CachedInputTokens != 80 {
		t.Errorf("peak %d, cached %v", u.PeakContextTokens, u.CachedInputTokens)
	}
}

func TestARunWithNoOverseerHasNoOverseerShare(t *testing.T) {
	c := &eventCollector{adapter: overseerLines{}, events: io.Discard}
	c.consume(strings.NewReader("run\nrun\n"))
	if u := c.usage(); u.Overseer != (receipt.OverseerUsage{}) {
		t.Errorf("overseer share %+v", u.Overseer)
	}
}
