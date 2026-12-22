package messenger

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	signalTestAccount = "+15550100"
	signalTestPaired  = "11111111-1111-4111-8111-111111111111"
	signalTestStrange = "22222222-2222-4222-8222-222222222222"
)

// fakeSignal is signal-cli's JSON-RPC daemon on a Unix socket: it answers
// the few requests the role makes, pushes the notifications it is given to
// every connected client, and records every request.
type fakeSignal struct {
	t        *testing.T
	l        net.Listener
	path     string
	accounts string

	mu       sync.Mutex
	requests []map[string]any
	clients  []net.Conn
	sendType string
	data     map[string][]byte
	extra    []string
	// listenFrom is how many connections there were when the role asked for
	// its accounts: the next one is the role's listening connection.
	listenFrom int
}

func startFakeSignal(t *testing.T) *fakeSignal {
	t.Helper()
	dir, err := os.MkdirTemp("", "sg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "socket")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSignal{t: t, l: l, path: path, accounts: fmt.Sprintf(`[{"number":%q,"aci":"33333333-3333-4333-8333-333333333333"}]`, signalTestAccount), data: map[string][]byte{}}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.clients = append(f.clients, c)
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeSignal) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var req struct {
			Method string         `json:"method"`
			ID     string         `json:"id"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		f.mu.Lock()
		f.requests = append(f.requests, map[string]any{"method": req.Method, "params": req.Params})
		f.mu.Unlock()
		var result string
		switch req.Method {
		case "version":
			result = `{"version":"0.14.11"}`
		case "listAccounts":
			f.mu.Lock()
			f.listenFrom = len(f.clients)
			f.mu.Unlock()
			result = f.accounts
		case "send":
			typ := f.sendType
			if typ == "" {
				typ = "SUCCESS"
			}
			result = fmt.Sprintf(`{"timestamp":1,"results":[{"type":%q}]}`, typ)
		case "sendTyping":
			result = `{}`
		case "getAttachment":
			f.mu.Lock()
			b, ok := f.data[fmt.Sprint(req.Params["id"])]
			f.mu.Unlock()
			if !ok {
				_, _ = fmt.Fprintf(c, `{"jsonrpc":"2.0","error":{"code":-1,"message":"no such attachment"},"id":%q}`+"\n", req.ID)
				continue
			}
			result = `"` + base64.StdEncoding.EncodeToString(b) + `"`
		default:
			_, _ = fmt.Fprintf(c, `{"jsonrpc":"2.0","error":{"code":-32601,"message":"Method not implemented"},"id":%q}`+"\n", req.ID)
			continue
		}
		// A notification can arrive between a request and its answer.
		f.mu.Lock()
		extra := f.extra
		f.extra = nil
		f.mu.Unlock()
		for _, e := range extra {
			_, _ = fmt.Fprintln(c, e)
		}
		_, _ = fmt.Fprintf(c, `{"jsonrpc":"2.0","result":%s,"id":%q}`+"\n", result, req.ID)
	}
}

// push sends every connected client a receive notification of env.
func (f *fakeSignal) push(account string, env map[string]any) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "receive", "params": map[string]any{"envelope": env, "account": account}})
	// The role listens on a connection it opens after it has its accounts.
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		if f.listenFrom > 0 && len(f.clients) > f.listenFrom {
			break
		}
		f.mu.Unlock()
		if time.Now().After(deadline) {
			f.t.Fatal("the role never listened")
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer f.mu.Unlock()
	for _, c := range f.clients[f.listenFrom:] {
		_, _ = c.Write(append(append([]byte{}, b...), '\n'))
	}
}

func (f *fakeSignal) called(method string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, r := range f.requests {
		if r["method"] == method {
			out = append(out, r["params"].(map[string]any))
		}
	}
	return out
}

func dm(from, text string) map[string]any {
	return map[string]any{
		"source": from, "sourceUuid": from, "sourceNumber": nil, "timestamp": time.Now().UnixMilli(),
		"dataMessage": map[string]any{"timestamp": time.Now().UnixMilli(), "message": text, "attachments": []any{}},
	}
}

func startSignalRole(t *testing.T, f *fakeSignal, peer *Peer) *roleUnderTest {
	t.Helper()
	return serveRoleWith(t, Config{Socket: f.path}, Start{Kind: KindSignal, Token: signalTestAccount, Peer: peer})
}

var signalPaired = &Peer{Sender: signalTestPaired, Chat: signalTestPaired}

func TestSignalTheRoleSaysWhichAccountItDrives(t *testing.T) {
	f := startFakeSignal(t)
	r := startSignalRole(t, f, nil)
	if got := r.next(t); got.Ready == nil || got.Ready.Account != signalTestAccount || got.Ready.Name != signalTestAccount {
		t.Fatalf("first frame = %+v, want the account's ready line", got)
	}
}

func TestSignalRefusesAnAccountTheDaemonDoesNotHold(t *testing.T) {
	f := startFakeSignal(t)
	f.accounts = `[]`
	inR, inW := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- Serve(t.Context(), inR, &out, nil, Config{Socket: f.path}) }()
	b, _ := json.Marshal(ToRole{Start: &Start{Kind: KindSignal, Token: signalTestAccount}})
	go func() { _, _ = inW.Write(append(b, '\n')) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), TokenRefused) {
			t.Fatalf("err = %v, want the account refused", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the role kept running with no account")
	}
}

func TestSignalNeedsTheDaemonsSocket(t *testing.T) {
	inR, inW := io.Pipe()
	b, _ := json.Marshal(ToRole{Start: &Start{Kind: KindSignal, Token: signalTestAccount}})
	go func() { _, _ = inW.Write(append(b, '\n')) }()
	err := Serve(t.Context(), inR, &bytes.Buffer{}, nil, Config{})
	if err == nil || !strings.Contains(err.Error(), "socket") {
		t.Fatalf("err = %v, want the missing socket named", err)
	}
}

func TestSignalUnpairedSenderNeverReachesTheAgent(t *testing.T) {
	f := startFakeSignal(t)
	r := startSignalRole(t, f, signalPaired)
	r.next(t)
	f.push(signalTestAccount, dm(signalTestStrange, "hello, who are you?"))
	f.push(signalTestAccount, dm(signalTestPaired, "it is me"))
	if got := r.next(t); got.Dropped == nil || got.Dropped.Reason != DroppedUnpaired {
		t.Fatalf("a stranger's message = %+v, want it dropped as unpaired", got)
	}
	if got := r.next(t); got.Inbound == nil || got.Inbound.Text != "it is me" || got.Inbound.Sender != signalTestPaired || got.Inbound.Chat != signalTestPaired {
		t.Fatalf("the paired person's message = %+v, want it passed on", got)
	}
	if n := len(f.called("send")); n != 0 {
		t.Fatalf("the role wrote %d messages to an unpaired sender", n)
	}
}

func TestSignalPassesOverWhatIsNotAConversationWithThePerson(t *testing.T) {
	f := startFakeSignal(t)
	r := startSignalRole(t, f, signalPaired)
	r.next(t)
	group := dm(signalTestPaired, "in a group")
	group["dataMessage"].(map[string]any)["groupInfo"] = map[string]any{"groupId": "abc"}
	f.push(signalTestAccount, group)
	f.push(signalTestAccount, map[string]any{"source": signalTestPaired, "sourceUuid": signalTestPaired, "timestamp": 5, "typingMessage": map[string]any{"action": "STARTED"}})
	f.push(signalTestAccount, map[string]any{"source": signalTestAccount, "timestamp": 5, "syncMessage": map[string]any{"sentMessage": map[string]any{"destination": signalTestAccount, "message": "note to self"}}})
	f.push(signalTestAccount, dm(signalTestPaired, "after"))
	if got := r.next(t); got.Dropped == nil || got.Dropped.Reason != DroppedNotDirect {
		t.Fatalf("a group message = %+v, want it dropped as not direct", got)
	}
	if got := r.next(t); got.Inbound == nil || got.Inbound.Text != "after" {
		t.Fatalf("next = %+v, want only the direct message after the notices", got)
	}
}

func TestSignalIgnoresAnotherAccountsNotifications(t *testing.T) {
	f := startFakeSignal(t)
	r := startSignalRole(t, f, signalPaired)
	r.next(t)
	f.push("+15550199", dm(signalTestPaired, "for someone else's account"))
	f.push(signalTestAccount, dm(signalTestPaired, "for this one"))
	if got := r.next(t); got.Inbound == nil || got.Inbound.Text != "for this one" {
		t.Fatalf("next = %+v, want the message of this account alone", got)
	}
}

func TestSignalAPairingCodeGoesToTheSupervisor(t *testing.T) {
	f := startFakeSignal(t)
	r := startSignalRole(t, f, nil)
	r.next(t)
	f.push(signalTestAccount, dm(signalTestStrange, "abcd efgh"))
	if got := r.next(t); got.Pairing == nil || got.Pairing.Code != "ABCDEFGH" || got.Pairing.Sender != signalTestStrange || got.Pairing.Chat != signalTestStrange {
		t.Fatalf("a code = %+v, want a pairing frame", got)
	}
}

func TestSignalSendsOnlyToThePairedPersonAsPlainText(t *testing.T) {
	f := startFakeSignal(t)
	r := startSignalRole(t, f, signalPaired)
	r.next(t)
	r.write(t, ToRole{Reply: &Reply{ID: 1, Chat: signalTestStrange, Text: "to a stranger"}})
	if got := r.next(t); got.Sent == nil || got.Sent.Error == "" {
		t.Fatalf("a reply to another chat = %+v, want it refused", got)
	}
	r.write(t, ToRole{Reply: &Reply{ID: 2, Chat: signalTestPaired, Text: "**bold** and `code` and [a link](https://example.org)"}})
	if got := r.next(t); got.Sent == nil || got.Sent.Error != "" || got.Sent.Parts != 1 {
		t.Fatalf("a reply to the paired person = %+v, want it sent", got)
	}
	sends := f.called("send")
	if len(sends) != 1 {
		t.Fatalf("%d sends, want one", len(sends))
	}
	p := sends[0]
	if p["account"] != signalTestAccount || fmt.Sprint(p["recipient"]) != "["+signalTestPaired+"]" {
		t.Fatalf("send went to %v from %v", p["recipient"], p["account"])
	}
	if want := "bold and code and a link (https://example.org)"; p["message"] != want {
		t.Fatalf("message = %q, want %q", p["message"], want)
	}
}

func TestSignalSplitsALongAnswerAtItsMessageSize(t *testing.T) {
	f := startFakeSignal(t)
	r := startSignalRole(t, f, signalPaired)
	r.next(t)
	var paras []string
	for range 6 {
		paras = append(paras, strings.Repeat("word ", 150))
	}
	r.write(t, ToRole{Reply: &Reply{ID: 1, Chat: signalTestPaired, Text: strings.Join(paras, "\n\n")}})
	got := r.next(t)
	if got.Sent == nil || got.Sent.Parts < 2 {
		t.Fatalf("a long answer = %+v, want several messages", got)
	}
	for _, p := range f.called("send") {
		if n := len([]rune(p["message"].(string))); n > 2000 {
			t.Fatalf("a message of %d characters, over Signal's 2000", n)
		}
	}
}

func TestSignalAFailedDeliveryIsReportedNotHidden(t *testing.T) {
	f := startFakeSignal(t)
	f.sendType = "IDENTITY_FAILURE"
	r := startSignalRole(t, f, signalPaired)
	r.next(t)
	r.write(t, ToRole{Reply: &Reply{ID: 1, Chat: signalTestPaired, Text: "hi"}})
	if got := r.next(t); got.Sent == nil || !strings.Contains(got.Sent.Error, "safety number") {
		t.Fatalf("sent = %+v, want the safety number named", got.Sent)
	}
}

func TestSignalShowsTypingToThePairedChatAlone(t *testing.T) {
	f := startFakeSignal(t)
	r := startSignalRole(t, f, signalPaired)
	r.next(t)
	r.write(t, ToRole{Typing: &Typing{Chat: signalTestStrange}})
	r.write(t, ToRole{Typing: &Typing{Chat: signalTestPaired}})
	deadline := time.Now().Add(5 * time.Second)
	for len(f.called("sendTyping")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := f.called("sendTyping")
	if len(got) != 1 || fmt.Sprint(got[0]["recipient"]) != "["+signalTestPaired+"]" {
		t.Fatalf("typing = %v, want one, to the paired person", got)
	}
}

func TestSignalAFileArrivesFromThePairedPersonAndGoesOutAsADataURI(t *testing.T) {
	f := startFakeSignal(t)
	payload := pattern(200 << 10)
	f.data["att1"] = payload
	r := startSignalRole(t, f, signalPaired)
	r.next(t)
	env := dm(signalTestPaired, "see the file")
	env["dataMessage"].(map[string]any)["attachments"] = []any{map[string]any{"contentType": "application/pdf", "filename": "plan.pdf", "id": "att1", "size": len(payload)}}
	f.push(signalTestAccount, env)
	files, _, in, meta := gather(t, r)
	if in == nil || in.Text != "see the file" || in.Files != 1 {
		t.Fatalf("inbound = %+v, want the message with one file", in)
	}
	for id, data := range files {
		if !bytes.Equal(data, payload) {
			t.Fatalf("file %d: %d bytes, want the attachment's %d", id, len(data), len(payload))
		}
		if meta[id].Name != "plan.pdf" || meta[id].Mime != "application/pdf" {
			t.Fatalf("file meta = %+v", meta[id])
		}
	}
	if got := f.called("getAttachment"); len(got) != 1 || got[0]["recipient"] != signalTestPaired || got[0]["account"] != signalTestAccount {
		t.Fatalf("getAttachment = %v, want it asked for the paired sender's file", got)
	}
	for _, c := range chunksOf(9, signalTestPaired, "out;1,\\x.txt", "caption", []byte("hello")) {
		r.write(t, c)
	}
	if got := r.next(t); got.Sent == nil || got.Sent.Error != "" {
		t.Fatalf("file sent = %+v", got)
	}
	sends := f.called("send")
	att, _ := sends[len(sends)-1]["attachments"].([]any)
	if len(att) != 1 {
		t.Fatalf("send = %v, want one attachment", sends[len(sends)-1])
	}
	uri := att[0].(string)
	want := "data:text/plain;filename=out_1__x.txt;base64," + base64.StdEncoding.EncodeToString([]byte("hello"))
	if uri != want {
		t.Fatalf("attachment = %q, want %q", uri, want)
	}
	if sends[len(sends)-1]["message"] != "caption" {
		t.Fatalf("caption = %v", sends[len(sends)-1]["message"])
	}
}

func TestSignalAFileFromAnUnpairedSenderIsNeverFetched(t *testing.T) {
	f := startFakeSignal(t)
	f.data["att1"] = []byte("x")
	r := startSignalRole(t, f, signalPaired)
	r.next(t)
	env := dm(signalTestStrange, "")
	env["dataMessage"].(map[string]any)["attachments"] = []any{map[string]any{"contentType": "image/png", "id": "att1", "size": 1}}
	f.push(signalTestAccount, env)
	if got := r.next(t); got.Dropped == nil || got.Dropped.Reason != DroppedUnpaired {
		t.Fatalf("next = %+v, want it dropped", got)
	}
	if n := len(f.called("getAttachment")); n != 0 {
		t.Fatalf("%d attachments fetched for a stranger", n)
	}
}

func TestSignalAnAnswerIsNotMixedWithAMessageThatArrivesBetween(t *testing.T) {
	f := startFakeSignal(t)
	r := startSignalRole(t, f, signalPaired)
	r.next(t)
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "receive", "params": map[string]any{"envelope": dm(signalTestPaired, "meanwhile"), "account": signalTestAccount}})
	f.mu.Lock()
	f.extra = []string{string(b)}
	f.mu.Unlock()
	r.write(t, ToRole{Reply: &Reply{ID: 1, Chat: signalTestPaired, Text: "answer"}})
	if got := r.next(t); got.Sent == nil || got.Sent.Error != "" || got.Sent.Parts != 1 {
		t.Fatalf("sent = %+v, want the answer sent whatever arrived beside it", got)
	}
}

func TestSignalCredentialShapes(t *testing.T) {
	store := strings.Repeat("ab", 16)
	for _, good := range []string{"+15550100 " + store, signalTestPaired + " " + store} {
		if err := CheckCredentialShape(KindSignal, good); err != nil {
			t.Errorf("%q refused: %v", good, err)
		}
	}
	for _, bad := range []string{"", "+15550100", "15550100 " + store, "+15550100 " + store[:30], "+15550100 " + store + " x", "not a number " + store} {
		if err := CheckCredentialShape(KindSignal, bad); err == nil {
			t.Errorf("%q taken", bad)
		}
	}
	if got := CredentialParts(KindSignal, "+15550100 "+store); len(got) != 1 || got[0] != store {
		t.Errorf("parts = %v, want the store's id alone", got)
	}
}

func TestSignalIsASidecarKindWithItsHostsAndNoServer(t *testing.T) {
	k, ok := Lookup("signal")
	if !ok || !k.Sidecar || !k.EndToEnd || k.NamesServer || k.Format != FormatPlain {
		t.Fatalf("signal = %+v", k)
	}
	hosts, err := HostsFor(k, "")
	if err != nil || len(hosts) < 6 {
		t.Fatalf("hosts = %v, %v", hosts, err)
	}
	for _, h := range hosts {
		if !strings.HasSuffix(h, ".signal.org:443") {
			t.Errorf("host %q is not one of Signal's", h)
		}
	}
	if _, err := Check(t.Context(), Credential{Kind: KindSignal, Token: "+15550100 " + strings.Repeat("ab", 16)}, ""); err == nil {
		t.Error("a Signal credential was checked from the CLI's own process")
	}
}
