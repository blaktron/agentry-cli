package messenger

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// pattern is n bytes that are not all alike, so a chunk lost or repeated in
// transit changes the whole.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

// gather reads frames until the Inbound line, collecting the files ahead of
// it, whole, by id; errors are the files ended with a reason.
func gather(t *testing.T, r *roleUnderTest) (files map[uint64][]byte, ended map[uint64]string, in *Inbound, meta map[uint64]FileIn) {
	t.Helper()
	files, ended, meta = map[uint64][]byte{}, map[uint64]string{}, map[uint64]FileIn{}
	next := map[uint64]int{}
	for {
		f := r.next(t)
		switch {
		case f.File != nil:
			c := f.File
			if c.Seq != next[c.ID] {
				t.Fatalf("file %d: chunk %d where %d was due", c.ID, c.Seq, next[c.ID])
			}
			next[c.ID]++
			if len(c.Data) > MaxFileChunk {
				t.Fatalf("a chunk of %d bytes", len(c.Data))
			}
			meta[c.ID] = *c
			if c.Error != "" {
				ended[c.ID] = c.Error
				continue
			}
			files[c.ID] = append(files[c.ID], c.Data...)
		case f.Inbound != nil:
			return files, ended, f.Inbound, meta
		default:
			t.Fatalf("a frame ahead of the message: %+v", f)
		}
	}
}

// fileBot is the Bot API with files: it serves what files holds through
// getFile and its file path, and keeps the documents it was sent.
type fileBot struct {
	*fakeBot
	mu        sync.Mutex
	files     map[string][]byte
	fetched   []string
	documents []sentDocument
	refuse    string
}

type sentDocument struct {
	chat, caption, name string
	data                []byte
}

