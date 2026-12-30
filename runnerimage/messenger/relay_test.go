package messenger

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/messenger/relayproto"
)

const testRelayURL = "https://relay.example.test"

// fakeRelay is a relay's device side: it holds the relay's identity and the
// device's public key, signs in a device as the protocol says, and records
// what the device sent before and after each step.
type fakeRelay struct {
	t        *testing.T
	srv      *httptest.Server
	identity ed25519.PrivateKey
	devPub   ed25519.PublicKey
	keyID    string

	mu        sync.Mutex
	hellos    []*relayproto.Frame
	auths     []*relayproto.Frame
	pre       []string // frame types the device sent before it verified a proof
	conns     int
	peers     []*wsPeer
	frames    chan *relayproto.Frame // frames after the welcome
	script    func(p *wsPeer, nonce string, hello *relayproto.Frame) (proceed bool)
	proofKey  ed25519.PrivateKey // sign the proof with another key
	methods   []string
	version   int
	rejectAll bool
	// welcomeDevice, when set, is the device id the welcome names; rejectReason
	// is the reason a rejected token carries.
	welcomeDevice string
	rejectReason  string
}

func newRelayFixture(t *testing.T) (*fakeRelay, string) {
	t.Helper()
	_, ident, _ := ed25519.GenerateKey(rand.Reader)
	devPub, devPriv, _ := ed25519.GenerateKey(rand.Reader)
	f := &fakeRelay{t: t, identity: ident, devPub: devPub, keyID: "laptop", frames: make(chan *relayproto.Frame, 32), methods: []string{relayproto.AuthKey}, version: relayproto.Version}
	doc, _ := json.Marshal(relayproto.Pairing{Version: 1, RelayURL: testRelayURL, RelayKey: base64.StdEncoding.EncodeToString(ident.Public().(ed25519.PublicKey)),
		KeyID: "laptop", PrivateKey: base64.StdEncoding.EncodeToString(devPriv.Seed())})
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f, string(doc)
}

func (f *fakeRelay) wsURL() string { return "ws" + strings.TrimPrefix(f.srv.URL, "http") }

func (f *fakeRelay) send(p *wsPeer, fr *relayproto.Frame) {
	b, _ := relayproto.Encode(fr)
	p.text(b)
}

func (f *fakeRelay) serve(w http.ResponseWriter, r *http.Request) {
	p := acceptWS(f.t, w, r)
	if p == nil {
		return
	}
	f.mu.Lock()
	f.conns++
	f.peers = append(f.peers, p)
	f.mu.Unlock()
	nb := make([]byte, 32)
	_, _ = rand.Read(nb)
	nonce := relayproto.EncodeNonce(nb)
	ch := &relayproto.Frame{Type: relayproto.TypeChallenge, Nonce: nonce, Versions: []int{f.version}, Methods: f.methods, Limits: &relayproto.Limits{BindingSeconds: 3600}}
	f.send(p, ch)
	if f.script != nil && !f.script(p, nonce, nil) {
		return
	}
	b, ok := p.read()
	if !ok {
		return
	}
	hello, err := relayproto.Decode(b)
	if err != nil || hello.Type != relayproto.TypeHello {
		return
	}
	f.mu.Lock()
	f.hellos = append(f.hellos, hello)
	f.mu.Unlock()
	key := f.identity
	if f.proofKey != nil {
		key = f.proofKey
	}
	if f.script != nil && !f.script(p, nonce, hello) {
		return
	}
	f.send(p, &relayproto.Frame{Type: relayproto.TypeProof, RelaySignature: relayproto.SignProof(key, nonce, hello.ClientNonce, hello.Audience)})
	b, ok = p.read()
	if !ok {
		return
	}
	auth, err := relayproto.Decode(b)
	if err != nil || auth.Type != relayproto.TypeAuth || auth.Auth == nil || auth.Auth.Method != relayproto.AuthKey ||
		!relayproto.VerifyHello(f.devPub, auth.Auth.Signature, nonce, hello.ClientNonce, hello.Audience) {
		f.send(p, &relayproto.Frame{Type: relayproto.TypeError, Code: relayproto.CodeUnauthorized})
		return
	}
	f.mu.Lock()
	f.auths = append(f.auths, auth)
	f.mu.Unlock()
	wel := &relayproto.Frame{Type: relayproto.TypeWelcome, DeviceID: "key:" + f.keyID}
	if f.welcomeDevice != "" {
		wel.DeviceID = f.welcomeDevice
	}
	for i, tok := range auth.Bindings {
		id := strings.TrimPrefix(tok, "tok-")
		if f.rejectAll {
			reason := "expired"
			if f.rejectReason != "" {
				reason = f.rejectReason
			}
			wel.Rejected = append(wel.Rejected, relayproto.Rejected{Index: i, Reason: reason})
			continue
		}
		wel.Accepted = append(wel.Accepted, relayproto.Binding{ID: id, Kind: relayproto.KindSMS})
	}
	f.send(p, wel)
	for {
		b, ok := p.read()
		if !ok {
			return
		}
		fr, err := relayproto.Decode(b)
		if err != nil {
			return
		}
		f.frames <- fr
	}
}

