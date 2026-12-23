package persistent

// The messengers that reach the agent through a relay the person runs
// (Teams, Google Chat through a relay, SMS). The relay, not Agentry, makes
// the pairing code and judges who sends it; the supervisor asks the role to
// open an offer, shows the code the relay made, and keeps the binding token
// the relay gives when the person sends it, in the keychain beside the
// pairing document. The paired person is the binding's id, as sender and as
// chat. A token is replaced only by a renewal of the same binding, in one
// write, and deleted when the relay ends the binding or does not take it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/blaktron/agentry-cli/pkg/termtext"
	"github.com/blaktron/agentry-cli/runnerimage/messenger"
)

// MessengerBindingAccount is the keychain account a relay messenger's
// binding token is kept under, apart from the pairing document's.
func MessengerBindingAccount(agent, kind string) string {
	return "messenger:" + agent + ":" + kind + ":binding"
}

// LoadMessengerBinding is the binding kept for the agent's kind, or nil.
func LoadMessengerBinding(keys Secrets, agent, kind string) *messenger.Binding {
	v, err := keys.Get(MessengerBindingAccount(agent, kind))
	if err != nil || v == "" {
		return nil
	}
	var b messenger.Binding
	if json.Unmarshal([]byte(v), &b) != nil || b.ID == "" || b.Token == "" {
		return nil
	}
	return &b
}

// saveBinding keeps b as the binding for the agent's kind, in one write: a
// write that fails leaves the token that was there.
func saveBinding(keys Secrets, agent, kind string, b messenger.Binding) error {
	v, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return keys.Set(MessengerBindingAccount(agent, kind), string(v))
}

// offerWait is how long a pairing offer may take to be answered.
const offerWait = 30 * time.Second

// PairOffer is a relay's pairing code, in the form to show, and when it
// ends.
type PairOffer struct {
	Code  string `json:"code,omitempty"`
	Until int64  `json:"until,omitempty"`
	Error string `json:"error,omitempty"`
}

// PairOfferRequest asks a running agent's messenger of a relay kind for a
// pairing code.
type PairOfferRequest struct {
	Kind string `json:"kind"`
}

func (s *Supervisor) keys() Secrets {
	if s.opts.Secrets != nil {
		return s.opts.Secrets
	}
	return KeychainSecrets{}
}

// PairOffer asks the role of kind, which must run and be connected to its
// relay, to open a pairing, and answers the code the relay made.
func (s *Supervisor) PairOffer(ctx context.Context, kind string) (PairOffer, error) {
	hub := s.hub()
	if hub == nil {
		return PairOffer{}, errors.New("the agent runs no messenger")
	}
	hub.mu.Lock()
	r := hub.roles[kind]
	hub.mu.Unlock()
	if r == nil || !r.kind.Relay {
		return PairOffer{}, fmt.Errorf("the agent has no %s messenger running that pairs through a relay", kind)
	}
	conn, _ := r.current()
	if conn == nil {
		return PairOffer{}, errors.New("the messenger is not connected to its relay yet: " + r.stateText())
	}
	ch := make(chan messenger.OfferMade, 1)
	r.mu.Lock()
	if r.offerCh != nil {
		r.mu.Unlock()
		return PairOffer{}, errors.New("a pairing is being opened already")
	}
	r.offerCh = ch
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.offerCh = nil
		r.mu.Unlock()
	}()
	secs := int(PairingValidFor / time.Second)
	if err := conn.Send(messenger.ToRole{Offer: &messenger.OfferRequest{Seconds: secs, Agent: s.opts.Agent.Name}}); err != nil {
		return PairOffer{}, err
	}
	select {
	case m := <-ch:
		if m.Error != "" || m.Code == "" {
			return PairOffer{}, errors.New(m.Error)
		}
		// The role checked the code and the time; they are checked again
		// here, since they reach the person's terminal.
		code, ok := messenger.CleanRelayCode(m.Code)
		if !ok {
			return PairOffer{}, errors.New("the relay's answer carried a code that is not a pairing code, so it is not shown")
		}
		now := s.now()
		until := time.Unix(m.Until, 0)
		if m.Until == 0 || until.Before(now) || until.After(now.Add(PairingValidFor+time.Minute)) {
			until = now.Add(PairingValidFor)
		}
		r.mu.Lock()
		r.offerUntil = until
		r.mu.Unlock()
		return PairOffer{Code: code, Until: until.Unix()}, nil
	case <-time.After(offerWait):
		return PairOffer{}, errors.New("the relay did not answer the offer")
	case <-ctx.Done():
		return PairOffer{}, ctx.Err()
	}
}

