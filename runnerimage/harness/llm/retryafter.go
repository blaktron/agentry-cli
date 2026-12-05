package llm

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// longestAsked is what a wait too long to hold is read as: longer than any
// retry policy allows, so it is never taken for no wait.
const longestAsked = 366 * 24 * time.Hour

// retryAfter is the wait an answer's Retry-After header asks for, zero when
// it asks for none: no header, a date already past, or text that is neither
// of the header's two forms. Whole seconds are the wait. A date is measured
// from the answer's own Date header, so the two clocks' difference does not
// count, and from the clock here when the answer has none.
func retryAfter(h http.Header) time.Duration {
	s := strings.TrimSpace(h.Get("Retry-After"))
	if s == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		if secs < 0 {
			return 0
		}
		if secs > int64(longestAsked/time.Second) {
			return longestAsked
		}
		return time.Duration(secs) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(s, "-") {
		return longestAsked
	}
	at, err := http.ParseTime(s)
	if err != nil {
		return 0
	}
	from := time.Now()
	if sent, err := http.ParseTime(h.Get("Date")); err == nil {
		from = sent
	}
	return min(max(at.Sub(from), 0), longestAsked)
}
