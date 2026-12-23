package messenger

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // Twilio signs its webhook calls with HMAC-SHA1
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// The real relay program, built from the module the client is pinned to,
// against this client over a real connection. The services on each side are
// fakes: the vendors' calls into the relay are signed as Microsoft, Google
// and Twilio sign them, with keys the relay is told to trust, and the
// relay's own calls to the vendors land on fakes. No vendor account and no
// model is involved.

const (
	e2eSID    = "AC00000000000000000000000000000000"
	e2eToken  = "twilio-auth-token-for-tests"
	e2eNumber = "+15550001111"
	e2ePerson = "+15551230000"
)

const (
	e2eAppID    = "11111111-2222-3333-4444-555555555555"
	e2eChatPath = "/googlechat/events"
)

// e2eRelay is a running relay program with its fake vendors. It can be
// stopped and started again on the same address and files, as the person running it does
// restarts it.
type e2eRelay struct {
	t       *testing.T
	addr    string
	dir     string
	bin     string
	cfgPath string
	vend    *e2eVendors
	docs    map[string]string // device id -> pairing document
	seq     int

	mu   sync.Mutex
	cmd  *exec.Cmd
	stop context.CancelFunc
	logs bytes.Buffer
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
	bin := filepath.Join(dir, "messenger-relay")
	build := exec.Command("go", "build", "-o", bin, "./cmd/messenger-relay")
	build.Dir = strings.TrimSpace(string(out))
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the relay from the pinned module: %v\n%s", err, out)
	}
	runIn(t, dir, bin, "identity", "new", filepath.Join(dir, "identity"))
	runIn(t, dir, bin, "secret", "new", filepath.Join(dir, "binding"))
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	v := newE2EVendors(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	r := &e2eRelay{t: t, addr: addr, dir: dir, bin: bin, cfgPath: filepath.Join(dir, "relay.yaml"), vend: v, docs: map[string]string{}}
	cfg := func(devices string) string {
		vu := v.srv.URL
		return "listen: " + addr + "\npublicURL: " + testRelayURL + "\nidentityKeyFile: " + filepath.Join(dir, "identity") +
			"\nbindingKeys:\n  - id: k1\n    file: " + filepath.Join(dir, "binding") + "\n" + devices +
			"vendorCAFile: " + write("vendor-ca.pem", v.caPEM()) + "\n" +
			"teams:\n  appID: " + e2eAppID + "\n  appPasswordFile: " + write("teams-password", "bot-app-password-for-tests") +
			"\n  allowedServiceHosts: [\"" + strings.TrimPrefix(vu, "https://") + "\"]\n  openIDMetadataURL: " + vu + "/bf/openid\n  tokenURL: " + vu + "/ms/token\n" +
			"googleChat:\n  audienceType: url\n  audience: " + testRelayURL + e2eChatPath + "\n  serviceAccountFile: " + write("chat-sa.json", v.serviceAccountJSON()) +
			"\n  keysURL: " + vu + "/g/certs\n  tokenURL: " + vu + "/g/token\n  chatAPIURL: " + vu + "/g/v1\n" +
			"sms:\n  apiURL: " + vu + "/tw\n  accounts:\n    - accountSID: " + e2eSID + "\n      authTokenFile: " + write("twilio-token", e2eToken) + "\n      number: \"" + e2eNumber + "\"\n" +
			"limits:\n  inboundPerMinute: 1000\n  webhookPerMinutePerIP: 1000\n  sendPerMinute: 1000\n  sendPerHour: 1000\n"
	}
	if err := os.WriteFile(r.cfgPath, []byte(cfg("")), 0o600); err != nil {
		t.Fatal(err)
	}
	var devices string
	for _, id := range []string{"laptop", "phone"} {
		doc, note := runIn(t, dir, bin, "device", "new", "--config", r.cfgPath, "--id", id)
		m := regexp.MustCompile(`publicKey: (\S+)`).FindStringSubmatch(note)
		if m == nil {
			t.Fatalf("no device key in %q", note)
		}
		r.docs[id] = doc
		devices += "  - id: " + id + "\n    publicKey: " + m[1] + "\n"
	}
	if err := os.WriteFile(r.cfgPath, []byte(cfg("devices:\n"+devices)), 0o600); err != nil {
		t.Fatal(err)
	}
	r.start()
	t.Cleanup(r.halt)
	return r
}

