package messenger

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/messenger/relayproto"
)

// Whatever the relay writes reaches the person's terminal, so it is checked
// and cleaned before it leaves the role.
func TestRelayCodeIsCheckedBeforeItIsShown(t *testing.T) {
	good := "ABCD-EFGH-JKM"
	for name, code := range map[string]string{
		"an escape sequence": "\x1b[31mABCDEFGHJKM",
		"a bidi override":    "ABCD\u202eEFGH-JKM",
		"the wrong length":   "ABCD-EFGH",
		"a letter not in it": "ABCD-EFGH-JKO",
		"a long line":        strings.Repeat("A", 500),
	} {
		f, cred := newRelayFixture(t)
		r := startRelayRole(t, f, cred, KindSMS, nil, nil)
		r.next(t)
		p := f.peer(t)
		r.write(t, ToRole{Offer: &OfferRequest{Seconds: 300, Agent: "assistant"}})
		offer := f.nextFrame(t)
		f.send(p, &relayproto.Frame{Type: relayproto.TypeAck, Ref: offer.ID, PairCode: code, ExpiresUnix: time.Now().Add(time.Minute).Unix()})
		fr := r.next(t)
		if fr.Offer == nil || fr.Offer.Code != "" || fr.Offer.Error == "" {
			t.Fatalf("%s: offer made = %+v, want a refusal and no code shown", name, fr.Offer)
		}
		if strings.ContainsAny(fr.Offer.Error, "\x1b\n\u202e") {
			t.Fatalf("%s: the refusal carries the relay's text: %q", name, fr.Offer.Error)
		}
	}
	f, cred := newRelayFixture(t)
	r := startRelayRole(t, f, cred, KindSMS, nil, nil)
	r.next(t)
	p := f.peer(t)
	r.write(t, ToRole{Offer: &OfferRequest{Seconds: 300, Agent: "assistant"}})
	offer := f.nextFrame(t)
	f.send(p, &relayproto.Frame{Type: relayproto.TypeAck, Ref: offer.ID, PairCode: good, ExpiresUnix: time.Now().Add(time.Minute).Unix()})
	if fr := r.next(t); fr.Offer == nil || fr.Offer.Code != good {
		t.Fatalf("offer made = %+v, want the relay's code as it came", fr.Offer)
	}
}

func TestRelayOfferEndsWithinTheTimeAsked(t *testing.T) {
	for name, until := range map[string]int64{"in the past": 1, "far away": time.Now().Add(1000 * time.Hour).Unix(), "none": 0} {
		f, cred := newRelayFixture(t)
		r := startRelayRole(t, f, cred, KindSMS, nil, nil)
		r.next(t)
		p := f.peer(t)
		r.write(t, ToRole{Offer: &OfferRequest{Seconds: 300, Agent: "assistant"}})
		offer := f.nextFrame(t)
		f.send(p, &relayproto.Frame{Type: relayproto.TypeAck, Ref: offer.ID, PairCode: "ABCD-EFGH-JKM", ExpiresUnix: until})
		fr := r.next(t)
		if fr.Offer == nil || fr.Offer.Code == "" {
			t.Fatalf("%s: %+v", name, fr.Offer)
		}
		now := time.Now().Unix()
		if fr.Offer.Until < now || fr.Offer.Until > now+relayproto.MaxOfferSeconds+60 {
			t.Fatalf("%s: the offer ends at %d (now %d), want it within the 600 seconds the protocol allows", name, fr.Offer.Until, now)
		}
	}
}

func TestRelayReasonsAreBoundedAndCleaned(t *testing.T) {
	dirty := "\x1b]0;title\x07" + "bad\u202e\nreason" + strings.Repeat("x", 5000)
	check := func(what, s string) {
		t.Helper()
		if len(s) > 400 || strings.ContainsAny(s, "\x1b\x07\u202e\n") {
			t.Fatalf("%s carries the relay's text uncleaned or unbounded: %q", what, s)
		}
	}
	// A token the relay rejects.
	f, cred := newRelayFixture(t)
	f.rejectAll, f.rejectReason = true, dirty
	r := startRelayRole(t, f, cred, KindSMS, &Binding{ID: "b1", Token: "tok-b1"}, &Peer{Sender: "b1", Chat: "b1"})
	r.next(t)
	fr := r.next(t)
	if fr.Unbound == nil {
		t.Fatalf("frame = %+v", fr)
	}
	check("a rejected token's reason", fr.Unbound.Reason)
	// A pairing the relay ends.
	f2, cred2 := newRelayFixture(t)
	r2 := startRelayRole(t, f2, cred2, KindSMS, &Binding{ID: "b1", Token: "tok-b1"}, &Peer{Sender: "b1", Chat: "b1"})
	r2.next(t)
	f2.send(f2.peer(t), &relayproto.Frame{Type: relayproto.TypeUnbound, Binding: &relayproto.Binding{ID: "b1"}, Reason: dirty})
	fr = r2.next(t)
	if fr.Unbound == nil {
		t.Fatalf("frame = %+v", fr)
	}
	check("an unbound's reason", fr.Unbound.Reason)
}

