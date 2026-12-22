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
		return []adapter.Event{{Kind: adapter.EventUsage, Role: "overseer", Text: "summary", InputTokens: 900, OutputTokens: 50, ContextTokens: 90000, CostUSD: 0.30, RoleCostUSD: 0.20, CachedInputTokens: 300, CacheWriteInputTokens: 50, CacheReported: true}}
	case "own":
		return []adapter.Event{{Kind: adapter.EventUsage, Role: "overseer", Text: "own", InputTokens: 800, OutputTokens: 60, CostUSD: 0.45, RoleCostUSD: 0.35, CachedInputTokens: 200, CacheReported: true}}
	case "bare":
		// A server that says nothing of its cache: its input counts, and
		// no cache count is made up for it.
		return []adapter.Event{{Kind: adapter.EventUsage, Role: "overseer", Text: "check", InputTokens: 70, OutputTokens: 5, CachedInputTokens: 33}}
	case "failed":
		return []adapter.Event{{Kind: adapter.EventOverseerFailed, Text: "busy"}}
	}
	return nil
}

func TestTheEnvelopeGivesTheOverseersShareApartAndCountsItInTheRuns(t *testing.T) {
	c := &eventCollector{adapter: overseerLines{}, events: io.Discard}
	c.consume(strings.NewReader("run\nsummary\nown\nrun\nbare\nfailed\n"))
	u := c.usage()
	// The run's totals include the overseer's tokens and its cost.
	if u.InputTokens != 100+900+800+100+70 || u.OutputTokens != 10+50+60+10+5 || u.CostUSD != 0.45 {
		t.Errorf("totals: %d in, %d out, $%v", u.InputTokens, u.OutputTokens, u.CostUSD)
	}
	want := receipt.OverseerUsage{Requests: 3, InputTokens: 1770, OutputTokens: 115, CachedInputTokens: 500, CacheWriteInputTokens: 50, CostUSD: 0.35, Summaries: 1, Views: 1, Checks: 1, Failed: 1}
	if u.Overseer != want {
		t.Errorf("overseer share %+v, want %+v", u.Overseer, want)
	}
	// Its requests say nothing of the conversation's size, but its cache
	// reads and writes are counted with the run's, as its input is.
	if u.PeakContextTokens != 5000 || u.CachedInputTokens == nil || *u.CachedInputTokens != 80+500 || u.CacheWriteInputTokens != 50 {
		t.Errorf("peak %d, cached %v, written %d", u.PeakContextTokens, u.CachedInputTokens, u.CacheWriteInputTokens)
	}
}

func TestARunWithNoOverseerHasNoOverseerShare(t *testing.T) {
	c := &eventCollector{adapter: overseerLines{}, events: io.Discard}
	c.consume(strings.NewReader("run\nrun\n"))
	if u := c.usage(); u.Overseer != (receipt.OverseerUsage{}) {
		t.Errorf("overseer share %+v", u.Overseer)
	}
}

// An overseer's reading that finds the task not yet met is one of the run's
// asks, so the total of asks holds; one that finds it met or unmeetable is
// counted and asks nothing.
func TestAnOverseersNotYetIsOneOfTheRunsAsks(t *testing.T) {
	gated, _ := gatedFixture(t, &gatedHarness{})
	rd := asked(receipt.RestartLoopDetected)
	c := &eventCollector{}
	c.onOverseerReading = func(ev adapter.Event) { rd.overseerReading(gated, ev) }
	for _, ev := range []adapter.Event{
		{Kind: adapter.EventOverseerNote, Verdict: "met"},
		{Kind: adapter.EventOverseerNote, Verdict: "cannot_be_met", Text: "The file does not exist."},
		{Kind: adapter.EventOverseerNote, Verdict: "not_yet", Text: "b.txt was not read."},
	} {
		c.countVerdict(ev)
	}
	if c.overseer.NotYet != 1 || c.overseer.Unmet != 1 || c.overseer.UnmetReason != "The file does not exist." {
		t.Errorf("counts: %+v", c.overseer)
	}
	if n := rd.asksOf(receipt.RestartOverseerReview); n != 1 || rd.asksInTotal() != 2 {
		t.Errorf("%d overseer asks, %d in all", n, rd.asksInTotal())
	}
	// Asks of its own kind end at the limit of finish checks, and the total
	// of four for all the reasons together.
	rd = asked(receipt.RestartLoopDetected, receipt.RestartLoopDetected, receipt.RestartEmptyAnswer, receipt.RestartEmptyAnswer)
	if rd.mayAsk(gated, receipt.RestartOverseerReview) {
		t.Error("an overseer ask was allowed past the total")
	}
	if !asked().mayAsk(gated, receipt.RestartOverseerReview) {
		t.Error("an overseer ask was refused with none made")
	}
}
