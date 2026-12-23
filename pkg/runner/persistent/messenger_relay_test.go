package persistent

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/messenger"
)

const (
	relayAccount = "laptop@relay.example.test"
	relayServer  = "https://relay.example.test"
	// a pairing document's stand-in: the role is a fake here.
	relayDoc = `{"version":1,"relay_url":"https://relay.example.test","key_id":"laptop"}`
)

// failingSecrets refuses every write while fail is set.
type failingSecrets struct {
	mu sync.Mutex
	fakeSecrets
	fail bool
}

func (f *failingSecrets) refuse(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = on
}

func (f *failingSecrets) Get(account string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fakeSecrets.Get(account)
}

func (f *failingSecrets) Delete(account string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fakeSecrets.Delete(account)
}

func (f *failingSecrets) Set(account, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("the keychain is locked")
	}
	return f.fakeSecrets.Set(account, value)
}

// withRelay enables the Assistant with an SMS account through a relay added
// and agreed to, paired with a binding when bound says so.
func withRelay(t *testing.T, home string, bound bool) fakeSecrets {
	t.Helper()
	enable(t, home)
	a := assistantAgent(t)
	c, err := LoadConfig(home, a.Name)
	if err != nil {
		t.Fatal(err)
	}
	m := MessengerAccount{Kind: messenger.KindSMS, Account: relayAccount, Name: "device laptop on relay.example.test", Server: relayServer, Set: time.Now().UTC()}
	if _, err := ApplyChange(home, a, &c, Change{SetMessenger: &m, Consent: true}); err != nil {
		t.Fatal(err)
	}
	keys := fakeSecrets{MessengerKeychainAccount(a.Name, messenger.KindSMS): relayDoc}
	if bound {
		c.Messengers[0].Peer = &MessengerPeer{Sender: "b1", Chat: "b1", Paired: time.Now().UTC()}
		keys[MessengerBindingAccount(a.Name, messenger.KindSMS)] = `{"id":"b1","token":"tok-b1"}`
	}
	if err := SaveConfig(home, a.Name, c); err != nil {
		t.Fatal(err)
	}
	return keys
}

func relayToken(keys Secrets) string {
	if b := LoadMessengerBinding(keys, "assistant", messenger.KindSMS); b != nil {
		return b.ID + "/" + b.Token
	}
	return ""
}

func TestRelayRoleStartsWithTheKeptBinding(t *testing.T) {
	home := shortHome(t)
	keys := withRelay(t, home, true)
	st, rs := &starter{}, &roles{account: relayAccount}
	startWithMessengers(t, home, st, rs, keys, nil)
	rs.last(t)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	got := rs.starts[0]
	if got.Binding == nil || got.Binding.ID != "b1" || got.Binding.Token != "tok-b1" || got.Server != relayServer || got.Peer == nil || got.Peer.Sender != "b1" {
		t.Fatalf("start = %+v", got)
	}
}

