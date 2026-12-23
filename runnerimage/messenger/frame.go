package messenger

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// The link between the role and the agent's supervisor is JSON lines over
// the role's standard input and output. The supervisor writes a Start line
// first, which carries the account's credential, then replies, typing and
// pairing changes; the role writes its ready line, then the messages it
// accepted, the pairing codes unpaired senders sent, the messages it
// dropped, delivery reports and its connection's state; files cross it in
// chunks. Each line holds exactly one of them, and a line that holds
// anything else, or a field neither side knows, is refused. Nothing on the
// link names a tool, a roster entry, a grant or the agent's lifecycle, so a
// message from the service can only ever become a turn's text and the bytes
// of files, which the supervisor checks before the agent sees them.

// MaxLine bounds one line of the link either way.
const MaxLine = 256 << 10

// MaxInboundText bounds the text of one message the role passes on; a
// longer one is cut, and says so.
const MaxInboundText = 16 << 10

// Peer is the person's own account on the messenger, paired with the agent:
// the sender the role passes messages from, and the chat its replies go to.
type Peer struct {
	Sender string `json:"sender"`
	Chat   string `json:"chat"`
}

// Start is the supervisor's first line: the kind, the account's credential,
// the account's own server where the kind has one (a Matrix homeserver's
// https:// address), and the paired person, if any.
type Start struct {
	Kind   string `json:"kind"`
	Token  string `json:"token"`
	Server string `json:"server,omitempty"`
	Peer   *Peer  `json:"peer,omitempty"`
	// Binding is the token a relay gave when it paired the person, for a
	// kind that pairs through a relay: the role presents it each time it
	// connects.
	Binding *Binding `json:"binding,omitempty"`
}

// Binding is a relay's pairing of the person's account with the agent: its
// id on the relay and the token that proves it.
type Binding struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

// OfferRequest asks a role whose relay makes the pairing code to open an
// offer for Seconds.
type OfferRequest struct {
	Seconds int `json:"seconds"`
	// Agent names the agent the pairing is for, as the relay lists it.
	Agent string `json:"agent"`
}

// Reply is an answer for the paired person's chat. ID names its Sent report.
type Reply struct {
	ID   uint64 `json:"id"`
	Chat string `json:"chat"`
	Text string `json:"text"`
}

// Typing shows the paired person's chat that the agent is answering.
type Typing struct {
	Chat string `json:"chat"`
}

// Paired names the person paired from now on, or none.
type Paired struct {
	Peer *Peer `json:"peer,omitempty"`
}

// ToRole is one line the supervisor writes.
type ToRole struct {
	Start  *Start   `json:"start,omitempty"`
	Reply  *Reply   `json:"reply,omitempty"`
	Typing *Typing  `json:"typing,omitempty"`
	Paired *Paired  `json:"paired,omitempty"`
	File   *FileOut `json:"file,omitempty"`
	// Offer asks the role to open a pairing with its relay.
	Offer *OfferRequest `json:"offer,omitempty"`
}

// Ready is the role's first line, once the service took the credential:
// the account's own id and name there.
type Ready struct {
	Account string `json:"account"`
	Name    string `json:"name,omitempty"`
}

// The files that cross the link, one chunk a line: a file the paired person
// sent is written by the role in FileIn chunks ahead of the Inbound line of
// its message, and a file the agent sends is given to the role in FileOut
// chunks ahead of the line that names it. A chunk's bytes are base64 in the
// JSON, at most MaxFileChunk of them raw.
const MaxFileChunk = 96 << 10

// MaxFileBytes bounds one file either way, whatever a service takes.
const MaxFileBytes = 25 << 20

// MaxFilesPerMessage bounds the files one message of the paired person
// passes on; more are dropped.
const MaxFilesPerMessage = 5

// The sorts of a file, as the role names what the person sent.
const (
	FileKindFile  = "file"
	FileKindImage = "image"
	FileKindVoice = "voice"
	FileKindAudio = "audio"
	FileKindVideo = "video"
)

// FileIn is one chunk of a file the paired person sent, or the end of one
// the role could not take. ID names the file on this link and Msg the
// message it came with (Inbound.ID); the chunks of one file are in order
// from Seq 0, and Last ends it. Error, set on a chunk with no bytes, ends
// the file with why the role did not pass it on.
type FileIn struct {
	ID     uint64 `json:"id"`
	Msg    int64  `json:"msg,omitempty"`
	Chat   string `json:"chat"`
	Sender string `json:"sender"`
	Kind   string `json:"kind,omitempty"`
	Name   string `json:"name,omitempty"`
	Mime   string `json:"mime,omitempty"`
	// Size is the size the service declared, 0 when it did not.
	Size  int64  `json:"size,omitempty"`
	Seq   int    `json:"seq"`
	Data  []byte `json:"data,omitempty"`
	Last  bool   `json:"last,omitempty"`
	Error string `json:"error,omitempty"`
}

// The reasons the role gives for a file it did not pass on.
const (
	FileTooBig   = "too-big"
	FileTooMany  = "too-many"
	FileNotTaken = "not-taken"
)

// FileOut is one chunk of a file for the paired person's chat. The role
// holds the chunks until Last, then sends the file with Caption, and says
// how it went in a Sent line for ID.
type FileOut struct {
	ID      uint64 `json:"id"`
	Chat    string `json:"chat"`
	Name    string `json:"name,omitempty"`
	Mime    string `json:"mime,omitempty"`
	Caption string `json:"caption,omitempty"`
	Seq     int    `json:"seq"`
	Data    []byte `json:"data,omitempty"`
	Last    bool   `json:"last,omitempty"`
}

