// Package relayproto is the wire protocol between a messenger relay and a
// device that uses it: the frames, their limits, and the signed messages
// that authenticate each side.
//
// The relay receives the calls Microsoft Teams, Google Chat and Twilio make
// to a public address, and passes each message for a paired person to that
// person's device over a connection the device opened itself, so the device
// needs no public address of its own. The relay holds nothing: a message for
// a device that is not connected is answered "not running" and dropped.
//
// # Transport
//
// The device opens a WebSocket (RFC 6455) to the relay's `/v1/device` path
// over TLS, with no extension and no sub-protocol, and sends no
// authentication in the HTTP request: it authenticates in its first frame.
// Every frame is one WebSocket text message holding one JSON object whose
// `v` is Version and whose `type` names the frame. A frame is at most
// MaxFrameBytes. One host and one port are reached, so the connection
// passes through an allow-listing CONNECT proxy.
//
// # Conversation
//
//	relay  -> device   challenge   a fresh nonce, the methods the relay takes
//	device -> relay    hello       the device's own nonce and the address it dialled
//	relay  -> device   proof       the relay's signature: the device checks it
//	                               before it sends any credential
//	device -> relay    auth        the device's credential, the bindings it holds
//	relay  -> device   welcome     the device's identity, the bindings accepted
//	                   ... then, in either direction, until one side closes:
//	device -> relay    pair_offer  open a pairing; the relay answers with the
//	                               code, in the ack's pair_code
//	relay  -> device   bound       the person sent the code: a binding
//	relay  -> device   renew       a fresh token for a binding the device holds
//	relay  -> device   inbound     a message from a paired person
//	device -> relay    unbind      the person is no longer paired
//	device -> relay    send        a message to a paired person
//	relay  -> device   ack, error  the outcome of a device frame
//
// A frame of a type not listed for its direction closes the connection.
//
// # Authentication
//
// The relay proves itself first. After the device's `hello` (its own fresh
// nonce, EncodeNonce of at least 16 random bytes, and the address it dialled)
// the relay sends `proof`, a signature by its Ed25519 identity key over
// ProofMessage, and the device checks it against the relay key it already
// holds. A device that is not given the expected key by a source it trusts
// (its pairing document, or the service it signed in to over TLS), or whose
// check fails, closes the connection and sends nothing. Only then does the
// device send `auth`.
//
// The proof stops a peer that is not the relay: a server that merely answers
// at the relay's address, or at another address, cannot produce it. It does
// not stop a party that can already terminate TLS for the relay's own name
// and forwards the connection to the real relay, because the signed bytes
// name the address and the nonces, not the TLS session (a relay behind a
// TLS-terminating proxy has no session value to bind). Such a party sees
// every frame; with the key method it can read the messages and drop or
// delay frames, and it can act as the device on that one connection with the
// signature the device made for it, but it cannot make a signature for
// another connection and never sees the device's private key; with the
// account method it also sees the account token the device sends.
//
// A self-hosted relay knows each device by an Ed25519 public key set in its
// configuration; the device proves it holds the private key by signing
// HelloMessage. A hosted relay also accepts an account sign-in: the device
// sends an account token in `auth` and the relay checks it with the account
// service. The device sends the narrowest token the account service issues
// for this use, never the token it signs in to anything else with.
//
// # Bindings
//
// A binding ties one messenger account of one person (a Teams user, a
// Google Chat user, a phone number) to one device and one agent. The relay
// does not store it: when the person sends a pairing code, the relay issues
// the device a binding token, an opaque string the relay authenticated with
// its own key, and the device presents the tokens it holds each time it
// connects. The device keeps its tokens as it keeps a credential.
//
// A token lives for the lifetime the relay announces in `challenge`
// (Limits.BindingSeconds) from its last renewal, and the relay renews it
// over the connection (`renew`, and once after each `welcome`): the device
// replaces the token it holds with each one it receives. A device that stays
// away longer than the lifetime has to pair again. Each pairing carries an
// epoch; the relay refuses a token older than the newest pairing or the last
// unbind it has seen for the same messenger account, for as long as it has
// been running (its memory is all it has).
//
// # Pairing codes
//
// The relay makes the pairing code: CodeLen characters of CodeAlphabet from
// a cryptographic random source, about 54 bits. The device asks with
// `pair_offer` (the kind, the agent, how long the offer stays open) and shows
// the code that comes back in `ack` to the person, who sends it as a message
// to the bot from their own account.
package relayproto

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Version is the protocol version a frame's `v` carries. A relay refuses a
// frame of any other version; a change that an older peer cannot read
// raises it, and a relay serves the version in its challenge's `versions`.
const Version = 1

