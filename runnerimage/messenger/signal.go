package messenger

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Signal is driven through signal-cli, a program of its own in a container
// beside the role: it holds the linked device's keys and its connection to
// Signal's hosts, and serves JSON-RPC 2.0 on a Unix socket, one request a
// line, in a volume the two containers share. The role has no network and
// no credential: its only way to the service is that socket, which only the
// program's own user can open, and it asks for "version" and "listAccounts"
// to know the daemon is up and holds the account.
//
// The daemon is started with no account named, so every request names its
// account. A message the daemon receives comes to every client of the
// socket as a "receive" notification; this client reads them on a
// connection of its own and makes each request on another, so a request's
// answer is never mixed with the messages.
//
// Only a message of another account's, in a direct conversation, becomes a
// message of the role: a group message, a typing or receipt notice and a
// message the account's own other devices wrote are passed over. A person
// who linked Agentry to their own account and writes to themselves ("Note to
// Self") reaches nothing: the agent's account is one of its own.

// SignalSocket is where signal-cli's socket is, in the volume the role and
// the daemon share.
const SignalSocket = "/run/signal-cli/socket"

// maxSignalLine bounds one line of the daemon: an attachment arrives as one
// base64 line.
const maxSignalLine = 2*MaxFileBytes + 1<<20

// signalDialWait is how long the role waits for the daemon's socket to
// appear when it starts, the program being a native binary that takes a
// moment to open it.
const signalDialWait = 60 * time.Second

// signalCallTimeout bounds one request but a file's.
const signalCallTimeout = 60 * time.Second

type signal struct {
	socket  string
	account string
	seq     atomic.Uint64
}

func newSignal(socket, account string) (*signal, error) {
	if socket == "" {
		return nil, errors.New("the Signal role needs the daemon's socket")
	}
	if account == "" {
		return nil, errors.New("the start names no Signal account")
	}
	return &signal{socket: socket, account: account}, nil
}

// rpcMessage is one line of the daemon: an answer, with its id, or a
// notification, with its method.
type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data,omitempty"`
	} `json:"error,omitempty"`
}

func (s *signal) dial(ctx context.Context) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	return d.DialContext(ctx, "unix", s.socket)
}

// call makes one request on a connection of its own and decodes its result
// into out (nil to ignore it).
func (s *signal) call(ctx context.Context, method string, params any, out any, timeout time.Duration) error {
	c, err := s.dial(ctx)
	if err != nil {
		return fmt.Errorf("the Signal daemon is not reachable: %w", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(timeout))
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	id := strconv.FormatUint(s.seq.Add(1), 10)
	req := map[string]any{"jsonrpc": "2.0", "method": method, "id": id}
	if params != nil {
		req["params"] = params
	}
	line, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err := c.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	br := bufio.NewReaderSize(c, 64<<10)
	for {
		raw, err := readSignalLine(br)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%s: %w", method, err)
		}
		var m rpcMessage
		if json.Unmarshal(raw, &m) != nil || m.Method != "" || string(m.ID) != strconv.Quote(id) {
			continue
		}
		if m.Error != nil {
			return signalError(method, m.Error.Code, m.Error.Message)
		}
		if out != nil && len(m.Result) > 0 {
			if err := json.Unmarshal(m.Result, out); err != nil {
				return fmt.Errorf("%s: the daemon's answer is not what Signal's JSON-RPC gives: %w", method, err)
			}
		}
		return nil
	}
}

// readSignalLine reads one line, at most maxSignalLine bytes of it.
func readSignalLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxSignalLine {
			return nil, errors.New("a line of the daemon is longer than the role reads")
		}
		switch {
		case err == nil:
			return bytes.TrimSpace(line), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return nil, err
		}
	}
}

// signalError is the daemon's refusal of a request, with the account's own
// words taken out of it. A rate limit says how long to wait.
func signalError(method string, code int, msg string) error {
	e := &ServiceError{Service: "signal-cli", Method: method, Code: code, Description: truncateRunes(strings.TrimSpace(msg), 300)}
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "rate limit"):
		e.After = time.Minute
	case strings.Contains(low, "not registered") || strings.Contains(low, "user is not registered") || strings.Contains(low, "deactivated") || strings.Contains(low, "unauthorized"):
		return fmt.Errorf("%w: Signal no longer takes this linked device (%s): it was unlinked on the phone or the account was removed, so add it again", errTokenRefused, e.Description)
	}
	return e
}

type signalAccount struct {
	Number *string `json:"number"`
	ACI    string  `json:"aci"`
	UUID   string  `json:"uuid"`
}

func (a signalAccount) matches(id string) bool {
	return (a.Number != nil && *a.Number == id) || (a.ACI != "" && a.ACI == id) || (a.UUID != "" && a.UUID == id)
}

// name is how the account is shown: its number, or for an account with
// none, the start of its id.
func (a signalAccount) name() string {
	if a.Number != nil && *a.Number != "" {
		return *a.Number
	}
	id := a.ACI
	if id == "" {
		id = a.UUID
	}
	if len(id) > 8 {
		id = id[:8]
	}
	return "an account with no number (" + id + "…)"
}

// connect waits for the daemon, then checks that it holds the account.
func (s *signal) connect(ctx context.Context) (Ready, error) {
	deadline := time.Now().Add(signalDialWait)
	for {
		var v struct {
			Version string `json:"version"`
		}
		err := s.call(ctx, "version", nil, &v, 10*time.Second)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return Ready{}, ctx.Err()
		}
		if time.Now().After(deadline) {
			return Ready{}, err
		}
		if !sleep(ctx, 500*time.Millisecond) {
			return Ready{}, ctx.Err()
		}
	}
	var accounts []signalAccount
	if err := s.call(ctx, "listAccounts", nil, &accounts, 15*time.Second); err != nil {
		return Ready{}, err
	}
	for _, a := range accounts {
		if a.matches(s.account) {
			return Ready{Account: s.account, Name: a.name()}, nil
		}
	}
	return Ready{}, refused("signal-cli holds no linked device for this account: add it again")
}

type signalAttachment struct {
	ContentType string  `json:"contentType"`
	Filename    *string `json:"filename"`
	ID          string  `json:"id"`
	Size        int64   `json:"size"`
	VoiceNote   bool    `json:"voiceNote"`
}

type signalEnvelope struct {
	Source       string `json:"source"`
	SourceNumber string `json:"sourceNumber"`
	SourceUUID   string `json:"sourceUuid"`
	Timestamp    int64  `json:"timestamp"`
	DataMessage  *struct {
		Timestamp   int64              `json:"timestamp"`
		Message     *string            `json:"message"`
		Attachments []signalAttachment `json:"attachments"`
		GroupInfo   json.RawMessage    `json:"groupInfo"`
	} `json:"dataMessage"`
}

// sender is who wrote the envelope: its account id where the sealed sender
// gave one, which never changes, else its number.
func (e signalEnvelope) sender() string {
	for _, v := range []string{e.SourceUUID, e.SourceNumber, e.Source} {
		if v != "" {
			return v
		}
	}
	return ""
}

// signalNotification is a "receive" notification, whether the daemon names
// the account (several accounts) or not.
type signalNotification struct {
	Account  string         `json:"account"`
	Envelope signalEnvelope `json:"envelope"`
}

// toMessage is the envelope as a message of the role, and false for an
// envelope that holds none: a notice, a receipt, a sync of another device's.
func (n signalNotification) toMessage() (message, bool) {
	e := n.Envelope
	d := e.DataMessage
	if d == nil {
		return message{}, false
	}
	m := message{id: d.Timestamp, chat: e.sender(), sender: e.sender(), direct: len(d.GroupInfo) == 0 || string(d.GroupInfo) == "null"}
	if m.id == 0 {
		m.id = e.Timestamp
	}
	if m.id > 0 {
		m.at = time.UnixMilli(m.id)
	}
	if d.Message != nil {
		m.text = *d.Message
	}
	for i, a := range d.Attachments {
		if a.ID == "" {
			continue
		}
		name := ""
		if a.Filename != nil {
			name = *a.Filename
		}
		if name == "" {
			name = "file-" + id(m.id) + "-" + strconv.Itoa(i+1) + extFor(a.ContentType)
		}
		service := ""
		if a.VoiceNote {
			service = FileKindVoice
		}
		m.files = append(m.files, fileRef{kind: fileKindOf(a.ContentType, service), name: name, mime: a.ContentType, size: a.Size, id: a.ID, url: m.sender})
	}
	return m, true
}

// listen reads the daemon's notifications on one connection until it ends.
func (s *signal) listen(ctx context.Context, r *role) error {
	c, err := s.dial(ctx)
	if err != nil {
		return fmt.Errorf("the Signal daemon is not reachable: %w", err)
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	r.up()
	br := bufio.NewReaderSize(c, 64<<10)
	for {
		raw, err := readSignalLine(br)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return errors.New("the Signal daemon closed its socket")
			}
			return err
		}
		var m rpcMessage
		if json.Unmarshal(raw, &m) != nil || m.Method != "receive" {
			continue
		}
		var n signalNotification
		if json.Unmarshal(m.Params, &n) != nil {
			continue
		}
		if n.Account != "" && n.Account != s.account {
			continue
		}
		if msg, ok := n.toMessage(); ok {
			r.pass(msg)
		}
	}
}

// signalSendResult is a send's answer: one result for each recipient.
type signalSendResult struct {
	Results []struct {
		Type string `json:"type"`
	} `json:"results"`
}

// check turns a send's per-recipient results into an error where any did not
// go through.
func (s signalSendResult) check() error {
	for _, r := range s.Results {
		switch r.Type {
		case "", "SUCCESS":
		case "UNREGISTERED_FAILURE":
			return errors.New("the paired Signal account is not registered any more")
		case "IDENTITY_FAILURE":
			return errors.New("the paired person's safety number changed, and signal-cli does not send to a key it has not trusted: add the messenger again to link it afresh")
		case "RATE_LIMIT_FAILURE":
			return &ServiceError{Service: "Signal", Method: "send", Code: 429, Description: "rate limited", After: time.Minute}
		default:
			return fmt.Errorf("the Signal message was not delivered (%s)", r.Type)
		}
	}
	return nil
}

func (s *signal) send(ctx context.Context, chat string, p Part) error {
	var res signalSendResult
	err := s.call(ctx, "send", map[string]any{"account": s.account, "recipient": []string{chat}, "message": p.Plain}, &res, signalCallTimeout)
	if err != nil {
		return err
	}
	return res.check()
}

func (s *signal) typing(ctx context.Context, chat string) error {
	return s.call(ctx, "sendTyping", map[string]any{"account": s.account, "recipient": []string{chat}}, nil, 15*time.Second)
}

// fetch asks the daemon for an attachment's bytes, which come base64 in one
// line.
func (s *signal) fetch(ctx context.Context, f fileRef) (io.ReadCloser, error) {
	var raw json.RawMessage
	params := map[string]any{"account": s.account, "id": f.id}
	if f.url != "" {
		params["recipient"] = f.url
	}
	if err := s.call(ctx, "getAttachment", params, &raw, 2*signalCallTimeout); err != nil {
		return nil, err
	}
	var b64 string
	if json.Unmarshal(raw, &b64) != nil {
		var o struct {
			Data string `json:"data"`
		}
		if err := json.Unmarshal(raw, &o); err != nil || o.Data == "" {
			return nil, errors.New("getAttachment: the daemon gave no attachment data")
		}
		b64 = o.Data
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, errors.New("getAttachment: the attachment is not base64")
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// signalFileName is a file's name as a data URI carries it: no character
// that ends a parameter or the header.
func signalFileName(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f || r == ';' || r == ',' || r == '"' || r == '\\' || r == '/':
			return '_'
		}
		return r
	}, name)
}

// sendFile gives the file to the daemon as a data URI, with the caption as
// the message's text.
func (s *signal) sendFile(ctx context.Context, chat string, f outFile) error {
	mimeType, _, _ := strings.Cut(f.mime, ";")
	uri := "data:" + strings.TrimSpace(mimeType) + ";filename=" + signalFileName(f.name) + ";base64," + base64.StdEncoding.EncodeToString(f.data)
	var res signalSendResult
	params := map[string]any{"account": s.account, "recipient": []string{chat}, "attachments": []string{uri}}
	if f.caption != "" {
		params["message"] = f.caption
	}
	if err := s.call(ctx, "send", params, &res, 2*signalCallTimeout); err != nil {
		return err
	}
	return res.check()
}
