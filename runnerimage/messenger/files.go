package messenger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"path"
	"strings"
	"sync"
	"time"
)

// fileRef is a file a service says came with a message: how to fetch it, and
// what the service called it. Which of id and url a kind uses is its own.
type fileRef struct {
	kind string
	name string
	mime string
	size int64
	id   string
	url  string
}

// outFile is a file the agent sends: its bytes are held whole, at most
// MaxFileBytes.
type outFile struct {
	name    string
	mime    string
	caption string
	data    []byte
}

// errFileTooBig says a file is larger than the service lets the role take
// or send.
var errFileTooBig = errors.New("the file is larger than this messenger takes")

// fileKindOf is the sort a file is named by from its type and the service's
// own word for it: a voice note is audio, a picture is an image.
func fileKindOf(mimeType, service string) string {
	switch {
	case service == FileKindVoice:
		return FileKindVoice
	case strings.HasPrefix(mimeType, "image/"):
		return FileKindImage
	case strings.HasPrefix(mimeType, "audio/"):
		return FileKindAudio
	case strings.HasPrefix(mimeType, "video/"):
		return FileKindVideo
	}
	return FileKindFile
}

// extFor is the extension a type has, "" for one the role does not know.
func extFor(mimeType string) string {
	base, _, _ := strings.Cut(mimeType, ";")
	base = strings.TrimSpace(strings.ToLower(base))
	switch base {
	case "image/jpeg":
		return ".jpg"
	case "audio/ogg", "audio/opus":
		return ".ogg"
	case "audio/mpeg":
		return ".mp3"
	case "audio/mp4", "audio/x-m4a":
		return ".m4a"
	case "video/mp4":
		return ".mp4"
	}
	if exts, err := mime.ExtensionsByType(base); err == nil && len(exts) > 0 {
		return exts[0]
	}
	return ""
}

// mimeOf is the type a name says, "" when it says none.
func mimeOf(name string) string {
	if t := mime.TypeByExtension(strings.ToLower(path.Ext(name))); t != "" {
		return t
	}
	return ""
}

// sendFileIn writes ref's bytes, read from body, as chunks of file id for
// the message msg, and ends it; a file longer than max, or a body that
// fails, ends it with its reason instead, whatever was written before.
func (r *role) sendFileIn(id uint64, msg int64, m message, ref fileRef, body io.Reader, max int64) {
	base := FileIn{ID: id, Msg: msg, Chat: m.chat, Sender: m.sender, Kind: ref.kind, Name: ref.name, Mime: ref.mime, Size: ref.size}
	buf := make([]byte, MaxFileChunk)
	var total int64
	seq := 0
	for {
		n, err := io.ReadFull(body, buf)
		if n > 0 {
			total += int64(n)
			if total > max {
				r.endFile(base, seq, FileTooBig)
				return
			}
			c := base
			c.Seq, c.Data = seq, buf[:n]
			if werr := r.w.Write(FromRole{File: &c}); werr != nil {
				return
			}
			seq++
		}
		switch {
		case err == nil:
			continue
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			end := base
			end.Seq, end.Last = seq, true
			_ = r.w.Write(FromRole{File: &end})
			return
		default:
			r.logf("a file could not be read from the service: %s", err)
			r.endFile(base, seq, FileNotTaken)
			return
		}
	}
}

// endFile ends file base with why, and nothing of it is kept.
func (r *role) endFile(base FileIn, seq int, why string) {
	base.Seq, base.Data, base.Error = seq, nil, why
	_ = r.w.Write(FromRole{File: &base})
}

// fileLimits are the sizes a kind takes: the files it passes on from the
// person, and the files it sends them.
func (r *role) maxIn() int64  { return min(r.kind.MaxFileIn, MaxFileBytes) }
func (r *role) maxOut() int64 { return min(r.kind.MaxFileOut, MaxFileBytes) }

// takeFiles passes on the files that came with a message from the paired
// person, at most MaxFilesPerMessage of them, each ended with its reason
// when the role could not take it; it answers how many it passed on or
// ended. Nothing is downloaded for a message from anyone else.
func (r *role) takeFiles(ctx context.Context, m message) int {
	n := 0
	for _, ref := range m.files {
		id := r.fileID()
		if n >= MaxFilesPerMessage {
			r.endFile(FileIn{ID: id, Msg: m.id, Chat: m.chat, Sender: m.sender, Kind: ref.kind, Name: ref.name}, 0, FileTooMany)
			n++
			continue
		}
		n++
		if ref.size > r.maxIn() {
			r.endFile(FileIn{ID: id, Msg: m.id, Chat: m.chat, Sender: m.sender, Kind: ref.kind, Name: ref.name, Mime: ref.mime, Size: ref.size}, 0, FileTooBig)
			continue
		}
		body, err := r.c.fetch(ctx, ref)
		if err != nil {
			r.logf("a file could not be fetched: %s", err)
			r.endFile(FileIn{ID: id, Msg: m.id, Chat: m.chat, Sender: m.sender, Kind: ref.kind, Name: ref.name, Mime: ref.mime, Size: ref.size}, 0, FileNotTaken)
			continue
		}
		r.sendFileIn(id, m.id, m, ref, body, r.maxIn())
		_ = body.Close()
	}
	return n
}