func (f *fakeRelay) peer(t *testing.T) *wsPeer {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		n := len(f.peers)
		var p *wsPeer
		if n > 0 {
			p = f.peers[n-1]
		}
		ok := len(f.auths) >= n && n > 0
		f.mu.Unlock()
		if ok {
			return p
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the role never signed in")
	return nil
}

func (f *fakeRelay) nextFrame(t *testing.T) *relayproto.Frame {
	t.Helper()
	select {
	case fr := <-f.frames:
		return fr
	case <-time.After(5 * time.Second):
		t.Fatal("the device sent no frame")
	}
	return nil
}

func startRelayRole(t *testing.T, f *fakeRelay, cred, kind string, binding *Binding, peer *Peer) *roleUnderTest {
	t.Helper()
	return serveRoleWith(t, Config{API: f.wsURL()}, Start{Kind: kind, Token: cred, Server: testRelayURL, Binding: binding, Peer: peer})
}

func TestRelaySignsInAndNamesTheDevice(t *testing.T) {
	f, cred := newRelayFixture(t)
	r := startRelayRole(t, f, cred, KindSMS, nil, nil)
	fr := r.next(t)
	if fr.Ready == nil || fr.Ready.Account != "laptop@"+strings.TrimPrefix(f.srv.URL, "http://") {
		t.Fatalf("first frame = %+v, want ready as the paired device", fr)
	}
}

// Contract 1: the audience is the pairing's address, not the address dialled
// and not anything the relay says; the signature the relay verifies is over it.
func TestRelayAudienceIsThePairingsAddress(t *testing.T) {
	f, cred := newRelayFixture(t)
	r := startRelayRole(t, f, cred, KindSMS, nil, nil)
	r.next(t)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hellos) != 1 || f.hellos[0].Audience != testRelayURL {
		t.Fatalf("hello = %+v, want the audience %s although the relay was dialled at %s", f.hellos, testRelayURL, f.srv.URL)
	}
	if len(f.auths) != 1 {
		t.Fatalf("the relay's own check of the key signature over that audience did not pass: %d auths", len(f.auths))
	}
}

