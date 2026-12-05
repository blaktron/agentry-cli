package toolsrv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// openCalls is every tools/call read and not yet answered, by its request's
// id, so that a cancel notice reaches the call it names. A call is entered
// as its request is read, on the loop that reads every message, so a notice
// read after it always finds it; one that names no open call is for a call
// already answered, and does nothing.
type openCalls struct {
	mu   sync.Mutex
	byID map[string]context.CancelCauseFunc
}

// maxCancelReason bounds the reason a cancel notice gives, which the
// stopped call's answer repeats.
const maxCancelReason = 200

// errCancelled is the reason a call was stopped when its notice gave none.
var errCancelled = errors.New("the call was cancelled")

// requestKey is a request id as the map holds it. A number and a string
// holding the same integer name the same call, since a peer that renumbers
// requests may send the id back as either; any other id is its compacted
// JSON.
func requestKey(id json.RawMessage) string {
	d := json.NewDecoder(bytes.NewReader(id))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err == nil {
		var digits string
		switch t := v.(type) {
		case json.Number:
			digits = t.String()
		case string:
			digits = t
		}
		if n, err := strconv.ParseInt(digits, 10, 64); err == nil {
			return strconv.FormatInt(n, 10)
		}
	}
	var b bytes.Buffer
	if err := json.Compact(&b, id); err != nil {
		return string(id)
	}
	return b.String()
}

// openCall enters the call with request id and returns the context it runs
// under, which its cancel notice ends.
func (s *server) openCall(id json.RawMessage) context.Context {
	ctx, cancel := context.WithCancelCause(context.Background())
	s.open.mu.Lock()
	defer s.open.mu.Unlock()
	if s.open.byID == nil {
		s.open.byID = map[string]context.CancelCauseFunc{}
	}
	s.open.byID[requestKey(id)] = cancel
	return ctx
}

// closeCall removes the call with request id, once it is answered.
func (s *server) closeCall(id json.RawMessage) {
	s.open.mu.Lock()
	defer s.open.mu.Unlock()
	key := requestKey(id)
	if cancel, ok := s.open.byID[key]; ok {
		cancel(nil)
		delete(s.open.byID, key)
	}
}

// cancelCall ends the context of the call a notifications/cancelled names.
// The call is still answered: a program it ran is ended and the answer says
// it was stopped, and a call that had not started is answered without
// running.
func (s *server) cancelCall(params json.RawMessage) {
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
		Reason    string          `json:"reason"`
	}
	if err := json.Unmarshal(params, &p); err != nil || len(p.RequestID) == 0 {
		s.logf("dropping a cancel notice that names no request")
		return
	}
	reason := errCancelled
	if r := []rune(strings.TrimSpace(p.Reason)); len(r) > 0 {
		if len(r) > maxCancelReason {
			r = r[:maxCancelReason]
		}
		// The reason is repeated in the call's answer, on one line.
		for i, c := range r {
			if unicode.IsControl(c) {
				r[i] = ' '
			}
		}
		reason = errors.New(string(r))
	}
	s.open.mu.Lock()
	cancel, ok := s.open.byID[requestKey(p.RequestID)]
	s.open.mu.Unlock()
	if ok {
		cancel(reason)
	}
}

// callContext is the context the call runs under: ended by its cancel
// notice, and never for a call answered outside the read loop.
func (s *server) callContext() context.Context {
	if s.callState == nil || s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// stoppedReason is why the call was stopped, or empty while it runs on.
func (s *server) stoppedReason() string {
	ctx := s.callContext()
	if ctx.Err() == nil {
		return ""
	}
	return context.Cause(ctx).Error()
}

// stoppedCommand is the answer of a run_command whose call was cancelled:
// its program and every process it started were ended, and what it wrote
// until then follows.
func stoppedCommand(command, why, output string) string {
	return fmt.Sprintf("run_command: %q was stopped before it finished: %s\n%s", command, why, output)
}
