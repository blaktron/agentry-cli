package messenger

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Google Chat through the person's own Chat app in their own Google Cloud
// project: the app publishes its events to a Pub/Sub topic, the role reads
// a pull subscription of that topic and answers through the Chat API, both
// with the app's service account. No address of the person's own is needed.
// The credential is the account's key, cut down to the fields the role reads,
// and the subscription's name, one JSON document (PubSubCredential).

// The three addresses the role reaches, and the one scope each API takes.
const (
	pubsubAPI      = "https://pubsub.googleapis.com"
	chatAPI        = "https://chat.googleapis.com"
	googleTokenURL = "https://oauth2.googleapis.com/token"
	pubsubScopes   = "https://www.googleapis.com/auth/pubsub https://www.googleapis.com/auth/chat.bot"
)

// pubsubPollWait is how long the role waits for one pull's answer; Pub/Sub
// holds a pull open until a message is there or it gives up. A variable so a
// test need not wait.
var pubsubPollWait = 95 * time.Second

// pubsubMaxMessages bounds one pull.
const pubsubMaxMessages = 10

var (
	subscriptionName = regexp.MustCompile(`^projects/[a-z][a-z0-9.:-]{4,60}[a-z0-9]/subscriptions/[A-Za-z][A-Za-z0-9._~+%-]{2,254}$`)
	chatSpaceName    = regexp.MustCompile(`^spaces/[A-Za-z0-9_-]{1,64}$`)
)

// PubSubCredential is a Google Chat Pub/Sub messenger's credential as the
// keychain keeps it: the service account's key, cut down to the fields the role
// reads (serviceAccountKey), and the subscription's full name. A credential
// kept with the whole key file reads the same: the other fields are ignored.
type PubSubCredential struct {
	Subscription string          `json:"subscription"`
	Key          json.RawMessage `json:"key"`
}

