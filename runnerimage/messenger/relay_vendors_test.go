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
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// e2eVendors is a fake Microsoft (Bot Framework key set and token issuer,
// and the Bot Connector's reply API), Google (the Chat app's signing keys,
// the token endpoint and the Chat API) and Twilio, on one TLS server. The
// relay is told to trust its certificate and to use its addresses.
type e2eVendors struct {
	t     *testing.T
	srv   *httptest.Server
	msKey *rsa.PrivateKey
	gKey  *rsa.PrivateKey
	saKey *rsa.PrivateKey

	mu    sync.Mutex
	calls []e2eCall
}

type e2eCall struct {
	Path, Body string
	Form       url.Values
}

const (
	e2eMSKid = "ms-key-1"
	e2eGKid  = "g-key-1"
)

func newE2EVendors(t *testing.T) *e2eVendors {
	t.Helper()
	v := &e2eVendors{t: t}
	for _, k := range []**rsa.PrivateKey{&v.msKey, &v.gKey, &v.saKey} {
		var err error
		if *k, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			t.Fatal(err)
		}
	}
	v.srv = httptest.NewTLSServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.srv.Close)
	return v
}

func jwk(pub *rsa.PublicKey, kid string, endorse []string) map[string]any {
	m := map[string]any{"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())}
	if endorse != nil {
		m["endorsements"] = endorse
	}
	return m
}

func (v *e2eVendors) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c := e2eCall{Path: r.URL.Path, Body: string(body)}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		c.Form, _ = url.ParseQuery(string(body))
	}
	v.mu.Lock()
	v.calls = append(v.calls, c)
	v.mu.Unlock()
	switch {
	case r.URL.Path == "/bf/openid":
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": "https://api.botframework.com", "jwks_uri": v.srv.URL + "/bf/keys"})
	case r.URL.Path == "/bf/keys":
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{jwk(&v.msKey.PublicKey, e2eMSKid, []string{"msteams"})}})
	case r.URL.Path == "/ms/token":
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ms-access-token", "expires_in": 3600})
	case strings.HasPrefix(r.URL.Path, "/teams/v3/conversations/"):
		w.WriteHeader(http.StatusCreated)
	case r.URL.Path == "/g/certs":
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{jwk(&v.gKey.PublicKey, e2eGKid, nil)}})
	case r.URL.Path == "/g/token":
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "g-access-token", "expires_in": 3600})
	case strings.HasPrefix(r.URL.Path, "/g/v1/spaces/"):
		_ = json.NewEncoder(w).Encode(map[string]string{"name": "x"})
	case strings.HasSuffix(r.URL.Path, "/Messages.json"):
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"sid":"SM1"}`))
	default:
		http.NotFound(w, r)
	}
}

// sentTo is the bodies the fake services received on paths with prefix.
func (v *e2eVendors) sentTo(prefix string) []e2eCall {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []e2eCall
	for _, c := range v.calls {
		if strings.HasPrefix(c.Path, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// caPEM is the fake services' certificate, for the relay's vendor roots.
func (v *e2eVendors) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: v.srv.Certificate().Raw}))
}

// serviceAccountJSON is the Chat app's service account key.
func (v *e2eVendors) serviceAccountJSON() string {
	der, err := x509.MarshalPKCS8PrivateKey(v.saKey)
	if err != nil {
		v.t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]string{"client_email": "chat-app@project.iam.gserviceaccount.com", "private_key_id": "sa-1",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	return string(b)
}

// signRS256 is a compact JWT signed with key.
func signRS256(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	in := enc(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// teamsToken is the bearer token the Bot Connector sends the relay.
func (v *e2eVendors) teamsToken(appID string) string {
	return signRS256(v.t, v.msKey, e2eMSKid, map[string]any{"iss": "https://api.botframework.com", "aud": appID,
		"exp": time.Now().Add(time.Hour).Unix(), "nbf": time.Now().Add(-time.Minute).Unix(), "serviceurl": v.srv.URL + "/teams/"})
}

// teamsActivity is a personal-scope message the Bot Connector delivers.
func (v *e2eVendors) teamsActivity(id, user, text string) []byte {
	b, _ := json.Marshal(map[string]any{
		"type": "message", "id": id, "timestamp": time.Now().UTC().Format(time.RFC3339), "channelId": "msteams", "serviceUrl": v.srv.URL + "/teams/",
		"text": text, "from": map[string]any{"id": "29:" + user, "name": "Pat", "aadObjectId": user},
		"conversation": map[string]any{"id": "a:conv-" + user, "conversationType": "personal", "tenantId": "tenant-1"},
		"channelData":  map[string]any{"tenant": map[string]any{"id": "tenant-1"}},
	})
	return b
}

// chatToken is the Google-signed ID token Chat sends an HTTP endpoint app.
func (v *e2eVendors) chatToken(audience string) string {
	return signRS256(v.t, v.gKey, e2eGKid, map[string]any{"iss": "https://accounts.google.com", "aud": audience,
		"email": "chat@system.gserviceaccount.com", "email_verified": true, "exp": time.Now().Add(time.Hour).Unix()})
}

// chatEvent is a direct message event of an app that is not an add-on.
func chatEvent(id, user, text string) []byte {
	b, _ := json.Marshal(map[string]any{"type": "MESSAGE", "eventTime": time.Now().UTC().Format(time.RFC3339),
		"space":   map[string]any{"name": "spaces/" + user, "type": "DM", "singleUserBotDm": true},
		"message": map[string]any{"name": "spaces/" + user + "/messages/" + id, "text": text},
		"user":    map[string]any{"name": "users/" + user, "displayName": "Pat", "type": "HUMAN"}})
	return b
}