// Contract 7: the code is the relay's; the supervisor shows what the role
// brings back and never makes one for these kinds.
func TestRelayPairingShowsTheRelaysCodeAndKeepsTheTokenFirst(t *testing.T) {
	home := shortHome(t)
	keys := withRelay(t, home, false)
	st, rs := &starter{}, &roles{account: relayAccount}
	sv := startWithMessengers(t, home, st, rs, keys, nil)
	role := rs.last(t)

	// A binding nobody asked for is refused, and nothing is kept.
	role.frames <- messenger.FromRole{Bound: &messenger.Bound{Binding: messenger.Binding{ID: "evil", Token: "tok-evil"}}}
	eventually(t, "the unasked pairing refused", func() bool { return hasOutcome(t, sv, msgPairingRefused) })
	if relayToken(keys) != "" {
		t.Fatal("a pairing nobody asked for was kept")
	}
	// A code Agentry would have made is no pairing here.
	role.frames <- messenger.FromRole{Pairing: &messenger.Pairing{Chat: "x", Sender: "x", Code: "ABCDEFGH"}}

	got := make(chan PairOffer, 1)
	go func() {
		o, err := sv.PairOffer(t.Context(), messenger.KindSMS)
		if err != nil {
			o.Error = err.Error()
		}
		got <- o
	}()
	eventually(t, "the role asked for an offer", func() bool {
		role.mu.Lock()
		defer role.mu.Unlock()
		for _, g := range role.got {
			if g.Offer != nil && g.Offer.Agent == "assistant" && g.Offer.Seconds == int(PairingValidFor/time.Second) {
				return true
			}
		}
		return false
	})
	until := time.Now().Add(5 * time.Minute).Unix()
	role.frames <- messenger.FromRole{Offer: &messenger.OfferMade{Code: "ABCD-EFGH-JKM", Until: until}}
	select {
	case o := <-got:
		if o.Code != "ABCD-EFGH-JKM" || o.Until != until || o.Error != "" {
			t.Fatalf("offer = %+v, want the relay's code as it came", o)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no offer")
	}
	role.frames <- messenger.FromRole{Bound: &messenger.Bound{Binding: messenger.Binding{ID: "b7", Token: "tok-b7"}, Display: "+1555"}}
	eventually(t, "the person paired", func() bool { c, _ := LoadConfig(home, "assistant"); return c.Messengers[0].Peer != nil })
	c, _ := LoadConfig(home, "assistant")
	if p := c.Messengers[0].Peer; p.Sender != "b7" || p.Chat != "b7" {
		t.Fatalf("peer = %+v", p)
	}
	if relayToken(keys) != "b7/tok-b7" {
		t.Fatalf("kept %q", relayToken(keys))
	}
	if ps := role.paired(); len(ps) == 0 || ps[len(ps)-1].Peer == nil || ps[len(ps)-1].Peer.Sender != "b7" {
		t.Fatalf("the role was told %+v", ps)
	}
	if len(role.replies()) != 0 {
		t.Fatalf("the supervisor answered a pairing the relay already answered: %v", role.replies())
	}
}

func TestRelayPairingWhoseTokenCannotBeKeptPairsNobody(t *testing.T) {
	home := shortHome(t)
	keys := &failingSecrets{fakeSecrets: withRelay(t, home, false)}
	st, rs := &starter{}, &roles{account: relayAccount}
	sv := startWithMessengers(t, home, st, rs, keys, nil)
	role := rs.last(t)
	go func() { _, _ = sv.PairOffer(t.Context(), messenger.KindSMS) }()
	eventually(t, "the offer asked", func() bool { role.mu.Lock(); defer role.mu.Unlock(); return len(role.got) > 0 })
	role.frames <- messenger.FromRole{Offer: &messenger.OfferMade{Code: "ABCD-EFGH-JKM", Until: time.Now().Add(time.Minute).Unix()}}
	time.Sleep(100 * time.Millisecond)
	keys.refuse(true)
	role.frames <- messenger.FromRole{Bound: &messenger.Bound{Binding: messenger.Binding{ID: "b7", Token: "tok-b7"}}}
	eventually(t, "the pairing refused", func() bool { return hasOutcome(t, sv, msgPairingRefused) })
	if c, _ := LoadConfig(home, "assistant"); c.Messengers[0].Peer != nil {
		t.Fatal("a person was paired whose token was not kept")
	}
}

// Contract 6: a renewal replaces the token of the same binding, in one
// write, and a write that fails leaves the token that was there.
func TestRelayRenewalReplacesTheTokenOfTheSameBindingAtomically(t *testing.T) {
	home := shortHome(t)
	keys := &failingSecrets{fakeSecrets: withRelay(t, home, true)}
	st, rs := &starter{}, &roles{account: relayAccount}
	startWithMessengers(t, home, st, rs, keys, nil)
	role := rs.last(t)
	role.frames <- messenger.FromRole{Renewed: &messenger.Renewed{Binding: messenger.Binding{ID: "other", Token: "tok-other"}}}
	role.frames <- messenger.FromRole{Renewed: &messenger.Renewed{Binding: messenger.Binding{ID: "b1", Token: "tok-b1-new"}}}
	eventually(t, "the renewal kept", func() bool { return relayToken(keys) == "b1/tok-b1-new" })
	keys.refuse(true)
	role.frames <- messenger.FromRole{Renewed: &messenger.Renewed{Binding: messenger.Binding{ID: "b1", Token: "tok-b1-newer"}}}
	time.Sleep(200 * time.Millisecond)
	if got := relayToken(keys); got != "b1/tok-b1-new" {
		t.Fatalf("kept %q after a write that failed, want the token that was there", got)
	}
}

func TestRelayUnboundDeletesTheTokenAndThePairing(t *testing.T) {
	for _, reason := range []string{"superseded", "the relay did not take the pairing's token (expired)"} {
		home := shortHome(t)
		keys := withRelay(t, home, true)
		st, rs := &starter{}, &roles{account: relayAccount}
		sv := startWithMessengers(t, home, st, rs, keys, nil)
		role := rs.last(t)
		role.frames <- messenger.FromRole{Unbound: &messenger.Unbound{ID: "other", Reason: reason}}
		role.frames <- messenger.FromRole{Unbound: &messenger.Unbound{ID: "b1", Reason: reason}}
		eventually(t, "the pairing ended", func() bool { c, _ := LoadConfig(home, "assistant"); return c.Messengers[0].Peer == nil })
		if relayToken(keys) != "" {
			t.Fatalf("%s: the token was kept after the relay ended the pairing", reason)
		}
		if ps := role.paired(); len(ps) == 0 || ps[len(ps)-1].Peer != nil {
			t.Fatalf("the role was told %+v, want nobody paired", ps)
		}
		// Once unpaired, a message from the ended binding is no turn.
		role.frames <- messenger.FromRole{Inbound: &messenger.Inbound{Chat: "b1", Sender: "b1", Text: "late"}}
		eventually(t, "the late message refused", func() bool { return hasOutcome(t, sv, msgRefused) })
	}
}

func TestRelayPairingWithoutItsTokenIsEnded(t *testing.T) {
	home := shortHome(t)
	keys := withRelay(t, home, true)
	delete(keys, MessengerBindingAccount("assistant", messenger.KindSMS))
	st, rs := &starter{}, &roles{account: relayAccount}
	startWithMessengers(t, home, st, rs, keys, nil)
	rs.last(t)
	eventually(t, "the pairing without a token ended", func() bool { c, _ := LoadConfig(home, "assistant"); return c.Messengers[0].Peer == nil })
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.starts[0].Peer != nil || rs.starts[0].Binding != nil {
		t.Fatalf("start = %+v", rs.starts[0])
	}
}

func TestRelayConsentNamesThePathAndTheHost(t *testing.T) {
	for _, kind := range []string{messenger.KindTeams, messenger.KindGoogleChat, messenger.KindSMS} {
		k, _ := messenger.Lookup(kind)
		line := messengerLine(k, MessengerAccount{Kind: kind, Name: "device laptop", Server: relayServer})
		for _, want := range []string{"the relay you run, relay.example.test", "no server of SecureAgentry's is on the path", "reaches relay.example.test and nothing else", "the agent is never given it"} {
			if !strings.Contains(line, want) {
				t.Errorf("%s: the sentence lacks %q:\n%s", kind, want, line)
			}
		}
	}
}

func TestRelayConsentSaysWhoCanWriteAsYou(t *testing.T) {
	for _, kind := range []string{messenger.KindTeams, messenger.KindGoogleChat, messenger.KindSMS} {
		k, _ := messenger.Lookup(kind)
		line := messengerLine(k, MessengerAccount{Kind: kind, Name: "device laptop", Server: relayServer})
		for _, want := range []string{"can also send the agent messages as if they were you", "holds its key", "Text only"} {
			if !strings.Contains(line, want) {
				t.Errorf("%s: the sentence lacks %q:\n%s", kind, want, line)
			}
		}
		if strings.Contains(line, "Files go both ways") {
			t.Errorf("%s: the sentence promises files, which the relay does not carry", kind)
		}
	}
	k, _ := messenger.Lookup(messenger.KindGoogleChatPubSub)
	line := messengerLine(k, MessengerAccount{Kind: k.Name, Name: "chat-app@x"})
	for _, want := range []string{"may publish to the Pub/Sub topic", "as if they were you", "Text only"} {
		if !strings.Contains(line, want) {
			t.Errorf("pubsub: the sentence lacks %q:\n%s", want, line)
		}
	}
}

// What the relay writes about a pairing's end reaches the terminal as a
// notice, so the supervisor cleans it again whatever the role sent.
func TestRelayUnboundReasonIsCleanedBeforeItIsShown(t *testing.T) {
	home := shortHome(t)
	keys := withRelay(t, home, true)
	st, rs := &starter{}, &roles{account: relayAccount}
	sv := startWithMessengers(t, home, st, rs, keys, nil)
	role := rs.last(t)
	ch, cancel := sv.Subscribe()
	defer cancel()
	role.frames <- messenger.FromRole{Unbound: &messenger.Unbound{ID: "b1", Reason: "bad\x1b[31m\u202e reason" + strings.Repeat("y", 3000)}}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if strings.Contains(ev.Text, "pairing ended") {
				if strings.ContainsAny(ev.Text, "\x1b\u202e") || len(ev.Text) > 600 {
					t.Fatalf("the notice carries the relay's text uncleaned or unbounded: %q", ev.Text)
				}
				return
			}
		case <-deadline:
			t.Fatal("no notice that the pairing ended")
		}
	}
}

func TestRelayCodeFromTheRoleIsCheckedAgain(t *testing.T) {
	home := shortHome(t)
	keys := withRelay(t, home, false)
	st, rs := &starter{}, &roles{account: relayAccount}
	sv := startWithMessengers(t, home, st, rs, keys, nil)
	role := rs.last(t)
	got := make(chan PairOffer, 1)
	go func() {
		o, err := sv.PairOffer(t.Context(), messenger.KindSMS)
		if err != nil {
			o.Error = err.Error()
		}
		got <- o
	}()
	eventually(t, "the role asked for an offer", func() bool { role.mu.Lock(); defer role.mu.Unlock(); return len(role.got) > 0 })
	role.frames <- messenger.FromRole{Offer: &messenger.OfferMade{Code: "\x1b[2JABCD", Until: time.Now().Add(1000 * time.Hour).Unix()}}
	select {
	case o := <-got:
		if o.Code != "" || o.Error == "" || strings.Contains(o.Error, "\x1b") {
			t.Fatalf("offer = %+v, want a code that is not the protocol's refused", o)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
}
