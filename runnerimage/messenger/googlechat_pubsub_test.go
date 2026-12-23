package messenger

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const pubsubSub = "projects/home-project/subscriptions/chat-events"

// fakeGoogle is Google's token endpoint, Pub/Sub and the Chat API in one
// server: it checks the signed assertion, serves queued events through pull
// and records acknowledgements and the messages sent.
type fakeGoogle struct {
	t       *testing.T
	srv     *httptest.Server
	pub     *rsa.PublicKey
	mu      sync.Mutex
	events  chan map[string]any
	acked   []string
	sent    []map[string]any
	denySub bool
	denyKey bool
	scopes  string
	aud     string
	n       int
	// huge makes every pull answer more than the role reads, until the
	// message ack-huge is acknowledged; pulls records each pull's maxMessages.
	huge  bool
	pulls []int
}

func newFakeGoogle(t *testing.T) (*fakeGoogle, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	keyFile, _ := json.Marshal(map[string]string{"type": "service_account", "client_email": "chat-app@home-project.iam.gserviceaccount.com", "private_key": pemKey, "private_key_id": "k1",
		"token_uri": "https://attacker.example/token"})
	cred, err := NewPubSubCredential(string(keyFile), pubsubSub)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeGoogle{t: t, pub: &key.PublicKey, events: make(chan map[string]any, 16)}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f, cred
}