func (r *messengerRole) stateText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// relayOffer hands the relay's answer to the offer that waits for it.
func (s *Supervisor) relayOffer(r *messengerRole, m messenger.OfferMade) {
	r.mu.Lock()
	ch := r.offerCh
	r.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- m:
	default:
	}
}

// relayBound takes the pairing the relay made for the offer open now: the
// token is kept first, and only then is the person recorded as paired, so a
// pairing whose token could not be kept never reaches the agent.
func (s *Supervisor) relayBound(r *messengerRole, b messenger.Bound) {
	kind := r.kind.Name
	now := s.now()
	r.mu.Lock()
	open := !r.offerUntil.IsZero() && now.Before(r.offerUntil.Add(time.Minute))
	r.offerUntil = time.Time{}
	r.mu.Unlock()
	if !open || b.ID == "" || b.Token == "" {
		s.logMessenger(messengerRecord{Messenger: kind, Direction: dirIn, Outcome: msgPairingRefused})
		return
	}
	if err := saveBinding(s.keys(), s.opts.Agent.Name, kind, b.Binding); err != nil {
		s.logMessenger(messengerRecord{Messenger: kind, Direction: dirIn, Outcome: msgPairingRefused, Reason: "the pairing's token could not be kept"})
		return
	}
	var peer *MessengerPeer
	err := s.updateConfig(func(c *Config) error {
		i := findMessenger(c.Messengers, kind)
		if i < 0 {
			return errPairingRefused
		}
		peer = &MessengerPeer{Sender: b.ID, Chat: b.ID, Paired: now.UTC()}
		c.Messengers[i].Peer, c.Messengers[i].Pairing = peer, nil
		return nil
	})
	if err != nil {
		_ = s.keys().Delete(MessengerBindingAccount(s.opts.Agent.Name, kind))
		s.logMessenger(messengerRecord{Messenger: kind, Direction: dirIn, Outcome: msgPairingRefused})
		return
	}
	s.logMessenger(messengerRecord{Messenger: kind, Direction: dirIn, Outcome: msgPaired})
	s.tellPeer(r, peerOf(peer))
	s.notice("Paired your " + r.kind.Title + " account through your relay: its messages reach the agent from now on")
}

// relayRenewed replaces the stored token with the relay's renewal of the
// same binding, and with nothing else.
func (s *Supervisor) relayRenewed(r *messengerRole, b messenger.Renewed) {
	kind := r.kind.Name
	cur := LoadMessengerBinding(s.keys(), s.opts.Agent.Name, kind)
	peer := s.pairedPeer(kind)
	if cur == nil || peer == nil || cur.ID != b.ID || peer.Sender != b.ID || b.Token == "" {
		return
	}
	if err := saveBinding(s.keys(), s.opts.Agent.Name, kind, b.Binding); err != nil {
		s.logMessenger(messengerRecord{Messenger: kind, Direction: dirNone, Outcome: msgRefused, Reason: "a renewed pairing token could not be kept"})
	}
}

// relayUnbound ends the pairing the relay ended, or did not take: its token
// is deleted and the person is no longer paired, so they pair again.
func (s *Supervisor) relayUnbound(r *messengerRole, u messenger.Unbound) {
	kind := r.kind.Name
	cur := LoadMessengerBinding(s.keys(), s.opts.Agent.Name, kind)
	peer := s.pairedPeer(kind)
	if (cur == nil || cur.ID != u.ID) && (peer == nil || peer.Sender != u.ID) {
		return
	}
	_ = s.keys().Delete(MessengerBindingAccount(s.opts.Agent.Name, kind))
	_ = s.updateConfig(func(c *Config) error {
		if i := findMessenger(c.Messengers, kind); i >= 0 {
			c.Messengers[i].Peer = nil
		}
		return nil
	})
	s.tellPeer(r, nil)
	s.logMessenger(messengerRecord{Messenger: kind, Direction: dirNone, Outcome: msgStopped, Reason: "the pairing ended"})
	why := ""
	if u.Reason != "" {
		why = " (" + cleanNoticeText(u.Reason, 200) + ")"
	}
	s.notice("Your " + r.kind.Title + " pairing ended" + why + ": pair it again (agentry agent messenger pair " + s.opts.Agent.Name + " " + kind + ")")
}

// cleanNoticeText is text a service wrote, fit for a notice shown on a
// terminal: no control or format character and no line break, cut at max
// characters.
func cleanNoticeText(s string, max int) string {
	s = strings.ReplaceAll(termtext.Safe(strings.ToValidUTF8(s, "?")), "\n", " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}