func (b *fileBot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p, ok := strings.CutPrefix(r.URL.Path, "/file/bot"+testToken+"/"); ok {
		b.mu.Lock()
		b.fetched = append(b.fetched, p)
		data, ok := b.files[strings.TrimPrefix(p, "docs/")]
		b.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
		return
	}
	switch strings.TrimPrefix(r.URL.Path, "/bot"+testToken+"/") {
	case "getFile":
		var p struct {
			FileID string `json:"file_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]string{"file_path": "docs/" + p.FileID}})
		return
	case "sendDocument":
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f, h, err := r.FormFile("document")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(f)
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.refuse != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": b.refuse})
			return
		}
		b.documents = append(b.documents, sentDocument{chat: r.FormValue("chat_id"), caption: r.FormValue("caption"), name: h.Filename, data: data})
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]int{"message_id": 1}})
		return
	}
	b.fakeBot.ServeHTTP(w, r)
}

func startFileBot(t *testing.T, peer *Peer) (*fileBot, *roleUnderTest) {
	t.Helper()
	old := telegramPoll
	telegramPoll = 100 * time.Millisecond
	t.Cleanup(func() { telegramPoll = old })
	b := &fileBot{fakeBot: &fakeBot{}, files: map[string][]byte{}}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	return b, serveRole(t, srv.URL, Start{Kind: KindTelegram, Token: testToken, Peer: peer})
}

func TestAFileFromThePairedPersonArrivesInChunksBeforeItsMessage(t *testing.T) {
	b, r := startFileBot(t, paired)
	r.next(t)
	want := pattern(300 << 10)
	b.files["f1"] = want
	m := direct(42, 42, "")
	m.MessageID = 77
	m.Caption = "the quarterly numbers"
	m.Document = &telegramFile{FileID: "f1", FileName: "../../q3 report.pdf", MimeType: "application/pdf", FileSize: int64(len(want))}
	b.queue(m)
	files, ended, in, meta := gather(t, r)
	if len(ended) != 0 || len(files) != 1 {
		t.Fatalf("files = %d, ended = %v", len(files), ended)
	}
	for id, got := range files {
		if !bytes.Equal(got, want) {
			t.Fatalf("file %d came to %d bytes, not the %d sent", id, len(got), len(want))
		}
		if meta[id].Msg != 77 || meta[id].Chat != "42" || meta[id].Sender != "42" || meta[id].Mime != "application/pdf" {
			t.Errorf("meta = %+v", meta[id])
		}
		if !meta[id].Last && meta[id].Error == "" {
			// the last chunk carries Last: gather kept the final one
			t.Errorf("the file's last chunk did not say so: %+v", meta[id])
		}
	}
	if in.Text != "the quarterly numbers" || in.Files != 1 || in.ID != 77 {
		t.Fatalf("inbound = %+v, want the caption as its text and one file", in)
	}
}

func TestAFilesNameIsPassedAsTheServiceGaveItAndLeftToTheSupervisorToMakeSafe(t *testing.T) {
	b, r := startFileBot(t, paired)
	r.next(t)
	b.files["f1"] = []byte("x")
	m := direct(42, 42, "")
	m.Document = &telegramFile{FileID: "f1", FileName: "../../etc/passwd", FileSize: 1}
	b.queue(m)
	_, _, _, meta := gather(t, r)
	for _, c := range meta {
		if c.Name != "../../etc/passwd" {
			t.Errorf("name = %q", c.Name)
		}
	}
}

func TestAFileFromAnUnpairedSenderIsNeverDownloaded(t *testing.T) {
	b, r := startFileBot(t, paired)
	r.next(t)
	b.files["f1"] = pattern(1000)
	m := direct(7, 7, "")
	m.Document = &telegramFile{FileID: "f1", FileName: "a.bin", FileSize: 1000}
	b.queue(m)
	if f := r.next(t); f.Dropped == nil || f.Dropped.Reason != DroppedUnpaired {
		t.Fatalf("a stranger's file = %+v", f)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.fetched) != 0 {
		t.Fatalf("a stranger's file was fetched: %v", b.fetched)
	}
}

func TestAFileOverTheLimitIsEndedWithoutBeingPassedOn(t *testing.T) {
	b, r := startFileBot(t, paired)
	r.next(t)
	// Declared too large: not fetched at all.
	b.files["big"] = []byte("x")
	m := direct(42, 42, "")
	m.Document = &telegramFile{FileID: "big", FileName: "big.iso", FileSize: telegramMaxDownload + 1}
	b.queue(m)
	files, ended, in, _ := gather(t, r)
	if len(files) != 0 || len(ended) != 1 || in.Files != 1 {
		t.Fatalf("files = %d, ended = %v, inbound = %+v", len(files), ended, in)
	}
	for _, why := range ended {
		if why != FileTooBig {
			t.Errorf("reason = %q", why)
		}
	}
	b.mu.Lock()
	n := len(b.fetched)
	b.mu.Unlock()
	if n != 0 {
		t.Fatalf("a file declared too large was fetched")
	}
	// Declared small, but longer than that: ended when it passes the limit.
	b.files["liar"] = make([]byte, telegramMaxDownload+1)
	m = direct(42, 42, "")
	m.Document = &telegramFile{FileID: "liar", FileName: "liar.bin", FileSize: 10}
	b.queue(m)
	_, ended, _, _ = gather(t, r)
	if len(ended) != 1 {
		t.Fatalf("ended = %v", ended)
	}
	for _, why := range ended {
		if why != FileTooBig {
			t.Errorf("reason = %q", why)
		}
	}
}

func TestAPhotoIsTheLargestSizeTheRoleTakesAndAVoiceNoteIsAudio(t *testing.T) {
	b, r := startFileBot(t, paired)
	r.next(t)
	b.files["small"], b.files["mid"], b.files["huge"], b.files["v1"] = pattern(10), pattern(2000), pattern(10), pattern(500)
	m := direct(42, 42, "")
	m.MessageID = 5
	m.Photo = []telegramFile{{FileID: "small", FileSize: 10}, {FileID: "mid", FileSize: 2000}, {FileID: "huge", FileSize: telegramMaxDownload + 5}}
	b.queue(m)
	files, _, _, meta := gather(t, r)
	if len(files) != 1 {
		t.Fatalf("files = %d", len(files))
	}
	for id, got := range files {
		if len(got) != 2000 || meta[id].Kind != FileKindImage || meta[id].Name != "photo-5.jpg" {
			t.Errorf("the photo = %d bytes, %+v", len(got), meta[id])
		}
	}
	v := direct(42, 42, "")
	v.MessageID = 6
	v.Voice = &telegramFile{FileID: "v1", MimeType: "audio/ogg", FileSize: 500}
	b.queue(v)
	files, _, in, meta := gather(t, r)
	for id := range files {
		if meta[id].Kind != FileKindVoice || meta[id].Name != "voice-6.ogg" || meta[id].Mime != "audio/ogg" {
			t.Errorf("the voice note = %+v", meta[id])
		}
	}
	if in.Files != 1 || in.Text != "" {
		t.Fatalf("inbound = %+v", in)
	}
}

// stubClient is a client whose fetch answers from a map.
type stubClient struct {
	bodies  map[string][]byte
	sent    []outFile
	fetched int
}

func (s *stubClient) connect(context.Context) (Ready, error)   { return Ready{}, nil }
func (s *stubClient) listen(context.Context, *role) error      { return nil }
func (s *stubClient) send(context.Context, string, Part) error { return nil }
func (s *stubClient) typing(context.Context, string) error     { return nil }
func (s *stubClient) fetch(_ context.Context, f fileRef) (io.ReadCloser, error) {
	s.fetched++
	b, ok := s.bodies[f.id]
	if !ok {
		return nil, io.ErrUnexpectedEOF
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}
func (s *stubClient) sendFile(_ context.Context, _ string, f outFile) error {
	s.sent = append(s.sent, f)
	return nil
}

func stubRole(c client) (*role, *bytes.Buffer) {
	k, _ := Lookup(KindTelegram)
	var out bytes.Buffer
	r := &role{kind: k, c: c, w: NewWriter(&out), peer: paired, ctx: context.Background()}
	return r, &out
}

func framesOf(t *testing.T, out *bytes.Buffer) []FromRole {
	t.Helper()
	var fs []FromRole
	for _, l := range bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n")) {
		if len(l) == 0 {
			continue
		}
		f, err := ReadFromRole(l)
		if err != nil {
			t.Fatal(err)
		}
		fs = append(fs, f)
	}
	return fs
}

func TestOnlyFiveFilesPassFromOneMessageAndTheRestAreEnded(t *testing.T) {
	c := &stubClient{bodies: map[string][]byte{}}
	var refs []fileRef
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		c.bodies[id] = []byte(id)
		refs = append(refs, fileRef{kind: FileKindFile, name: id + ".txt", id: id, size: 1})
	}
	r, out := stubRole(c)
	if n := r.takeFiles(context.Background(), message{id: 1, chat: "42", sender: "42", files: refs}); n != 7 {
		t.Fatalf("takeFiles = %d, want every file accounted for", n)
	}
	if c.fetched != MaxFilesPerMessage {
		t.Fatalf("fetched %d files, want %d", c.fetched, MaxFilesPerMessage)
	}
	var tooMany int
	for _, f := range framesOf(t, out) {
		if f.File != nil && f.File.Error == FileTooMany {
			tooMany++
		}
	}
	if tooMany != 2 {
		t.Fatalf("%d files ended as too many, want 2", tooMany)
	}
}

func TestAFileTheServiceCannotGiveIsEndedNotTaken(t *testing.T) {
	c := &stubClient{bodies: map[string][]byte{}}
	r, out := stubRole(c)
	r.takeFiles(context.Background(), message{id: 1, chat: "42", sender: "42", files: []fileRef{{id: "gone", name: "a.txt", size: 1}}})
	fs := framesOf(t, out)
	if len(fs) != 1 || fs[0].File == nil || fs[0].File.Error != FileNotTaken {
		t.Fatalf("frames = %+v", fs)
	}
}

func chunksOf(id uint64, chat, name, caption string, data []byte) []ToRole {
	var out []ToRole
	for seq, off := 0, 0; ; seq++ {
		end := min(off+MaxFileChunk, len(data))
		c := FileOut{ID: id, Chat: chat, Name: name, Seq: seq, Data: data[off:end], Last: end == len(data)}
		if seq == 0 {
			c.Caption = caption
		}
		out = append(out, ToRole{File: &c})
		if end == len(data) {
			return out
		}
		off = end
	}
}

func TestAFileGoesOnlyToThePairedPerson(t *testing.T) {
	b, r := startFileBot(t, paired)
	r.next(t)
	data := pattern(300 << 10)
	for _, c := range chunksOf(1, "7", "brief.pdf", "", data) {
		r.write(t, c)
	}
	if f := r.next(t); f.Sent == nil || f.Sent.ID != 1 || f.Sent.Error == "" {
		t.Fatalf("a file for another chat = %+v, want it refused", f)
	}
	for _, c := range chunksOf(2, "42", "brief.pdf", "the morning brief", data) {
		r.write(t, c)
	}
	if f := r.next(t); f.Sent == nil || f.Sent.ID != 2 || f.Sent.Error != "" || f.Sent.Parts != 1 {
		t.Fatalf("a file for the paired person = %+v, want it sent", f.Sent)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.documents) != 1 {
		t.Fatalf("documents = %d", len(b.documents))
	}
	d := b.documents[0]
	if d.chat != "42" || d.caption != "the morning brief" || d.name != "brief.pdf" || !bytes.Equal(d.data, data) {
		t.Fatalf("document = chat %q, caption %q, name %q, %d bytes", d.chat, d.caption, d.name, len(d.data))
	}
}

func TestAFileTheServiceRefusesIsReportedNotSent(t *testing.T) {
	b, r := startFileBot(t, paired)
	r.next(t)
	b.refuse = "Bad Request: file must be non-empty"
	for _, c := range chunksOf(3, "42", "x.txt", "", []byte("x")) {
		r.write(t, c)
	}
	if f := r.next(t); f.Sent == nil || !strings.Contains(f.Sent.Error, "non-empty") || strings.Contains(f.Sent.Error, testToken) {
		t.Fatalf("sent = %+v", f)
	}
}

func TestAFileTooLargeOrOutOfOrderIsRefused(t *testing.T) {
	c := &stubClient{}
	r, out := stubRole(c)
	ctx := context.Background()
	// Chunks that do not begin at the first.
	if s := r.sendFile(ctx, paired, FileOut{ID: 1, Chat: "42", Seq: 1, Data: []byte("x"), Last: true}); s == nil || s.Error == "" {
		t.Fatalf("a file that did not begin at its first chunk = %+v", s)
	}
	// A chunk out of order.
	if s := r.sendFile(ctx, paired, FileOut{ID: 2, Chat: "42", Seq: 0, Data: []byte("x")}); s != nil {
		t.Fatalf("the first chunk answered %+v", s)
	}
	if s := r.sendFile(ctx, paired, FileOut{ID: 2, Chat: "42", Seq: 5, Data: []byte("x"), Last: true}); s == nil || s.Error == "" {
		t.Fatalf("a chunk out of order = %+v", s)
	}
	// Past the limit.
	max := int(r.maxOut())
	var last *Sent
	chunk := make([]byte, MaxFileChunk)
	for seq := 0; last == nil && seq*MaxFileChunk <= max+MaxFileChunk; seq++ {
		last = r.sendFile(ctx, paired, FileOut{ID: 3, Chat: "42", Seq: seq, Data: chunk})
	}
	if last == nil || !strings.Contains(last.Error, "MiB at most") {
		t.Fatalf("a file past the limit = %+v", last)
	}
	if len(c.sent) != 0 {
		t.Fatalf("sent %d files", len(c.sent))
	}
	_ = out
}

func TestFileFramesAreStrict(t *testing.T) {
	for _, line := range []string{
		`{"file":{"id":1,"chat":"42","seq":0,"tool":"grant"}}`,
		`{"file":{"id":1,"chat":"42","seq":0},"reply":{"id":1,"chat":"42","text":"x"}}`,
	} {
		if _, err := ReadToRole([]byte(line)); err == nil {
			t.Errorf("ReadToRole(%s) took it", line)
		}
	}
	for _, line := range []string{
		`{"file":{"id":1,"chat":"42","sender":"42","seq":0,"path":"/etc/passwd"}}`,
		`{"file":{"id":1,"chat":"42","sender":"42","seq":0},"inbound":{"chat":"1","sender":"1","text":"x"}}`,
	} {
		if _, err := ReadFromRole([]byte(line)); err == nil {
			t.Errorf("ReadFromRole(%s) took it", line)
		}
	}
	// A whole chunk's line stays under the link's bound.
	c := FileIn{ID: 1<<63 - 1, Msg: 1 << 62, Chat: strings.Repeat("c", 64), Sender: strings.Repeat("s", 64), Kind: FileKindFile,
		Name: strings.Repeat("n", 255), Mime: strings.Repeat("m", 100), Size: MaxFileBytes, Seq: 1 << 20, Data: pattern(MaxFileChunk), Last: true}
	b, _ := json.Marshal(FromRole{File: &c})
	if len(b) >= MaxLine {
		t.Fatalf("a full chunk's line is %d bytes, the link carries %d", len(b), MaxLine)
	}
}

// multipartOf reads a request's multipart body: its fields and the file part.
func multipartOf(t *testing.T, r *http.Request) (fields map[string]string, filename string, data []byte) {
	t.Helper()
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("content type: %v", err)
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	fields = map[string]string{}
	for {
		p, err := mr.NextPart()
		if err != nil {
			return fields, filename, data
		}
		b, _ := io.ReadAll(p)
		if p.FileName() != "" {
			filename, data = p.FileName(), b
			continue
		}
		fields[p.FormName()] = string(b)
	}
}

// ---- Discord ----

// discordFiles serves attachments and takes a file's upload, over the fake.
type discordFiles struct {
	*fakeDiscord
	mu     sync.Mutex
	bodies map[string][]byte
	asked  []string
	upload struct {
		chat, name string
		fields     map[string]string
		data       []byte
	}
}

func (d *discordFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p, ok := strings.CutPrefix(r.URL.Path, "/cdn/"); ok {
		d.mu.Lock()
		d.asked = append(d.asked, r.Header.Get("Authorization"))
		b, found := d.bodies[p]
		d.mu.Unlock()
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/messages") && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		fields, name, data := multipartOf(t0(d.fakeDiscord), r)
		d.mu.Lock()
		d.upload.chat, d.upload.name, d.upload.fields, d.upload.data = strings.Split(r.URL.Path, "/")[4], name, fields, data
		d.mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"2"}`))
		return
	}
	d.fakeDiscord.ServeHTTP(w, r)
}