// Contract 1 and 3: a relay whose key is not the pinned one is sent nothing
// but the hello, which holds no credential.
func TestRelayWithAnotherKeyIsSentNoCredential(t *testing.T) {
	f, cred := newRelayFixture(t)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	f.proofKey = other
	r := startRelayRole(t, f, cred, KindSMS, &Binding{ID: "b1", Token: "tok-b1"}, nil)
	select {
	case err := <-r.done:
		if err == nil || !strings.Contains(err.Error(), "did not prove") || strings.Contains(err.Error(), "tok-b1") {
			t.Fatalf("Serve = %v, want a refusal naming the missing proof", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the role kept going with a relay that did not prove itself")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.auths) != 0 {
		t.Fatal("the role sent its credential to a relay whose proof failed")
	}
	h := f.hellos[0]
	if h.Auth != nil || len(h.Bindings) != 0 || h.Token != "" {
		t.Fatalf("the hello holds a credential: %+v", h)
	}
}

// Contract 2: a fresh nonce of at least 16 random bytes per connection.
func TestRelayNonceIsFreshPerConnection(t *testing.T) {
	f, cred := newRelayFixture(t)
	r := startRelayRole(t, f, cred, KindSMS, nil, nil)
	r.next(t)
	// Take the connection down: the role connects again with a nonce of its own.
	f.peer(t).closeWith(1001)
	deadline := time.Now().Add(15 * time.Second)
	for {
		f.mu.Lock()
		n := len(f.hellos)
		f.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the role did not connect again")
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]bool{}
	for _, h := range f.hellos {
		b, err := base64.StdEncoding.DecodeString(h.ClientNonce)
		if err != nil || len(b) < 16 {
			t.Fatalf("client nonce %q is not base64 of at least 16 bytes", h.ClientNonce)
		}
		if seen[h.ClientNonce] {
			t.Fatal("a client nonce was used twice")
		}
		seen[h.ClientNonce] = true
	}
}

// Contract 4: frames out of order, and a version it does not know, end the
// sign-in before any credential is sent.
func TestRelayRefusesFramesOutOfOrder(t *testing.T) {
	cases := map[string]func(f *fakeRelay, p *wsPeer, nonce string, hello *relayproto.Frame) bool{
		"an inbound message before the challenge": nil,
		"a welcome instead of the proof": func(f *fakeRelay, p *wsPeer, nonce string, hello *relayproto.Frame) bool {
			if hello == nil {
				return true
			}
			f.send(p, &relayproto.Frame{Type: relayproto.TypeWelcome, DeviceID: "key:laptop"})
			return false
		},
		"an inbound message instead of the proof": func(f *fakeRelay, p *wsPeer, nonce string, hello *relayproto.Frame) bool {
			if hello == nil {
				return true
			}
			f.send(p, &relayproto.Frame{Type: relayproto.TypeInbound, Text: "hi", Binding: &relayproto.Binding{ID: "b1"}})
			return false
		},
	}
	for name, script := range cases {
		t.Run(name, func(t *testing.T) {
			f, cred := newRelayFixture(t)
			if script == nil {
				// The inbound frame is the first the relay sends: the
				// handler of this case replaces the challenge.
				f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					p := acceptWS(t, w, r)
					if p == nil {
						return
					}
					f.send(p, &relayproto.Frame{Type: relayproto.TypeInbound, Text: "hi", Binding: &relayproto.Binding{ID: "b1"}})
					if b, ok := p.read(); ok {
						f.mu.Lock()
						f.pre = append(f.pre, string(b))
						f.mu.Unlock()
					}
				})
			} else {
				f.script = func(p *wsPeer, nonce string, hello *relayproto.Frame) bool { return script(f, p, nonce, hello) }
			}
			r := startRelayRole(t, f, cred, KindSMS, &Binding{ID: "b1", Token: "tok-b1"}, nil)
			time.Sleep(600 * time.Millisecond)
			select {
			case fr := <-r.frames:
				if fr.Ready != nil {
					t.Fatalf("the role took %s as a sign-in", name)
				}
			default:
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.auths) != 0 || len(f.pre) != 0 {
				t.Fatalf("the role sent %v %d after %s", f.pre, len(f.auths), name)
			}
		})
	}
}

func TestRelayRefusesAnUnknownVersionBeforeSendingAnything(t *testing.T) {
	f, cred := newRelayFixture(t)
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := acceptWS(t, w, r)
		if p == nil {
			return
		}
		// A challenge of version 2, which relayproto.Decode refuses.
		p.text([]byte(`{"v":2,"type":"challenge","nonce":"` + relayproto.EncodeNonce(make([]byte, 32)) + `","methods":["key"],"versions":[2]}`))
		if b, ok := p.read(); ok {
			f.mu.Lock()
			f.pre = append(f.pre, string(b))
			f.mu.Unlock()
		}
	})
	r := startRelayRole(t, f, cred, KindSMS, nil, nil)
	time.Sleep(600 * time.Millisecond)
	_ = r
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pre) != 0 {
		t.Fatalf("the role answered a challenge of an unknown version with %v", f.pre)
	}
}

