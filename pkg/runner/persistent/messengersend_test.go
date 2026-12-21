package persistent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage/applink"
	"github.com/blaktron/agentry-cli/runnerimage/messenger"
)

// reporting makes a fake role report on every reply it is given, as the
// service taking the message: with errText when that is set.
func reporting(t *testing.T, role *fakeRole, errText string) {
	t.Helper()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	var mu sync.Mutex
	done := map[uint64]bool{}
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
			for _, r := range role.replies() {
				mu.Lock()
				seen := done[r.ID]
				done[r.ID] = true
				mu.Unlock()
				if seen {
					continue
				}
				s := &messenger.Sent{ID: r.ID, Parts: 1, Error: errText}
				select {
				case role.frames <- messenger.FromRole{Sent: s}:
				case <-stop:
					return
				}
			}
		}
	}()
}

// sendTool calls messenger_send as the agent's harness would.
func sendTool(t *testing.T, sv *Supervisor, args string) applink.Answer {
	t.Helper()
	return sv.answerAppLink(context.Background(), applink.Request{Tool: applink.MessengerSend, Arguments: json.RawMessage(args)})
}

// connectedTelegram starts the Assistant with a paired Telegram account and
// waits until its role is connected.
func connectedTelegram(t *testing.T, paired bool, pol *policy.Policy) (*Supervisor, *fakeRole, *messengerRole) {
	t.Helper()
	home := shortHome(t)
	keys := withTelegram(t, home, paired)
	st, rs := &starter{}, &roles{}
	sv := startWithMessengers(t, home, st, rs, keys, pol)
	role := rs.last(t)
	var r *messengerRole
	eventually(t, "connected", func() bool {
		hub := sv.hub()
		if hub == nil {
			return false
		}
		r = hub.role(messenger.KindTelegram)
		if r == nil {
			return false
		}
		c, _ := r.current()
		return c != nil
	})
	return sv, role, r
}

func TestMessengerSendNamesNoRecipientAndReachesOnlyThePairedPerson(t *testing.T) {
	sv, role, _ := connectedTelegram(t, true, nil)
	reporting(t, role, "")
	for _, args := range []string{
		`{"text":"hi","chat":"999"}`, `{"text":"hi","to":"999"}`, `{"text":"hi","recipient":"@someone"}`,
		`{"text":"hi","messenger":"telegram","chat_id":"999"}`, `{"text":"hi"} {"text":"again"}`, ``, `not json`,
	} {
		if a := sendTool(t, sv, args); !a.IsError {
			t.Errorf("%s: answered %q", args, a.Text)
		}
	}
	if n := len(role.replies()); n != 0 {
		t.Fatalf("a refused call sent %d messages", n)
	}
	a := sendTool(t, sv, `{"text":"the morning brief"}`)
	if a.IsError || !strings.Contains(a.Text, "Sent to the person on Telegram") {
		t.Fatalf("answer = %+v", a)
	}
	got := role.replies()
	if len(got) != 1 || got[0].Chat != you || got[0].Text != "the morning brief" {
		t.Fatalf("replies = %+v", got)
	}
}

func TestMessengerSendIsARefusedWhereNobodyIsPaired(t *testing.T) {
	sv, role, _ := connectedTelegram(t, false, nil)
	a := sendTool(t, sv, `{"text":"hi"}`)
	if !a.IsError || !strings.Contains(a.Text, "nobody is paired") {
		t.Fatalf("answer = %+v", a)
	}
	if n := len(role.replies()); n != 0 {
		t.Fatalf("sent %d messages to nobody", n)
	}
}

func TestMessengerSendNamesAMessengerTheAgentHas(t *testing.T) {
	sv, role, _ := connectedTelegram(t, true, nil)
	reporting(t, role, "")
	if a := sendTool(t, sv, `{"text":"hi","messenger":"discord"}`); !a.IsError || !strings.Contains(a.Text, "not one of your messengers (telegram)") {
		t.Fatalf("answer = %+v", a)
	}
	if a := sendTool(t, sv, `{"text":"hi","messenger":" Telegram "}`); a.IsError {
		t.Fatalf("answer = %+v", a)
	}
}