// serviceAccountKey is what the role reads of a key file: the account's
// address and private key to sign the assertion, and the key's id for its
// header. Everything else in the file (the project, the client id, the
// certificate and sign-in addresses) is never used, since the token address
// is Google's alone.
type serviceAccountKey struct {
	Type        string `json:"type"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	PrivateID   string `json:"private_key_id,omitempty"`
}

// keychainSecretLimit is the most a credential may hold: Windows Credential
// Manager keeps 2560 bytes at most, and a secret is never split over entries.
const keychainSecretLimit = 2560

// NewPubSubCredential joins a service account's key file and a subscription
// into the credential, refusing either when it is not one.
func NewPubSubCredential(keyFile, subscription string) (string, error) {
	subscription = strings.TrimSpace(subscription)
	if !subscriptionName.MatchString(subscription) {
		return "", errors.New("the subscription is named as projects/<project>/subscriptions/<name>")
	}
	var full serviceAccountKey
	if err := json.Unmarshal([]byte(keyFile), &full); err != nil {
		return "", errors.New("that is not a service account's key file: it is the JSON file Google Cloud downloads")
	}
	cred := PubSubCredential{Subscription: subscription, Key: json.RawMessage(mustJSON(full))}
	if _, _, err := parsePubSubCredential(mustJSON(cred)); err != nil {
		return "", err
	}
	out := mustJSON(cred)
	if len(out) > keychainSecretLimit {
		return "", fmt.Errorf("the service account's key is too large for this computer's keychain: the credential is %d bytes and the keychain holds %d at most", len(out), keychainSecretLimit)
	}
	return out, nil
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// parsePubSubCredential reads the credential and the account's RSA key.
func parsePubSubCredential(s string) (PubSubCredential, *rsa.PrivateKey, error) {
	var c PubSubCredential
	if err := json.Unmarshal([]byte(s), &c); err != nil || !subscriptionName.MatchString(c.Subscription) {
		return c, nil, errors.New("that is not a Google Chat credential: it is the service account's key file and the subscription's name")
	}
	var k serviceAccountKey
	if err := json.Unmarshal(c.Key, &k); err != nil || k.Type != "service_account" || k.ClientEmail == "" || k.PrivateKey == "" {
		return c, nil, errors.New("that is not a service account's key file: its type is service_account, with a client_email and a private_key")
	}
	if !strings.HasSuffix(k.ClientEmail, ".gserviceaccount.com") {
		return c, nil, errors.New("the key file's client_email is not a service account's")
	}
	block, _ := pem.Decode([]byte(k.PrivateKey))
	if block == nil {
		return c, nil, errors.New("the key file's private_key is not PEM")
	}
	pk, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return c, nil, errors.New("the key file's private_key is not a PKCS#8 key")
	}
	rk, ok := pk.(*rsa.PrivateKey)
	if !ok {
		return c, nil, errors.New("the key file's private_key is not an RSA key")
	}
	return c, rk, nil
}

// pubsubParts are the values to mask: the whole credential and the
// private key's own text.
func pubsubParts(token string) []string {
	parts := []string{token}
	if c, _, err := parsePubSubCredential(token); err == nil {
		var k serviceAccountKey
		if json.Unmarshal(c.Key, &k) == nil {
			parts = append(parts, k.PrivateKey, k.PrivateID)
		}
	}
	return parts
}

// pubsubChat is one Chat app's client.
type pubsubChat struct {
	sub   string
	email string
	keyID string
	key   *rsa.PrivateKey
	// base overrides the three addresses with one (a test's server): the
	// token at /token, Pub/Sub at /v1 and the Chat API at /chatv1.
	base   string
	raw    string
	client *http.Client

	mu     sync.Mutex
	token  string
	expiry time.Time
	// pull is how many messages one pull asks for, 0 for the most.
	pull int
}

func newPubSubChat(base, credential, proxy string) (*pubsubChat, error) {
	c, key, err := parsePubSubCredential(credential)
	if err != nil {
		return nil, err
	}
	var k serviceAccountKey
	_ = json.Unmarshal(c.Key, &k)
	hc, err := newHTTPClient(proxy, pubsubPollWait+10*time.Second)
	if err != nil {
		return nil, err
	}
	return &pubsubChat{sub: c.Subscription, email: k.ClientEmail, keyID: k.PrivateID, key: key, base: strings.TrimRight(base, "/"), raw: credential, client: hc}, nil
}

func (g *pubsubChat) scrub(text string) string {
	return scrubber("the credential", pubsubParts(g.raw)...)(text)
}

func (g *pubsubChat) tokenURL() string {
	if g.base != "" {
		return g.base + "/token"
	}
	return googleTokenURL
}

func (g *pubsubChat) pubsubURL(path string) string {
	if g.base != "" {
		return g.base + "/v1/" + path
	}
	return pubsubAPI + "/v1/" + path
}

func (g *pubsubChat) chatURL(path string) string {
	if g.base != "" {
		return g.base + "/chatv1/" + path
	}
	return chatAPI + "/v1/" + path
}

// accessToken is a token for both APIs, asked for with a signed assertion
// (RFC 7523) at Google's token address alone, whatever the key file names.
func (g *pubsubChat) accessToken(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token != "" && time.Now().Before(g.expiry.Add(-5*time.Minute)) {
		return g.token, nil
	}
	now := time.Now()
	hdr := map[string]string{"alg": "RS256", "typ": "JWT"}
	if g.keyID != "" {
		hdr["kid"] = g.keyID
	}
	claims := map[string]any{"iss": g.email, "scope": pubsubScopes, "aud": googleTokenURL, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	hb, _ := json.Marshal(hdr)
	cb, _ := json.Marshal(claims)
	signing := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("the key file's private_key could not sign")
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {signing + "." + base64.RawURLEncoding.EncodeToString(sig)}}
	a, err := doBytes(ctx, g.client, http.MethodPost, g.tokenURL(), "", "application/x-www-form-urlencoded", []byte(form.Encode()), callTimeout, "signing in to Google", g.scrub)
	if err != nil {
		return "", err
	}
	var res struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	_ = json.Unmarshal(a.body, &res)
	switch {
	case a.status == http.StatusOK && res.AccessToken != "":
		g.token = res.AccessToken
		g.expiry = now.Add(time.Duration(max(res.ExpiresIn, 60)) * time.Second)
		return g.token, nil
	case a.status == http.StatusBadRequest || a.status == http.StatusUnauthorized:
		return "", refused("Google does not take the service account's key (" + g.scrub(res.Error) + "): it was deleted or disabled")
	}
	return "", &ServiceError{Service: "Google", Method: "signing in", Code: a.status, Description: g.scrub(res.Error), After: retryAfterHeader(a.header)}
}

func (g *pubsubChat) drop() {
	g.mu.Lock()
	g.token = ""
	g.mu.Unlock()
}

// call sends a request with the account's token. A 401 or 403 is the
// service refusing the account; a 429 or 503 says to wait.
func (g *pubsubChat) call(ctx context.Context, method, address, what string, body, out any, timeout time.Duration) error {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return err
	}
	var a answer
	a, err = doJSON(ctx, g.client, method, address, "Bearer "+tok, body, timeout, what, g.scrub)
	if err != nil {
		return err
	}
	switch {
	case a.status/100 == 2 && a.cut && out != nil:
		return &answerTooLarge{prefix: a.body}
	case a.status/100 == 2:
		if out != nil && len(a.body) > 0 {
			if err := json.Unmarshal(a.body, out); err != nil {
				return fmt.Errorf("%s: Google's answer could not be read", what)
			}
		}
		return nil
	case a.status == http.StatusUnauthorized:
		g.drop()
		return &ServiceError{Service: "Google", Method: what, Code: a.status, Description: "the token was not taken"}
	case a.status == http.StatusForbidden || a.status == http.StatusNotFound:
		return refused(what + ": Google answered " + strconv.Itoa(a.status) + ": " + g.reason(a.body) + ": check that the service account may use the subscription (Pub/Sub Subscriber) and is the Chat app's, and that the app is added to the space")
	}
	return &ServiceError{Service: "Google", Method: what, Code: a.status, Description: g.reason(a.body), After: max(retryAfterHeader(a.header), backoffFor(a.status))}
}

// answerTooLarge is a successful answer that was longer than the role reads;
// prefix is the part it read.
type answerTooLarge struct{ prefix []byte }

func (e *answerTooLarge) Error() string { return "Google's answer was longer than the role reads" }

// ackIDPattern finds the complete ackIds in the start of a pull's answer.
var ackIDPattern = regexp.MustCompile(`"ackId"\s*:\s*"([^"\\]{1,1000})"`)