// No account credential goes to a relay, whatever it offers.
func TestRelayThatTakesAnAccountAloneIsSentNothing(t *testing.T) {
	f, cred := newRelayFixture(t)
	f.methods = []string{relayproto.AuthAccount}
	r := startRelayRole(t, f, cred, KindSMS, nil, nil)
	select {
	case err := <-r.done:
		if err == nil || !strings.Contains(err.Error(), "paired key") {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the role kept going")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hellos) != 0 || len(f.auths) != 0 {
		t.Fatal("the role answered a relay that takes an account alone")
	}
}

func TestRelayCredentialIsAPairingDocumentAlone(t *testing.T) {
	for _, bad := range []string{"", "token", `{"version":1}`, `{"token":"acct-abc"}`} {
		err := CheckCredentialShape(KindTeams, bad)
		if err == nil || !strings.Contains(err.Error(), "no account credential") {
			t.Errorf("%q: %v, want a refusal that says no account credential is sent", bad, err)
		}
	}
	_, cred := newRelayFixture(t)
	if err := CheckCredentialShape(KindTeams, cred); err != nil {
		t.Fatal(err)
	}
	if err := CheckCredentialShape(KindTeams, strings.Replace(cred, testRelayURL, "http://relay.example.test", 1)); err == nil {
		t.Error("an http:// relay was taken")
	}
	if err := CheckCredentialShape(KindTeams, strings.Replace(cred, testRelayURL, "https://10.0.0.5", 1)); err == nil {
		t.Error("a relay on a private address was taken")
	}
	parts := CredentialParts(KindSMS, cred)
	var p relayproto.Pairing
	_ = json.Unmarshal([]byte(cred), &p)
	found := false
	for _, x := range parts {
		found = found || x == p.PrivateKey
	}
	if !found {
		t.Fatal("the device's private key is not masked on its own")
	}
}

// Contract 5: the relay's certificate is always verified.
func TestRelayCertificateIsAlwaysVerified(t *testing.T) {
	f, cred := newRelayFixture(t)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(tlsSrv.Close)
	wss := "wss" + strings.TrimPrefix(tlsSrv.URL, "https")

	// Not signed by a root the role trusts: refused, and nothing reaches it.
	r := serveRoleWith(t, Config{API: wss}, Start{Kind: KindSMS, Token: cred, Server: testRelayURL})
	deadline := time.After(3 * time.Second)
	select {
	case fr := <-r.frames:
		if fr.Ready != nil {
			t.Fatal("the role signed in to a relay with a certificate no root vouches for")
		}
	case <-deadline:
	}
	f.mu.Lock()
	n := len(f.hellos)
	f.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d hellos reached a relay whose certificate is not trusted", n)
	}
	r.cancel()

	// Vouched for by the root the test gives it, but for another name: refused.
	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())
	relayRoots = pool
	t.Cleanup(func() { relayRoots = nil })
	named := strings.Replace(wss, "127.0.0.1", "localhost", 1)
	r2 := serveRoleWith(t, Config{API: named}, Start{Kind: KindSMS, Token: cred, Server: testRelayURL})
	select {
	case fr := <-r2.frames:
		if fr.Ready != nil {
			t.Fatal("the role signed in to a relay whose certificate does not name the host dialled")
		}
	case <-time.After(3 * time.Second):
	}
	r2.cancel()

	// Vouched for, for this name: signs in.
	r3 := serveRoleWith(t, Config{API: wss}, Start{Kind: KindSMS, Token: cred, Server: testRelayURL})
	if fr := r3.next(t); fr.Ready == nil {
		t.Fatalf("frame = %+v, want ready over a verified certificate", fr)
	}
}

