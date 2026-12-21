package toolsrv

// A persistent agent's fetch for public addresses: the same tool, held to
// the web tools' address rule at every connection and redirect hop, with
// each text response read by AI Review before the agent sees it.

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/webscan"
)

// failRefusedFetch is the closed words for an address a public fetch does
// not reach.
const failRefusedFetch = "the address is not a public address on port 80 or 443"

// Closed words for a response a reviewed fetch does not give.
const (
	failFetchNotText   = "the response is not text: a fetch read by AI Review gives HTML, text, JSON, XML and YAML responses only"
	failFetchTooLarge  = "the response is larger than one tool result, which AI Review could not read whole: ask for less of it"
	failFetchNotReaded = "the response could not be read"
)

// publicFetchTransport is the fetch transport of a public fetch: no proxy
// from the environment, no automatic decoding (fetch decodes itself), and
// every connection checked at the address it is made to, a public one on
// port 80 or 443.
func (s *server) publicFetchTransport() http.RoundTripper {
	w := s.web()
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("refused %s: %w", address, err)
			}
			if err := w.allow(ap); err != nil {
				return &addressRefused{fmt.Errorf("refused %s: %w", address, err)}
			}
			return nil
		},
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if w.mapAddr != nil {
			address = w.mapAddr(address)
		}
		return dialer.DialContext(ctx, network, address)
	}
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            dial,
		DisableCompression:     true,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  20 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		MaxIdleConns:           8,
		IdleConnTimeout:        30 * time.Second,
		ForceAttemptHTTP2:      true,
	}
}

// recordFetchRefusal writes a fetch the tools refused before reading
// anything to the web ledger.
func (s *server) recordFetchRefusal(address, word string, err error) {
	s.record(LedgerEntry{Tool: ToolFetch, URL: address, Refused: word, Detail: detail(err)})
}

// fetchReviewed answers a fetch whose responses AI Review reads: a text
// response that fits one tool result, read by AI Review before the agent
// sees it and withheld when it is flagged or not scanned. Any other
// response is refused in the tools' own words, never in the host's.
func (s *server) fetchReviewed(u *url.URL, method string, resp *http.Response) (string, bool) {
	refuse := func(word string) (string, bool) {
		s.record(LedgerEntry{Tool: ToolFetch, URL: resp.Request.URL.String(), Refused: word})
		return "fetch: refused: " + word, true
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if method != http.MethodHead && textKind(mt) == "" && resp.StatusCode != http.StatusNoContent && resp.ContentLength != 0 {
		return refuse(failFetchNotText)
	}
	body, _, err := s.decodedBody(method, resp)
	if err != nil {
		return refuse(failFetchNotReaded)
	}
	limit := s.budget().room().bytes
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return refuse(failFetchNotReaded)
	}
	if int64(len(data)) > limit {
		return refuse(failFetchTooLarge)
	}
	// The status and the content type are the host's own words, so they
	// are scanned with the body, and what the agent is given is the text
	// that passed.
	head := fmt.Sprintf("HTTP %s\ncontent-type: %s\n\n", clip(resp.Status, maxFetchHeadField), clip(resp.Header.Get("Content-Type"), maxFetchHeadField))
	text := head + string(data)
	if !s.budget().fits(text) {
		return refuse(failFetchTooLarge)
	}
	res := s.scan(webscan.SourcePage, text)
	s.record(LedgerEntry{Tool: ToolFetch, Source: webscan.SourcePage, URL: resp.Request.URL.String(), Bytes: len(text), Result: res})
	if !res.Passed() {
		return withheldText("this response", u.String(), res), false
	}
	return text, false
}
