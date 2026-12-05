package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// limited makes, for each API, a client of a server that answers every
// request with a rate limit and the headers it is given. A header given as
// empty is left out of the answer.
func limited(t *testing.T, date, retryAfter string) map[string]Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		if date == "" {
			w.Header()["Date"] = nil
		} else {
			w.Header().Set("Date", date)
		}
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down","type":"rate_limit_error","code":429,"status":"RESOURCE_EXHAUSTED"}}`)
	}))
	t.Cleanup(srv.Close)
	key := func() string { return "k" }
	return map[string]Client{
		"anthropic":        &Anthropic{BaseURL: srv.URL + "/", Model: "m", Key: key, HTTP: srv.Client()},
		"chat completions": &Chat{BaseURL: srv.URL + "/v1/", Model: "m", Key: key, HTTP: srv.Client()},
		"responses":        &Responses{BaseURL: srv.URL + "/v1/", Model: "m", Key: key, HTTP: srv.Client()},
		"gemini":           &Gemini{BaseURL: srv.URL + "/", Model: "m", Key: key, HTTP: srv.Client()},
	}
}

// asked is the wait a client read from a rate limit's answer.
func asked(t *testing.T, c Client) time.Duration {
	t.Helper()
	_, err := c.Stream(context.Background(), Request{Messages: []Message{{Role: User, Parts: []Part{{Kind: Text, Text: "hi"}}}}}, func(Delta) {})
	var e *Error
	if !errors.As(err, &e) || e.Class != RateLimit {
		t.Fatalf("a 429 was read as %v", err)
	}
	return e.RetryAfter
}

func TestTheWaitAServerAsksForIsReadInBothItsForms(t *testing.T) {
	const date = "Mon, 07 Dec 2026 10:00:00 GMT"
	for _, tc := range []struct {
		name, retryAfter string
		want             time.Duration
	}{
		{"whole seconds", "30", 30 * time.Second},
		{"whole seconds between spaces", " 30 ", 30 * time.Second},
		{"a date after the answer's own", "Mon, 07 Dec 2026 10:00:45 GMT", 45 * time.Second},
		{"a date in the older form", "Monday, 07-Dec-26 10:02:00 GMT", 2 * time.Minute},
		{"a date already past", "Mon, 07 Dec 2026 09:59:00 GMT", 0},
		{"the answer's own moment", date, 0},
		{"neither a number nor a date", "soon", 0},
		{"a number below zero", "-5", 0},
		{"a number with a fraction", "1.5", 0},
		{"no header", "", 0},
	} {
		for api, client := range limited(t, date, tc.retryAfter) {
			if got := asked(t, client); got != tc.want {
				t.Errorf("%s, %s: Retry-After %q was read as %s, want %s", api, tc.name, tc.retryAfter, got, tc.want)
			}
		}
	}
}

// A number of seconds too large to hold is still a wait, longer than any
// retry policy allows, and never one read as none.
func TestAWaitTooLongToHoldIsStillAWait(t *testing.T) {
	for _, secs := range []string{"10000000000", "99999999999999999999999"} {
		for api, client := range limited(t, "", secs) {
			if got := asked(t, client); got != longestAsked {
				t.Errorf("%s: Retry-After %s was read as %s", api, secs, got)
			}
		}
	}
}

// A date in an answer that carries no date of its own is measured from the
// clock here.
func TestADateIsMeasuredFromTheClockWhenTheAnswerHasNone(t *testing.T) {
	at := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	for api, client := range limited(t, "", at) {
		if got := asked(t, client); got < 59*time.Minute || got > time.Hour {
			t.Errorf("%s: a date an hour on was read as %s", api, got)
		}
	}
}