// Pairing: the code is the relay's, shown as it came; the binding is kept
// only for the offer the role made; a binding nobody asked for is ignored.
func TestRelayPairingShowsTheRelaysCode(t *testing.T) {
	f, cred := newRelayFixture(t)
	r := startRelayRole(t, f, cred, KindSMS, nil, nil)
	r.next(t)
	p := f.peer(t)
	f.send(p, &relayproto.Frame{Type: relayproto.TypeBound, ID: "stray", Binding: &relayproto.Binding{ID: "evil", Kind: relayproto.KindSMS}, Token: "tok-evil"})
	r.write(t, ToRole{Offer: &OfferRequest{Seconds: 300, Agent: "assistant"}})
	offer := f.nextFrame(t)
	if offer.Type != relayproto.TypePairOffer || offer.Kind != relayproto.KindSMS || offer.Agent != "assistant" || offer.TTLSeconds != 300 || offer.ID == "" {
		t.Fatalf("offer = %+v", offer)
	}
	exp := time.Now().Add(5 * time.Minute).Unix()
	f.send(p, &relayproto.Frame{Type: relayproto.TypeAck, Ref: offer.ID, PairCode: "ABCD-EFGH-JKM", ExpiresUnix: exp})
	fr := r.next(t)
	if fr.Offer == nil || fr.Offer.Code != "ABCD-EFGH-JKM" || fr.Offer.Until != exp {
		t.Fatalf("offer made = %+v, want the relay's own code", fr)
	}
	f.send(p, &relayproto.Frame{Type: relayproto.TypeBound, ID: offer.ID, Binding: &relayproto.Binding{ID: "b9", Kind: relayproto.KindSMS, Display: "+1555"}, Token: "tok-b9"})
	fr = r.next(t)
	if fr.Bound == nil || fr.Bound.ID != "b9" || fr.Bound.Token != "tok-b9" || fr.Bound.Display != "+1555" {
		t.Fatalf("bound = %+v, want the offer's binding, never the stray one", fr)
	}
}

