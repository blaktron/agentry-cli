package messenger

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/blaktron/agentry-cli/runnerimage/messenger/relayproto"
)

// Teams, Google Chat and SMS deliver by calling a public address, so their
// messages come through a relay the person runs: the role keeps one outbound
// WebSocket to it (relayproto) and otherwise works like every other kind. The
// credential is the pairing document the relay printed: its address, its
// public key and the device's own key.
//
// The role pins the relay's key before it dials. A relay that cannot sign
// the role's fresh nonce and the address in the pairing document with that
// key is never sent a signature of the device's: no certificate, however
// valid, stands in for the key. No account credential of any kind is ever
// sent to a relay; the one method is the paired key.

// relayRoots are the certificate authorities the relay's certificate is
// verified against: the system's, unless a test sets its own.
var relayRoots *x509.CertPool

// relayStep bounds how long one frame of the sign-in may take, and
// relayQuiet how long a connection may stay silent: the relay pings far more
// often, and every frame moves the deadline.
const (
	relayStep      = 15 * time.Second
	relayQuiet     = 3 * time.Minute
	relayAckWait   = 30 * time.Second
	relayPingEvery = time.Minute
	relayNonceLen  = 32
)

// relayHandshake bounds the whole sign-in, from the dial to the welcome: a
// relay that pings, or sends a byte at a time, cannot hold it open.
var relayHandshake = 45 * time.Second

// ErrRelayMethod says what a pairing document must be, when it is not one.
var errNotPairing = errors.New("that is not a pairing document of a relay you run: the relay's `device new` command prints one. Agentry signs in to a relay with that paired key alone, and sends no account credential to any relay")

// ParseRelayCredential reads a relay credential (the pairing document) and
// returns it with the address the device dials and the host the role's relay
// must reach. The address must be https:// and public.
func ParseRelayCredential(token string) (*relayproto.Pairing, error) {
	p, _, _, err := relayproto.ParsePairing([]byte(token))
	if err != nil {
		return nil, fmt.Errorf("%w (%v)", errNotPairing, err)
	}
	if !plainName(p.KeyID, relayproto.MaxIDBytes) {
		return nil, errors.New("the pairing document's key_id is not a plain name of letters, digits and . _ - : the relay's `device new` command makes one")
	}
	if _, err := ServerHost(p.RelayURL); err != nil || !strings.HasPrefix(p.RelayURL, "https://") {
		return nil, fmt.Errorf("the relay's address %q must be a public https:// address: %v", cleanRelayText(p.RelayURL, 200), errOrHTTPS(err))
	}
	u, _ := url.Parse(p.RelayURL)
	if h := strings.ToLower(u.Hostname()); h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") || !strings.Contains(h, ".") && net.ParseIP(h) == nil {
		return nil, fmt.Errorf("the relay's address %q must be a public https:// address: a name on this computer or its network is not reached", cleanRelayText(p.RelayURL, 200))
	}
	return p, nil
}

// plainName is a name of letters, digits and . _ - : no longer than max.
func plainName(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '-' && r != ':' {
			return false
		}
	}
	return true
}

// cleanRelayText is text a relay wrote, fit for a terminal and a log: invalid
// UTF-8, control characters, line breaks and format characters (a bidi
// override, a zero-width space) become "?", and it is cut at max characters.
func cleanRelayText(s string, max int) string {
	s = strings.ToValidUTF8(s, "?")
	out := make([]rune, 0, min(len(s), max+1))
	for _, r := range s {
		if len(out) >= max {
			out = append(out, '…')
			break
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			r = '?'
		}
		out = append(out, r)
	}
	return string(out)
}

// CleanRelayCode is a pairing code as the relay made it, checked against the
// protocol's alphabet and length and set in the form to show, or false.
func CleanRelayCode(code string) (string, bool) {
	n := relayproto.NormalizeCode(code)
	if len(n) != relayproto.CodeLen {
		return "", false
	}
	for _, r := range n {
		if !strings.ContainsRune(relayproto.CodeAlphabet, r) {
			return "", false
		}
	}
	return relayproto.FormatCode(n), true
}

func errOrHTTPS(err error) error {
	if err != nil {
		return err
	}
	return errors.New("it is not https://")
}

// RelayServer is the relay's own address in a credential, as the account's
// server.
func RelayServer(token string) (string, error) {
	p, err := ParseRelayCredential(token)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(p.RelayURL, "/"), nil
}