// Path is the request path of the device connection.
const Path = "/v1/device"

// Limits both sides keep.
const (
	// MaxFrameBytes is the most one frame may hold, in bytes.
	MaxFrameBytes = 64 << 10
	// MaxTextRunes is the most characters of message text a frame carries.
	MaxTextRunes = 8000
	// MaxTokenBytes is the most a binding token or an account token holds.
	MaxTokenBytes = 2048
	// MaxBindings is the most bindings one device presents or holds.
	MaxBindings = 16
	// MaxPendingOffers is the most pairing offers one device may have open.
	MaxPendingOffers = 3
	// MaxOfferSeconds is the longest a pairing offer stays open.
	MaxOfferSeconds = 600
	// MaxIDBytes bounds a frame's `id`, an agent name and a key id.
	MaxIDBytes = 128
)

// The kinds of messenger the relay carries.
const (
	KindTeams      = "teams"
	KindGoogleChat = "googlechat"
	KindSMS        = "sms"
)

// Kinds lists every kind.
var Kinds = []string{KindTeams, KindGoogleChat, KindSMS}

// ValidKind reports whether k names a kind the relay carries.
func ValidKind(k string) bool {
	for _, x := range Kinds {
		if x == k {
			return true
		}
	}
	return false
}

// The authentication methods of `hello`.
const (
	AuthKey     = "key"
	AuthAccount = "account"
)

// The frame types.
const (
	TypeChallenge  = "challenge"
	TypeHello      = "hello"
	TypeProof      = "proof"
	TypeAuth       = "auth"
	TypeWelcome    = "welcome"
	TypeRenew      = "renew"
	TypePairOffer  = "pair_offer"
	TypePairCancel = "pair_cancel"
	TypeUnbind     = "unbind"
	TypeBound      = "bound"
	TypeUnbound    = "unbound"
	TypeInbound    = "inbound"
	TypeSend       = "send"
	TypeAck        = "ack"
	TypeError      = "error"
	TypeSMSAccount = "sms_account"
)

// The error codes of an `error` frame.
const (
	CodeBadFrame      = "bad_frame"
	CodeUnauthorized  = "unauthorized"
	CodeVersion       = "version"
	CodeRate          = "rate_limited"
	CodeNoBinding     = "no_binding"
	CodeTooMany       = "too_many"
	CodeSendFailed    = "send_failed"
	CodeSuperseded    = "superseded"
	CodeTooLarge      = "too_large"
	CodeNotConfigured = "not_configured"
)

// Frame is every frame's envelope. Only the fields a type names are set.
type Frame struct {
	V    int    `json:"v"`
	Type string `json:"type"`
	// ID names a frame the device sent, so the relay's ack or error can
	// refer to it, and names an inbound message.
	ID string `json:"id,omitempty"`
	// Ref is the ID of the device frame an ack or error answers.
	Ref string `json:"ref,omitempty"`

	// challenge
	Nonce    string   `json:"nonce,omitempty"`
	Methods  []string `json:"methods,omitempty"`
	Versions []int    `json:"versions,omitempty"`
	Limits   *Limits  `json:"limits,omitempty"`

	// hello
	ClientNonce string `json:"client_nonce,omitempty"`
	Audience    string `json:"audience,omitempty"`

	// proof
	RelaySignature string `json:"relay_signature,omitempty"`

	// auth
	Auth     *Auth    `json:"auth,omitempty"`
	Bindings []string `json:"bindings,omitempty"`

	// welcome
	DeviceID string     `json:"device_id,omitempty"`
	Accepted []Binding  `json:"accepted,omitempty"`
	Rejected []Rejected `json:"rejected,omitempty"`

	// pair_offer, pair_cancel
	Kind       string `json:"kind,omitempty"`
	Agent      string `json:"agent,omitempty"`
	TTLSeconds int    `json:"ttl_seconds,omitempty"`

	// ack of a pair_offer: the code the person sends, in the form to show
	// them, and when the offer ends.
	PairCode string `json:"pair_code,omitempty"`
	// ExpiresUnix is when an offer ends.
	ExpiresUnix int64 `json:"expires,omitempty"`

	// bound, renew, unbound, inbound, send
	Binding *Binding `json:"binding,omitempty"`
	Token   string   `json:"token,omitempty"`
	Text    string   `json:"text,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	// ReceivedUnix is when the relay accepted an inbound message.
	ReceivedUnix int64 `json:"received,omitempty"`

	// sms_account
	SMS *SMSAccount `json:"sms,omitempty"`

	// ack, error
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	// RetryAfterSeconds says when a rate-limited frame may be sent again.
	RetryAfterSeconds int `json:"retry_after,omitempty"`
}

// Auth is the device's credential in `auth`.
type Auth struct {
	Method string `json:"method"`
	// KeyID and Signature are the key method's: Signature is the base64
	// (standard, padded) Ed25519 signature of HelloMessage.
	KeyID     string `json:"key_id,omitempty"`
	Signature string `json:"signature,omitempty"`
	// Token is the account method's token.
	Token string `json:"token,omitempty"`
}

// Limits are what the relay tells the device it keeps, in `challenge`.
type Limits struct {
	SendPerMinute int `json:"send_per_minute"`
	SendPerHour   int `json:"send_per_hour"`
	MaxTextRunes  int `json:"max_text_runes"`
	// BindingSeconds is how long a binding token lives from its last
	// renewal.
	BindingSeconds int `json:"binding_seconds"`
}

// Binding names one binding. Its ID is stable for one pairing.
type Binding struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Agent string `json:"agent,omitempty"`
	// Display is a name for the person to recognise the account, as the
	// messenger gave it. It carries no credential.
	Display string `json:"display,omitempty"`
}

// Rejected is a binding token the relay did not accept, with the reason.
type Rejected struct {
	Index  int    `json:"index"`
	Reason string `json:"reason"`
}

// SMSAccount registers the Twilio account whose webhook calls the relay
// verifies for this device. The auth token is held in the relay's memory
// for the life of the connection only and is never written or logged.
type SMSAccount struct {
	AccountSID string `json:"account_sid"`
	AuthToken  string `json:"auth_token"`
	// Number is the Twilio number in E.164 form that receives the messages.
	Number string `json:"number"`
}

// Decode parses one frame and checks the limits every frame keeps.
func Decode(b []byte) (*Frame, error) {
	if len(b) > MaxFrameBytes {
		return nil, errors.New("the frame is too large")
	}
	var f Frame
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, errors.New("the frame is not a valid object of this protocol")
	}
	if dec.More() {
		return nil, errors.New("the frame holds more than one value")
	}
	if f.V != Version {
		return nil, fmt.Errorf("the frame's version is %d, not %d", f.V, Version)
	}
	if f.Type == "" {
		return nil, errors.New("the frame has no type")
	}
	if err := f.check(); err != nil {
		return nil, err
	}
	return &f, nil
}

func (f *Frame) check() error {
	for _, s := range []string{f.ID, f.Ref, f.Agent, f.DeviceID} {
		if len(s) > MaxIDBytes {
			return errors.New("a name in the frame is too long")
		}
	}
	if utf8.RuneCountInString(f.Text) > MaxTextRunes {
		return errors.New("the text is too long")
	}
	if len(f.Token) > MaxTokenBytes || (f.Auth != nil && len(f.Auth.Token) > MaxTokenBytes) {
		return errors.New("a token is too long")
	}
	if len(f.Bindings) > MaxBindings {
		return errors.New("too many bindings")
	}
	for _, t := range f.Bindings {
		if len(t) > MaxTokenBytes {
			return errors.New("a token is too long")
		}
	}
	if f.Kind != "" && !ValidKind(f.Kind) {
		return errors.New("the kind is not one the relay carries")
	}
	return nil
}

// Encode writes a frame, setting its version.
func Encode(f *Frame) ([]byte, error) {
	f.V = Version
	b, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxFrameBytes {
		return nil, errors.New("the frame is too large")
	}
	return b, nil
}

// EncodeNonce is the base64 form of a nonce's bytes; both sides write a
// nonce the same way.
func EncodeNonce(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// HelloMessage is what a device signs to prove its key: a domain tag, the
// relay's nonce, the device's own nonce, and the relay address the device
// dialled. Signing the address stops a relay that is not the intended one
// from forwarding the challenge it was given by the real relay.
func HelloMessage(nonce, clientNonce, audience string) []byte {
	return []byte("agentry-relay/1\nhello\n" + nonce + "\n" + clientNonce + "\n" + audience)
}

// ProofMessage is what the relay signs to prove itself to the device: the
// device's own fresh nonce makes the proof one nobody can have recorded.
func ProofMessage(nonce, clientNonce, audience string) []byte {
	return []byte("agentry-relay/1\nproof\n" + nonce + "\n" + clientNonce + "\n" + audience)
}

// SignHello returns the base64 signature a device sends in `auth`.
func SignHello(priv ed25519.PrivateKey, nonce, clientNonce, audience string) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, HelloMessage(nonce, clientNonce, audience)))
}

// VerifyHello reports whether sig is pub's signature of the hello message.
func VerifyHello(pub ed25519.PublicKey, sig, nonce, clientNonce, audience string) bool {
	s, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || len(pub) != ed25519.PublicKeySize || len(s) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, HelloMessage(nonce, clientNonce, audience), s)
}

// SignProof returns the base64 signature the relay sends in `proof`.
func SignProof(priv ed25519.PrivateKey, nonce, clientNonce, audience string) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, ProofMessage(nonce, clientNonce, audience)))
}

// VerifyProof is what a device runs against the relay key it was given by a
// source it trusts, before it sends any credential: false means the peer is
// not the relay the device was set up for.
func VerifyProof(pub ed25519.PublicKey, sig, nonce, clientNonce, audience string) bool {
	s, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || len(pub) != ed25519.PublicKeySize || len(s) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, ProofMessage(nonce, clientNonce, audience), s)
}

// NormalizeCode is a pairing code as the relay compares it: upper case, with
// spaces and hyphens removed.
func NormalizeCode(code string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(code) {
		if r == ' ' || r == '-' || r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// The pairing code the relay makes: CodeLen characters of CodeAlphabet, which
// leaves out the characters read alike (0, 1, I, L, O). 31 characters
// eleven times is about 54 bits.
const (
	CodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	CodeLen      = 11
)

// FormatCode is a code as a person reads it: groups of four, then three.
func FormatCode(code string) string {
	if len(code) != CodeLen {
		return code
	}
	return code[0:4] + "-" + code[4:8] + "-" + code[8:]
}

// Pairing is what a person gives a device so it can use a self-hosted relay:
// the relay's address, the relay's public key (which the device checks the
// relay's proof against), and the key pair the device signs in with. The
// relay's own `device new` command prints one; a hosted relay needs none,
// since the device signs in with an account.
type Pairing struct {
	Version int `json:"version"`
	// RelayURL is the address the device dials and signs as `audience`.
	RelayURL string `json:"relay_url"`
	// RelayKey is the relay's Ed25519 public key, base64.
	RelayKey string `json:"relay_key"`
	// KeyID names the device's key in the relay's configuration.
	KeyID string `json:"key_id"`
	// PrivateKey is the device's Ed25519 seed, base64. It is a credential.
	PrivateKey string `json:"private_key"`
}

// ParsePairing reads a pairing document and returns it with the device's
// private key and the relay's public key.
func ParsePairing(b []byte) (*Pairing, ed25519.PrivateKey, ed25519.PublicKey, error) {
	var p Pairing
	if err := json.Unmarshal(b, &p); err != nil || p.Version != 1 || p.RelayURL == "" || p.KeyID == "" {
		return nil, nil, nil, errors.New("not a relay pairing document")
	}
	seed, err := base64.StdEncoding.DecodeString(p.PrivateKey)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, nil, nil, errors.New("the pairing's private key is not an Ed25519 seed")
	}
	pub, err := base64.StdEncoding.DecodeString(p.RelayKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, nil, nil, errors.New("the pairing's relay key is not an Ed25519 public key")
	}
	return &p, ed25519.NewKeyFromSeed(seed), ed25519.PublicKey(pub), nil
}