// A role that has signed in takes a pairing at once: the supervisor may ask
// for one before the role has begun to read what the relay sends, and the
// code, and the pairing made with it, are taken when it does.
func TestRelayPairsFromTheMomentItHasSignedIn(t *testing.T) {
	f, cred := newRelayFixture(t)
	c, err := newRelayClient(KindSMS, f.wsURL(), cred, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.closeAll)
	if _, err := c.connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	made := make(chan OfferMade, 1)
	go func() { made <- c.offer(t.Context(), 300, "assistant") }()
	var asked *relayproto.Frame
	select {
	case asked = <-f.frames:
	case m := <-made:
		t.Fatalf("the offer ended before the relay was asked: %+v", m)
	case <-time.After(5 * time.Second):
		t.Fatal("the relay was not asked for a pairing")
	}

	pr, pw := io.Pipe()
	bound := make(chan *Bound, 1)
	go func() {
		for dec := json.NewDecoder(pr); ; {
			var fr FromRole
			if dec.Decode(&fr) != nil {
				return
			}
			if fr.Bound != nil {
				bound <- fr.Bound
			}
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	listening := make(chan error, 1)
	go func() { listening <- c.listen(ctx, &role{w: NewWriter(pw)}) }()
	p := f.peer(t)
	f.send(p, &relayproto.Frame{Type: relayproto.TypeAck, Ref: asked.ID, PairCode: "ABCD-EFGH-JKM", ExpiresUnix: time.Now().Unix() + 300})
	if m := <-made; m.Error != "" || m.Code != "ABCD-EFGH-JKM" {
		t.Fatalf("offer = %+v, want the relay's code", m)
	}
	f.send(p, &relayproto.Frame{Type: relayproto.TypeBound, ID: asked.ID, Token: "tok-b1", Binding: &relayproto.Binding{ID: "b1", Kind: relayproto.KindSMS}})
	select {
	case b := <-bound:
		if b.ID != "b1" || b.Token != "tok-b1" {
			t.Errorf("bound = %+v", b)
		}
	case <-time.After(5 * time.Second):
		t.Error("the pairing made with the code was not taken")
	}
	cancel()
	if err := <-listening; !errors.Is(err, context.Canceled) {
		t.Errorf("listen = %v, want its stop", err)
	}
	_ = pw.Close()
}

func TestRelayOnlyThePairedBindingBecomesATurn(t *testing.T) {
	f, cred := newRelayFixture(t)
	peer := &Peer{Sender: "b1", Chat: "b1"}
	r := startRelayRole(t, f, cred, KindSMS, &Binding{ID: "b1", Token: "tok-b1"}, peer)
	r.next(t)
	p := f.peer(t)
	f.send(p, &relayproto.Frame{Type: relayproto.TypeInbound, ID: "m0", Binding: &relayproto.Binding{ID: "b2"}, Text: "from another binding", ReceivedUnix: time.Now().Unix()})
	if fr := r.next(t); fr.Dropped == nil || fr.Dropped.Reason != DroppedUnpaired {
		t.Fatalf("another binding's message = %+v, want dropped", fr)
	}
	f.send(p, &relayproto.Frame{Type: relayproto.TypeInbound, ID: "m1", Binding: &relayproto.Binding{ID: "b1"}, Text: "STOP", ReceivedUnix: time.Now().Unix()})
	if fr := r.next(t); fr.Dropped == nil || fr.Dropped.Reason != DroppedCommand {
		t.Fatalf("an opt-out keyword = %+v, want it left to the carrier", fr)
	}
	f.send(p, &relayproto.Frame{Type: relayproto.TypeInbound, ID: "m2", Binding: &relayproto.Binding{ID: "b1"}, Text: "what is on tomorrow?", ReceivedUnix: time.Now().Unix()})
	fr := r.next(t)
	if fr.Inbound == nil || fr.Inbound.Text != "what is on tomorrow?" || fr.Inbound.Chat != "b1" || fr.Inbound.Sender != "b1" || fr.Inbound.ID == 0 {
		t.Fatalf("paired message = %+v", fr)
	}
	f.send(p, &relayproto.Frame{Type: relayproto.TypeInbound, ID: "m3", Binding: &relayproto.Binding{ID: "b1"}, Text: "again", ReceivedUnix: time.Now().Unix()})
	if second := r.next(t); second.Inbound == nil || second.Inbound.ID <= fr.Inbound.ID {
		t.Fatalf("ids = %v then %+v, want them to grow so none is taken as seen", fr.Inbound.ID, second)
	}
}

func TestRelayAKindOtherThanSMSPassesStopAsText(t *testing.T) {
	f, cred := newRelayFixture(t)
	peer := &Peer{Sender: "b1", Chat: "b1"}
	r := startRelayRole(t, f, cred, KindTeams, &Binding{ID: "b1", Token: "tok-b1"}, peer)
	r.next(t)
	f.send(f.peer(t), &relayproto.Frame{Type: relayproto.TypeInbound, ID: "m1", Binding: &relayproto.Binding{ID: "b1"}, Text: "/stop", ReceivedUnix: time.Now().Unix()})
	if fr := r.next(t); fr.Inbound == nil || fr.Inbound.Text != "/stop" {
		t.Fatalf("frame = %+v, want /stop passed on for the supervisor", fr)
	}
}

// Contract 6: a renewal replaces the token for the same binding alone; an
// unbind ends it; a token the relay did not take is reported.
func TestRelayRenewUnbindAndRejection(t *testing.T) {
	f, cred := newRelayFixture(t)
	r := startRelayRole(t, f, cred, KindSMS, &Binding{ID: "b1", Token: "tok-b1"}, &Peer{Sender: "b1", Chat: "b1"})
	r.next(t)
	p := f.peer(t)
	f.send(p, &relayproto.Frame{Type: relayproto.TypeRenew, Binding: &relayproto.Binding{ID: "b2"}, Token: "tok-b2-new"})
	f.send(p, &relayproto.Frame{Type: relayproto.TypeRenew, Binding: &relayproto.Binding{ID: "b1"}, Token: "tok-b1-new"})
	if fr := r.next(t); fr.Renewed == nil || fr.Renewed.ID != "b1" || fr.Renewed.Token != "tok-b1-new" {
		t.Fatalf("renewed = %+v, want the held binding's alone", fr)
	}
	f.send(p, &relayproto.Frame{Type: relayproto.TypeUnbound, Binding: &relayproto.Binding{ID: "b2"}, Reason: "superseded"})
	f.send(p, &relayproto.Frame{Type: relayproto.TypeUnbound, Binding: &relayproto.Binding{ID: "b1"}, Reason: "superseded"})
	if fr := r.next(t); fr.Unbound == nil || fr.Unbound.ID != "b1" {
		t.Fatalf("unbound = %+v, want the held binding's alone", fr)
	}
	// Once unbound the role holds no token: a message for it is dropped.
	f.send(p, &relayproto.Frame{Type: relayproto.TypeInbound, ID: "m", Binding: &relayproto.Binding{ID: "b1"}, Text: "late", ReceivedUnix: time.Now().Unix()})
	if fr := r.next(t); fr.Dropped == nil {
		t.Fatalf("frame = %+v, want a late message dropped", fr)
	}
}

func TestRelayRejectedTokenIsReported(t *testing.T) {
	f, cred := newRelayFixture(t)
	f.rejectAll = true
	r := startRelayRole(t, f, cred, KindSMS, &Binding{ID: "b1", Token: "tok-b1"}, &Peer{Sender: "b1", Chat: "b1"})
	r.next(t)
	fr := r.next(t)
	if fr.Unbound == nil || fr.Unbound.ID != "b1" || !strings.Contains(fr.Unbound.Reason, "expired") {
		t.Fatalf("frame = %+v, want the rejected token reported so the person pairs again", fr)
	}
}

func TestRelaySendsToThePairedBindingAlone(t *testing.T) {
	f, cred := newRelayFixture(t)
	r := startRelayRole(t, f, cred, KindSMS, &Binding{ID: "b1", Token: "tok-b1"}, &Peer{Sender: "b1", Chat: "b1"})
	r.next(t)
	p := f.peer(t)
	r.write(t, ToRole{Reply: &Reply{ID: 1, Chat: "b2", Text: "to someone else"}})
	if fr := r.next(t); fr.Sent == nil || fr.Sent.Error == "" {
		t.Fatalf("a reply to another chat = %+v, want it refused", fr)
	}
	r.write(t, ToRole{Reply: &Reply{ID: 2, Chat: "b1", Text: "**Tomorrow**: nothing"}})
	send := f.nextFrame(t)
	if send.Type != relayproto.TypeSend || send.Binding == nil || send.Binding.ID != "b1" || send.Text != "Tomorrow: nothing" {
		t.Fatalf("send = %+v, want the paired binding and plain text", send)
	}
	f.send(p, &relayproto.Frame{Type: relayproto.TypeAck, Ref: send.ID})
	if fr := r.next(t); fr.Sent == nil || fr.Sent.Error != "" || fr.Sent.Parts != 1 {
		t.Fatalf("sent = %+v", fr)
	}
	r.write(t, ToRole{Reply: &Reply{ID: 3, Chat: "b1", Text: "another"}})
	send = f.nextFrame(t)
	f.send(p, &relayproto.Frame{Type: relayproto.TypeError, Ref: send.ID, Code: relayproto.CodeSendFailed})
	if fr := r.next(t); fr.Sent == nil || !strings.Contains(fr.Sent.Error, "refused") {
		t.Fatalf("sent = %+v, want the failure said", fr)
	}
}

func TestRelayKindsDeclareTheRelaysHostAlone(t *testing.T) {
	for _, name := range []string{KindTeams, KindGoogleChat, KindSMS} {
		k, _ := Lookup(name)
		if !k.Relay || !k.NamesServer || len(k.Hosts) != 0 || !k.TerminalOnly {
			t.Errorf("%s = %+v, want a kind whose one host is the relay's", name, k)
		}
		hosts, err := HostsFor(k, testRelayURL)
		if err != nil || len(hosts) != 1 || hosts[0] != "relay.example.test:443" {
			t.Errorf("%s hosts = %v %v", name, hosts, err)
		}
	}
}

func TestRelayDoesNotLogTheCredential(t *testing.T) {
	f, cred := newRelayFixture(t)
	f.rejectAll = true
	c, err := newRelayClient(KindSMS, "", cred, "")
	if err != nil {
		t.Fatal(err)
	}
	c.setBinding(&Binding{ID: "b1", Token: "tok-secret-b1"})
	msg := c.scrub("dial failed for " + cred + " and " + c.pairing.PrivateKey + " with tok-secret-b1")
	if strings.Contains(msg, c.pairing.PrivateKey) || strings.Contains(msg, "tok-secret-b1") {
		t.Fatalf("scrub = %q", msg)
	}
}
