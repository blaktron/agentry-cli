package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

func TestTheComputedWaitIsBetweenHalfOfItAndTheWhole(t *testing.T) {
	policy := &proto.Retry{Attempts: 8, BaseSeconds: 2, MaxSeconds: 60}
	below := math.Nextafter(1, 0)
	chance := rand.New(rand.NewPCG(1, 2))
	for attempt, secs := range []int{2, 4, 8, 16, 32, 60, 60, 60} {
		attempt++
		whole := time.Duration(secs) * time.Second
		if got := backoff(policy, attempt, 0); got != whole/2 {
			t.Errorf("attempt %d at the least chance: %s, want %s", attempt, got, whole/2)
		}
		if got := backoff(policy, attempt, 0.5); got != whole*3/4 {
			t.Errorf("attempt %d at the middle: %s, want %s", attempt, got, whole*3/4)
		}
		if got := backoff(policy, attempt, below); got > whole || got < whole-time.Millisecond {
			t.Errorf("attempt %d at the most chance: %s, want just under %s", attempt, got, whole)
		}
		for range 200 {
			if got := backoff(policy, attempt, chance.Float64()); got < whole/2 || got > whole {
				t.Fatalf("attempt %d: a wait of %s is outside %s to %s", attempt, got, whole/2, whole)
			}
		}
	}
	if got := backoff(&proto.Retry{Attempts: 1, MaxSeconds: 10}, 1, 0.9); got != 0 {
		t.Errorf("a policy with no first wait waits %s", got)
	}
}

func TestAChanceOutsideItsRangeIsTakenAsTheNearestEnd(t *testing.T) {
	policy := &proto.Retry{Attempts: 1, BaseSeconds: 2, MaxSeconds: 60}
	for _, tc := range []struct {
		chance float64
		want   time.Duration
	}{
		{math.NaN(), time.Second},
		{-1, time.Second},
		{math.Inf(-1), time.Second},
		{1, 2 * time.Second},
		{2, 2 * time.Second},
		{math.Inf(1), 2 * time.Second},
	} {
		if got := backoff(policy, 1, tc.chance); got != tc.want {
			t.Errorf("a chance of %v waits %s, want %s", tc.chance, got, tc.want)
		}
	}
}

// A wait is over as soon as the turn is.
func TestAWaitEndsWhenTheTurnDoes(t *testing.T) {
	busy := &llm.Error{Class: llm.Capacity, Status: 529, Message: "overloaded"}
	model := &failing{fails: []*llm.Error{busy}}
	var out bytes.Buffer
	h := New(proto.Config{Retry: &proto.Retry{Attempts: 1, BaseSeconds: 60, MaxSeconds: 60}}, model, nil, &out)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := h.stream(ctx, llm.Request{}, func(llm.Delta) {})
	if !errors.Is(err, context.DeadlineExceeded) || model.asked != 1 || time.Since(start) > 10*time.Second {
		t.Errorf("asked %d times, ended after %s with %v", model.asked, time.Since(start), err)
	}
}

// failing is a model whose first requests fail as it is told, and whose
// next one answers.
type failing struct {
	fails []*llm.Error
	asked int
}

func (m *failing) Stream(context.Context, llm.Request, func(llm.Delta)) (*llm.Response, error) {
	m.asked++
	if m.asked <= len(m.fails) {
		return nil, m.fails[m.asked-1]
	}
	return &llm.Response{Parts: []llm.Part{{Kind: llm.Text, Text: "Here."}}, Finish: llm.FinishStop}, nil
}