// fileID is the next file's id on this link.
func (r *role) fileID() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files++
	return r.files
}

// incoming is a file the supervisor is giving the role, chunk by chunk.
type incoming struct {
	next int
	chat string
	name string
	mime string
	cap  string
	data []byte
	at   time.Time
}

// fileAssembly holds the files being given to the role. At most
// maxAssembling are held, each at most MaxFileBytes, and one that has not
// ended within assemblyHeld is dropped.
type fileAssembly struct {
	mu    sync.Mutex
	files map[uint64]*incoming
	// dead are the files already refused, whose remaining chunks are
	// dropped without another answer; the file's last chunk forgets it.
	dead map[uint64]bool
}

const (
	maxAssembling = 2
	assemblyHeld  = 2 * time.Minute
)

// add takes a chunk. It answers the whole file when the chunk ends it, and
// why the file was refused otherwise.
func (a *fileAssembly) add(c FileOut, max int64) (*incoming, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.files == nil {
		a.files, a.dead = map[uint64]*incoming{}, map[uint64]bool{}
	}
	if a.dead[c.ID] {
		if c.Last {
			delete(a.dead, c.ID)
		}
		return nil, errSilent
	}
	f, err := a.take(c, max)
	if err != nil && !c.Last {
		a.dead[c.ID] = true
	}
	return f, err
}

// refuse marks file id refused, so the rest of its chunks are dropped.
func (a *fileAssembly) refuse(c FileOut) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dead == nil {
		a.files, a.dead = map[uint64]*incoming{}, map[uint64]bool{}
	}
	if c.Last {
		delete(a.dead, c.ID)
	} else {
		a.dead[c.ID] = true
	}
}

// errSilent is a chunk of a file already refused: dropped without a word.
var errSilent = errors.New("a chunk of a file already refused")

func (a *fileAssembly) take(c FileOut, max int64) (*incoming, error) {
	now := time.Now()
	for id, f := range a.files {
		if now.Sub(f.at) > assemblyHeld {
			delete(a.files, id)
		}
	}
	f, ok := a.files[c.ID]
	if !ok {
		if c.Seq != 0 {
			return nil, errors.New("a file's chunks did not begin at its first")
		}
		if len(a.files) >= maxAssembling {
			return nil, errors.New("too many files at once")
		}
		f = &incoming{chat: c.Chat, name: c.Name, mime: c.Mime, cap: c.Caption, at: now}
		a.files[c.ID] = f
	}
	if c.Seq != f.next || c.Chat != f.chat {
		delete(a.files, c.ID)
		return nil, errors.New("a file's chunks were out of order")
	}
	if int64(len(f.data)+len(c.Data)) > max {
		delete(a.files, c.ID)
		return nil, errFileTooBig
	}
	f.data = append(f.data, c.Data...)
	f.next++
	f.at = now
	if c.Last {
		delete(a.files, c.ID)
		return f, nil
	}
	return nil, nil
}

// sendFile gives the file to the service for the paired person's chat, in
// the service's own way, and answers how it went.
func (r *role) sendFile(ctx context.Context, peer *Peer, c FileOut) *Sent {
	if peer == nil || c.Chat != peer.Chat {
		if r.assembly.silent(c.ID) {
			r.assembly.refuse(c)
			return nil
		}
		r.assembly.refuse(c)
		return &Sent{ID: c.ID, Error: "not the paired person's chat"}
	}
	f, err := r.assembly.add(c, r.maxOut())
	switch {
	case errors.Is(err, errSilent):
		return nil
	case errors.Is(err, errFileTooBig):
		return &Sent{ID: c.ID, Error: fmt.Sprintf("%s takes files of %d MiB at most", r.kind.Title, r.maxOut()>>20)}
	case err != nil:
		return &Sent{ID: c.ID, Error: err.Error()}
	case f == nil:
		return nil
	}
	of := outFile{name: f.name, mime: f.mime, caption: f.cap, data: f.data}
	if of.mime == "" {
		of.mime = mimeOf(of.name)
	}
	if of.mime == "" {
		of.mime = "application/octet-stream"
	}
	err = r.c.sendFile(ctx, peer.Chat, of)
	if d := retryAfter(err); d > 0 && d <= maxBackoff && sleep(ctx, d) {
		err = r.c.sendFile(ctx, peer.Chat, of)
	}
	if err != nil {
		return &Sent{ID: c.ID, Error: err.Error()}
	}
	return &Sent{ID: c.ID, Parts: 1}
}

// silent says file id was refused already.
func (a *fileAssembly) silent(id uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dead[id]
}
