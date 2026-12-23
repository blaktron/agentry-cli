package messenger

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // Twilio signs its webhook calls with HMAC-SHA1
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// The real relay program, built from the module the client is pinned to,
// against this client over a real connection, with a fake Twilio on each
// side: the vendor's calls into the relay are signed as Twilio signs them,
// and the relay's own calls to Twilio land on a fake. No vendor account and
// no model is involved.

const (
	e2eSID    = "AC00000000000000000000000000000000"
	e2eToken  = "twilio-auth-token-for-tests"
	e2eNumber = "+15550001111"
	e2ePerson = "+15551230000"
)

type fakeTwilioAPI struct {
	mu   sync.Mutex
	sent []url.Values
}

func (f *fakeTwilioAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	v, _ := url.ParseQuery(string(b))
	f.mu.Lock()
	f.sent = append(f.sent, v)
	f.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte(`{"sid":"SM1"}`))
}

func (f *fakeTwilioAPI) messages() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.sent...)
}

func twilioSign(token, fullURL string, p url.Values) string {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	sb.WriteString(fullURL)
	for _, k := range keys {
		sb.WriteString(k + p.Get(k))
	}
	m := hmac.New(sha1.New, []byte(token))
	m.Write([]byte(sb.String()))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

type e2eRelay struct {
	t       *testing.T
	addr    string
	pairing string
	twilio  *fakeTwilioAPI
	seq     int
}

func runIn(t *testing.T, dir, bin string, args ...string) (string, string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %v: %v\n%s", filepath.Base(bin), args, err, errb.String())
	}
	return out.String(), errb.String()
}