// retrying sends one request of a harness whose chances are the ones given
// in turn, and returns the waits it made, its retry warnings and the
// request's error.
func retrying(t *testing.T, policy proto.Retry, model *failing, chances ...float64) (waits []time.Duration, warnings []proto.Event, err error) {
	t.Helper()
	var out bytes.Buffer
	h := New(proto.Config{Retry: &policy}, model, nil, &out)
	h.Rand = func() float64 {
		if len(chances) == 0 {
			t.Fatal("more chances were drawn than the test gave")
		}
		c := chances[0]
		chances = chances[1:]
		return c
	}
	h.pause = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	_, err = h.stream(t.Context(), llm.Request{}, func(llm.Delta) {})
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var ev proto.Event
		if jerr := json.Unmarshal([]byte(line), &ev); jerr != nil {
			t.Fatalf("an event that is not JSON: %s", line)
		}
		if ev.Type == proto.TypeWarning && ev.Code == proto.WarnRetry {
			warnings = append(warnings, ev)
		}
	}
	return waits, warnings, err
}

func TestARetrysWarningCarriesTheWaitThatWasMade(t *testing.T) {
	busy := &llm.Error{Class: llm.Capacity, Status: 529, Message: "overloaded"}
	model := &failing{fails: []*llm.Error{busy, busy, busy}}
	waits, warnings, err := retrying(t, proto.Retry{Attempts: 3, BaseSeconds: 2, MaxSeconds: 60}, model, 0, 0.5, 0.25)
	if err != nil || model.asked != 4 {
		t.Fatalf("the request was asked %d times and ended with %v", model.asked, err)
	}
	want := []time.Duration{time.Second, 3 * time.Second, 5 * time.Second}
	if len(waits) != len(want) || len(warnings) != len(want) {
		t.Fatalf("waits %v, %d warnings", waits, len(warnings))
	}
	for i, w := range want {
		ev := warnings[i]
		if waits[i] != w || ev.WaitMs != int(w/time.Millisecond) || ev.RetryAfterSeconds != 0 || ev.Count != i+1 || !strings.Contains(ev.Text, "sent again in "+w.String()) {
			t.Errorf("attempt %d waited %s, and its warning says %d ms, a server's %d s, attempt %d: %s", i+1, waits[i], ev.WaitMs, ev.RetryAfterSeconds, ev.Count, ev.Text)
		}
	}
}

func TestAWaitTheServerAsksForIsMadeWhole(t *testing.T) {
	limited := &llm.Error{Class: llm.RateLimit, Status: 429, Message: "slow down", RetryAfter: 2500 * time.Millisecond}
	// No chance is given: none is drawn for a wait that is the server's.
	waits, warnings, err := retrying(t, proto.Retry{Attempts: 1, BaseSeconds: 2, MaxSeconds: 60}, &failing{fails: []*llm.Error{limited}})
	if err != nil || len(waits) != 1 || len(warnings) != 1 {
		t.Fatalf("waits %v, %d warnings, %v", waits, len(warnings), err)
	}
	if ev := warnings[0]; waits[0] != 2500*time.Millisecond || ev.WaitMs != 2500 || ev.RetryAfterSeconds != 3 {
		t.Errorf("waited %s, and the warning says %d ms and a server's %d s", waits[0], ev.WaitMs, ev.RetryAfterSeconds)
	}
}

func TestAWaitLongerThanThePolicysLongestEndsTheRetries(t *testing.T) {
	limited := &llm.Error{Class: llm.RateLimit, Status: 429, Message: "slow down", RetryAfter: 60*time.Second + time.Millisecond}
	model := &failing{fails: []*llm.Error{limited}}
	waits, warnings, err := retrying(t, proto.Retry{Attempts: 3, BaseSeconds: 2, MaxSeconds: 60}, model)
	var me *llm.Error
	if !errors.As(err, &me) || me.RetryAfter != limited.RetryAfter || model.asked != 1 || len(waits) != 0 || len(warnings) != 0 {
		t.Errorf("asked %d times, waits %v, %d warnings, %v", model.asked, waits, len(warnings), err)
	}
	if got := wholeSeconds(me.RetryAfter); got != 61 {
		t.Errorf("a wait of %s is said as %d seconds", me.RetryAfter, got)
	}
}
