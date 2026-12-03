package convo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
)

func call(id, name string) llm.Part {
	return llm.Part{Kind: llm.Call, CallID: id, Name: name, Arguments: `{}`}
}

func result(id, text string) *llm.Part {
	return &llm.Part{Kind: llm.Result, CallID: id, Text: text}
}

// shape writes a message list as one line a message, for comparison.
func shape(msgs []llm.Message) string {
	var lines []string
	for _, m := range msgs {
		var parts []string
		for _, p := range m.Parts {
			s := string(p.Kind)
			switch p.Kind {
			case llm.Call:
				s += ":" + p.CallID
			case llm.Result:
				s += ":" + p.CallID + "=" + p.Text
				if p.Failed {
					s += "!"
				}
			default:
				s += ":" + p.Text
			}
			parts = append(parts, s)
		}
		lines = append(lines, string(m.Role)+" "+strings.Join(parts, " | "))
	}
	return strings.Join(lines, "\n")
}

func TestProject(t *testing.T) {
	entries := []Entry{
		{Kind: KindHeader, Version: Version, Conversation: "c"},
		{Kind: KindUser, Text: "task"},
		{Kind: KindAssistant, Parts: []llm.Part{{Kind: llm.Text, Text: "reading"}, call("a", "fs_read"), call("b", "fs_list")}},
		{Kind: KindUsage, Usage: &llm.Usage{Input: 1}},
		{Kind: KindCall, CallID: "a"},
		// Results are recorded as they arrive; the model is answered in
		// the order it asked.
		{Kind: KindCall, CallID: "b"},
		{Kind: KindResult, CallID: "b", Result: result("b", "two files")},
		{Kind: KindResult, CallID: "a", Result: result("a", "hello")},
		{Kind: KindAssistant, Parts: []llm.Part{call("c", "run_command"), call("d", "fs_read")}},
		{Kind: KindCall, CallID: "c"},
		// The process died here: c was started, d never was.
		{Kind: KindUser, Text: "carry on"},
		{Kind: KindAssistant, Parts: []llm.Part{{Kind: llm.Text, Text: "done"}}},
	}
	want := strings.Join([]string{
		"user text:task",
		"assistant text:reading | call:a | call:b",
		"user result:a=hello | result:b=two files",
		"assistant call:c | call:d",
		"user result:c=" + Interrupted + "! | result:d=" + NotRun + "! | text:carry on",
		"assistant text:done",
	}, "\n")
	if got := shape(Project(entries)); got != want {
		t.Errorf("messages:\n%s\nwant:\n%s", got, want)
	}

	// Calls still open at the end of the record are answered too, so the
	// conversation is always one a server accepts.
	open := entries[:9]
	if got := shape(Project(open)); !strings.HasSuffix(got, "user result:c="+NotRun+"! | result:d="+NotRun+"!") {
		t.Errorf("open calls at the end:\n%s", got)
	}
}

func TestProjectNamesAResultByItsCall(t *testing.T) {
	msgs := Project([]Entry{
		{Kind: KindUser, Text: "task"},
		{Kind: KindAssistant, Parts: []llm.Part{call("a", "fs_read")}},
		{Kind: KindResult, CallID: "a", Result: &llm.Part{Text: "hello"}},
		// A second result for a call never replaces the first.
		{Kind: KindResult, CallID: "a", Result: &llm.Part{Text: "other"}},
	})
	r := msgs[2].Parts[0]
	if r.Kind != llm.Result || r.CallID != "a" || r.Name != "fs_read" || r.Text != "hello" {
		t.Errorf("result part: %+v", r)
	}
}

func TestALogIsCarriedOnAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	l, existed, err := Open(dir, "run-1")
	if err != nil || existed {
		t.Fatalf("open: existed %v, err %v", existed, err)
	}
	for _, e := range []Entry{
		{Kind: KindUser, Text: "task"},
		{Kind: KindAssistant, Parts: []llm.Part{call("a", "fs_read")}},
		{Kind: KindCall, CallID: "a"},
	} {
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	before := shape(l.Messages())
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	// A process that died while writing leaves half a line.
	path := filepath.Join(dir, "run-1.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"kind":"result","callId":"a","result":{"kind":"res`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	l, existed, err = Open(dir, "run-1")
	if err != nil || !existed {
		t.Fatalf("reopen: existed %v, err %v", existed, err)
	}
	defer func() { _ = l.Close() }()
	if got := shape(l.Messages()); got != before {
		t.Errorf("after reopening:\n%s\nwant:\n%s", got, before)
	}
	if err := l.Append(Entry{Kind: KindUser, Text: "carry on"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("%d lines, want 5 (the half line gone, the new entry after):\n%s", len(lines), raw)
	}
	for i, line := range lines {
		var e Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Errorf("line %d is not an entry: %q", i+1, line)
		}
		if e.At == "" {
			t.Errorf("line %d has no time", i+1)
		}
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("the file's mode is %v, want 0600", info.Mode().Perm())
	}
}

func TestOpenRefuses(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"", ".", "..", "../x", "a/b", "-x", strings.Repeat("a", 129), "a b"} {
		if _, _, err := Open(dir, id); err == nil {
			t.Errorf("conversation id %q was accepted", id)
		}
	}

	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name+".jsonl"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("newer", `{"kind":"header","version":2,"conversation":"newer"}`+"\n")
	write("other", `{"kind":"header","version":1,"conversation":"someone-else"}`+"\n")
	write("headless", `{"kind":"user","text":"task"}`+"\n")
	write("broken", `{"kind":"header","version":1,"conversation":"broken"}`+"\nnot json\n"+`{"kind":"user","text":"x"}`+"\n")
	for _, id := range []string{"newer", "other", "headless", "broken"} {
		if _, _, err := Open(dir, id); err == nil {
			t.Errorf("the file %s was accepted", id)
		}
	}
}

// The messages after each kind of edit: a stub in a cut-off reply's place,
// placeholders for cleared results, a summary for all that came before it
// but for what it keeps, and no reasoning in a reply recorded before a clear
// or a compaction.
func TestProjectAppliesTheRecordsEdits(t *testing.T) {
	thinks := func(text string, more ...llm.Part) []llm.Part {
		return append([]llm.Part{{Kind: llm.Reasoning, Text: text}}, more...)
	}
	entries := []Entry{
		{Kind: KindHeader, Version: Version, Conversation: "c"},
		{Kind: KindUser, Text: "task"},
		{Kind: KindAssistant, Parts: thinks("r1", call("a", "fs_read"))},
		{Kind: KindCall, CallID: "a"},
		{Kind: KindResult, CallID: "a", Result: result("a", "long result")},
		{Kind: KindAssistant, Parts: thinks("r2", llm.Part{Kind: llm.Text, Text: "cut off te"}, call("b", "fs_write")), Finish: "length"},
		{Kind: KindStub, Text: "[stub]"},
		{Kind: KindUser, Text: "note: cut", Note: NoteCut},
		{Kind: KindAssistant, Parts: thinks("r3", llm.Part{Kind: llm.Text, Text: "done"})},
	}
	if got, want := shape(Project(entries)), strings.Join([]string{
		"user text:task",
		"assistant reasoning:r1 | call:a",
		"user result:a=long result",
		"assistant text:[stub]",
		"user text:note: cut",
		"assistant reasoning:r3 | text:done",
	}, "\n"); got != want {
		t.Errorf("after a stub:\n%s\nwant:\n%s", got, want)
	}

	// A new turn opens with a clear of the old result.
	entries = append(entries,
		Entry{Kind: KindUser, Text: "next"},
		Entry{Kind: KindClear, Cleared: []Cleared{{CallID: "a", Text: "[cleared]"}}},
		Entry{Kind: KindAssistant, Parts: thinks("r4", call("c", "fs_read"))},
		Entry{Kind: KindCall, CallID: "c"},
		Entry{Kind: KindResult, CallID: "c", Result: result("c", "new result")},
	)
	if got, want := shape(Project(entries)), strings.Join([]string{
		"user text:task",
		"assistant call:a",
		"user result:a=[cleared]",
		"assistant text:[stub]",
		"user text:note: cut",
		"assistant text:done",
		"user text:next",
		"assistant reasoning:r4 | call:c",
		"user result:c=new result",
	}, "\n"); got != want {
		t.Errorf("after a clear:\n%s\nwant:\n%s", got, want)
	}

	// A summary replaces all of it but the last reply's calls and results,
	// and a note after them; the reply before it is one more of the model's.
	keep := len(entries) - 3
	entries = append(entries,
		Entry{Kind: KindUser, Text: "note: nudge", Note: NoteNudge},
		Entry{Kind: KindUsage, Reason: "summary"},
		Entry{Kind: KindCompaction, Text: "SUMMARY", KeepFrom: keep},
		Entry{Kind: KindAssistant, Parts: thinks("r5", llm.Part{Kind: llm.Text, Text: "after"})},
	)
	if Live(entries) != keep {
		t.Errorf("the live part starts at %d, want %d", Live(entries), keep)
	}
	if got, want := shape(Project(entries)), strings.Join([]string{
		"user text:SUMMARY",
		"assistant call:c",
		"user result:c=new result | text:note: nudge",
		"assistant reasoning:r5 | text:after",
	}, "\n"); got != want {
		t.Errorf("after a compaction:\n%s\nwant:\n%s", got, want)
	}
	// The same entries, the same messages.
	if a, b := shape(Project(entries)), shape(Project(append([]Entry(nil), entries...))); a != b {
		t.Error("two readings of one record differ")
	}

	// A compaction that keeps nothing, and a prompt after it.
	entries = append(entries, Entry{Kind: KindCompaction, Text: "SUMMARY 2"}, Entry{Kind: KindUser, Text: "and now"})
	if got, want := shape(Project(entries)), "user text:SUMMARY 2 | text:and now"; got != want {
		t.Errorf("after a compaction that keeps nothing:\n%s\nwant:\n%s", got, want)
	}
}

// A file whose requests and calls were written without their times has none
// of those fields. It is read as it is: the messages it gives are the ones
// it gave when it was written, byte for byte, and opening it changes nothing
// in it.
func TestAFileWithNoTimesReadsAsItDid(t *testing.T) {
	// One file whose conversation was replaced by a summary, and one that
	// still shows its cut-off reply and its cleared result.
	for _, id := range []string{"untimed", "untimed-whole"} {
		t.Run(id, func(t *testing.T) { untimedFileReadsAsItDid(t, id) })
	}
}

func untimedFileReadsAsItDid(t *testing.T, id string) {
	file, err := os.ReadFile(filepath.Join("testdata", id+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", id+".messages.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"started"`, `"firstByte"`, `"ended"`, `"durationMs"`, `"model"`, `"CacheReported"`} {
		if strings.Contains(string(file), field) {
			t.Fatalf("the file holds %s", field)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, id+".jsonl")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	l, existed, err := Open(dir, id)
	if err != nil || !existed {
		t.Fatalf("open: existed %v, %v", existed, err)
	}
	got, err := json.MarshalIndent(l.Messages(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if string(got)+"\n" != string(want) {
		t.Errorf("the file's messages changed:\n%s", got)
	}
	// Every entry is written back as it was read: no field it did not
	// have appears, none it had is lost.
	lines := strings.Split(strings.TrimSuffix(string(file), "\n"), "\n")
	entries := l.Entries()
	if len(entries) != len(lines) {
		t.Fatalf("%d entries read from %d lines", len(entries), len(lines))
	}
	for i, e := range entries {
		again, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		// The file is written without HTML escaping; Marshal escapes.
		var a, b any
		if json.Unmarshal(again, &a) != nil || json.Unmarshal([]byte(lines[i]), &b) != nil {
			t.Fatalf("line %d is not JSON", i+1)
		}
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if string(ja) != string(jb) {
			t.Errorf("line %d reads back as\n%s\nand was\n%s", i+1, ja, jb)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(file) {
		t.Error("opening the file changed it")
	}
}

// The times, the model's name and a call's duration are no part of the
// messages: a record gives the same ones with them and without.
func TestWhenThingsHappenedIsNoPartOfTheMessages(t *testing.T) {
	ms := int64(1250)
	timed := []Entry{
		{Kind: KindHeader, Version: Version, Conversation: "c"},
		{Kind: KindUser, Text: "task"},
		{Kind: KindAssistant, Parts: []llm.Part{{Kind: llm.Reasoning, Text: "hm"}, call("a", "fs_read")}},
		{Kind: KindUsage, Usage: &llm.Usage{Input: 5, CacheRead: 7, CacheReported: true},
			Model: "m-1", Started: "2026-01-01T00:00:00Z", FirstByte: "2026-01-01T00:00:01Z", Ended: "2026-01-01T00:00:02Z"},
		{Kind: KindCall, CallID: "a"},
		{Kind: KindResult, CallID: "a", Result: result("a", "hello"), DurationMS: &ms},
		{Kind: KindAssistant, Parts: []llm.Part{{Kind: llm.Text, Text: "done"}}},
	}
	bare := append([]Entry(nil), timed...)
	bare[3] = Entry{Kind: KindUsage, Usage: &llm.Usage{Input: 12}}
	bare[5] = Entry{Kind: KindResult, CallID: "a", Result: result("a", "hello")}
	with, _ := json.Marshal(Project(timed))
	without, _ := json.Marshal(Project(bare))
	if string(with) != string(without) {
		t.Errorf("the messages differ:\n%s\n%s", with, without)
	}
	// An entry with nothing timed is written with none of the fields, a
	// duration of zero is written as one.
	line, _ := json.Marshal(bare[5])
	if strings.Contains(string(line), "durationMs") {
		t.Errorf("an untimed result is written as %s", line)
	}
	zero := int64(0)
	line, _ = json.Marshal(Entry{Kind: KindResult, CallID: "a", DurationMS: &zero})
	if !strings.Contains(string(line), `"durationMs":0`) {
		t.Errorf("a call that took under a millisecond is written as %s", line)
	}
}
