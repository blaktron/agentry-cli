package harness

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
)

// answered is a model request that was answered: the reply, and when the
// attempt that got it was sent, when the first byte of the reply was read
// and when the reply was whole. firstByte is zero when it was not seen.
type answered struct {
	*llm.Response
	started, firstByte, ended time.Time
	// earlier is the requests made before this one for the same answer,
	// whose replies were cut off.
	earlier []*answered
}

// stamp is a time as the record and the events write it, "" for none.
func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// firstByteKey is the context key of what a model request calls when the
// first byte of its reply is read.
// maxModelName is the longest name of a model the harness writes down.
const maxModelName = 128

// modelName is the name a model's server gave the model that answered, when
// it is one: printable, without a space, and no longer than a name is. The
// server chooses the text, and it is written with every request, so
// anything else is recorded as no name at all.
func modelName(s string) string {
	if len(s) > maxModelName {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] > '~' {
			return ""
		}
	}
	return s
}

type firstByteKey struct{}

// mark notes a moment once, from whichever goroutine reads the reply.
type mark struct {
	mu  sync.Mutex
	now func() time.Time
	at  time.Time
}

func (m *mark) set() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.at.IsZero() {
		m.at = m.now()
	}
}

func (m *mark) time() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.at
}

// watchFirstByte returns a context for one attempt of a model request, and
// the mark a transport that reads the reply sets at its first byte.
func watchFirstByte(ctx context.Context, now func() time.Time) (context.Context, *mark) {
	m := &mark{now: now}
	return context.WithValue(ctx, firstByteKey{}, m), m
}

// firstByteTransport tells a request that asked to know when the first
// byte of its reply's body was read. A server may answer with its headers
// long before it has read the conversation, so the body's first byte is
// what says the reply has begun.
type firstByteTransport struct {
	base http.RoundTripper
}

func (t *firstByteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if m, ok := req.Context().Value(firstByteKey{}).(*mark); ok && res.StatusCode < 300 {
		res.Body = &firstByteBody{ReadCloser: res.Body, mark: m}
	}
	return res, nil
}

type firstByteBody struct {
	io.ReadCloser
	mark *mark
}

func (b *firstByteBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.mark.set()
	}
	return n, err
}