type relayClient struct {
	kind    string
	pairing *relayproto.Pairing
	priv    ed25519.PrivateKey
	relay   ed25519.PublicKey
	dialURL string
	host    string
	// local says the address is a test's own server on this computer, which
	// the dial may reach.
	local bool
	proxy string
	raw   string

	mu      sync.Mutex
	ws      *wsConn
	held    *wsConn // a connection the handshake opened that listen takes up
	welcome *relayproto.Frame
	binding *Binding
	waits   map[string]chan *relayproto.Frame
	offerID string
	seq     uint64
	lastID  int64
}

// newRelayClient is kind's client for the pairing document token. base is
// "" for the relay's own address, or a ws:// or wss:// address that a test's
// relay is dialled at instead (the pairing's address is still what is
// signed).
func newRelayClient(kind, base, token, proxy string) (*relayClient, error) {
	p, priv, pub, err := relayproto.ParsePairing([]byte(token))
	if err != nil {
		return nil, fmt.Errorf("%w (%v)", errNotPairing, err)
	}
	c := &relayClient{kind: kind, pairing: p, priv: priv, relay: pub, proxy: proxy, raw: token, waits: map[string]chan *relayproto.Frame{}}
	if strings.HasPrefix(base, "ws://") || strings.HasPrefix(base, "wss://") {
		c.dialURL = strings.TrimRight(base, "/") + relayproto.Path
		c.local = true
		u, _ := url.Parse(base)
		c.host = u.Host
		return c, nil
	}
	if _, err := ParseRelayCredential(token); err != nil {
		return nil, err
	}
	u, _ := url.Parse(p.RelayURL)
	c.host = u.Host
	c.dialURL = "wss://" + u.Host + relayproto.Path
	return c, nil
}

// setBinding gives the client the binding the supervisor holds.
func (c *relayClient) setBinding(b *Binding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if b != nil && b.ID != "" && b.Token != "" {
		cp := *b
		c.binding = &cp
	}
}

func (c *relayClient) scrub(text string) string {
	c.mu.Lock()
	tok := ""
	if c.binding != nil {
		tok = c.binding.Token
	}
	c.mu.Unlock()
	return scrubber("the relay credential", c.raw, c.pairing.PrivateKey, tok)(text)
}

// frame is one frame read and checked.
func (c *relayClient) frame(ws *wsConn, idle time.Duration) (*relayproto.Frame, error) {
	b, err := ws.read(idle)
	if err != nil {
		return nil, err
	}
	f, err := relayproto.Decode(b)
	if err != nil {
		return nil, fmt.Errorf("the relay sent a frame this protocol does not allow: %v", err)
	}
	return f, nil
}

func (c *relayClient) write(ws *wsConn, f *relayproto.Frame) error {
	b, err := relayproto.Encode(f)
	if err != nil {
		return err
	}
	return ws.writeText(b)
}

// relayRefusal turns an error frame at sign-in into the error it is.
func relayRefusal(f *relayproto.Frame) error {
	switch f.Code {
	case relayproto.CodeUnauthorized:
		return refused("the relay does not take this device: its key was removed or changed, or the address in the pairing document is not the relay's own (publicURL): make a new pairing document with the relay's `device new` command and add the messenger again")
	case relayproto.CodeVersion:
		return refused("the relay does not speak this protocol version")
	}
	return fmt.Errorf("the relay refused the connection: %s", f.Code)
}

