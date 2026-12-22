package engine

import (
	"maps"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
)

// runFigures counts, from a harness's events, what the envelope says of a
// run's tools, of the size its conversation reached and of the model
// server's cache. A figure is given only once the harness has reported it:
// one it never reports stays out of the envelope, where a zero would read
// as a count.
type runFigures struct {
	// calls counts the tool calls by tool.
	calls map[string]int
	// results says a tool's result was reported, and errors counts the
	// ones that were errors.
	results bool
	errors  int
	// peak is the largest size reported for the conversation.
	peak int64
	// cacheSeen says a request's count of input read from the cache was
	// reported; cached and cacheWrite add those counts up.
	cacheSeen  bool
	cached     int64
	cacheWrite int64
}

// record takes one event. mask hides a secret in a tool's name, which is
// whatever the model wrote.
func (f *runFigures) record(ev adapter.Event, mask func(string) string) {
	switch ev.Kind {
	case adapter.EventToolCall:
		if ev.Tool == "" {
			// A call whose harness did not name its tool is counted in
			// the run's turns alone.
			return
		}
		if f.calls == nil {
			f.calls = map[string]int{}
		}
		f.calls[receipt.ToolKey(mask(ev.Tool), f.calls)]++
	case adapter.EventToolResult:
		f.results = true
		if ev.Failed {
			f.errors++
		}
	case adapter.EventUsage:
		// Another model's request says nothing of the run's conversation,
		// but its input is in the run's input, so its cache reads and
		// writes are in the run's too.
		if ev.Role == "" {
			f.peak = max(f.peak, ev.ContextTokens)
		}
		if ev.CacheReported {
			f.cacheSeen = true
			f.cached += ev.CachedInputTokens
			f.cacheWrite += ev.CacheWriteInputTokens
		}
	}
}

// into writes the figures into a usage block. What it writes shares
// nothing with f, so it may be read while f goes on counting.
func (f *runFigures) into(u *receipt.Usage) {
	if len(f.calls) > 0 {
		u.CallsByTool = maps.Clone(f.calls)
	}
	if f.results {
		n := f.errors
		u.ToolErrors = &n
	}
	u.PeakContextTokens = f.peak
	if f.cacheSeen {
		n := f.cached
		u.CachedInputTokens = &n
	}
	u.CacheWriteInputTokens = f.cacheWrite
}