func TestMessengerSendIsRefusedWhereThePolicyForbidsTheMessenger(t *testing.T) {
	home := shortHome(t)
	keys := withTelegram(t, home, true)
	off := false
	pol := policy.Default()
	pol.AllowMessengers = &off
	sv := startWithMessengers(t, home, &starter{}, &roles{}, keys, pol)
	a := sendTool(t, sv, `{"text":"hi"}`)
	if !a.IsError || !strings.Contains(a.Text, "allowMessengers: false") {
		t.Fatalf("answer = %+v", a)
	}
}

func TestMessengerSendIsRefusedOnceTheMessengerIsSwitchedOff(t *testing.T) {
	sv, _, _ := connectedTelegram(t, true, nil)
	if _, err := sv.Change(Change{Switch: &Switch{ID: MessengerEntryID(messenger.KindTelegram), On: false}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the role gone", func() bool { return sv.hub().role(messenger.KindTelegram) == nil })
	if a := sendTool(t, sv, `{"text":"hi"}`); !a.IsError || !strings.Contains(a.Text, "switched off") {
		t.Fatalf("answer = %+v", a)
	}
}

func TestMessengerSendHourlyCapSaysWhenItClears(t *testing.T) {
	sv, role, r := connectedTelegram(t, true, nil)
	reporting(t, role, "")
	role.frames <- messenger.FromRole{Sent: &messenger.Sent{ID: 1000, Parts: MaxMessengerSentAnHour}}
	eventually(t, "counted", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return len(r.sent) == MaxMessengerSentAnHour })
	oldest := r.sent[0]
	a := sendTool(t, sv, `{"text":"one more"}`)
	if !a.IsError || !strings.Contains(a.Text, "room comes at "+oldest.Add(time.Hour).Local().Format("15:04")) {
		t.Fatalf("answer = %+v (oldest %v)", a, oldest)
	}
	if n := len(role.replies()); n != 0 {
		t.Fatalf("sent %d over the cap", n)
	}
	var capped bool
	for _, rec := range messengerReceipts(t, sv) {
		capped = capped || (rec.Outcome == msgCapped && rec.Via == applink.MessengerSend)
	}
	if !capped {
		t.Errorf("receipts = %v", outcomes(t, sv))
	}
}

// The bound counts a message the role has not reported on yet, so messages
// sent one turn after another, faster than the service answers, cannot pass
// it; and it is one bound for the answers and the agent's own messages.
func TestMessengerSendCapHoldsAcrossTurnsAndAnswers(t *testing.T) {
	sv, role, r := connectedTelegram(t, true, nil)
	old := messengerSendWait
	messengerSendWait = 5 * time.Millisecond
	t.Cleanup(func() { messengerSendWait = old })
	taken := 0
	for turn := 1; turn <= 30; turn++ {
		sv.mu.Lock()
		sv.usage.UserTurns = turn
		sv.mu.Unlock()
		a := sendTool(t, sv, `{"text":"brief"}`)
		if a.IsError {
			if !strings.Contains(a.Text, "room comes at") {
				t.Fatalf("turn %d: %+v", turn, a)
			}
			break
		}
		taken++
	}
	if want := MaxMessengerSentAnHour / messenger.MaxParts; taken != want {
		t.Fatalf("took %d unreported messages, want %d", taken, want)
	}
	// An answer is under the same bound.
	sv.messengerReply(r, you, "an answer")
	if n := len(role.replies()); n != taken {
		t.Fatalf("an answer went out over the bound: %d replies", n)
	}
}

func TestMessengerSendIsBoundedAPerTurn(t *testing.T) {
	sv, role, _ := connectedTelegram(t, true, nil)
	reporting(t, role, "")
	for i := 0; i < applink.MessengerSendPerTurn; i++ {
		if a := sendTool(t, sv, `{"text":"x"}`); a.IsError {
			t.Fatalf("call %d: %+v", i, a)
		}
	}
	if a := sendTool(t, sv, `{"text":"x"}`); !a.IsError || !strings.Contains(a.Text, "at most") {
		t.Fatalf("answer = %+v", a)
	}
	sv.mu.Lock()
	sv.usage.UserTurns++
	sv.mu.Unlock()
	if a := sendTool(t, sv, `{"text":"x"}`); a.IsError {
		t.Fatalf("the next turn: %+v", a)
	}
}

func TestMessengerSendDoesNotDoubleAnAnswer(t *testing.T) {
	sv, role, _ := connectedTelegram(t, true, nil)
	sv.hub().mu.Lock()
	sv.hub().turn = messenger.KindTelegram
	sv.hub().mu.Unlock()
	if a := sendTool(t, sv, `{"text":"x"}`); !a.IsError || !strings.Contains(a.Text, "sent back there already") {
		t.Fatalf("answer = %+v", a)
	}
	if n := len(role.replies()); n != 0 {
		t.Fatalf("sent %d", n)
	}
}

func TestMessengerSendTellsWhenTheServiceRefusesIt(t *testing.T) {
	sv, role, _ := connectedTelegram(t, true, nil)
	reporting(t, role, "Bad Request: chat not found")
	a := sendTool(t, sv, `{"text":"x"}`)
	if !a.IsError || !strings.Contains(a.Text, "chat not found") {
		t.Fatalf("answer = %+v", a)
	}
	var seen bool
	eventually(t, "a receipt", func() bool {
		for _, rec := range messengerReceipts(t, sv) {
			seen = seen || (rec.Outcome == msgNotSent && rec.Via == applink.MessengerSend)
		}
		return seen
	})
}

func TestMessengerSendMasksTheMessageWholeAndIsAReceiptLine(t *testing.T) {
	sv, role, _ := connectedTelegram(t, true, nil)
	reporting(t, role, "")
	if a := sendTool(t, sv, `{"text":"the token is `+botToken+` ok"}`); a.IsError {
		t.Fatalf("answer = %+v", a)
	}
	got := role.replies()
	if len(got) != 1 || strings.Contains(got[0].Text, botToken) || strings.Contains(got[0].Text, "AAbot-token") {
		t.Fatalf("replies = %+v", got)
	}
	var sent int
	eventually(t, "a receipt for the send", func() bool {
		sent = 0
		for _, rec := range messengerReceipts(t, sv) {
			if rec.Outcome == msgSent && rec.Via == applink.MessengerSend && rec.Direction == dirOut {
				sent++
			}
		}
		return sent == 1
	})
}

func TestMessengerSendDefaultsToARunningMessenger(t *testing.T) {
	sv, role, _ := connectedTelegram(t, true, nil)
	reporting(t, role, "")
	// A last messenger the agent does not have falls to the first running.
	sv.hub().mu.Lock()
	sv.hub().last = "slack"
	sv.hub().mu.Unlock()
	if a := sendTool(t, sv, `{"text":"x"}`); a.IsError {
		t.Fatalf("answer = %+v", a)
	}
}

func TestTheMessengerToolIsOfferedWhereAMessengerIsSetUp(t *testing.T) {
	a := assistantAgent(t)
	if applink.Has(a.AppLinkWith(Config{}), applink.PartMessengers) {
		t.Fatal("offered with no messenger")
	}
	c := Config{Messengers: []MessengerAccount{{Kind: messenger.KindTelegram}}}
	if !applink.Has(a.AppLinkWith(c), applink.PartMessengers) {
		t.Fatal("not offered with a messenger")
	}
	if got := applink.Tools(a.AppLinkWith(c)); !slices.Contains(got, applink.MessengerSend) {
		t.Fatalf("tools = %v", got)
	}
	main, err := Lookup("main")
	if err == nil && applink.Has(main.AppLinkWith(c), applink.PartMessengers) {
		t.Fatal("Main is offered the messenger tool")
	}
}

func TestATaskTurnIsToldWhereItCanWriteToTheMessenger(t *testing.T) {
	task := Task{ID: "t1", Name: "brief", Zone: "UTC"}
	with, without := taskFrame(task, time.Now(), true), taskFrame(task, time.Now(), false)
	if !strings.Contains(with, applink.MessengerSend) || strings.Contains(without, applink.MessengerSend) {
		t.Fatalf("with: %q\nwithout: %q", with, without)
	}
}