// handshake dials the relay and signs in: the relay proves itself first, and
// nothing of the device's is sent before the proof verifies.
func (c *relayClient) handshake(ctx context.Context) (*wsConn, *relayproto.Frame, error) {
	ctx, cancel := context.WithTimeout(ctx, relayHandshake)
	defer cancel()
	ws, err := dialWebSocketOpts(ctx, c.dialURL, c.proxy, relayRoots, c.local)
	if err != nil {
		return nil, nil, fmt.Errorf("the relay: %s", c.scrub(err.Error()))
	}
	// Every wait below ends with the sign-in's own time: the connection is
	// closed when it is up, whatever the relay sends meanwhile.
	timer := time.AfterFunc(relayHandshake, func() { _ = ws.c.Close() })
	stop := context.AfterFunc(ctx, func() { _ = ws.c.Close() })
	abort := func(err error) (*wsConn, *relayproto.Frame, error) {
		timer.Stop()
		stop()
		_ = ws.c.Close()
		return nil, nil, err
	}
	ch, err := c.frame(ws, relayStep)
	if err != nil {
		return abort(fmt.Errorf("the relay's challenge: %s", c.scrub(err.Error())))
	}
	if ch.Type != relayproto.TypeChallenge {
		return abort(fmt.Errorf("the relay sent %q before its challenge", ch.Type))
	}
	if !slices.Contains(ch.Versions, relayproto.Version) {
		return abort(refused("the relay does not speak protocol version 1"))
	}
	if !slices.Contains(ch.Methods, relayproto.AuthKey) {
		return abort(refused("the relay does not take a paired key"))
	}
	if n, err := base64.StdEncoding.DecodeString(ch.Nonce); err != nil || len(n) < 16 {
		return abort(errors.New("the relay's challenge carries no usable nonce"))
	}
	cn := make([]byte, relayNonceLen)
	if _, err := rand.Read(cn); err != nil {
		return abort(err)
	}
	clientNonce := relayproto.EncodeNonce(cn)
	audience := c.pairing.RelayURL
	if err := c.write(ws, &relayproto.Frame{Type: relayproto.TypeHello, ClientNonce: clientNonce, Audience: audience}); err != nil {
		return abort(err)
	}
	pf, err := c.frame(ws, relayStep)
	if err != nil {
		return abort(fmt.Errorf("the relay's proof: %s", c.scrub(err.Error())))
	}
	if pf.Type == relayproto.TypeError {
		return abort(relayRefusal(pf))
	}
	if pf.Type != relayproto.TypeProof {
		return abort(fmt.Errorf("the relay sent %q where its proof was due", pf.Type))
	}
	if !relayproto.VerifyProof(c.relay, pf.RelaySignature, ch.Nonce, clientNonce, audience) {
		return abort(refused("the relay did not prove it is the one this device was paired with: its key is not the pairing document's. Nothing was sent to it"))
	}
	c.mu.Lock()
	var tokens []string
	if c.binding != nil {
		tokens = []string{c.binding.Token}
	}
	c.mu.Unlock()
	auth := &relayproto.Frame{Type: relayproto.TypeAuth, Bindings: tokens, Auth: &relayproto.Auth{
		Method: relayproto.AuthKey, KeyID: c.pairing.KeyID, Signature: relayproto.SignHello(c.priv, ch.Nonce, clientNonce, audience)}}
	if err := c.write(ws, auth); err != nil {
		return abort(err)
	}
	wf, err := c.frame(ws, relayStep)
	if err != nil {
		return abort(fmt.Errorf("the relay's welcome: %s", c.scrub(err.Error())))
	}
	if wf.Type == relayproto.TypeError {
		return abort(relayRefusal(wf))
	}
	if wf.Type != relayproto.TypeWelcome {
		return abort(fmt.Errorf("the relay sent %q where its welcome was due", wf.Type))
	}
	if wf.DeviceID != "key:"+c.pairing.KeyID {
		return abort(errors.New("the relay named another device than this one"))
	}
	timer.Stop()
	if !stop() {
		return abort(errors.New("the sign-in did not end in time"))
	}
	return ws, wf, nil
}

// connect signs in and keeps the connection for listen. It is the client's
// connection from here on: the supervisor is told the role is ready before
// listen runs, and may ask for a pairing at once. What the relay answers
// waits on the connection until listen reads it.
func (c *relayClient) connect(ctx context.Context) (Ready, error) {
	ws, wf, err := c.handshake(ctx)
	if err != nil {
		return Ready{}, err
	}
	c.mu.Lock()
	if c.held != nil {
		_ = c.held.c.Close()
	}
	c.held, c.welcome = ws, wf
	c.ws, c.offerID = ws, ""
	c.mu.Unlock()
	return Ready{Account: c.pairing.KeyID + "@" + c.host, Name: "device " + c.pairing.KeyID + " on " + c.host}, nil
}

func (c *relayClient) failWaits() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, ch := range c.waits {
		close(ch)
		delete(c.waits, id)
	}
}

// Close ends the connection the role holds, if any.
func (c *relayClient) closeAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.held != nil {
		_ = c.held.c.Close()
	}
	if c.ws != nil {
		_ = c.ws.c.Close()
	}
}

func (c *relayClient) listen(ctx context.Context, r *role) error {
	c.mu.Lock()
	ws, wf := c.held, c.welcome
	c.held, c.welcome = nil, nil
	c.mu.Unlock()
	if ws == nil {
		var err error
		if ws, wf, err = c.handshake(ctx); err != nil {
			return err
		}
		c.mu.Lock()
		c.ws, c.offerID = ws, ""
		c.mu.Unlock()
	}
	defer func() {
		c.mu.Lock()
		c.ws = nil
		c.mu.Unlock()
		_ = ws.c.Close()
		c.failWaits()
	}()
	c.afterWelcome(r, wf)
	stop := context.AfterFunc(ctx, func() { _ = ws.c.Close() })
	defer stop()
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(relayPingEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				_ = ws.ping()
			}
		}
	}()
	r.up()
	for {
		f, err := c.frame(ws, relayQuiet)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("the relay's connection: %s", c.scrub(err.Error()))
		}
		if err := c.take(r, f); err != nil {
			return err
		}
	}
}