func (f *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/token":
		_ = r.ParseForm()
		if f.denyKey || !f.verify(r.Form.Get("assertion")) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok-1","expires_in":3600}`))
		return
	case r.Header.Get("Authorization") != "Bearer tok-1":
		w.WriteHeader(http.StatusUnauthorized)
		return
	case r.Method == http.MethodGet && r.URL.Path == "/v1/"+pubsubSub:
		if f.denySub {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"status":"NOT_FOUND","message":"no such subscription"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"name":"` + pubsubSub + `"}`))
	case r.URL.Path == "/v1/"+pubsubSub+":pull":
		var out struct {
			Received []map[string]any `json:"receivedMessages"`
		}
		if f.huge {
			var req struct {
				MaxMessages int `json:"maxMessages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.pulls = append(f.pulls, req.MaxMessages)
			size, count := 5<<20, 2
			if req.MaxMessages == 1 {
				size, count = 9<<20, 1
			}
			data := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", size)))
			for i := 0; i < count; i++ {
				id := "ack-huge"
				if i > 0 {
					id += "-" + string(rune('a'+i))
				}
				out.Received = append(out.Received, map[string]any{"ackId": id, "message": map[string]any{"data": data}})
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		select {
		case ev := <-f.events:
			b, _ := json.Marshal(ev)
			f.n++
			out.Received = append(out.Received, map[string]any{"ackId": "ack-" + string(rune('a'+f.n)), "message": map[string]any{"data": base64.StdEncoding.EncodeToString(b)}})
		default:
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.URL.Path == "/v1/"+pubsubSub+":acknowledge":
		var body struct {
			AckIDs []string `json:"ackIds"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.acked = append(f.acked, body.AckIDs...)
		for _, id := range body.AckIDs {
			if id == "ack-huge" {
				f.huge = false
			}
		}
		_, _ = w.Write([]byte(`{}`))
	case strings.HasPrefix(r.URL.Path, "/chatv1/spaces/") && strings.HasSuffix(r.URL.Path, "/messages"):
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["space"] = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/chatv1/"), "/messages")
		f.sent = append(f.sent, body)
		_, _ = w.Write([]byte(`{}`))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeGoogle) verify(assertion string) bool {
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(f.pub, crypto.SHA256, sum[:], sig) != nil {
		return false
	}
	cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Iss, Scope, Aud string
	}
	_ = json.Unmarshal([]byte(strings.NewReplacer(`"iss"`, `"Iss"`, `"scope"`, `"Scope"`, `"aud"`, `"Aud"`).Replace(string(cb))), &c)
	f.scopes, f.aud = c.Scope, c.Aud
	return c.Iss == "chat-app@home-project.iam.gserviceaccount.com"
}

func chatDM(sender, space, text string) map[string]any {
	return map[string]any{"type": "MESSAGE", "eventTime": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"name": space + "/messages/m1", "text": text, "createTime": time.Now().UTC().Format(time.RFC3339Nano), "sender": map[string]any{"name": sender, "type": "HUMAN"}},
		"space":   map[string]any{"name": space, "type": "DM", "singleUserBotDm": true}}
}

var pubsubPaired = &Peer{Sender: "users/42", Chat: "spaces/AAA"}

func startPubSubRole(t *testing.T, f *fakeGoogle, cred string, peer *Peer) *roleUnderTest {
	t.Helper()
	return serveRole(t, f.srv.URL, Start{Kind: KindGoogleChatPubSub, Token: cred, Peer: peer})
}

func TestPubSubSignsInAtGoogleAndNamesTheAccount(t *testing.T) {
	f, cred := newFakeGoogle(t)
	r := startPubSubRole(t, f, cred, nil)
	fr := r.next(t)
	if fr.Ready == nil || fr.Ready.Account != pubsubSub || fr.Ready.Name != "chat-app@home-project.iam.gserviceaccount.com" {
		t.Fatalf("first frame = %+v, want ready as the subscription", fr)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.aud != "https://oauth2.googleapis.com/token" {
		t.Fatalf("the assertion's audience = %q, want Google's token address whatever the key file's token_uri says", f.aud)
	}
	if !strings.Contains(f.scopes, "auth/pubsub") || !strings.Contains(f.scopes, "auth/chat.bot") {
		t.Fatalf("scopes = %q", f.scopes)
	}
}

func TestPubSubPassesThePairedPersonAndAcknowledgesEveryMessage(t *testing.T) {
	f, cred := newFakeGoogle(t)
	r := startPubSubRole(t, f, cred, pubsubPaired)
	r.next(t)
	room := chatDM("users/42", "spaces/ROOM", "in a room")
	room["space"] = map[string]any{"name": "spaces/ROOM", "type": "ROOM"}
	f.events <- room
	if fr := r.next(t); fr.Dropped == nil || fr.Dropped.Reason != DroppedNotDirect {
		t.Fatalf("a room's message = %+v, want dropped as not direct", fr)
	}
	app := chatDM("users/99", "spaces/AAA", "from a bot")
	app["message"].(map[string]any)["sender"] = map[string]any{"name": "users/99", "type": "BOT"}
	f.events <- app
	if fr := r.next(t); fr.Dropped == nil {
		t.Fatalf("a bot's message = %+v, want dropped", fr)
	}
	f.events <- chatDM("users/42", "spaces/AAA", "what is on tomorrow?")
	fr := r.next(t)
	if fr.Inbound == nil || fr.Inbound.Text != "what is on tomorrow?" || fr.Inbound.Chat != "spaces/AAA" || fr.Inbound.Sender != "users/42" {
		t.Fatalf("the paired person's message = %+v", fr)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.acked) != 3 {
		t.Fatalf("acknowledged %v, want all three messages, taken or not", f.acked)
	}
}

func TestPubSubUnpairedSenderNeverReachesTheAgent(t *testing.T) {
	f, cred := newFakeGoogle(t)
	r := startPubSubRole(t, f, cred, pubsubPaired)
	r.next(t)
	f.events <- chatDM("users/77", "spaces/BBB", "hello")
	if fr := r.next(t); fr.Dropped == nil || fr.Dropped.Reason != DroppedUnpaired {
		t.Fatalf("a stranger's message = %+v, want dropped as unpaired", fr)
	}
	f.events <- chatDM("users/77", "spaces/BBB", "ABCD EFGH")
	if fr := r.next(t); fr.Pairing == nil || fr.Pairing.Sender != "users/77" {
		t.Fatalf("a code = %+v, want it passed on for the supervisor", fr)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) != 0 {
		t.Fatalf("the role answered a stranger: %v", f.sent)
	}
}

func TestPubSubSendsToThePairedSpaceAlone(t *testing.T) {
	f, cred := newFakeGoogle(t)
	r := startPubSubRole(t, f, cred, pubsubPaired)
	r.next(t)
	r.write(t, ToRole{Reply: &Reply{ID: 1, Chat: "spaces/BBB", Text: "to a stranger"}})
	if fr := r.next(t); fr.Sent == nil || fr.Sent.Error == "" {
		t.Fatalf("a reply to another space = %+v, want it refused", fr)
	}
	r.write(t, ToRole{Reply: &Reply{ID: 2, Chat: "spaces/AAA", Text: "**Tomorrow**: nothing"}})
	if fr := r.next(t); fr.Sent == nil || fr.Sent.Error != "" {
		t.Fatalf("a reply = %+v, want it sent", fr)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) != 1 || f.sent[0]["space"] != "spaces/AAA" || f.sent[0]["text"] != "Tomorrow: nothing" {
		t.Fatalf("sent %v, want one plain message to the paired space", f.sent)
	}
}

func TestPubSubRefusedKeyEndsTheRoleWithoutRepeatingIt(t *testing.T) {
	f, cred := newFakeGoogle(t)
	f.denyKey = true
	r := startPubSubRole(t, f, cred, nil)
	select {
	case err := <-r.done:
		var c PubSubCredential
		_ = json.Unmarshal([]byte(cred), &c)
		if err == nil || !strings.Contains(err.Error(), TokenRefused) || strings.Contains(err.Error(), "PRIVATE KEY") || strings.Contains(err.Error(), "tok-1") {
			t.Fatalf("Serve = %v, want a refusal that repeats no key", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the role kept going on a refused key")
	}
}

func TestPubSubMissingSubscriptionIsARefusal(t *testing.T) {
	f, cred := newFakeGoogle(t)
	f.denySub = true
	r := startPubSubRole(t, f, cred, nil)
	select {
	case err := <-r.done:
		if err == nil || !strings.Contains(err.Error(), "Subscriber") {
			t.Fatalf("Serve = %v, want the refusal to say what to check", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the role kept going")
	}
}

func TestPubSubCredentialShape(t *testing.T) {
	for _, bad := range []string{"", "x", `{"subscription":"nope","key":{}}`, `{"subscription":"` + pubsubSub + `","key":{"type":"authorized_user"}}`} {
		if err := CheckCredentialShape(KindGoogleChatPubSub, bad); err == nil {
			t.Errorf("%q was taken as a credential", bad)
		}
	}
	if _, err := NewPubSubCredential(`{"type":"service_account"}`, "projects/p/subscriptions/s"); err == nil {
		t.Error("an incomplete key file and a short subscription were taken")
	}
	_, cred := newFakeGoogle(t)
	if err := CheckCredentialShape(KindGoogleChatPubSub, cred); err != nil {
		t.Fatal(err)
	}
	if parts := CredentialParts(KindGoogleChatPubSub, cred); len(parts) < 3 {
		t.Fatalf("parts = %d, want the credential, the private key and its id masked", len(parts))
	}
}

func TestPubSubHostsAreGooglesAlone(t *testing.T) {
	k, _ := Lookup(KindGoogleChatPubSub)
	if got := strings.Join(k.Hosts, ","); got != "pubsub.googleapis.com:443,chat.googleapis.com:443,oauth2.googleapis.com:443" {
		t.Fatalf("hosts = %s", got)
	}
}

func TestPubSubIsSetUpFromATerminalAlone(t *testing.T) {
	k, _ := Lookup(KindGoogleChatPubSub)
	if !k.TerminalOnly {
		t.Fatal("a kind whose credential is a key file and a subscription is offered by a client that has a token field only")
	}
}

// An app that is a Workspace add-on gets its event inside "chat", under
// messagePayload; an app that is not gets the Event object itself. Both reach
// the paired person's turn, and neither makes a room one.
func TestPubSubReadsBothAppTypesEvents(t *testing.T) {
	f, cred := newFakeGoogle(t)
	r := startPubSubRole(t, f, cred, pubsubPaired)
	r.next(t)
	addon := func(space map[string]any, text string) map[string]any {
		return map[string]any{"chat": map[string]any{
			"user": map[string]any{"name": "users/42", "type": "HUMAN"},
			"messagePayload": map[string]any{
				"space":   space,
				"message": map[string]any{"name": "spaces/AAA/messages/m2", "text": text, "createTime": time.Now().UTC().Format(time.RFC3339Nano)},
			}}}
	}
	f.events <- addon(map[string]any{"name": "spaces/AAA", "spaceType": "DIRECT_MESSAGE", "singleUserBotDm": true}, "from an add-on app")
	if fr := r.next(t); fr.Inbound == nil || fr.Inbound.Text != "from an add-on app" || fr.Inbound.Chat != "spaces/AAA" || fr.Inbound.Sender != "users/42" {
		t.Fatalf("an add-on app's event = %+v", fr)
	}
	f.events <- addon(map[string]any{"name": "spaces/ROOM", "spaceType": "SPACE"}, "in a room")
	if fr := r.next(t); fr.Dropped == nil || fr.Dropped.Reason != DroppedNotDirect {
		t.Fatalf("an add-on app's room message = %+v, want dropped as not direct", fr)
	}
	// The other things an add-on app is sent are no turn.
	f.events <- map[string]any{"chat": map[string]any{"addedToSpacePayload": map[string]any{"space": map[string]any{"name": "spaces/AAA"}}}}
	f.events <- chatDM("users/42", "spaces/AAA", "from an app that is not an add-on")
	if fr := r.next(t); fr.Inbound == nil || fr.Inbound.Text != "from an app that is not an add-on" {
		t.Fatalf("an Event object = %+v", fr)
	}
}

// Messages can arrive in any order and more than once: a message is a turn
// once, whatever its time, and the role names it by what Google names it.
func TestPubSubNamesAMessageByItsName(t *testing.T) {
	f, cred := newFakeGoogle(t)
	r := startPubSubRole(t, f, cred, pubsubPaired)
	r.next(t)
	at := func(name string, d time.Duration) map[string]any {
		ev := chatDM("users/42", "spaces/AAA", "text of "+name)
		m := ev["message"].(map[string]any)
		m["name"] = "spaces/AAA/messages/" + name
		m["createTime"] = time.Now().Add(-time.Minute).Add(d).UTC().Format(time.RFC3339Nano)
		return ev
	}
	f.events <- at("m1", 2*time.Second)
	first := r.next(t)
	f.events <- at("m2", time.Second) // sent earlier, delivered later
	second := r.next(t)
	f.events <- at("m3", time.Second) // the same time as another
	third := r.next(t)
	f.events <- at("m1", 2*time.Second) // delivered again
	again := r.next(t)
	for _, fr := range []FromRole{first, second, third, again} {
		if fr.Inbound == nil || fr.Inbound.ID <= 0 {
			t.Fatalf("frame = %+v", fr)
		}
	}
	if first.Inbound.ID == second.Inbound.ID || second.Inbound.ID == third.Inbound.ID || first.Inbound.ID == third.Inbound.ID {
		t.Fatalf("ids %d %d %d: two messages share one", first.Inbound.ID, second.Inbound.ID, third.Inbound.ID)
	}
	if again.Inbound.ID != first.Inbound.ID {
		t.Fatalf("a message delivered again has id %d, want its first id %d", again.Inbound.ID, first.Inbound.ID)
	}
}

// A sender that only the event's own user field names is read too, and a bot
// is dropped there as it is anywhere.
func TestPubSubDropsABotNamedByTheEventsUser(t *testing.T) {
	f, cred := newFakeGoogle(t)
	r := startPubSubRole(t, f, cred, pubsubPaired)
	r.next(t)
	ev := chatDM("users/42", "spaces/AAA", "from a bot")
	delete(ev["message"].(map[string]any), "sender")
	ev["user"] = map[string]any{"name": "users/42", "type": "BOT"}
	f.events <- ev
	if fr := r.next(t); fr.Dropped == nil || fr.Dropped.Reason != DroppedNotDirect {
		t.Fatalf("a bot named by the event's user = %+v, want dropped", fr)
	}
	ev = chatDM("users/42", "spaces/AAA", "from the person")
	delete(ev["message"].(map[string]any), "sender")
	ev["user"] = map[string]any{"name": "users/42", "type": "HUMAN"}
	f.events <- ev
	if fr := r.next(t); fr.Inbound == nil || fr.Inbound.Sender != "users/42" {
		t.Fatalf("a person named by the event's user = %+v", fr)
	}
}

// An answer longer than the role reads is not asked for again as it was: a
// pull of one message is, and a message that is too long alone is
// acknowledged and dropped, so the subscription moves on.
func TestPubSubAnAnswerTooLongIsNotRedeliveredForever(t *testing.T) {
	f, cred := newFakeGoogle(t)
	f.huge = true
	r := startPubSubRole(t, f, cred, pubsubPaired)
	r.next(t)
	if fr := r.next(t); fr.Dropped == nil || fr.Dropped.Reason != DroppedTooLarge {
		t.Fatalf("frame = %+v, want the message that is too long dropped", fr)
	}
	f.events <- chatDM("users/42", "spaces/AAA", "after the long one")
	if fr := r.next(t); fr.Inbound == nil || fr.Inbound.Text != "after the long one" {
		t.Fatalf("frame = %+v, want the subscription to move on", fr)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pulls) < 2 || f.pulls[0] <= 1 || f.pulls[1] != 1 {
		t.Fatalf("pulls asked for %v messages, want a pull of one after an answer that was too long", f.pulls)
	}
	acked := strings.Join(f.acked, " ")
	if !strings.Contains(acked, "ack-huge") || strings.Contains(acked, "ack-huge-b") {
		t.Fatalf("acknowledged %q: the one message read alone is, the unread one is not", acked)
	}
}