func backoffFor(status int) time.Duration {
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		return 5 * time.Second
	}
	return 0
}

// reason is Google's own description of an error, bounded.
func (g *pubsubChat) reason(b []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	s := e.Error.Status
	if e.Error.Message != "" {
		s += " " + e.Error.Message
	}
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = s[:200]
	}
	return g.scrub(strings.ToValidUTF8(s, ""))
}

func (g *pubsubChat) connect(ctx context.Context) (Ready, error) {
	if err := g.call(ctx, http.MethodGet, g.pubsubURL(g.sub), "reading the subscription", nil, nil, callTimeout); err != nil {
		return Ready{}, err
	}
	return Ready{Account: g.sub, Name: g.email}, nil
}

// chatUser, chatMsg and chatSpace are the parts of Google's Chat resources the
// role reads.
type chatUser struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type chatMsg struct {
	Name         string   `json:"name"`
	Text         string   `json:"text"`
	ArgumentText string   `json:"argumentText"`
	CreateTime   string   `json:"createTime"`
	Sender       chatUser `json:"sender"`
}

type chatSpace struct {
	Name string `json:"name"`
	// Type is the field Google has deprecated for SpaceType; it still
	// carries DM for a direct message with an app.
	Type            string `json:"type"`
	SpaceType       string `json:"spaceType"`
	SingleUserBotDm bool   `json:"singleUserBotDm"`
}

// pubsubEvent is the Chat event a message of the topic carries. An app that
// is not a Workspace add-on gets the Event object itself (a type of MESSAGE,
// the space, the message and the user at the top). An app that is an add-on
// gets the same facts inside "chat", under messagePayload.
type pubsubEvent struct {
	Type    string    `json:"type"`
	User    chatUser  `json:"user"`
	Message chatMsg   `json:"message"`
	Space   chatSpace `json:"space"`
	Chat    *struct {
		User           chatUser `json:"user"`
		MessagePayload *struct {
			Space   chatSpace `json:"space"`
			Message chatMsg   `json:"message"`
		} `json:"messagePayload"`
	} `json:"chat"`
}

