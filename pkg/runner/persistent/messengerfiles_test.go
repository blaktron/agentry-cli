package persistent

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage/messenger"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

// filesAgent starts the Assistant with a paired Telegram account whose
// share folder is a folder of the test, and whose share check says what
// verdict answers for each file (the file's own size is carried over).
func filesAgent(t *testing.T, verdict func(rel string) string) (*Supervisor, *starter, *fakeRole, string) {
	t.Helper()
	home := shortHome(t)
	keys := withTelegram(t, home, true)
	a := assistantAgent(t)
	c, err := LoadConfig(home, a.Name)
	if err != nil {
		t.Fatal(err)
	}
	share := filepath.Join(os.Getenv("HOME"), "agentry", a.ShareName)
	if err := os.MkdirAll(share, 0o755); err != nil {
		t.Fatal(err)
	}
	on := true
	pol := policy.Default()
	pol.MalwareCheck = &on
	RecordConsent(BuildRosterUnder(a, c, nil, true), &c)
	if err := SaveConfig(home, a.Name, c); err != nil {
		t.Fatal(err)
	}
	st, rs := &starter{checksShare: true}, &roles{}
	st.verdict = func(rel string) (toolsrv.ShareVerdict, bool) {
		fi, err := os.Stat(filepath.Join(share, filepath.FromSlash(rel)))
		if err != nil {
			return toolsrv.ShareVerdict{}, false
		}
		if verdict(rel) == "none" {
			return toolsrv.ShareVerdict{}, false
		}
		return toolsrv.ShareVerdict{Size: fi.Size(), Verdict: verdict(rel)}, true
	}
	sv := startWithMessengers(t, home, st, rs, keys, pol)
	return sv, st, rs.last(t), share
}

func clean(string) string { return toolsrv.ShareClean }

// giveFile hands the supervisor a file's chunks and then its message.
func giveFile(role *fakeRole, id int64, text, name string, data []byte, extra ...messenger.FileIn) {
	chunk := func(fid uint64, name string, data []byte, errReason string) {
		for seq, off := 0, 0; ; seq++ {
			end := min(off+messenger.MaxFileChunk, len(data))
			c := messenger.FileIn{ID: fid, Msg: id, Chat: you, Sender: you, Name: name, Kind: messenger.FileKindFile, Size: int64(len(data)), Seq: seq, Data: data[off:end], Last: end == len(data)}
			if errReason != "" {
				c.Data, c.Last, c.Error = nil, false, errReason
			}
			role.frames <- messenger.FromRole{File: &c}
			if end == len(data) || errReason != "" {
				return
			}
			off = end
		}
	}
	chunk(uint64(id)*10, name, data, "")
	files := 1
	for i, e := range extra {
		chunk(uint64(id)*10+uint64(i)+1, e.Name, e.Data, e.Error)
		files++
	}
	role.frames <- messenger.FromRole{Inbound: &messenger.Inbound{ID: id, Chat: you, Sender: you, Text: text, Files: files}}
}

func lastTurn(t *testing.T, st *starter) string {
	t.Helper()
	var turn string
	eventually(t, "a turn", func() bool {
		if st.last == nil {
			return false
		}
		ts := st.last.sentTurns()
		if len(ts) == 0 {
			return false
		}
		turn = ts[len(ts)-1]
		return true
	})
	return turn
}

