package harness

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// firstByteWatch sees a request of the conversation wait far longer for the
// first byte of its reply than the requests before it did, though it began
// with every message the request before it held. A server that keeps what it
// has read reads only what is new in such a request, so its wait stays
// short as the conversation grows; one that reads the whole conversation
// again waits longer with every request. It is told, and nothing changes
// for it.
type firstByteWatch struct {
	// before is a digest of the last request's system prompt and tools,
	// then one of each of its messages.
	before [][sha256.Size]byte
	// waits are the newest waits of requests that began as the one before
	// them did, oldest first.
	waits []time.Duration
	// slow says the last request that began as the one before it was a
	// jump. The jumps that follow it are one slowing, told once.
	slow bool
}

const (
	// firstByteKeep is how many waits the usual wait is taken from, and
	// firstByteSeen how many there must be before a jump is looked for.
	firstByteKeep = 5
	firstByteSeen = 3
	// A wait is a jump when it is firstByteFactor times the usual wait and
	// at least firstByteFloor longer than it: a short wait that doubles is
	// noise, while reading a long conversation again takes a server many
	// seconds.
	firstByteFactor = 4
	firstByteFloor  = 5 * time.Second
)

// see takes a request of the conversation and how long it waited for the
// first byte of its reply (zero when that was not seen), and reports the
// usual wait when this one jumped past it.
func (w *firstByteWatch) see(req llm.Request, wait time.Duration) (usual time.Duration, jumped bool) {
	now := digests(req)
	held := len(w.before) > 0 && len(now) >= len(w.before) && slices.Equal(now[:len(w.before)], w.before)
	w.before = now
	if !held {
		// A server reads a changed conversation again, so a slowing is
		// over and the next is told.
		w.slow = false
		return 0, false
	}
	if wait <= 0 {
		return 0, false
	}
	if len(w.waits) >= firstByteSeen {
		usual = median(w.waits)
		jumped = wait >= firstByteFactor*usual && wait-usual >= firstByteFloor
	}
	// A server that goes on reading everything again is told once, not
	// after every request; a jump joins the waits too, so the usual wait
	// follows a server that stays slow.
	jumped, w.slow = jumped && !w.slow, jumped
	w.waits = append(w.waits, wait)
	if len(w.waits) > firstByteKeep {
		w.waits = w.waits[1:]
	}
	return usual, jumped
}

// newTurn starts a turn: its first request is compared with none before it.
func (w *firstByteWatch) newTurn() { w.before = nil }

// digests are a digest of the request's system prompt and tools, then one
// of each message, in order.
func digests(req llm.Request) [][sha256.Size]byte {
	out := make([][sha256.Size]byte, 0, len(req.Messages)+1)
	head, _ := json.Marshal(struct {
		System string
		Tools  []llm.Tool
	}{req.System, req.Tools})
	out = append(out, sha256.Sum256(head))
	for _, m := range req.Messages {
		b, _ := json.Marshal(m)
		out = append(out, sha256.Sum256(b))
	}
	return out
}

// median is the middle of the waits, the lower of the two middle ones for
// an even count.
func median(waits []time.Duration) time.Duration {
	sorted := slices.Clone(waits)
	slices.Sort(sorted)
	return sorted[(len(sorted)-1)/2]
}

// watchFirstBytes tells of a request of the conversation whose reply was far
// slower to begin than usual, though the request began as the one before it
// did.
func (h *Harness) watchFirstBytes(req llm.Request, reply *answered) {
	var wait time.Duration
	if !reply.firstByte.IsZero() {
		wait = reply.firstByte.Sub(reply.started)
	}
	usual, jumped := h.firstBytes.see(req, wait)
	if !jumped {
		return
	}
	h.emit(proto.Event{
		Type: proto.TypeWarning, Code: proto.WarnFirstByteSlow,
		WaitMs: millis(wait), Count: millis(usual),
		Text: fmt.Sprintf("The reply's first byte came after %s, against about %s for the requests before it, though the request began with all of the one before it: "+
			"the model's server is likely reading the whole conversation again instead of using its cache.",
			shortly(wait), shortly(usual)),
	})
}

// millis is d in whole milliseconds, a wait shorter than one counted as one.
func millis(d time.Duration) int { return max(int(d/time.Millisecond), 1) }

// shortly is d as words give a wait: tenths of a second from a second up,
// milliseconds below.
func shortly(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(time.Second / 10)
	}
	return max(d.Round(time.Millisecond), time.Millisecond)
}