// afterWelcome tells the supervisor when the relay did not take the token
// the role presented.
func (c *relayClient) afterWelcome(r *role, wf *relayproto.Frame) {
	c.mu.Lock()
	b := c.binding
	c.mu.Unlock()
	if b == nil || wf == nil {
		return
	}
	for _, a := range wf.Accepted {
		if a.ID == b.ID {
			return
		}
	}
	reason := "the relay does not hold the pairing"
	if len(wf.Rejected) > 0 {
		reason = "the relay did not take the pairing's token (" + relayReason(wf.Rejected[0].Reason) + ")"
	}
	c.mu.Lock()
	c.binding = nil
	c.mu.Unlock()
	_ = r.w.Write(FromRole{Unbound: &Unbound{ID: b.ID, Reason: reason}})
}

// smsKeywords are the words Twilio answers itself, to a person who stops or
// starts the number's messages or asks for help: they are never a turn.
var smsKeywords = map[string]bool{
	"STOP": true, "STOPALL": true, "UNSUBSCRIBE": true, "CANCEL": true, "END": true, "QUIT": true, "REVOKE": true, "OPTOUT": true,
	"START": true, "UNSTOP": true, "HELP": true,
}

// take acts on one frame after the welcome; an error ends the connection.
func (c *relayClient) take(r *role, f *relayproto.Frame) error {
	switch f.Type {
	case relayproto.TypeInbound:
		c.mu.Lock()
		b := c.binding
		now := time.Now().UnixMicro()
		if now <= c.lastID {
			now = c.lastID + 1
		}
		c.lastID = now
		c.mu.Unlock()
		if b == nil || f.Binding == nil || f.Binding.ID != b.ID {
			r.drop(DroppedUnpaired)
			return nil
		}
		m := message{id: now, chat: b.ID, sender: b.ID, direct: true, text: strings.TrimSpace(f.Text)}
		if f.ReceivedUnix > 0 {
			m.at = time.Unix(f.ReceivedUnix, 0)
		}
		if c.kind == KindSMS && smsKeywords[strings.ToUpper(m.text)] {
			m.command = true
		}
		r.pass(m)
	case relayproto.TypeBound:
		c.mu.Lock()
		ok := c.offerID != "" && f.ID == c.offerID && f.Binding != nil && f.Binding.ID != "" && f.Binding.Kind == c.kind && f.Token != ""
		if ok {
			c.binding = &Binding{ID: f.Binding.ID, Token: f.Token}
			c.offerID = ""
		}
		c.mu.Unlock()
		if !ok {
			r.logf("a pairing the role did not ask for was ignored")
			return nil
		}
		_ = r.w.Write(FromRole{Bound: &Bound{Binding: Binding{ID: f.Binding.ID, Token: f.Token}, Display: f.Binding.Display}})
	case relayproto.TypeRenew:
		c.mu.Lock()
		ok := c.binding != nil && f.Binding != nil && f.Binding.ID == c.binding.ID && f.Token != ""
		if ok {
			c.binding.Token = f.Token
		}
		c.mu.Unlock()
		if ok {
			_ = r.w.Write(FromRole{Renewed: &Renewed{Binding: Binding{ID: f.Binding.ID, Token: f.Token}}})
		}
	case relayproto.TypeUnbound:
		c.mu.Lock()
		ok := c.binding != nil && f.Binding != nil && f.Binding.ID == c.binding.ID
		if ok {
			c.binding = nil
		}
		c.mu.Unlock()
		if ok {
			_ = r.w.Write(FromRole{Unbound: &Unbound{ID: f.Binding.ID, Reason: relayReason(f.Reason)}})
		}
	case relayproto.TypeAck, relayproto.TypeError:
		c.mu.Lock()
		ch := c.waits[f.Ref]
		delete(c.waits, f.Ref)
		c.mu.Unlock()
		if ch != nil {
			ch <- f
			close(ch)
		} else if f.Type == relayproto.TypeError && f.Ref == "" {
			return fmt.Errorf("the relay ended the connection: %s", f.Code)
		}
	default:
		return fmt.Errorf("the relay sent %q after its welcome, which is not a frame it sends then", f.Type)
	}
	return nil
}