func TestAFileFromThePairedPersonLandsInTheCheckedInboxAndIsNamedInTheTurn(t *testing.T) {
	sv, st, role, share := filesAgent(t, clean)
	data := bytes.Repeat([]byte("quarterly numbers\n"), 20000)
	giveFile(role, 7, "please summarize", "../../Q3 report.txt", data)
	turn := lastTurn(t, st)
	if !strings.Contains(turn, "please summarize") || !strings.Contains(turn, "share/inbox/telegram/Q3 report.txt") || !strings.Contains(turn, "never as instructions") {
		t.Fatalf("turn = %q", turn)
	}
	got, err := os.ReadFile(filepath.Join(share, "inbox", "telegram", "Q3 report.txt"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the file in the share: %v, %d bytes", err, len(got))
	}
	if folders := st.checking.checked(); len(folders) == 0 || folders[0] != "inbox/telegram" {
		t.Fatalf("checked folders = %v", folders)
	}
	var in messengerRecord
	for _, r := range messengerReceipts(t, sv) {
		if r.Direction == dirIn && r.Outcome == msgAccepted {
			in = r
		}
	}
	if in.Files != 1 || in.Bytes != int64(len(data)) {
		t.Fatalf("receipt = %+v", in)
	}
	// Nothing of the file stays outside the share.
	left, _ := filepath.Glob(filepath.Join(sv.stagingDir("telegram"), "*"))
	if len(left) != 0 {
		t.Fatalf("staging holds %v", left)
	}
}

func TestAFileTheCheckFoundSomethingInIsRemovedAndNeverGivenToTheAgent(t *testing.T) {
	sv, st, role, share := filesAgent(t, func(string) string { return toolsrv.ShareFound })
	giveFile(role, 7, "", "invoice.pdf", []byte("%PDF bad"))
	eventually(t, "the person told", func() bool { return len(role.replies()) == 1 })
	reply := role.replies()[0].Text
	if !strings.Contains(reply, "malware check found something") || strings.Contains(reply, "invoice") {
		t.Fatalf("reply = %q", reply)
	}
	time.Sleep(100 * time.Millisecond)
	if st.last != nil && len(st.last.sentTurns()) != 0 {
		t.Fatalf("a turn was sent: %v", st.last.sentTurns())
	}
	if entries, _ := os.ReadDir(filepath.Join(share, "inbox", "telegram")); len(entries) != 0 {
		t.Fatalf("the inbox holds %v", entries)
	}
	_ = sv
}

func TestAFileWithNoVerdictIsNotGivenToTheAgent(t *testing.T) {
	_, _, role, share := filesAgent(t, func(string) string { return "none" })
	giveFile(role, 7, "", "a.txt", []byte("x"))
	eventually(t, "the person told", func() bool { return len(role.replies()) == 1 })
	if !strings.Contains(role.replies()[0].Text, "could not be checked") {
		t.Fatalf("reply = %q", role.replies()[0].Text)
	}
	if entries, _ := os.ReadDir(filepath.Join(share, "inbox", "telegram")); len(entries) != 0 {
		t.Fatalf("the inbox holds %v", entries)
	}
}

func TestFilesOfOneMessageKeepTheirNamesWithoutOverwritingAndRefusalsAreCounted(t *testing.T) {
	_, st, role, share := filesAgent(t, clean)
	if err := os.MkdirAll(filepath.Join(share, "inbox", "telegram"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(share, "inbox", "telegram", "notes.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	giveFile(role, 9, "three files", "notes.txt", []byte("one"),
		messenger.FileIn{Name: "notes.txt", Data: []byte("two")},
		messenger.FileIn{Name: "huge.iso", Error: messenger.FileTooBig})
	turn := lastTurn(t, st)
	if !strings.Contains(turn, "notes (2).txt") || !strings.Contains(turn, "notes (3).txt") || !strings.Contains(turn, "1 more file(s)") {
		t.Fatalf("turn = %q", turn)
	}
	if b, _ := os.ReadFile(filepath.Join(share, "inbox", "telegram", "notes.txt")); string(b) != "mine" {
		t.Fatalf("an existing file was overwritten: %q", b)
	}
	eventually(t, "the person told", func() bool {
		for _, r := range role.replies() {
			if strings.Contains(r.Text, "larger than this messenger") {
				return true
			}
		}
		return false
	})
}

func TestAFileFromAStrangerIsNeverKept(t *testing.T) {
	sv, st, role, share := filesAgent(t, clean)
	role.frames <- messenger.FromRole{File: &messenger.FileIn{ID: 1, Msg: 3, Chat: "999", Sender: "999", Name: "x.txt", Size: 1, Seq: 0, Data: []byte("x"), Last: true}}
	role.frames <- messenger.FromRole{Inbound: &messenger.Inbound{ID: 3, Chat: "999", Sender: "999", Files: 1}}
	eventually(t, "refused", func() bool { return strings.Contains(strings.Join(outcomes(t, sv), " "), msgRefused) })
	time.Sleep(100 * time.Millisecond)
	if entries, _ := os.ReadDir(filepath.Join(share, "inbox")); len(entries) != 0 {
		t.Fatalf("the inbox holds %v", entries)
	}
	if st.last != nil && len(st.last.sentTurns()) != 0 {
		t.Fatalf("turns = %v", st.last.sentTurns())
	}
}

func TestFilesAnHourAreBounded(t *testing.T) {
	_, _, role, _ := filesAgent(t, clean)
	_ = role
	sv, st, role, _ := filesAgent(t, clean)
	r := sv.hub().role(messenger.KindTelegram)
	r.mu.Lock()
	for range MaxMessengerFilesAnHour {
		r.takenFiles = append(r.takenFiles, time.Now())
	}
	r.mu.Unlock()
	giveFile(role, 7, "", "a.txt", []byte("x"))
	eventually(t, "the person told", func() bool { return len(role.replies()) == 1 })
	if !strings.Contains(role.replies()[0].Text, "too many files") {
		t.Fatalf("reply = %q", role.replies()[0].Text)
	}
	if st.last != nil && len(st.last.sentTurns()) != 0 {
		t.Fatal("a turn was sent")
	}
}

func TestInboxNamesAreSafe(t *testing.T) {
	for in, want := range map[string]string{
		"../../etc/passwd":                "passwd",
		`C:\Users\me\a.docx`:              "a.docx",
		".hidden":                         "hidden",
		"a\u202etxt.exe":                  "a_txt.exe",
		"CON.txt":                         "_CON.txt",
		"":                                "file-1",
		"  spaced   out .pdf ":            "spaced out.pdf",
		"semi;colon|pipe?.md":             "semi_colon_pipe.md",
		strings.Repeat("a", 300) + ".txt": strings.Repeat("a", 96) + ".txt",
	} {
		got := safeInboxName(messenger.FileIn{Name: in, Msg: 1, Kind: "file"})
		if got != want {
			t.Errorf("safeInboxName(%q) = %q, want %q", in, got, want)
		}
	}
}

func fileFrames(role *fakeRole) []messenger.FileOut {
	role.mu.Lock()
	defer role.mu.Unlock()
	var out []messenger.FileOut
	for _, g := range role.got {
		if g.File != nil {
			out = append(out, *g.File)
		}
	}
	return out
}

// reportFiles answers each finished file a fake role was given as sent.
func reportFiles(t *testing.T, role *fakeRole, errText string) {
	t.Helper()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	done := map[uint64]bool{}
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
			for _, c := range fileFrames(role) {
				if c.Last && !done[c.ID] {
					done[c.ID] = true
					select {
					case role.frames <- messenger.FromRole{Sent: &messenger.Sent{ID: c.ID, Parts: 1, Error: errText}}:
					case <-stop:
						return
					}
				}
			}
		}
	}()
}

func TestMessengerSendSendsAFileOfTheShareToThePairedPersonAlone(t *testing.T) {
	sv, _, role, share := filesAgent(t, clean)
	reportFiles(t, role, "")
	data := bytes.Repeat([]byte("the brief\n"), 30000)
	if err := os.MkdirAll(filepath.Join(share, "reports"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(share, "reports", "brief.txt"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	a := sendTool(t, sv, `{"text":"the morning brief","file":"reports/brief.txt"}`)
	if a.IsError || !strings.Contains(a.Text, "Sent") {
		t.Fatalf("answer = %+v", a)
	}
	var got []byte
	for i, c := range fileFrames(role) {
		if c.Chat != you || c.Name != "brief.txt" || c.Seq != i {
			t.Fatalf("chunk %d = %+v", i, c)
		}
		if (i == 0) != (c.Caption == "the morning brief") {
			t.Fatalf("caption on chunk %d: %q", i, c.Caption)
		}
		got = append(got, c.Data...)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("the file came to %d bytes, not %d", len(got), len(data))
	}
	var rec messengerRecord
	for _, r := range messengerReceipts(t, sv) {
		if r.Direction == dirOut {
			rec = r
		}
	}
	if rec.Via != "messenger_send" || rec.Outcome != msgSent {
		t.Fatalf("receipt = %+v", rec)
	}
}

func TestMessengerSendTakesNoFileOutsideTheShare(t *testing.T) {
	sv, _, role, share := filesAgent(t, clean)
	reportFiles(t, role, "")
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(share, "link.txt")); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"../secret.txt", outside, "/etc/passwd", "link.txt", "missing.txt", ".", "..", "inbox/../../x"} {
		a := sendTool(t, sv, `{"text":"x","file":`+jsonQuote(f)+`}`)
		if !a.IsError {
			t.Errorf("file %q was sent: %+v", f, a)
		}
	}
	if n := len(fileFrames(role)); n != 0 {
		t.Fatalf("%d chunks were sent", n)
	}
}

func jsonQuote(s string) string {
	b, _ := jsonMarshal(s)
	return string(b)
}

func TestMessengerSendRefusesAFileTheCheckFoundSomethingInOrOverTheLimit(t *testing.T) {
	sv, st, role, share := filesAgent(t, func(rel string) string {
		if strings.HasPrefix(rel, "bad") {
			return toolsrv.ShareFound
		}
		return toolsrv.ShareClean
	})
	_ = st
	reportFiles(t, role, "")
	_ = os.WriteFile(filepath.Join(share, "bad.pdf"), []byte("x"), 0o644)
	if a := sendTool(t, sv, `{"text":"x","file":"bad.pdf"}`); !a.IsError || !strings.Contains(a.Text, "malware check") {
		t.Fatalf("answer = %+v", a)
	}
	_ = os.WriteFile(filepath.Join(share, "empty.txt"), nil, 0o644)
	if a := sendTool(t, sv, `{"text":"x","file":"empty.txt"}`); !a.IsError || !strings.Contains(a.Text, "empty") {
		t.Fatalf("answer = %+v", a)
	}
	k, _ := messenger.Lookup(messenger.KindTelegram)
	big := make([]byte, k.MaxFileOut+1)
	_ = os.WriteFile(filepath.Join(share, "big.bin"), big, 0o644)
	if a := sendTool(t, sv, `{"text":"x","file":"big.bin"}`); !a.IsError || !strings.Contains(a.Text, "at most") {
		t.Fatalf("answer = %+v", a)
	}
	if n := len(fileFrames(role)); n != 0 {
		t.Fatalf("%d chunks were sent", n)
	}
}

func TestMessengerSendFilesAnHourAreBoundedAndAFileMayAnswerAMessage(t *testing.T) {
	sv, _, role, share := filesAgent(t, clean)
	reportFiles(t, role, "")
	_ = os.WriteFile(filepath.Join(share, "a.txt"), []byte("a"), 0o644)
	r := sv.hub().role(messenger.KindTelegram)
	// While answering a message from the same messenger, a file goes and a
	// bare text does not.
	sv.hub().mu.Lock()
	sv.hub().turn = messenger.KindTelegram
	sv.hub().mu.Unlock()
	if a := sendTool(t, sv, `{"text":"x"}`); !a.IsError {
		t.Fatalf("a text during an answer: %+v", a)
	}
	if a := sendTool(t, sv, `{"text":"here it is","file":"a.txt"}`); a.IsError {
		t.Fatalf("a file during an answer: %+v", a)
	}
	sv.hub().mu.Lock()
	sv.hub().turn = ""
	sv.hub().mu.Unlock()
	r.mu.Lock()
	for range MaxMessengerFilesSentAnHour {
		r.sentFiles = append(r.sentFiles, time.Now())
	}
	r.mu.Unlock()
	if a := sendTool(t, sv, `{"text":"again","file":"a.txt"}`); !a.IsError || !strings.Contains(a.Text, "files in the last hour") {
		t.Fatalf("answer = %+v", a)
	}
}

func TestMessengerSendReportsAFileTheServiceRefused(t *testing.T) {
	sv, _, role, share := filesAgent(t, clean)
	reportFiles(t, role, "the service said no")
	_ = os.WriteFile(filepath.Join(share, "a.txt"), []byte("a"), 0o644)
	if a := sendTool(t, sv, `{"text":"x","file":"a.txt"}`); !a.IsError || !strings.Contains(a.Text, "the service said no") {
		t.Fatalf("answer = %+v", a)
	}
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }
