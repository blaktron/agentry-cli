package harness

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// pending is one call of a reply on its way through the harness.
type pending struct {
	call llm.Part
	// place is the call's place among the reply's calls, from 1.
	place int
	// args are the arguments the tool is sent.
	args json.RawMessage
	// answered says the call has its result without having been sent.
	answered bool
	// result is the call's result as the model is sent it, once it has one.
	result string
	// limit is the most bytes its result may hold (share).
	limit int
}

// runCalls runs a reply's calls and returns each one's result as the model
// is sent it, in the order the model made the calls.
//
// The calls are taken in the model's order. Calls that may overlap and
// follow one another form a group, sent together; any other call is a group
// of its own, so it starts after every call before it has returned and no
// later call starts until it has. Each call of a group is reported, checked
// and, in a session, permitted, in order, before any of the group is sent.
// Each result is recorded as it returns, and runCalls returns only once
// every call it sent has returned, so nothing is written for a call after
// the turn ends.
//
// The error is non-nil only when the log could not be written or the turn
// was cancelled; the calls not sent by then have no result.
func (h *Harness) runCalls(ctx context.Context, calls []llm.Part) ([]string, error) {
	limit := h.share(len(calls))
	all := make([]*pending, len(calls))
	for i, c := range calls {
		all[i] = &pending{call: c, place: i + 1, limit: limit}
	}
	for start := 0; start < len(all); {
		end := start + 1
		if h.overlap[all[start].call.Name] {
			for end < len(all) && h.overlap[all[end].call.Name] {
				end++
			}
		}
		group := all[start:end]
		for _, p := range group {
			if err := ctx.Err(); err != nil {
				// Stopped between two calls: the rest are not made.
				return nil, err
			}
			if err := h.prepare(ctx, p); err != nil {
				return nil, err
			}
		}
		if err := h.sendGroup(ctx, group); err != nil {
			return nil, err
		}
		start = end
	}
	results := make([]string, len(all))
	for i, p := range all {
		results[i] = p.result
	}
	return results, nil
}

// share is the most bytes each result of a reply of n calls may hold: the
// result policy's size, and for a reply of several calls in a window the
// harness knows, no more than an equal share of half the room left in it,
// so a reply's results together cannot fill the window. A share is never
// less than room for the notice of what was cut.
func (h *Harness) share(n int) int {
	limit, w := h.resultLimit(), h.window()
	if n < 2 || w <= 0 {
		return limit
	}
	room := max(w-h.contextTokens(), 0)
	each := max(int(float64(room)*h.rate()/2/float64(n)), proto.MinResultBytes)
	if limit > 0 && limit < each {
		return limit
	}
	return each
}

// inFlight is the most calls of a group sent and not yet answered at once.
func (h *Harness) inFlight() int {
	if h.cfg.Calls == nil {
		return 1
	}
	return max(h.cfg.Calls.MaxInFlight, 1)
}

// sendGroup sends the prepared calls of a group that are not answered yet,
// started in the model's order, with no more than the limit unanswered at
// once, and
// waits for all of them. A call that fails is that call's result and does
// not end the others. Once the turn is cancelled, or the log cannot be
// written, no further call is sent.
func (h *Harness) sendGroup(ctx context.Context, group []*pending) error {
	slots := make(chan struct{}, h.inFlight())
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed error
	)
	fail := func(err error) {
		mu.Lock()
		if failed == nil {
			failed = err
		}
		mu.Unlock()
	}
	ok := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return failed == nil && ctx.Err() == nil
	}
	for _, p := range group {
		if p.answered {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if !ok() {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			if err := h.send(ctx, p); err != nil {
				fail(err)
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	return failed
}
