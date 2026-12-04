package harness

import (
	"fmt"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
)

// grown is a request of n messages, each the same as in a shorter one.
func grown(n int) llm.Request {
	req := llm.Request{System: "You are a careful agent.", Tools: []llm.Tool{{Name: "search"}}}
	for i := range n {
		req.Messages = append(req.Messages, llm.Message{Role: llm.User, Parts: []llm.Part{{Kind: llm.Text, Text: fmt.Sprintf("message %d", i)}}})
	}
	return req
}

func TestAFirstByteJumpIsSeenOnlyWhereTheBeginningHeld(t *testing.T) {
	s := time.Second
	type ask struct {
		req  llm.Request
		wait time.Duration
		jump bool
	}
	for name, asks := range map[string][]ask{
		"a jump after three usual waits": {
			{grown(1), 30 * s, false}, // the first has nothing before it
			{grown(3), s, false}, {grown(5), 2 * s, false}, {grown(7), s, false},
			{grown(9), 12 * s, true},
			// The server that reads everything again is told once.
			{grown(11), 13 * s, false},
			{grown(13), 14 * s, false},
		},
		"a second slowing after the waits came back down": {
			{grown(1), s, false}, {grown(3), s, false}, {grown(5), s, false}, {grown(7), s, false},
			{grown(9), 12 * s, true}, {grown(11), s, false}, {grown(13), 20 * s, true},
		},
		"a usual wait taken from the newest waits alone": {
			{grown(1), s, false}, {grown(3), 20 * s, false}, {grown(5), 20 * s, false}, {grown(7), 20 * s, false},
			{grown(9), 20 * s, false}, {grown(11), 20 * s, false}, {grown(13), 20 * s, false},
			{grown(15), s, false}, {grown(17), s, false}, {grown(19), s, false}, {grown(21), s, false}, {grown(23), s, false},
			{grown(25), 12 * s, true},
		},
		"a second slowing after the beginning changed": {
			{grown(1), s, false}, {grown(3), s, false}, {grown(5), s, false}, {grown(7), s, false},
			{grown(9), 12 * s, true}, {grown(4), 3 * s, false}, {grown(6), 20 * s, true},
		},
		"too few waits to know the usual one": {
			{grown(1), s, false}, {grown(3), s, false}, {grown(5), s, false},
			{grown(7), 40 * s, false},
		},
		"four times the usual, but a short wait": {
			{grown(1), s, false}, {grown(3), s, false}, {grown(5), s, false}, {grown(7), s, false},
			{grown(9), 4 * s, false},
		},
		"long, but not four times the usual": {
			{grown(1), s, false}, {grown(3), 10 * s, false}, {grown(5), 10 * s, false}, {grown(7), 10 * s, false},
			{grown(9), 35 * s, false},
		},
		"a beginning that changed": {
			{grown(1), s, false}, {grown(3), s, false}, {grown(5), s, false}, {grown(7), s, false},
			{func() llm.Request { r := grown(9); r.Messages[2].Parts[0].Text = "cleared"; return r }(), 60 * s, false},
		},
		"other tools": {
			{grown(1), s, false}, {grown(3), s, false}, {grown(5), s, false}, {grown(7), s, false},
			{func() llm.Request { r := grown(9); r.Tools = append(r.Tools, llm.Tool{Name: "fetch"}); return r }(), 60 * s, false},
		},
		"a shorter conversation": {
			{grown(1), s, false}, {grown(3), s, false}, {grown(5), s, false}, {grown(7), s, false},
			{grown(4), 60 * s, false},
		},
		"no first byte seen": {
			{grown(1), s, false}, {grown(3), 0, false}, {grown(5), 0, false}, {grown(7), 0, false},
			{grown(9), 60 * s, false},
		},
	} {
		var w firstByteWatch
		for i, a := range asks {
			usual, jumped := w.see(a.req, a.wait)
			if jumped != a.jump {
				t.Errorf("%s, request %d: jumped %v (usual %s)", name, i+1, jumped, usual)
			}
			if jumped && usual != s {
				t.Errorf("%s, request %d: the usual wait is %s", name, i+1, usual)
			}
		}
	}
}

// A turn's first request follows a wait for the person, and is compared
// with nothing, whatever it waited.
func TestATurnsFirstRequestIsComparedWithNothing(t *testing.T) {
	var w firstByteWatch
	for _, n := range []int{1, 3, 5, 7} {
		w.see(grown(n), time.Second)
	}
	w.newTurn()
	if _, jumped := w.see(grown(9), time.Minute); jumped {
		t.Error("a turn's first request was a jump")
	}
	if _, jumped := w.see(grown(11), time.Minute); !jumped {
		t.Error("the next request, as slow, was no jump")
	}
}
