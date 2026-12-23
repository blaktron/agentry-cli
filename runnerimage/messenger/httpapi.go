package messenger

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/netaddr"
)

// The HTTP side every client shares: one transport through the relay, and
// one JSON request whose errors never repeat the request's address or the
// credential.

// callTimeout bounds every request but a long poll.
const callTimeout = 30 * time.Second

// maxAnswer bounds what the role reads of one answer.
const maxAnswer = 8 << 20

// newHTTPClient is a client reaching its service through proxy (an http://
// CONNECT proxy, or "" for none), whose answers must begin within header.
func newHTTPClient(proxy string, header time.Duration) (*http.Client, error) {
	tr := &http.Transport{
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: header,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          4,
	}
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Scheme != "http" || u.Host == "" {
			return nil, fmt.Errorf("the relay's address %q is not an http:// proxy", proxy)
		}
		tr.Proxy = http.ProxyURL(u)
	} else {
		// Without the relay (the CLI checking a credential, which on a
		// remote runhost is the server itself), the client dials what the
		// relay would: public addresses, and loopback for a server on this
		// machine, whose certificate must still name the host asked for.
		d := &net.Dialer{Timeout: callTimeout, Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			if a := ap.Addr().Unmap(); !a.IsLoopback() && !netaddr.Public(a) {
				return fmt.Errorf("%s is not a public address, and a messenger's service is reached on public addresses alone", a)
			}
			return nil
		}}
		tr.DialContext = d.DialContext
	}
	return &http.Client{Transport: tr}, nil
}

// answer is one request's answer.
type answer struct {
	status int
	header http.Header
	body   []byte
	// cut says the answer was longer than the role reads: body holds its
	// first maxAnswer bytes.
	cut bool
}

// doJSON sends method to address with body as JSON (none when nil) and the
// header auth, within timeout. what names the request in an error, and
// scrub takes the credential out of every error's text.
func doJSON(ctx context.Context, c *http.Client, method, address, auth string, body any, timeout time.Duration, what string, scrub func(string) string) (answer, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return answer{}, err
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, address, rd)
	if err != nil {
		return answer{}, fmt.Errorf("%s: the request could not be made", what)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("User-Agent", "agentry-messenger")
	resp, err := c.Do(req)
	if err != nil {
		return answer{}, fmt.Errorf("%s: %s", what, scrub(transportError(err)))
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return answer{}, fmt.Errorf("%s: reading the answer: %s", what, scrub(err.Error()))
	}
	cut := len(b) > maxAnswer
	if cut {
		b = b[:maxAnswer]
	}
	return answer{status: resp.StatusCode, header: resp.Header, body: b, cut: cut}, nil
}

// retryAfterHeader is an answer's Retry-After in seconds, or 0.
func retryAfterHeader(h http.Header) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After")))
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// scrubber takes each of secrets out of text.
func scrubber(what string, secrets ...string) func(string) string {
	return func(text string) string {
		for _, s := range secrets {
			if s != "" {
				text = strings.ReplaceAll(text, s, "["+what+"]")
			}
		}
		return text
	}
}

// fileTimeout bounds the transfer of one file, either way.
const fileTimeout = 5 * time.Minute

// cancelBody closes a response's body and cancels the request's context
// with it.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelBody) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// openGet opens a GET of address with the header auth (none when empty) and
// answers its body, which the caller closes. Anything but a 2xx answer is an
// error with what the service said, cut short; so is an HTML page where a
// file was asked for, which is a service's sign-in page.
func openGet(ctx context.Context, c *http.Client, address, auth, what string, scrub func(string) string) (io.ReadCloser, http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("%s: the request could not be made", what)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("User-Agent", "agentry-messenger")
	resp, err := c.Do(req)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("%s: %s", what, scrub(transportError(err)))
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		cancel()
		return nil, nil, &ServiceError{Service: "the service", Method: what, Code: resp.StatusCode, Description: scrub(strings.TrimSpace(string(b))), After: retryAfterHeader(resp.Header)}
	}
	if strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		_ = resp.Body.Close()
		cancel()
		return nil, nil, fmt.Errorf("%s: the service answered with a page, not the file", what)
	}
	return cancelBody{ReadCloser: resp.Body, cancel: cancel}, resp.Header, nil
}

// formPart is one field of a multipart body, and file one file of it.
type formPart struct{ name, value string }

type formFile struct{ field, name, mime string }

// doMultipart posts fields and the file's bytes to address as a multipart
// form, within fileTimeout.
func doMultipart(ctx context.Context, c *http.Client, address, auth string, fields []formPart, file formFile, data []byte, what string, scrub func(string) string) (answer, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range fields {
		if err := mw.WriteField(f.name, f.value); err != nil {
			return answer{}, err
		}
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, escapeQuotes(file.field), escapeQuotes(file.name)))
	h.Set("Content-Type", file.mime)
	part, err := mw.CreatePart(h)
	if err != nil {
		return answer{}, err
	}
	if _, err := part.Write(data); err != nil {
		return answer{}, err
	}
	if err := mw.Close(); err != nil {
		return answer{}, err
	}
	return doBytes(ctx, c, http.MethodPost, address, auth, mw.FormDataContentType(), buf.Bytes(), fileTimeout, what, scrub)
}

var quoteEscaper = strings.NewReplacer("\\", "\\\\", `"`, "\\\"", "\r", "", "\n", "")

func escapeQuotes(s string) string { return quoteEscaper.Replace(s) }

// doBytes sends body as it is, with contentType, within timeout.
func doBytes(ctx context.Context, c *http.Client, method, address, auth, contentType string, body []byte, timeout time.Duration, what string, scrub func(string) string) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return answer{}, fmt.Errorf("%s: the request could not be made", what)
	}
	req.Header.Set("Content-Type", contentType)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("User-Agent", "agentry-messenger")
	resp, err := c.Do(req)
	if err != nil {
		return answer{}, fmt.Errorf("%s: %s", what, scrub(transportError(err)))
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return answer{}, fmt.Errorf("%s: reading the answer: %s", what, scrub(err.Error()))
	}
	return answer{status: resp.StatusCode, header: resp.Header, body: b}, nil
}