func TestRelayKeyIDIsAPlainName(t *testing.T) {
	_, cred := newRelayFixture(t)
	var p map[string]any
	_ = json.Unmarshal([]byte(cred), &p)
	for _, id := range []string{"lap\x1btop", "lap\u202etop", "lap top", strings.Repeat("k", 300)} {
		p["key_id"] = id
		b, _ := json.Marshal(p)
		if err := CheckCredentialShape(KindSMS, string(b)); err == nil {
			t.Errorf("key id %q was taken", id)
		}
	}
}

func TestRelayAddressMustBeAPublicName(t *testing.T) {
	_, cred := newRelayFixture(t)
	for _, addr := range []string{"https://localhost", "https://100.100.100.200", "https://[::1]", "https://169.254.169.254", "https://relay.localhost", "https://relay.internal"} {
		doc := strings.Replace(cred, testRelayURL, addr, 1)
		if err := CheckCredentialShape(KindSMS, doc); err == nil {
			t.Errorf("a relay at %s was taken", addr)
		}
	}
	// http:// is refused even where the address is this computer's own.
	for _, addr := range []string{"http://127.0.0.1:8443", "http://localhost", "http://relay.example.test"} {
		if err := CheckCredentialShape(KindSMS, strings.Replace(cred, testRelayURL, addr, 1)); err == nil {
			t.Errorf("a relay at %s was taken", addr)
		}
	}
}

// The relay's own address is dialled on the host with the public-address
// guard of every other call: a name that resolves to this computer, or to a
// cloud's metadata address, is refused at the connection.
func TestRelayDialRefusesANonPublicAddress(t *testing.T) {
	_, cred := newRelayFixture(t)
	c, err := newRelayClient(KindSMS, "", strings.Replace(cred, testRelayURL, "https://example.test", 1), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"wss://127.0.0.1:1/v1/device", "wss://100.100.100.200:1/v1/device", "wss://169.254.169.254:1/v1/device", "wss://[::1]:1/v1/device"} {
		c.dialURL = addr
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, err := c.handshake(ctx)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "not a public address") {
			t.Errorf("%s: %v, want a refusal at the connection", addr, err)
		}
	}
}

// A relay that keeps the sign-in open by pinging forever is given up on.
func TestRelayHandshakeIsBoundedAsAWhole(t *testing.T) {
	old := relayHandshake
	relayHandshake = 700 * time.Millisecond
	t.Cleanup(func() { relayHandshake = old })
	f, cred := newRelayFixture(t)
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := acceptWS(t, w, r)
		if p == nil {
			return
		}
		for i := 0; i < 100; i++ {
			p.frame(wsPing, nil)
			time.Sleep(100 * time.Millisecond)
		}
	})
	start := time.Now()
	_, err := Check(context.Background(), Credential{Kind: KindSMS, Token: cred, Server: testRelayURL}, f.wsURL())
	if err == nil {
		t.Fatal("the sign-in took a relay that never answered")
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("the sign-in took %v, want it bounded as a whole", took)
	}
}