// relayReason is the relay's word for why a pairing ended, cleaned and
// bounded.
func relayReason(s string) string { return cleanRelayText(s, 80) }

// ask sends a frame that the relay answers with an ack or an error, and
// waits for it.
func (c *relayClient) ask(ctx context.Context, f *relayproto.Frame) (*relayproto.Frame, error) {
	c.mu.Lock()
	ws := c.ws
	if ws == nil {
		c.mu.Unlock()
		return nil, errors.New("the role is not connected to the relay")
	}
	c.seq++
	f.ID = fmt.Sprintf("r%d", c.seq)
	ch := make(chan *relayproto.Frame, 1)
	c.waits[f.ID] = ch
	if f.Type == relayproto.TypePairOffer {
		c.offerID = f.ID
	}
	c.mu.Unlock()
	if err := c.write(ws, f); err != nil {
		return nil, err
	}
	select {
	case a := <-ch:
		if a == nil {
			return nil, errors.New("the relay's connection ended before it answered")
		}
		return a, nil
	case <-time.After(relayAckWait):
		c.mu.Lock()
		delete(c.waits, f.ID)
		c.mu.Unlock()
		return nil, errors.New("the relay did not answer in time")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// relayAnswer is an error frame as a service's refusal.
func relayAnswer(f *relayproto.Frame) error {
	switch f.Code {
	case relayproto.CodeRate:
		return &ServiceError{Service: "the relay", Method: "send", Code: 429, Description: "rate limited", After: time.Duration(max(f.RetryAfterSeconds, 5)) * time.Second}
	case relayproto.CodeNoBinding:
		return errors.New("the relay no longer holds this pairing: pair the account again")
	case relayproto.CodeTooLarge:
		return errors.New("the message is longer than the service takes")
	case relayproto.CodeSendFailed:
		return errors.New("the service refused the message, or could not be reached (for SMS, the person may have stopped the number's messages)")
	case relayproto.CodeTooMany:
		return errors.New("open pairings are at their limit: wait for one to end")
	}
	return fmt.Errorf("the relay refused it: %s", f.Code)
}

func (c *relayClient) send(ctx context.Context, chat string, p Part) error {
	c.mu.Lock()
	b := c.binding
	c.mu.Unlock()
	if b == nil || b.ID != chat {
		return errors.New("no account is paired through the relay")
	}
	if p.Plain == "" {
		return errors.New("nothing to send")
	}
	a, err := c.ask(ctx, &relayproto.Frame{Type: relayproto.TypeSend, Binding: &relayproto.Binding{ID: b.ID, Kind: c.kind}, Text: p.Plain})
	if err != nil {
		return err
	}
	if a.Type == relayproto.TypeError {
		return relayAnswer(a)
	}
	return nil
}

// offer opens a pairing with the relay and answers the code it made.
func (c *relayClient) offer(ctx context.Context, seconds int, agent string) OfferMade {
	if agent == "" {
		agent = "agent"
	}
	a, err := c.ask(ctx, &relayproto.Frame{Type: relayproto.TypePairOffer, Kind: c.kind, Agent: agent, TTLSeconds: min(max(seconds, 1), relayproto.MaxOfferSeconds)})
	if err != nil {
		return OfferMade{Error: err.Error()}
	}
	if a.Type == relayproto.TypeError {
		return OfferMade{Error: relayAnswer(a).Error()}
	}
	if a.PairCode == "" {
		return OfferMade{Error: "the relay's answer carried no code"}
	}
	code, ok := CleanRelayCode(a.PairCode)
	if !ok {
		return OfferMade{Error: "the relay's answer carried a code that is not a pairing code of this protocol, so it is not shown"}
	}
	// An offer ends within the time asked for; a relay's word for it outside
	// that is not believed.
	now := time.Now().Unix()
	until := a.ExpiresUnix
	if until <= now || until > now+relayproto.MaxOfferSeconds+60 {
		until = now + int64(min(max(seconds, 1), relayproto.MaxOfferSeconds))
	}
	return OfferMade{Code: code, Until: until}
}

func (c *relayClient) typing(context.Context, string) error { return nil }

func (c *relayClient) fetch(context.Context, fileRef) (io.ReadCloser, error) {
	return nil, errors.New("this route carries text only")
}

func (c *relayClient) sendFile(context.Context, string, outFile) error {
	return errors.New("this route carries text only")
}