func (e pubsubEvent) message() (message, bool) {
	typ, user, sp, msg := e.Type, e.User, e.Space, e.Message
	if e.Chat != nil {
		if e.Chat.MessagePayload == nil {
			return message{}, false
		}
		typ, user = "MESSAGE", e.Chat.User
		sp, msg = e.Chat.MessagePayload.Space, e.Chat.MessagePayload.Message
	}
	if typ != "MESSAGE" {
		return message{}, false
	}
	sender, stype := msg.Sender.Name, msg.Sender.Type
	if sender == "" {
		sender, stype = user.Name, user.Type
	}
	m := message{chat: sp.Name, sender: sender, bot: stype == "BOT"}
	m.direct = chatSpaceName.MatchString(sp.Name) && (sp.Type == "DM" || sp.SpaceType == "DIRECT_MESSAGE" || sp.SingleUserBotDm)
	// A message's text names the app when it was mentioned; the argument
	// text is what follows.
	m.text = strings.TrimSpace(msg.ArgumentText)
	if m.text == "" {
		m.text = strings.TrimSpace(msg.Text)
	}
	if t, err := time.Parse(time.RFC3339Nano, msg.CreateTime); err == nil {
		m.at, m.id = t, t.UnixMicro()
	}
	// Pub/Sub delivers in no order and may deliver twice, so a message is
	// known by its name, which is the same each time, and never by its time.
	if msg.Name != "" {
		h := fnv.New64a()
		_, _ = h.Write([]byte(msg.Name))
		m.id = int64(h.Sum64()>>1) | 1
	}
	return m, true
}

func (g *pubsubChat) listen(ctx context.Context, r *role) error {
	for ctx.Err() == nil {
		var res struct {
			ReceivedMessages []struct {
				AckID   string `json:"ackId"`
				Message struct {
					Data string `json:"data"`
				} `json:"message"`
			} `json:"receivedMessages"`
		}
		err := g.call(ctx, http.MethodPost, g.pubsubURL(g.sub+":pull"), "pulling the subscription", map[string]any{"maxMessages": g.pullSize()}, &res, pubsubPollWait)
		var big *answerTooLarge
		if errors.As(err, &big) {
			// The pull's answer is longer than the role reads. It is not
			// acknowledged, so Google sends it again: ask for one message
			// at a time, and a message that is too long alone is
			// acknowledged and dropped, so the subscription moves on.
			if g.pullSize() > 1 {
				g.setPullSize(1)
				continue
			}
			if m := ackIDPattern.FindSubmatch(big.prefix); m != nil {
				if err := g.call(ctx, http.MethodPost, g.pubsubURL(g.sub+":acknowledge"), "acknowledging", map[string]any{"ackIds": []string{string(m[1])}}, nil, callTimeout); err != nil {
					return err
				}
				r.drop(DroppedTooLarge)
				r.up()
				continue
			}
			return errors.New("the answer from Google was longer than the role reads, and names no message to acknowledge")
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		r.up()
		if len(res.ReceivedMessages) == 0 {
			continue
		}
		// Every message is acknowledged at once, taken or not: a chat
		// message that is delivered twice would be a turn twice.
		ids := make([]string, 0, len(res.ReceivedMessages))
		for _, rm := range res.ReceivedMessages {
			ids = append(ids, rm.AckID)
		}
		if err := g.call(ctx, http.MethodPost, g.pubsubURL(g.sub+":acknowledge"), "acknowledging", map[string]any{"ackIds": ids}, nil, callTimeout); err != nil {
			return err
		}
		for _, rm := range res.ReceivedMessages {
			data, err := base64.StdEncoding.DecodeString(rm.Message.Data)
			if err != nil {
				r.drop(DroppedNoText)
				continue
			}
			var ev pubsubEvent
			if json.Unmarshal(data, &ev) != nil {
				r.drop(DroppedNoText)
				continue
			}
			if m, ok := ev.message(); ok {
				r.pass(m)
			}
		}
	}
	return ctx.Err()
}

func (g *pubsubChat) pullSize() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pull == 0 {
		return pubsubMaxMessages
	}
	return g.pull
}

func (g *pubsubChat) setPullSize(n int) {
	g.mu.Lock()
	g.pull = n
	g.mu.Unlock()
}

func (g *pubsubChat) send(ctx context.Context, chat string, p Part) error {
	if !chatSpaceName.MatchString(chat) {
		return errors.New("not a Chat space")
	}
	return g.call(ctx, http.MethodPost, g.chatURL(chat+"/messages"), "sending a message", map[string]string{"text": p.Plain}, nil, callTimeout)
}

func (g *pubsubChat) typing(context.Context, string) error { return nil }

func (g *pubsubChat) fetch(context.Context, fileRef) (io.ReadCloser, error) {
	return nil, errors.New("this route carries text only")
}

func (g *pubsubChat) sendFile(context.Context, string, outFile) error {
	return errors.New("this route carries text only")
}
