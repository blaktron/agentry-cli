package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// retried reports whether a failure of class may pass by itself: the server
// was busy or failing, or the connection broke. A request the server
// refused for what it is (too long, malformed, an unpaid account, a key it
// does not take) fails the same way however often it is sent.
func retried(class llm.Class) bool {
	switch class {
	case llm.Capacity, llm.RateLimit, llm.Transport, llm.Server:
		return true
	}
	return false
}

// schedule is the retry schedule for a failure of class under the
// configuration's policy: its own for an overloaded server when the policy
// gives one, the policy's otherwise. overloaded says which.
func schedule(policy *proto.Retry, class llm.Class) (s *proto.Retry, overloaded bool) {
	if c := policy.Capacity; class == llm.Capacity && c != nil {
		return &proto.Retry{Attempts: c.Attempts, BaseSeconds: c.BaseSeconds, MaxSeconds: c.MaxSeconds}, true
	}
	return policy, false
}

// stream sends one model request, and sends it again after a failure that
// may pass, as the configuration's retry policy says: an overloaded server
// on its own schedule, every other failure on the ordinary one, each with
// its own count of attempts. Each new attempt is reported as a warning
// before its wait. The times it returns are those of the attempt that was
// answered.
func (h *Harness) stream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (*answered, error) {
	return h.streamTo(ctx, h.model, true, req, onDelta)
}

// streamTo is stream to the model client given. own says it is the run's
// own model, whose partial answer a failed attempt takes back and whose
// refusal of an answer's shape or strict tools sets what every request
// after it carries; the overseer's requests carry neither.
func (h *Harness) streamTo(ctx context.Context, model llm.Client, own bool, req llm.Request, onDelta func(llm.Delta)) (*answered, error) {
	var tries [2]int // the ordinary schedule's attempts, the overload one's
	if own {
		req.Plain = req.Plain || h.plain
	}
	for {
		// What a failed attempt wrote is part of no reply.
		if own {
			h.said.Reset()
		}
		watched, first := watchFirstByte(ctx, h.Now)
		started := h.Now()
		reply, err := model.Stream(watched, req, onDelta)
		if err == nil {
			return &answered{Response: reply, started: started, firstByte: first.time(), ended: h.Now()}, nil
		}
		var me *llm.Error
		if errors.As(err, &me) && me.Class == llm.BadRequest && own && !req.Plain && (req.Answer || h.cfg.Model.StrictTools) && ctx.Err() == nil {
			// The server may not take the answer's shape or a strict
			// tool after all: the request goes again without either, as
			// do the ones after it, and the run keeps the answer's check.
			h.plain, req.Plain = true, true
			h.emit(proto.Event{Type: proto.TypeWarning, Code: proto.WarnAnswerFormat, Reason: proto.AnswerRefused,
				Text: "The model's server refused a request that asked for the answer's shape or sent tools strict, so it was sent again without either, as are the requests after it: " + clip(me.Message, 200)})
			continue
		}
		if h.cfg.Retry == nil || !errors.As(err, &me) || !retried(me.Class) || ctx.Err() != nil {
			return nil, err
		}
		policy, overloaded := schedule(h.cfg.Retry, me.Class)
		which := 0
		if overloaded {
			which = 1
		}
		tries[which]++
		attempt := tries[which]
		if attempt > policy.Attempts {
			return nil, err
		}
		longest := time.Duration(policy.MaxSeconds) * time.Second
		var wait time.Duration
		asked := 0
		switch {
		case me.RetryAfter > longest:
			// Longer than the harness waits: the runner decides what
			// to do with a server that asks for this much.
			return nil, err
		case me.RetryAfter > 0:
			// The server's own wait is made whole, never shortened.
			wait, asked = upTo(me.RetryAfter, time.Millisecond), wholeSeconds(me.RetryAfter)
		default:
			wait = backoff(policy, attempt, h.chance())
		}
		h.emit(proto.Event{
			Type: proto.TypeWarning, Code: proto.WarnRetry, Class: string(me.Class), Status: me.Status, Count: attempt,
			RetryAfterSeconds: asked, WaitMs: int(wait / time.Millisecond),
			Text: fmt.Sprintf("The model request failed (%s) and is sent again in %s, attempt %d of %d.", me.Class, wait, attempt, policy.Attempts),
		})
		if err := h.wait(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// backoff is the wait before a request is sent again when its server asked
// for none: the policy's first wait doubled for each attempt before this
// one and never past its longest, then shortened by chance to no less than
// half of itself, so that requests which failed together are not sent again
// together. chance is from 0 up to 1, and one outside that, or no number,
// is taken as the nearest end. The wait is in whole milliseconds.
func backoff(policy *proto.Retry, attempt int, chance float64) time.Duration {
	if !(chance >= 0) {
		chance = 0
	}
	chance = min(chance, 1)
	longest := time.Duration(policy.MaxSeconds) * time.Second
	whole := time.Duration(policy.BaseSeconds) * time.Second
	for i := 1; i < attempt && whole < longest; i++ {
		whole *= 2
	}
	whole = min(whole, longest)
	half := whole / 2
	return (half + time.Duration(chance*float64(whole-half))).Truncate(time.Millisecond)
}

// chance draws from the harness's source of chance.
func (h *Harness) chance() float64 {
	if h.Rand == nil {
		return rand.Float64()
	}
	return h.Rand()
}

// wait lets d pass, or returns why ctx ended first.
func (h *Harness) wait(ctx context.Context, d time.Duration) error {
	if h.pause != nil {
		return h.pause(ctx, d)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// upTo rounds d up to a whole number of unit.
func upTo(d, unit time.Duration) time.Duration {
	if r := d % unit; r > 0 {
		d += unit - r
	}
	return d
}

// wholeSeconds is d in seconds, a part of one counted as a whole one.
func wholeSeconds(d time.Duration) int {
	return int(upTo(d, time.Second) / time.Second)
}

// idleTransport ends a request whose server has sent nothing for idle: no
// response headers, or no further byte of the reply. A model that streams
// for an hour is not cut off; one whose connection hangs is.
type idleTransport struct {
	base http.RoundTripper
	idle time.Duration
}

func (t *idleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	w := &idleWatch{idle: t.idle, cancel: cancel}
	w.timer = time.AfterFunc(t.idle, w.expire)
	res, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		w.stop()
		if w.expired.Load() {
			return nil, w.err()
		}
		return nil, err
	}
	res.Body = &idleBody{ReadCloser: res.Body, watch: w}
	return res, nil
}

type idleWatch struct {
	idle    time.Duration
	cancel  context.CancelFunc
	timer   *time.Timer
	expired atomic.Bool
	once    sync.Once
}

func (w *idleWatch) expire() {
	w.expired.Store(true)
	w.cancel()
}

func (w *idleWatch) stop() {
	w.once.Do(func() {
		w.timer.Stop()
		w.cancel()
	})
}

func (w *idleWatch) err() error {
	return fmt.Errorf("the model's server sent nothing for %s", w.idle)
}

// idleBody is a reply's body that restarts the watch at every read.
type idleBody struct {
	io.ReadCloser
	watch *idleWatch
}

func (b *idleBody) Read(p []byte) (int, error) {
	if !b.watch.expired.Load() {
		b.watch.timer.Reset(b.watch.idle)
	}
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.watch.expired.Load() {
		err = b.watch.err()
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.watch.stop()
	return b.ReadCloser.Close()
}
