package persistent

// messenger_send: the agent writes first to the person paired on one of its
// messengers. The tool names a messenger and never a recipient: the chat is
// the one the person's pairing recorded, read here again whatever the call
// says, and a call that names anything else is refused. A message goes out
// through the same masking, splitting and hourly bound as an answer does.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/applink"
	"github.com/blaktron/agentry-cli/runnerimage/messenger"
)

// messengerSendWait is how long messenger_send waits for the role to report
// that the service took the message.
var messengerSendWait = 30 * time.Second

// answerMessengerSend answers a messenger_send call.
func (s *Supervisor) answerMessengerSend(ctx context.Context, cfg Config, raw json.RawMessage) applink.Answer {
	fail := func(format string, args ...any) applink.Answer {
		return applink.Answer{Text: "not sent: " + fmt.Sprintf(format, args...), IsError: true}
	}
	var args struct {
		Text      string `json:"text"`
		Messenger string `json:"messenger"`
		File      string `json:"file"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(bytes.TrimSpace(raw)) == 0 || dec.Decode(&args) != nil || dec.More() {
		return fail("%s takes a text, a messenger's name and a file of your share folder, and nothing else: it writes to the person who paired you, never to an address", applink.MessengerSend)
	}
	text := strings.TrimSpace(args.Text)
	switch {
	case text == "":
		return fail("%s needs a text", applink.MessengerSend)
	case len(text) > applink.MessengerSendMax:
		return fail("the message is %d bytes, more than %d", len(text), applink.MessengerSendMax)
	}
	s.mu.Lock()
	stopped, turnNo := s.stopped, s.usage.UserTurns
	s.mu.Unlock()
	if stopped {
		return fail("the agent is stopping")
	}
	hub := s.hub()
	if hub == nil {
		return fail("none of your messengers is running")
	}
	kind, why := s.messengerToWrite(hub, cfg, strings.ToLower(strings.TrimSpace(args.Messenger)))
	if why != "" {
		return fail("%s", why)
	}
	r := hub.role(kind)
	peer := s.pairedPeer(kind)
	hub.mu.Lock()
	answering := hub.turn == kind
	if hub.sendsTurn != turnNo {
		hub.sendsTurn, hub.sends = turnNo, 0
	}
	n := hub.sends
	if !answering && n < applink.MessengerSendPerTurn {
		hub.sends++
	}
	hub.mu.Unlock()
	title := r.kind.Title
	withFile := strings.TrimSpace(args.File) != ""
	switch {
	case peer == nil:
		return fail("nobody is paired on %s yet: the person pairs it in Agentry (agentry agent messenger pair)", title)
	case answering && !withFile:
		return fail("this turn answers a message the person sent on %s, and your answer is sent back there already", title)
	case n >= applink.MessengerSendPerTurn:
		return fail("a turn sends at most %d messages", applink.MessengerSendPerTurn)
	}
	var file *outgoingFile
	if withFile {
		var why string
		if file, why = s.shareFileToSend(ctx, args.File, r.kind.MaxFileOut); why != "" {
			return fail("%s", why)
		}
	}
	d := s.deliverWith(r, peer.Chat, text, applink.MessengerSend, file)
	if d.refused != "" && file != nil {
		_ = file.f.Close()
	}
	if d.refused != "" {
		if !d.clears.IsZero() {
			return fail("%s allows %d messages an hour and this hour's are used: room comes at %s (in %s)", title, MaxMessengerSentAnHour,
				d.clears.Local().Format("15:04"), time.Until(d.clears).Round(time.Minute))
		}
		return fail("%s: %s", title, d.refused)
	}
	select {
	case sent := <-d.done:
		if sent.Error != "" {
			return fail("%s refused it: %s", title, cutText(sent.Error, maxMessengerReason))
		}
		return applink.Answer{Text: "Sent to the person on " + title + "."}
	case <-time.After(messengerSendWait):
		return applink.Answer{Text: "Handed to " + title + "; its delivery was not confirmed yet."}
	case <-ctx.Done():
		return applink.Answer{Text: "Handed to " + title + "; its delivery was not confirmed."}
	}
}

// messengerToWrite is the messenger a call writes on: the one it names, or
// the one the person wrote from last, or the first set up that is running.
// It is a messenger that runs now, or why none does.
func (s *Supervisor) messengerToWrite(hub *messengerHub, cfg Config, named string) (string, string) {
	if len(cfg.Messengers) == 0 {
		return "", "you have no messenger set up"
	}
	if named != "" {
		if _, ok := messenger.Lookup(named); !ok || findMessenger(cfg.Messengers, named) < 0 {
			return "", fmt.Sprintf("%q is not one of your messengers (%s)", named, strings.Join(messengerKinds(cfg), ", "))
		}
		return s.runningMessenger(hub, cfg, named)
	}
	hub.mu.Lock()
	last := hub.last
	hub.mu.Unlock()
	if last != "" && findMessenger(cfg.Messengers, last) >= 0 {
		if kind, why := s.runningMessenger(hub, cfg, last); why == "" {
			return kind, ""
		}
	}
	var reasons []string
	for _, m := range cfg.Messengers {
		kind, why := s.runningMessenger(hub, cfg, m.Kind)
		if why == "" {
			return kind, ""
		}
		reasons = append(reasons, why)
	}
	return "", strings.Join(reasons, "; ")
}

// runningMessenger says kind's role runs and is connected, or why not.
func (s *Supervisor) runningMessenger(hub *messengerHub, cfg Config, kind string) (string, string) {
	title := kind
	if k, ok := messenger.Lookup(kind); ok {
		title = k.Title
	}
	r := hub.role(kind)
	if r == nil {
		if _, refused := s.messengerWanted(cfg); refused[kind] != "" {
			return "", title + " is not running: " + refused[kind]
		}
		return "", title + " is switched off"
	}
	if conn, _ := r.current(); conn == nil {
		r.mu.Lock()
		state := r.state
		r.mu.Unlock()
		return "", title + " is not connected: " + cutText(state, maxMessengerReason)
	}
	return kind, ""
}

// messengerKinds are the kinds of the agent's messengers.
func messengerKinds(cfg Config) []string {
	out := make([]string, 0, len(cfg.Messengers))
	for _, m := range cfg.Messengers {
		out = append(out, m.Kind)
	}
	return out
}