func startE2ERelay(t *testing.T) *e2eRelay {
	t.Helper()
	dir := t.TempDir()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/blaktron/agentry").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	mod := strings.TrimSpace(string(out))
	bin := filepath.Join(dir, "messenger-relay")
	build := exec.Command("go", "build", "-o", bin, "./cmd/messenger-relay")
	build.Dir = mod
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the relay from the pinned module: %v\n%s", err, out)
	}
	runIn(t, dir, bin, "identity", "new", filepath.Join(dir, "identity"))
	runIn(t, dir, bin, "secret", "new", filepath.Join(dir, "binding"))
	if err := os.WriteFile(filepath.Join(dir, "twilio-token"), []byte(e2eToken), 0o600); err != nil {
		t.Fatal(err)
	}
	api := &fakeTwilioAPI{}
	tw := httptest.NewServer(api)
	t.Cleanup(tw.Close)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	cfgPath := filepath.Join(dir, "relay.yaml")
	cfg := func(devices string) string {
		return "listen: " + addr + "\npublicURL: https://relay.example.test\nidentityKeyFile: " + filepath.Join(dir, "identity") +
			"\nbindingKeys:\n  - id: k1\n    file: " + filepath.Join(dir, "binding") + "\n" + devices +
			"sms:\n  apiURL: " + tw.URL + "\n  accounts:\n    - accountSID: " + e2eSID + "\n      authTokenFile: " + filepath.Join(dir, "twilio-token") + "\n      number: \"" + e2eNumber + "\"\n" +
			"limits:\n  inboundPerMinute: 1000\n  webhookPerMinutePerIP: 1000\n  sendPerMinute: 1000\n  sendPerHour: 1000\n"
	}
	if err := os.WriteFile(cfgPath, []byte(cfg("")), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, note := runIn(t, dir, bin, "device", "new", "--config", cfgPath, "--id", "laptop")
	m := regexp.MustCompile(`publicKey: (\S+)`).FindStringSubmatch(note)
	if m == nil {
		t.Fatalf("no device key in %q", note)
	}
	if err := os.WriteFile(cfgPath, []byte(cfg("devices:\n  - id: laptop\n    publicKey: "+m[1]+"\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	srv := exec.CommandContext(ctx, bin, "serve", "--config", cfgPath)
	var logs bytes.Buffer
	srv.Stderr = &logs
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = srv.Wait() })
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the relay did not come up:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	return &e2eRelay{t: t, addr: addr, pairing: doc, twilio: api}
}

// text is Twilio calling the relay's webhook with an incoming message.
func (r *e2eRelay) text(from, body string) string {
	r.t.Helper()
	r.seq++
	p := url.Values{"AccountSid": {e2eSID}, "MessageSid": {"SM" + strings.Repeat("0", 30) + string(rune('a'+r.seq))}, "From": {from}, "To": {e2eNumber}, "Body": {body}}
	req, _ := http.NewRequest(http.MethodPost, "http://"+r.addr+"/sms/twilio", strings.NewReader(p.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Twilio-Signature", twilioSign(e2eToken, "https://relay.example.test/sms/twilio", p))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		r.t.Fatalf("the webhook answered %d: %s", resp.StatusCode, b)
	}
	return string(b)
}

func TestRealRelayAgainstTheClientOverSMS(t *testing.T) {
	r := startE2ERelay(t)
	start := Start{Kind: KindSMS, Token: r.pairing, Server: testRelayURL}
	role := serveRoleWith(t, Config{API: "ws://" + r.addr}, start)
	if fr := role.next(t); fr.Ready == nil || !strings.HasPrefix(fr.Ready.Account, "laptop@") {
		t.Fatalf("first frame = %+v, want the paired device signed in to the real relay", fr)
	}

	// The code is the relay's; a text of it from a phone binds that phone.
	role.write(t, ToRole{Offer: &OfferRequest{Seconds: 300, Agent: "assistant"}})
	fr := role.next(t)
	if fr.Offer == nil || fr.Offer.Code == "" || fr.Offer.Error != "" {
		t.Fatalf("offer = %+v", fr)
	}
	if reply := r.text(e2ePerson, fr.Offer.Code); !strings.Contains(reply, "Response") {
		t.Fatalf("the relay's answer to the code = %q", reply)
	}
	fr = role.next(t)
	if fr.Bound == nil || fr.Bound.ID == "" || fr.Bound.Token == "" {
		t.Fatalf("bound = %+v, want the binding the relay made", fr)
	}
	binding := *fr.Bound
	role.write(t, ToRole{Paired: &Paired{Peer: &Peer{Sender: binding.ID, Chat: binding.ID}}})

	// The paired phone's text is a turn; another phone's text is nothing.
	r.text("+15557770000", "let me in")
	r.text(e2ePerson, "what is on today?")
	fr = role.next(t)
	if fr.Inbound == nil || fr.Inbound.Text != "what is on today?" || fr.Inbound.Chat != binding.ID {
		t.Fatalf("frame = %+v, want the paired phone's message alone", fr)
	}
	r.text(e2ePerson, "STOP")
	if fr = role.next(t); fr.Dropped == nil || fr.Dropped.Reason != DroppedCommand {
		t.Fatalf("frame = %+v, want the carrier's keyword left to the carrier", fr)
	}

	// The agent's answer goes to the paired phone's number through Twilio.
	role.write(t, ToRole{Reply: &Reply{ID: 1, Chat: binding.ID, Text: "Nothing today."}})
	if fr = role.next(t); fr.Sent == nil || fr.Sent.Error != "" {
		t.Fatalf("sent = %+v", fr)
	}
	var to []string
	for _, m := range r.twilio.messages() {
		to = append(to, m.Get("To")+"|"+m.Get("Body"))
	}
	found := false
	for _, s := range to {
		if s == e2ePerson+"|Nothing today." {
			found = true
		}
		if strings.HasPrefix(s, "+15557770000") {
			t.Fatalf("a message went to a phone that was never paired: %v", to)
		}
	}
	if !found {
		t.Fatalf("Twilio was sent %v, want the answer to the paired phone", to)
	}

	// A new connection with the kept token is the same pairing.
	role.cancel()
	again := serveRoleWith(t, Config{API: "ws://" + r.addr}, Start{Kind: KindSMS, Token: r.pairing, Server: testRelayURL, Binding: &binding.Binding, Peer: &Peer{Sender: binding.ID, Chat: binding.ID}})
	if fr = again.next(t); fr.Ready == nil {
		t.Fatalf("frame = %+v", fr)
	}
	r.text(e2ePerson, "still there?")
	fr = again.next(t)
	if fr.Renewed != nil {
		// The relay renews a token it has taken again: the same binding's.
		if fr.Renewed.ID != binding.ID || fr.Renewed.Token == "" {
			t.Fatalf("renewed = %+v, want the same binding's new token", fr.Renewed)
		}
		fr = again.next(t)
	}
	if fr.Inbound == nil || fr.Inbound.Text != "still there?" {
		t.Fatalf("frame = %+v, want the pairing to hold across a connection", fr)
	}
}

// A pairing document of another relay's key is refused before any
// credential leaves, with the real relay on the other end.
func TestRealRelayIsRefusedWhenItsKeyIsNotThePairedOne(t *testing.T) {
	r := startE2ERelay(t)
	other := startE2ERelay(t)
	// This pairing names the other relay's key, and this relay's address.
	role := serveRoleWith(t, Config{API: "ws://" + r.addr}, Start{Kind: KindSMS, Token: other.pairing, Server: testRelayURL})
	select {
	case err := <-role.done:
		if err == nil {
			t.Fatal("the role served a relay that is not the paired one")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the role kept going")
	}
}