// start runs the relay and waits until it answers.
func (r *e2eRelay) start() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, r.bin, "serve", "--config", r.cfgPath)
	cmd.Stderr = &lockedWriter{mu: &r.mu, b: &r.logs}
	if err := cmd.Start(); err != nil {
		cancel()
		r.t.Fatal(err)
	}
	r.mu.Lock()
	r.cmd, r.stop = cmd, cancel
	r.mu.Unlock()
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get("http://" + r.addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("the relay did not come up:\n%s", r.log())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// halt stops the relay: its connections close and what it holds in memory is gone.
func (r *e2eRelay) halt() {
	r.mu.Lock()
	cmd, stop := r.cmd, r.stop
	r.cmd, r.stop = nil, nil
	r.mu.Unlock()
	if cmd == nil {
		return
	}
	stop()
	_ = cmd.Wait()
}

func (r *e2eRelay) log() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.logs.String()
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (r *e2eRelay) postTo(path string, header map[string]string, body []byte) string {
	r.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://"+r.addr+path, bytes.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		r.t.Fatalf("%s answered %d: %s", path, resp.StatusCode, b)
	}
	return string(b)
}

// text is Twilio calling the relay's webhook with an incoming message.
func (r *e2eRelay) text(from, body string) string {
	r.t.Helper()
	r.seq++
	p := url.Values{"AccountSid": {e2eSID}, "MessageSid": {"SM" + strings.Repeat("0", 28) + fmt.Sprintf("%04d", r.seq)}, "From": {from}, "To": {e2eNumber}, "Body": {body}}
	return r.postTo("/sms/twilio", map[string]string{"Content-Type": "application/x-www-form-urlencoded",
		"X-Twilio-Signature": twilioSign(e2eToken, testRelayURL+"/sms/twilio", p)}, []byte(p.Encode()))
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

// e2eKind is how one service delivers a person's message to the relay and
// what the relay has sent that person through the service's API.
type e2eKind struct {
	kind             string
	person, stranger string
	in               func(r *e2eRelay, user, text string)
	out              func(r *e2eRelay, user string) []string
}

var e2eKinds = []e2eKind{
	{kind: KindTeams, person: "user-1", stranger: "user-2",
		in: func(r *e2eRelay, user, text string) {
			r.seq++
			r.postTo("/teams/messages", map[string]string{"Authorization": "Bearer " + r.vend.teamsToken(e2eAppID), "Content-Type": "application/json"},
				r.vend.teamsActivity(fmt.Sprintf("act-%d", r.seq), user, text))
		},
		out: func(r *e2eRelay, user string) []string {
			var out []string
			for _, c := range r.vend.sentTo("/teams/v3/conversations/") {
				var a struct{ Text string }
				if strings.Contains(c.Path, "conv-"+user) && json.Unmarshal([]byte(c.Body), &a) == nil {
					out = append(out, a.Text)
				}
			}
			return out
		}},
	{kind: KindGoogleChat, person: "42", stranger: "77",
		in: func(r *e2eRelay, user, text string) {
			r.seq++
			r.postTo(e2eChatPath, map[string]string{"Authorization": "Bearer " + r.vend.chatToken(testRelayURL+e2eChatPath), "Content-Type": "application/json"},
				chatEvent(fmt.Sprintf("m%d", r.seq), user, text))
		},
		out: func(r *e2eRelay, user string) []string {
			var out []string
			for _, c := range r.vend.sentTo("/g/v1/spaces/" + user + "/") {
				var a struct{ Text string }
				if json.Unmarshal([]byte(c.Body), &a) == nil {
					out = append(out, a.Text)
				}
			}
			return out
		}},
	{kind: KindSMS, person: e2ePerson, stranger: "+15557770000",
		in: func(r *e2eRelay, user, text string) { r.text(user, text) },
		out: func(r *e2eRelay, user string) []string {
			var out []string
			for _, c := range r.vend.sentTo("/tw/Accounts/") {
				if c.Form.Get("To") == user {
					out = append(out, c.Form.Get("Body"))
				}
			}
			return out
		}},
}

// until is the next frame of the role that satisfies want, skipping the
// connection's own housekeeping (a state, a ready, a renewed token).
func (r *roleUnderTest) until(t *testing.T, within time.Duration, what string, want func(FromRole) bool) FromRole {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case f, ok := <-r.frames:
			if !ok {
				t.Fatalf("the role ended while waiting for %s", what)
			}
			if want(f) {
				return f
			}
			if f.State != nil || f.Ready != nil || f.Renewed != nil {
				continue
			}
			t.Fatalf("waiting for %s, the role sent %+v", what, f)
		case <-deadline:
			t.Fatalf("no %s from the role", what)
		}
	}
}