func t0(f *fakeDiscord) *testing.T { return f.t }

func TestDiscordAttachmentsArriveAndAVoiceMessageIsAudio(t *testing.T) {
	f := newFakeDiscord(t)
	d := &discordFiles{fakeDiscord: f, bodies: map[string][]byte{"a/report.pdf": pattern(5000), "b/voice.ogg": pattern(700)}}
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	r := serveRole(t, srv.URL, Start{Kind: KindDiscord, Token: discordTestToken, Peer: discordPaired})
	r.next(t)
	m := discordDM("20", "42", "7001", "see attached")
	m["attachments"] = []map[string]any{{"filename": "report.pdf", "size": 5000, "content_type": "application/pdf", "url": srv.URL + "/cdn/a/report.pdf"}}
	f.events <- m
	files, _, in, meta := gather(t, r)
	if len(files) != 1 || in.Text != "see attached" || in.Files != 1 {
		t.Fatalf("files = %d, inbound = %+v", len(files), in)
	}
	for id, got := range files {
		if !bytes.Equal(got, pattern(5000)) || meta[id].Name != "report.pdf" {
			t.Errorf("the attachment = %d bytes, %+v", len(got), meta[id])
		}
	}
	v := discordDM("21", "42", "7001", "")
	v["flags"] = discordVoiceMessage
	v["attachments"] = []map[string]any{{"filename": "voice-message.ogg", "size": 700, "content_type": "audio/ogg", "url": srv.URL + "/cdn/b/voice.ogg"}}
	f.events <- v
	files, _, in, meta = gather(t, r)
	for id := range files {
		if meta[id].Kind != FileKindVoice {
			t.Errorf("voice = %+v", meta[id])
		}
	}
	if in.Files != 1 {
		t.Fatalf("inbound = %+v", in)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, a := range d.asked {
		if a != "" {
			t.Fatalf("the bot's token was sent to the attachment's host: %q", a)
		}
	}
}

func TestDiscordFetchesOnlyFromItsOwnContentHosts(t *testing.T) {
	d, err := newDiscord("", discordTestToken, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"https://evil.example/a.bin", "http://cdn.discordapp.com/a.bin", "https://cdn.discordapp.com.evil.example/a", "file:///etc/passwd", "https://169.254.169.254/latest"} {
		if _, err := d.fetch(context.Background(), fileRef{url: u}); err == nil || !strings.Contains(err.Error(), "content hosts") {
			t.Errorf("fetch(%s) = %v", u, err)
		}
	}
}

func TestDiscordSendsAFileAsAnAttachmentToThePairedChatAlone(t *testing.T) {
	f := newFakeDiscord(t)
	d := &discordFiles{fakeDiscord: f, bodies: map[string][]byte{}}
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	r := serveRole(t, srv.URL, Start{Kind: KindDiscord, Token: discordTestToken, Peer: discordPaired})
	r.next(t)
	data := pattern(40 << 10)
	for _, c := range chunksOf(1, "7001", "brief.pdf", "the brief", data) {
		r.write(t, c)
	}
	if fr := r.next(t); fr.Sent == nil || fr.Sent.Error != "" {
		t.Fatalf("sent = %+v", fr.Sent)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var payload struct {
		Content string         `json:"content"`
		Allowed map[string]any `json:"allowed_mentions"`
	}
	_ = json.Unmarshal([]byte(d.upload.fields["payload_json"]), &payload)
	if d.upload.chat != "7001" || d.upload.name != "brief.pdf" || !bytes.Equal(d.upload.data, data) || payload.Content != "the brief" || len(payload.Allowed["parse"].([]any)) != 0 {
		t.Fatalf("upload = %+v, payload = %+v", d.upload, payload)
	}
}

// ---- Slack ----

type slackFiles struct {
	*fakeSlack
	mu        sync.Mutex
	bodies    map[string][]byte
	asked     []string
	auths     []string
	got       []byte
	form      map[string]string
	completed map[string]any
	scope     bool // refuse the file methods for a missing scope
}

func (s *slackFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case strings.HasPrefix(r.URL.Path, "/files/"):
		s.mu.Lock()
		s.asked = append(s.asked, r.URL.Path)
		s.auths = append(s.auths, r.Header.Get("Authorization"))
		b, ok := s.bodies[strings.TrimPrefix(r.URL.Path, "/files/")]
		s.mu.Unlock()
		if !ok {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>sign in</html>"))
			return
		}
		_, _ = w.Write(b)
	case r.URL.Path == "/api/files.getUploadURLExternal":
		if s.scope {
			write(map[string]any{"ok": false, "error": "missing_scope", "needed": "files:write"})
			return
		}
		_ = r.ParseForm()
		s.mu.Lock()
		s.form = map[string]string{"filename": r.FormValue("filename"), "length": r.FormValue("length"), "auth": r.Header.Get("Authorization")}
		s.mu.Unlock()
		write(map[string]any{"ok": true, "upload_url": "http://" + r.Host + "/upload/F1", "file_id": "F1"})
	case r.URL.Path == "/upload/F1":
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.got = b
		s.mu.Unlock()
		_, _ = w.Write([]byte("OK"))
	case r.URL.Path == "/api/files.completeUploadExternal":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.completed = body
		s.mu.Unlock()
		write(map[string]any{"ok": true})
	default:
		s.fakeSlack.ServeHTTP(w, r)
	}
}

func startSlackFiles(t *testing.T, s *slackFiles, peer *Peer) *roleUnderTest {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.srv = srv
	return serveRole(t, srv.URL, Start{Kind: KindSlack, Token: slackTestCred, Peer: peer})
}

func TestSlackFileShareArrivesWithTheBotsTokenAndANonFileIsNotTaken(t *testing.T) {
	f := newFakeSlack(t)
	s := &slackFiles{fakeSlack: f, bodies: map[string][]byte{"ok.pdf": pattern(3000)}}
	r := startSlackFiles(t, s, slackPaired)
	r.next(t)
	ev := slackIM("U42", "D42", slackNow(1), "here it is")
	ev["subtype"] = "file_share"
	ev["files"] = []map[string]any{
		{"name": "ok.pdf", "mimetype": "application/pdf", "size": 3000, "url_private_download": "http://" + strings.TrimPrefix(f.srv.URL, "http://") + "/files/ok.pdf"},
		{"name": "login.pdf", "mimetype": "application/pdf", "size": 10, "url_private_download": f.srv.URL + "/files/login.pdf"},
	}
	f.events <- ev
	files, ended, in, _ := gather(t, r)
	if in.Text != "here it is" || in.Files != 2 || len(files) != 1 || len(ended) != 1 {
		t.Fatalf("inbound = %+v, files = %d, ended = %v", in, len(files), ended)
	}
	for _, why := range ended {
		if why != FileNotTaken {
			t.Errorf("a sign-in page was %q", why)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.auths) == 0 || s.auths[0] != "Bearer "+slackBotToken {
		t.Fatalf("auths = %v, want the bot's token", s.auths)
	}
}

func TestSlackFetchesOnlyFromItsFilesHost(t *testing.T) {
	sl, err := newSlack("", slackTestCred, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"https://evil.example/f", "https://files.slack.com.evil.example/f", "http://files.slack.com/f"} {
		if _, err := sl.fetch(context.Background(), fileRef{url: u}); err == nil || !strings.Contains(err.Error(), "file hosts") {
			t.Errorf("fetch(%s) = %v", u, err)
		}
	}
}

func TestSlackUploadsAFileInThreeSteps(t *testing.T) {
	s := &slackFiles{fakeSlack: newFakeSlack(t), bodies: map[string][]byte{}}
	r := startSlackFiles(t, s, slackPaired)
	r.next(t)
	data := pattern(70 << 10)
	for _, c := range chunksOf(1, "D42", "brief.pdf", "the brief", data) {
		r.write(t, c)
	}
	if fr := r.next(t); fr.Sent == nil || fr.Sent.Error != "" {
		t.Fatalf("sent = %+v", fr.Sent)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.form["filename"] != "brief.pdf" || s.form["length"] != itoa(int64(len(data))) || s.form["auth"] != "Bearer "+slackBotToken {
		t.Fatalf("step one = %v", s.form)
	}
	if !bytes.Equal(s.got, data) {
		t.Fatalf("the upload was %d bytes", len(s.got))
	}
	if s.completed["channel_id"] != "D42" || s.completed["initial_comment"] != "the brief" {
		t.Fatalf("step three = %v", s.completed)
	}
}

func TestSlackAMissingFileScopeIsReportedAndTheRoleStaysUp(t *testing.T) {
	s := &slackFiles{fakeSlack: newFakeSlack(t), bodies: map[string][]byte{}, scope: true}
	r := startSlackFiles(t, s, slackPaired)
	r.next(t)
	for _, c := range chunksOf(1, "D42", "brief.pdf", "", []byte("x")) {
		r.write(t, c)
	}
	fr := r.next(t)
	if fr.Sent == nil || !strings.Contains(fr.Sent.Error, "files:write") {
		t.Fatalf("sent = %+v", fr.Sent)
	}
	// Still answering.
	r.write(t, ToRole{Reply: &Reply{ID: 2, Chat: "D42", Text: "hello"}})
	if fr := r.next(t); fr.Sent == nil || fr.Sent.Error != "" {
		t.Fatalf("after the refusal = %+v", fr)
	}
}

// ---- Matrix ----

type matrixFiles struct {
	*fakeHomeserver
	mu       sync.Mutex
	media    map[string][]byte // by "server/id"
	paths    []string
	uploaded []byte
	upName   string
	upType   string
	noAuth   bool // the homeserver has no authenticated media
}

func (m *matrixFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, "/_matrix/client/v1/media/download/"):
		m.mu.Lock()
		m.paths = append(m.paths, r.URL.Path)
		noAuth := m.noAuth
		m.mu.Unlock()
		if noAuth {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errcode":"M_UNRECOGNIZED"}`))
			return
		}
		m.serveMedia(w, r, "/_matrix/client/v1/media/download/")
	case strings.HasPrefix(r.URL.Path, "/_matrix/media/v3/download/"):
		m.mu.Lock()
		m.paths = append(m.paths, r.URL.Path)
		m.mu.Unlock()
		m.serveMedia(w, r, "/_matrix/media/v3/download/")
	case r.URL.Path == "/_matrix/media/v3/upload":
		b, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.uploaded, m.upName, m.upType = b, r.URL.Query().Get("filename"), r.Header.Get("Content-Type")
		m.mu.Unlock()
		_, _ = w.Write([]byte(`{"content_uri":"mxc://hs.test/UP1"}`))
	default:
		m.fakeHomeserver.ServeHTTP(w, r)
	}
}

func (m *matrixFiles) serveMedia(w http.ResponseWriter, r *http.Request, prefix string) {
	if r.Header.Get("Authorization") != "Bearer "+matrixTestToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	m.mu.Lock()
	b, ok := m.media[strings.TrimPrefix(r.URL.Path, prefix)]
	m.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(b)
}

func startMatrixFiles(t *testing.T, h *matrixFiles, peer *Peer) *roleUnderTest {
	t.Helper()
	old := matrixPoll
	matrixPoll = 100 * time.Millisecond
	t.Cleanup(func() { matrixPoll = old })
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return serveRole(t, "", Start{Kind: KindMatrix, Token: matrixTestToken, Server: srv.URL, Peer: peer})
}

func matrixFileEvent(sender string, ts int64, content map[string]any) map[string]any {
	return map[string]any{"type": "m.room.message", "sender": sender, "origin_server_ts": ts, "content": content}
}

func TestMatrixFilesArriveThroughTheAuthenticatedMediaPathOrTheOlderOne(t *testing.T) {
	for _, noAuth := range []bool{false, true} {
		h := &matrixFiles{fakeHomeserver: newFakeHomeserver(), media: map[string][]byte{"hs.test/ABC": pattern(4000)}, noAuth: noAuth}
		h.members["!dm:hs.test"] = 2
		r := startMatrixFiles(t, h, matrixPaired)
		r.next(t)
		now := time.Now().UnixMilli()
		h.batches <- map[string]any{"join": map[string]any{"!dm:hs.test": joinedRoom(matrixFileEvent("@me:hs.test", now, map[string]any{
			"msgtype": "m.file", "body": "see this", "filename": "notes.txt", "url": "mxc://hs.test/ABC", "info": map[string]any{"mimetype": "text/plain", "size": 4000}}))}}
		files, _, in, meta := gather(t, r)
		if len(files) != 1 || in.Text != "see this" || in.Files != 1 {
			t.Fatalf("noAuth=%v: files = %d, inbound = %+v", noAuth, len(files), in)
		}
		for id, got := range files {
			if !bytes.Equal(got, pattern(4000)) || meta[id].Name != "notes.txt" {
				t.Errorf("the file = %d bytes, %+v", len(got), meta[id])
			}
		}
		h.mu.Lock()
		if len(h.paths) != 1+btoi(noAuth) {
			t.Errorf("noAuth=%v: media requests = %v", noAuth, h.paths)
		}
		h.mu.Unlock()
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestMatrixAVoiceMessageIsAudioAndABadAddressIsNotTaken(t *testing.T) {
	h := &matrixFiles{fakeHomeserver: newFakeHomeserver(), media: map[string][]byte{"hs.test/V": pattern(100)}}
	h.members["!dm:hs.test"] = 2
	r := startMatrixFiles(t, h, matrixPaired)
	r.next(t)
	now := time.Now().UnixMilli()
	h.batches <- map[string]any{"join": map[string]any{"!dm:hs.test": joinedRoom(
		matrixFileEvent("@me:hs.test", now, map[string]any{"msgtype": "m.audio", "body": "Voice message.ogg", "url": "mxc://hs.test/V",
			"info": map[string]any{"mimetype": "audio/ogg", "size": 100}, "org.matrix.msc3245.voice": map[string]any{}}),
		matrixFileEvent("@me:hs.test", now+1, map[string]any{"msgtype": "m.file", "body": "x", "url": "mxc://../../etc/passwd", "info": map[string]any{"size": 1}}),
	)}}
	files, _, in, meta := gather(t, r)
	if in.Files != 1 || len(files) != 1 {
		t.Fatalf("inbound = %+v, files = %d", in, len(files))
	}
	for id := range files {
		if meta[id].Kind != FileKindVoice || meta[id].Name != "Voice message.ogg" {
			t.Errorf("voice = %+v", meta[id])
		}
	}
	_, ended, in, _ := gather(t, r)
	if in.Files != 1 || len(ended) != 1 {
		t.Fatalf("a bad address: inbound = %+v, ended = %v", in, ended)
	}
}

func TestMatrixUploadsAFileAndSendsItToTheDirectRoom(t *testing.T) {
	h := &matrixFiles{fakeHomeserver: newFakeHomeserver(), media: map[string][]byte{}}
	h.members["!dm:hs.test"] = 2
	r := startMatrixFiles(t, h, matrixPaired)
	r.next(t)
	data := pattern(30 << 10)
	for _, c := range chunksOf(1, "!dm:hs.test", "brief.pdf", "the brief", data) {
		r.write(t, c)
	}
	if fr := r.next(t); fr.Sent == nil || fr.Sent.Error != "" {
		t.Fatalf("sent = %+v", fr.Sent)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !bytes.Equal(h.uploaded, data) || h.upName != "brief.pdf" || h.upType != "application/pdf" {
		t.Fatalf("upload = %d bytes, %q, %q", len(h.uploaded), h.upName, h.upType)
	}
	h.fakeHomeserver.mu.Lock()
	defer h.fakeHomeserver.mu.Unlock()
	if len(h.sent) != 1 || h.sent[0]["msgtype"] != "m.file" || h.sent[0]["url"] != "mxc://hs.test/UP1" || h.sent[0]["body"] != "the brief" || h.sent[0]["filename"] != "brief.pdf" {
		t.Fatalf("sent = %+v", h.sent)
	}
}