// Inbound is a message from the paired person.
type Inbound struct {
	// ID is the message's id in its chat, which grows message by message.
	ID     int64  `json:"id,omitempty"`
	Chat   string `json:"chat"`
	Sender string `json:"sender"`
	Text   string `json:"text"`
	// Cut says the text was longer than MaxInboundText.
	Cut bool `json:"cut,omitempty"`
	// Files is how many files came with the message: the FileIn lines
	// ahead of this one that end with its ID in Msg. The text may be empty
	// when it is not 0.
	Files int `json:"files,omitempty"`
}

// Pairing is a pairing code an unpaired sender sent in a direct message:
// the supervisor alone knows whether it is the code it showed.
type Pairing struct {
	Chat   string `json:"chat"`
	Sender string `json:"sender"`
	Code   string `json:"code"`
}

// The reasons a message is dropped.
const (
	DroppedUnpaired  = "unpaired"     // from a sender who is not paired
	DroppedNotDirect = "not-direct"   // in a group or a channel
	DroppedNoText    = "no-text"      // a sticker, a photo, a voice note
	DroppedCommand   = "command"      // the service's own command (/start)
	DroppedPairings  = "pairing-rate" // more pairing codes than the role passes on
)

// Dropped is a message the role did not pass on, and why: never who sent it
// or what it said.
type Dropped struct {
	Reason string `json:"reason"`
}

// Sent reports a Reply: how many messages it went as, whether it was cut at
// MaxParts, or why it was not sent.
type Sent struct {
	ID    uint64 `json:"id"`
	Parts int    `json:"parts,omitempty"`
	Cut   bool   `json:"cut,omitempty"`
	Error string `json:"error,omitempty"`
}

// State is the connection's state as it changes: connected, or why not.
type State struct {
	Connected bool   `json:"connected"`
	Error     string `json:"error,omitempty"`
}

// OfferMade answers an OfferRequest: the code the relay made, in the form to
// show the person, and when it ends, or why there is none.
type OfferMade struct {
	Code  string `json:"code,omitempty"`
	Until int64  `json:"until,omitempty"`
	Error string `json:"error,omitempty"`
}

// Bound says the relay paired the person's account: the binding, the name
// the service gave the account, and the token to keep.
type Bound struct {
	Binding
	Display string `json:"display,omitempty"`
}

// Renewed is a fresh token for the binding the role holds.
type Renewed struct {
	Binding
}

// Unbound says the relay ended the binding the role holds, or did not take
// its token: Reason is the relay's, in words.
type Unbound struct {
	ID     string `json:"id"`
	Reason string `json:"reason,omitempty"`
}

// FromRole is one line the role writes.
type FromRole struct {
	Ready   *Ready   `json:"ready,omitempty"`
	Inbound *Inbound `json:"inbound,omitempty"`
	Pairing *Pairing `json:"pairing,omitempty"`
	Dropped *Dropped `json:"dropped,omitempty"`
	Sent    *Sent    `json:"sent,omitempty"`
	State   *State   `json:"state,omitempty"`
	File    *FileIn  `json:"file,omitempty"`
	// Offer, Bound, Renewed and Unbound are a relay's pairing, as it
	// happens.
	Offer   *OfferMade `json:"offer,omitempty"`
	Bound   *Bound     `json:"bound,omitempty"`
	Renewed *Renewed   `json:"renewed,omitempty"`
	Unbound *Unbound   `json:"unbound,omitempty"`
}

// errFrame refuses a line that is not exactly one frame.
var errFrame = errors.New("a line of the messenger link is not exactly one frame")

// ReadToRole decodes one line the supervisor wrote, strictly.
func ReadToRole(line []byte) (ToRole, error) {
	var f ToRole
	if err := strictDecode(line, &f); err != nil {
		return ToRole{}, err
	}
	if count(f.Start != nil, f.Reply != nil, f.Typing != nil, f.Paired != nil, f.File != nil, f.Offer != nil) != 1 {
		return ToRole{}, errFrame
	}
	return f, nil
}

// ReadFromRole decodes one line the role wrote, strictly.
func ReadFromRole(line []byte) (FromRole, error) {
	var f FromRole
	if err := strictDecode(line, &f); err != nil {
		return FromRole{}, err
	}
	if count(f.Ready != nil, f.Inbound != nil, f.Pairing != nil, f.Dropped != nil, f.Sent != nil, f.State != nil, f.File != nil, f.Offer != nil, f.Bound != nil, f.Renewed != nil, f.Unbound != nil) != 1 {
		return FromRole{}, errFrame
	}
	return f, nil
}

func strictDecode(line []byte, v any) error {
	if len(line) > MaxLine {
		return fmt.Errorf("a line of the messenger link is longer than %d bytes", MaxLine)
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errFrame
	}
	return nil
}

func count(set ...bool) int {
	n := 0
	for _, s := range set {
		if s {
			n++
		}
	}
	return n
}

// Writer writes frames as lines, one at a time.
type Writer struct {
	mu sync.Mutex
	w  io.Writer
}

// NewWriter writes frames to w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// Write writes one frame as a line.
func (w *Writer) Write(frame any) error {
	b, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	if len(b) >= MaxLine {
		return fmt.Errorf("a frame of %d bytes is longer than the messenger link carries", len(b))
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err = w.w.Write(append(b, '\n'))
	return err
}