// within is the next frame that satisfies want inside d, or false: housekeeping
// and other frames are passed over.
func (r *roleUnderTest) within(d time.Duration, want func(FromRole) bool) (FromRole, bool) {
	deadline := time.After(d)
	for {
		select {
		case f, ok := <-r.frames:
			if !ok {
				return FromRole{}, false
			}
			if want(f) {
				return f, true
			}
		case <-deadline:
			return FromRole{}, false
		}
	}
}

// quiet fails if the role sends anything but housekeeping within d.
func (r *roleUnderTest) quiet(t *testing.T, d time.Duration, what string) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case f, ok := <-r.frames:
			if ok && f.State == nil && f.Ready == nil && f.Renewed == nil {
				t.Fatalf("%s: the role sent %+v", what, f)
			}
		case <-deadline:
			return
		}
	}
}

func pairThrough(t *testing.T, r *e2eRelay, k e2eKind, role *roleUnderTest, person string) Bound {
	t.Helper()
	role.write(t, ToRole{Offer: &OfferRequest{Seconds: 300, Agent: "assistant"}})
	offer := role.until(t, 10*time.Second, "the offer", func(f FromRole) bool { return f.Offer != nil })
	if offer.Offer.Code == "" || offer.Offer.Error != "" {
		t.Fatalf("offer = %+v", offer.Offer)
	}
	k.in(r, person, offer.Offer.Code)
	b := role.until(t, 10*time.Second, "the binding", func(f FromRole) bool { return f.Bound != nil })
	if b.Bound.ID == "" || b.Bound.Token == "" {
		t.Fatalf("bound = %+v", b.Bound)
	}
	role.write(t, ToRole{Paired: &Paired{Peer: &Peer{Sender: b.Bound.ID, Chat: b.Bound.ID}}})
	return *b.Bound
}