// A relay that accepts the sign-in and then drops the connection is not
// asked again at once: the wait grows until a connection has held.
func TestRelayThatAcceptsAndDropsIsBackedOffFrom(t *testing.T) {
	f, cred := newRelayFixture(t)
	f.script = nil
	r := startRelayRole(t, f, cred, KindSMS, nil, nil)
	r.next(t)
	deadline := time.Now().Add(4500 * time.Millisecond)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		peers := append([]*wsPeer(nil), f.peers...)
		f.mu.Unlock()
		for _, p := range peers {
			p.closeWith(1001)
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.mu.Lock()
	n := len(f.hellos)
	f.mu.Unlock()
	if n > 4 {
		t.Fatalf("the role signed in %d times in 4.5 seconds to a relay that dropped it each time, want the wait to grow (1s, 2s, 4s)", n)
	}
}

func TestRelayCheckedWelcomeNamesThisDevice(t *testing.T) {
	f, cred := newRelayFixture(t)
	f.welcomeDevice = "key:someone-else"
	_, err := Check(context.Background(), Credential{Kind: KindSMS, Token: cred, Server: testRelayURL}, f.wsURL())
	if err == nil || !strings.Contains(err.Error(), "another device") {
		t.Fatalf("Check = %v, want a welcome that names another device refused", err)
	}
}

func TestRelayServerMustBeThePairingsOwnAddress(t *testing.T) {
	f, cred := newRelayFixture(t)
	r := serveRoleWith(t, Config{API: f.wsURL()}, Start{Kind: KindSMS, Token: cred, Server: "https://another.example.test"})
	select {
	case err := <-r.done:
		if err == nil || !strings.Contains(err.Error(), "pairing document") {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the role served a relay other than the pairing's")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hellos) != 0 {
		t.Fatal("the role dialled before it checked the address")
	}
}

func TestRelayBoundOfAnotherKindIsIgnored(t *testing.T) {
	f, cred := newRelayFixture(t)
	r := startRelayRole(t, f, cred, KindSMS, nil, nil)
	r.next(t)
	p := f.peer(t)
	r.write(t, ToRole{Offer: &OfferRequest{Seconds: 300, Agent: "assistant"}})
	offer := f.nextFrame(t)
	f.send(p, &relayproto.Frame{Type: relayproto.TypeAck, Ref: offer.ID, PairCode: "ABCD-EFGH-JKM", ExpiresUnix: time.Now().Add(time.Minute).Unix()})
	r.next(t)
	f.send(p, &relayproto.Frame{Type: relayproto.TypeBound, ID: offer.ID, Binding: &relayproto.Binding{ID: "b9", Kind: relayproto.KindTeams}, Token: "tok-b9"})
	r.quiet(t, 500*time.Millisecond, "a pairing of another kind")
	f.send(p, &relayproto.Frame{Type: relayproto.TypeBound, ID: offer.ID, Binding: &relayproto.Binding{ID: "b9", Kind: relayproto.KindSMS}, Token: "tok-b9"})
	if fr := r.next(t); fr.Bound == nil || fr.Bound.ID != "b9" {
		t.Fatalf("frame = %+v, want the pairing of the kind the offer was for", fr)
	}
}

// A message from a sender other than the paired one is no pairing code: the
// relay judges who may pair, so the role never passes one on.
func TestRelayMessageFromAnotherSenderIsNeverACode(t *testing.T) {
	f, cred := newRelayFixture(t)
	// The role holds the binding b1 but was told the person is b2.
	r := startRelayRole(t, f, cred, KindSMS, &Binding{ID: "b1", Token: "tok-b1"}, &Peer{Sender: "b2", Chat: "b2"})
	r.next(t)
	f.send(f.peer(t), &relayproto.Frame{Type: relayproto.TypeInbound, ID: "m", Binding: &relayproto.Binding{ID: "b1"}, Text: "ABCD EFGH", ReceivedUnix: time.Now().Unix()})
	fr := r.next(t)
	if fr.Pairing != nil {
		t.Fatalf("a relay's message was passed on as a pairing code: %+v", fr.Pairing)
	}
	if fr.Dropped == nil || fr.Dropped.Reason != DroppedUnpaired {
		t.Fatalf("frame = %+v, want it dropped as unpaired", fr)
	}
}

func TestRelayUnbindTellsTheRelayAndIsNotHeldUpByIt(t *testing.T) {
	f, cred := newRelayFixture(t)
	go func() {
		// The relay answers an unbind with an ack.
		for fr := range f.frames {
			if fr.Type == relayproto.TypeUnbind {
				f.mu.Lock()
				p := f.peers[len(f.peers)-1]
				f.mu.Unlock()
				f.send(p, &relayproto.Frame{Type: relayproto.TypeAck, Ref: fr.ID})
			}
		}
	}()
	err := Unbind(context.Background(), Credential{Kind: KindSMS, Token: cred, Server: testRelayURL}, Binding{ID: "b1", Token: "tok-b1"}, f.wsURL())
	if err != nil {
		t.Fatalf("Unbind = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.auths) != 1 || len(f.auths[0].Bindings) != 1 || f.auths[0].Bindings[0] != "tok-b1" {
		t.Fatalf("the relay was not shown the pairing it was asked to end: %+v", f.auths)
	}
	// A relay that cannot be reached is an error the caller reports.
	if err := Unbind(context.Background(), Credential{Kind: KindSMS, Token: cred, Server: testRelayURL}, Binding{ID: "b1", Token: "tok-b1"}, "ws://127.0.0.1:1"); err == nil {
		t.Fatal("an unreachable relay was reported as told")
	}
}
