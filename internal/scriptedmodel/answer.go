package scriptedmodel

import (
	"net/http"
	"time"
)

// ParseRequest reads a model request the way the test server does. body is
// the request's body, already read.
func ParseRequest(r *http.Request, body []byte) Request { return parseRequest(r, body) }

// Answer plays the step as the answer to req, outside a test server: for a
// long-lived service that picks each request's step itself. n numbers the
// answer, from 1, and makes the ids the answer carries (its message id, its
// calls' ids) unique among the service's answers. Closing quit ends any
// stream the step holds open.
func (s Step) Answer(w http.ResponseWriter, r *http.Request, req Request, n int, quit <-chan struct{}) {
	if req.API == Unknown {
		http.Error(w, "scriptedmodel: no such path: "+r.URL.Path, http.StatusNotFound)
		return
	}
	s.play(&exchange{w: w, r: r, req: req, n: n, quit: quit, fail: func(string, ...any) {}})
}

// HeldFor holds a reply back for d before it ends the model's turn. On a
// streamed Chat Completions reply it sends a one-space text delta every
// interval while it waits, because a client that sees no data on a stream
// for a few minutes gives up on it. On any other API, and on a reply that is
// not streamed, it holds the answer's first byte for d.
func (s Step) HeldFor(d, every time.Duration) Step {
	s.held, s.heldEvery = d, every
	return s
}

// keepAlive sends a one-space delta through send every s.heldEvery until
// s.held has passed, and reports whether the client is still there.
func (s Step) keepAlive(x *exchange, send func(string)) bool {
	every := s.heldEvery
	if every <= 0 {
		every = 20 * time.Second
	}
	deadline := time.Now().Add(s.held)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return true
		}
		if !x.pause(min(every, left)) {
			return false
		}
		send(" ")
	}
}