func TestRealRelayAgainstTheClient(t *testing.T) {
	for _, k := range e2eKinds {
		t.Run(k.kind, func(t *testing.T) {
			r := startE2ERelay(t)
			start := func(device string, b *Bound) *roleUnderTest {
				s := Start{Kind: k.kind, Token: r.docs[device], Server: testRelayURL}
				if b != nil {
					s.Binding, s.Peer = &b.Binding, &Peer{Sender: b.ID, Chat: b.ID}
				}
				return serveRoleWith(t, Config{API: "ws://" + r.addr}, s)
			}

			// The device signs in to the relay it was paired with.
			laptop := start("laptop", nil)
			if fr := laptop.next(t); fr.Ready == nil || !strings.HasPrefix(fr.Ready.Account, "laptop@") {
				t.Fatalf("first frame = %+v, want the device signed in to the real relay", fr)
			}

			// Pairing is the relay's code, sent from the person's own account.
			first := pairThrough(t, r, k, laptop, k.person)

			// A stranger's message is nothing, and is not answered; the paired
			// person's is a turn.
			k.in(r, k.stranger, "let me in")
			k.in(r, k.person, "what is on today?")
			fr := laptop.until(t, 10*time.Second, "the paired person's message", func(f FromRole) bool { return f.Inbound != nil || f.Dropped != nil })
			if fr.Inbound == nil || fr.Inbound.Text != "what is on today?" || fr.Inbound.Chat != first.ID || fr.Inbound.Sender != first.ID {
				t.Fatalf("frame = %+v, want the paired person's message alone", fr)
			}
			if got := k.out(r, k.stranger); len(got) != 0 {
				t.Fatalf("the stranger was answered: %v", got)
			}

			// The agent's answer reaches the paired person through the service.
			laptop.write(t, ToRole{Reply: &Reply{ID: 1, Chat: first.ID, Text: "Nothing today."}})
			if fr := laptop.until(t, 10*time.Second, "the reply's outcome", func(f FromRole) bool { return f.Sent != nil }); fr.Sent.Error != "" {
				t.Fatalf("sent = %+v", fr.Sent)
			}
			if got := k.out(r, k.person); !slices.Contains(got, "Nothing today.") {
				t.Fatalf("the service was sent %v for the paired person, want the answer", got)
			}

			// The person pairs the same account on another device: the relay
			// moves the binding, and tells the first device it is unbound.
			phone := start("phone", nil)
			phone.until(t, 10*time.Second, "the second device's sign-in", func(f FromRole) bool { return f.Ready != nil })
			second := pairThrough(t, r, k, phone, k.person)
			gone := laptop.until(t, 10*time.Second, "the first device's unbind", func(f FromRole) bool { return f.Unbound != nil })
			if gone.Unbound.ID != first.ID {
				t.Fatalf("unbound = %+v, want the first binding", gone.Unbound)
			}
			k.in(r, k.person, "now on the phone")
			if fr := phone.until(t, 10*time.Second, "the message on the second device", func(f FromRole) bool { return f.Inbound != nil }); fr.Inbound.Text != "now on the phone" {
				t.Fatalf("frame = %+v", fr)
			}
			laptop.quiet(t, time.Second, "the first device after it was unbound")
			laptop.cancel()

			// The relay is restarted: what it held in memory is gone,
			// and the device, signing in again with its token, is the same pairing.
			r.halt()
			r.start()
			// A message sent while the device is reconnecting is answered by the
			// relay and dropped, so the person tries again.
			deadline := time.Now().Add(90 * time.Second)
			for {
				k.in(r, k.person, "after the restart")
				if fr, ok := phone.within(4*time.Second, func(f FromRole) bool { return f.Inbound != nil }); ok {
					if fr.Inbound.Text != "after the restart" {
						t.Fatalf("frame = %+v", fr)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the pairing did not hold across the relay's restart; the relay's log:\n%s", r.log())
				}
			}
			phone.write(t, ToRole{Reply: &Reply{ID: 2, Chat: second.ID, Text: "Back again."}})
			if fr := phone.until(t, 10*time.Second, "the reply's outcome", func(f FromRole) bool { return f.Sent != nil }); fr.Sent.Error != "" {
				t.Fatalf("sent = %+v", fr.Sent)
			}
			if got := k.out(r, k.person); !slices.Contains(got, "Back again.") {
				t.Fatalf("the service was sent %v, want the answer after the restart", got)
			}
			for _, secret := range []string{second.Token, first.Token, "what is on today?", "Nothing today."} {
				if strings.Contains(r.log(), secret) {
					t.Errorf("the relay's log carries %q", secret)
				}
			}
		})
	}
}

// A pairing document of another relay's key is refused before any
// credential leaves, with the real relay on the other end.
func TestRealRelayIsRefusedWhenItsKeyIsNotThePairedOne(t *testing.T) {
	r := startE2ERelay(t)
	other := startE2ERelay(t)
	// This pairing names the other relay's key, and this relay's address.
	role := serveRoleWith(t, Config{API: "ws://" + r.addr}, Start{Kind: KindSMS, Token: other.docs["laptop"], Server: testRelayURL})
	select {
	case err := <-role.done:
		if err == nil {
			t.Fatal("the role served a relay that is not the paired one")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the role kept going")
	}
}
