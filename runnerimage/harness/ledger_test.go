package harness

import (
	"fmt"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
	"github.com/blaktron/agentry-cli/runnerimage/harness/llm"
)

// record is a conversation's entries: the person's task, then for each call
// a reply that asks for it and its result.
func record(task string, calls ...doneCall) []convo.Entry {
	entries := []convo.Entry{{Kind: convo.KindUser, Text: task}}
	for i, c := range calls {
		id := fmt.Sprintf("c%d", i+1)
		entries = append(entries,
			convo.Entry{Kind: convo.KindAssistant, Parts: []llm.Part{{Kind: llm.Call, CallID: id, Name: c.name, Arguments: c.args}}},
			convo.Entry{Kind: convo.KindResult, CallID: id, Place: 1, Result: &llm.Part{Kind: llm.Result, Text: c.result, Failed: c.failed}},
		)
	}
	return entries
}

func TestTheLedgerIsTheRecordsCallsEachOnceInTheOrderFirstMade(t *testing.T) {
	calls := []doneCall{
		{name: "fs_read", args: `{"path":"a.txt"}`, result: "one"},
		{name: "fs_list", args: `{}`, result: "a.txt"},
		{name: "fs_read", args: `{ "path" : "a.txt" }`, result: "one"},
		{name: "fs_read", args: `{"path":"b.txt"}`, result: "two"},
		{name: "fs_read", args: `{"path":"a.txt"}`, result: "one"},
		// A note the runtime added to a result is not the result.
		{name: "fs_read", args: `{"path":"a.txt"}`, result: "one" + noteLead + "it was cut short.]"},
		{name: "http_get", args: `{"url":"https://example.test/"}`, result: "200"},
		{name: "http_get", args: `{"url":"https://example.test/"}`, result: "503"},
		{name: "fs_read", args: `{"path":"a.txt"}`, result: "one"},
	}
	got := ledger(recordedCalls(record("Read them.", calls...)), false)
	want := runtimeNote + "the calls made so far, from the runtime's record rather than from the summary. " +
		"Each distinct call is listed once with how many times it was made; a call that gave the same result each time will give it again.\n" +
		`- fs_read {"path":"a.txt"}: 5 times, the same result each time` + "\n" +
		`- fs_list {}: once` + "\n" +
		`- fs_read {"path":"b.txt"}: once` + "\n" +
		`- http_get {"url":"https://example.test/"}: 2 times, 2 different results` + "\n" +
		"Files read: b.txt, a.txt."
	if got != want {
		t.Errorf("the ledger:\n%s\n\nwant:\n%s", got, want)
	}
	// It is the record's alone: the same record gives the same ledger.
	if again := ledger(recordedCalls(record("Read them.", calls...)), false); again != got {
		t.Errorf("the same record gave another ledger:\n%s", again)
	}
	if ledger(nil, false) != "" || putBack(nil, 0, false) != "" {
		t.Errorf("a record with nothing in it is followed by something")
	}
}

func TestAResultIsPairedWithItsOwnCall(t *testing.T) {
	entries := []convo.Entry{
		{Kind: convo.KindUser, Text: "Go."},
		{Kind: convo.KindAssistant, Parts: []llm.Part{
			{Kind: llm.Text, Text: "Two at once."},
			{Kind: llm.Call, CallID: "x", Name: "fs_read", Arguments: `{"path":"a.txt"}`},
			{Kind: llm.Call, CallID: "x", Name: "fs_read", Arguments: `{"path":"b.txt"}`},
		}},
		// By id, a repeated id answers the calls in turn.
		{Kind: convo.KindResult, CallID: "x", Result: &llm.Part{Kind: llm.Result, Text: "A"}},
		{Kind: convo.KindResult, CallID: "x", Result: &llm.Part{Kind: llm.Result, Text: "B"}},
		// A third answer to the same id has no call left to answer.
		{Kind: convo.KindResult, CallID: "x", Result: &llm.Part{Kind: llm.Result, Text: "C"}},
		{Kind: convo.KindAssistant, Parts: []llm.Part{
			{Kind: llm.Call, CallID: "y", Name: "fs_read", Arguments: `{"path":"c.txt"}`},
			{Kind: llm.Call, CallID: "y", Name: "fs_read", Arguments: `{"path":"d.txt"}`},
		}},
		// By place, whatever the id says.
		// An entry with no result answers nothing.
		{Kind: convo.KindResult, CallID: "y", Place: 1},
		{Kind: convo.KindResult, CallID: "y", Place: 2, Result: &llm.Part{Kind: llm.Result, Text: "D", Failed: true}},
		{Kind: convo.KindResult, CallID: "y", Place: 1, Result: &llm.Part{Kind: llm.Result, Text: "C"}},
		{Kind: convo.KindResult, CallID: "y", Place: 2, Result: &llm.Part{Kind: llm.Result, Text: "again"}},
		{Kind: convo.KindResult, CallID: "z", Place: 3},
		{Kind: convo.KindAssistant, Parts: []llm.Part{
			{Kind: llm.Call, CallID: "p", Name: "fs_read", Arguments: `{"path":"e.txt"}`},
			{Kind: llm.Call, CallID: "q", Name: "fs_read", Arguments: `{"path":"f.txt"}`},
		}},
		{Kind: convo.KindResult, CallID: "q", Place: 1, Result: &llm.Part{Kind: llm.Result, Text: "E"}},
	}
	got := recordedCalls(entries)
	want := []doneCall{
		{name: "fs_read", args: `{"path":"a.txt"}`, result: "A"},
		{name: "fs_read", args: `{"path":"b.txt"}`, result: "B"},
		{name: "fs_read", args: `{"path":"d.txt"}`, result: "D", failed: true},
		{name: "fs_read", args: `{"path":"c.txt"}`, result: "C"},
		{name: "fs_read", args: `{"path":"e.txt"}`, result: "E"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("calls:\n%v\nwant:\n%v", got, want)
	}
}

func TestTheLedgerIsBoundedAndSaysWhatItLeftOut(t *testing.T) {
	var calls []doneCall
	// Once-made calls, then the same calls made 2 and 3 times, each line
	// near 100 bytes.
	pad := strings.Repeat("p", 60)
	for i := range 80 {
		calls = append(calls, doneCall{name: "fs_read", args: fmt.Sprintf(`{"path":"once-%02d-%s"}`, i, pad), result: "r"})
	}
	for range 2 {
		for i := range 10 {
			calls = append(calls, doneCall{name: "fs_list", args: fmt.Sprintf(`{"dir":"twice-%02d-%s"}`, i, pad), result: "r"})
		}
	}
	for range 3 {
		calls = append(calls, doneCall{name: "fs_list", args: fmt.Sprintf(`{"dir":"thrice-%s"}`, pad), result: "r"})
	}
	got := ledger(calls, false)
	lines := strings.Split(got, "\n")
	var body int
	for _, l := range lines {
		if strings.HasPrefix(l, "- ") {
			body += len(l) + 1
		}
	}
	if body > ledgerMost {
		t.Errorf("the ledger's calls take %d bytes, more than %d", body, ledgerMost)
	}
	// The calls made more than once are all kept; of those made once the
	// newest are.
	for _, want := range []string{"thrice-", "twice-00", "twice-09", "once-79"} {
		if !strings.Contains(got, want) {
			t.Errorf("the ledger left out %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "once-00") {
		t.Errorf("the ledger kept the oldest call made once:\n%s", got)
	}
	kept := strings.Count(got, `"once-`)
	if want := fmt.Sprintf("(%d more calls left out, those made fewest times and longest ago first.)", 80-kept); !strings.Contains(got, want) {
		t.Errorf("the ledger does not say %q:\n%s", want, got)
	}
	// Past the most files named, the newest are, and the rest counted.
	files := strings.TrimSuffix(lines[len(lines)-1], ".")
	if !strings.HasPrefix(files, "Files read: once-40-") || !strings.HasSuffix(files, "once-79-"+pad+" (and 40 read earlier)") {
		t.Errorf("the files read: %s", files)
	}

	// The calls made more than once go too when they alone are past the
	// bound, fewest times first however old.
	calls = nil
	for range 3 {
		calls = append(calls, doneCall{name: "fs_list", args: `{"dir":"thrice"}`, result: "r"})
	}
	for i := range 60 {
		for range 2 {
			calls = append(calls, doneCall{name: "fs_list", args: fmt.Sprintf(`{"dir":"twice-%02d-%s"}`, i, pad), result: "r"})
		}
	}
	got = ledger(calls, false)
	if !strings.Contains(got, `"thrice"`) || strings.Contains(got, "twice-00") || !strings.Contains(got, "twice-59") {
		t.Errorf("the ledger of repeated calls:\n%s", got)
	}

	// Past the most files named by a few, those few are counted.
	calls = nil
	for i := range ledgerFilesMost + 5 {
		calls = append(calls, doneCall{name: "fs_read", args: fmt.Sprintf(`{"path":"f%02d"}`, i), result: "r"})
	}
	if got := ledger(calls, false); !strings.Contains(got, "Files read: f05, f06,") || !strings.HasSuffix(got, "f44 (and 5 read earlier).") {
		t.Errorf("the files read: %s", got[strings.LastIndex(got, "\n")+1:])
	}

	// A call's arguments are cut short, at a character's start, from the
	// first byte past the most.
	just := `{"q":"` + strings.Repeat("x", ledgerArgsMost-7) + `"}`
	if line := strings.Split(ledger([]doneCall{{name: "q", args: just, result: "ok"}}, false), "\n")[1]; !strings.HasSuffix(line, `x"…: once`) {
		t.Errorf("arguments a byte past the most are shown as %s", line)
	}
	long := ledger([]doneCall{{name: "fs_write", args: `{"text":"` + strings.Repeat("é", 200) + `"}`, result: "ok"}}, false)
	line := strings.Split(long, "\n")[1]
	if args := strings.TrimSuffix(strings.TrimPrefix(line, "- fs_write "), ": once"); len(args) > ledgerArgsMost+len("…") || !strings.HasSuffix(args, "é…") {
		t.Errorf("long arguments are shown as %q", args)
	}
}

func TestALedgerLineIsOneLineWithNoPartOfASecret(t *testing.T) {
	// A key that the cut at the most bytes of arguments would split.
	token := shaped("hf", "_", strings.Repeat("a1B2", 10))
	args := `{"command":"` + strings.Repeat("x", ledgerArgsMost-20) + ` ` + token + `"}`
	got := ledger([]doneCall{
		{name: "shell", args: args, result: "ok"},
		{name: "fs_read", args: `{"path":"` + token + `.txt"}`, result: "ok"},
		{name: "odd", args: "not json\nsecond line", result: "ok"},
	}, true)
	if strings.Contains(got, "hf_a1") || !strings.Contains(got, "[secret") || !strings.Contains(got, "Files read: [secret removed].txt.") {
		t.Errorf("the ledger keeps part of a secret:\n%s", got)
	}
	if lines := strings.Split(got, "\n"); len(lines) != 5 || lines[3] != `- odd not json\nsecond line: once` {
		t.Errorf("the ledger's lines:\n%s", got)
	}
}

func TestThePersonsWordsArePutBackUnlessTheConversationStillHoldsThem(t *testing.T) {
	entries := []convo.Entry{
		{Kind: convo.KindUser, Text: "Do the task."},
		{Kind: convo.KindAssistant, Parts: []llm.Part{{Kind: llm.Text, Text: "Working."}}},
		// What the person sends while a turn is under way is theirs too.
		{Kind: convo.KindUser, Text: "Use b.txt instead.", Note: convo.NoteSteer},
		{Kind: convo.KindUser, Text: "a runtime message", Note: convo.NoteNudge},
		// What the runner sends in its own name is not.
		{Kind: convo.KindUser, Text: runtimeNote + "time is short.", Note: convo.NoteSteer},
		{Kind: convo.KindUser, Text: runtimeNote + "answer now.", Note: convo.NoteFinal},
		{Kind: convo.KindAssistant, Parts: []llm.Part{{Kind: llm.Text, Text: "Fine."}}},
	}
	if first, latest := tasks(entries, 0); first != "Do the task." || latest != "Use b.txt instead." {
		t.Errorf("the person's words: %q, %q", first, latest)
	}
	// From the entry kept onward the conversation still holds them.
	if first, latest := tasks(entries, 2); first != "Do the task." || latest != "" {
		t.Errorf("with the steer kept: %q, %q", first, latest)
	}
	if first, latest := tasks(entries, 1); first != "Do the task." || latest != "" {
		t.Errorf("with everything after the task kept: %q, %q", first, latest)
	}
	if first, latest := tasks(entries[2:], 0); first != "" || latest != "Use b.txt instead." {
		t.Errorf("with no prompt: %q, %q", first, latest)
	}
	if first, _ := tasks(append([]convo.Entry{{Kind: convo.KindAssistant}}, entries...), 1); first != "" {
		t.Errorf("a kept task was put back: %q", first)
	}
}

func TestOnlyAToolThatReadsAPathNamesAFileRead(t *testing.T) {
	for _, c := range []struct {
		call doneCall
		want string
	}{
		{doneCall{name: "fs_read", args: `{"path":" a.txt "}`}, "a.txt"},
		{doneCall{name: "read_input", args: `{"path":"in/b.csv"}`}, "in/b.csv"},
		{doneCall{name: "scratch_read", args: `{"paths":["c.txt"," ","d\ne","d.txt"]}`}, "c.txt d.txt"},
		{doneCall{name: "fs_write", args: `{"path":"a.txt"}`}, ""},
		{doneCall{name: "fs_read", args: `{"path":""}`}, ""},
		{doneCall{name: "fs_read", args: `{"path":"a\nb"}`}, ""},
		{doneCall{name: "fs_read", args: `{"path":"` + strings.Repeat("x", ledgerArgsMost+1) + `"}`}, ""},
		{doneCall{name: "fs_read", args: `not json`}, ""},
	} {
		if got := strings.Join(readPaths(c.call), " "); got != c.want {
			t.Errorf("%s %s read %q, want %q", c.call.name, c.call.args, got, c.want)
		}
	}
}

func TestTheChecklistIsTheLatestItsToolGave(t *testing.T) {
	calls := []doneCall{
		{name: checklistTool, args: `{}`, result: "- [ ] one"},
		{name: checklistTool, args: `{}`, result: "- [x] one\n- [ ] two\n"},
		{name: checklistTool, args: `{}`, result: "no such item", failed: true},
		{name: checklistTool, args: `{}`, result: "  "},
		{name: "fs_read", args: `{}`, result: "- [x] everything"},
	}
	if got := lastChecklist(calls); got != "- [x] one\n- [ ] two" {
		t.Errorf("the checklist: %q", got)
	}
	if got := lastChecklist(calls[2:]); got != "" {
		t.Errorf("a failed call gave the checklist %q", got)
	}
}

func TestWhatFollowsASummaryIsMarkedAndScrubbedButForThePersonsWords(t *testing.T) {
	token := shaped("gh", "p_", strings.Repeat("a1B2", 9))
	entries := record("Use "+token+" to fetch the items.",
		doneCall{name: "http_get", args: `{"headers":{"X-Key":"` + token + `"}}`, result: "200"},
		doneCall{name: checklistTool, args: `{}`, result: "- [ ] fetch"},
	)
	entries = append(entries,
		convo.Entry{Kind: convo.KindUser, Text: "Now the rest."},
		// The runtime's own message is not the person's.
		convo.Entry{Kind: convo.KindUser, Text: "a note", Note: "runtime"},
	)
	got := putBack(entries, 0, true)
	parts := strings.Split(got, "\n\n"+runtimeNote)
	if len(parts) != 4 || !strings.HasPrefix(got, runtimeNote+"the task as the person gave it, word for word:\n\nUse "+token+" to fetch the items.") ||
		!strings.HasPrefix(parts[1], "the person's latest message, word for word:\n\nNow the rest.") ||
		!strings.HasPrefix(parts[2], "the checklist as its tool last gave it:") || !strings.HasPrefix(parts[3], "the calls made so far") {
		t.Errorf("what follows a summary:\n%s", got)
	}
	if strings.Contains(parts[3], token) || !strings.Contains(parts[3], `"X-Key":"[secret removed]"`) {
		t.Errorf("the ledger: %s", parts[3])
	}
	if !strings.Contains(putBack(entries, 0, false), `"X-Key":"`+token) {
		t.Errorf("a run that scrubs nothing has its ledger scrubbed")
	}

	// A task past the most put back is cut at a character's start and says so.
	long := "x" + strings.Repeat("é", taskMost/2)
	first, _ := tasks(record(long), 0)
	back := putBack(record(long), 0, false)
	if !strings.Contains(back, "é\n[The rest is left out here; it was in the conversation the summary replaced.]") ||
		strings.Count(back, "é") != taskMost/2-1 || first != long {
		t.Errorf("a long task is put back in %d bytes", len(back))
	}
}

func TestARepeatedResultIsFoldedInALoopsSummaryRequest(t *testing.T) {
	big := strings.Repeat("line of a.txt\n", 400)
	call := func(id, path string) llm.Message {
		return llm.Message{Role: llm.Assistant, Parts: []llm.Part{{Kind: llm.Call, CallID: id, Name: "fs_read", Arguments: `{"path":"` + path + `"}`}}}
	}
	result := func(id, text string) llm.Message {
		return llm.Message{Role: llm.User, Parts: []llm.Part{{Kind: llm.Result, CallID: id, Text: text}}}
	}
	msgs := []llm.Message{
		{Role: llm.User, Parts: []llm.Part{{Kind: llm.Text, Text: "Read a.txt."}}},
		call("c1", "a.txt"), result("c1", big),
		call("c2", "b.txt"), result("c2", big),
		call("c3", "a.txt"), result("c3", big),
		call("c4", "a.txt"), result("c4", "changed"),
		call("c5", "a.txt"), result("c5", big+noteLead+"cleared.]"),
	}
	before := fmt.Sprint(msgs)
	got := foldRepeats(msgs)
	if fmt.Sprint(msgs) != before {
		t.Fatalf("folding changed the conversation it was given")
	}
	folded := fmt.Sprintf(foldedResult, "fs_read")
	var texts []string
	for _, m := range got {
		if m.Role == llm.User && m.Parts[0].Kind == llm.Result {
			texts = append(texts, m.Parts[0].Text)
		}
	}
	// A result is folded when the call and the result repeat an earlier
	// one's: another path or another result is not.
	if len(texts) != 5 || texts[0] != big || texts[1] != big || texts[2] != folded || texts[3] != "changed" || texts[4] != folded {
		t.Errorf("results: %q", texts)
	}
	size := func(ms []llm.Message) (n int) {
		for _, m := range ms {
			for _, p := range m.Parts {
				n += len(p.Text)
			}
		}
		return n
	}
	if size(got) >= size(msgs)-len(big) {
		t.Errorf("folding took the request from %d to %d bytes", size(msgs), size(got))
	}
	// A result whose images differ is not a repeat.
	shot := func(id, data string) llm.Message {
		return llm.Message{Role: llm.User, Parts: []llm.Part{{Kind: llm.Result, CallID: id, Text: "screenshot", Images: []llm.Image{{MediaType: "image/png", Data: data}}}}}
	}
	shots := []llm.Message{call("s1", "page"), shot("s1", "AAAA"), call("s2", "page"), shot("s2", "BBBB"), call("s3", "page"), shot("s3", "BBBB")}
	if got := foldRepeats(shots); got[3].Parts[0].Text != "screenshot" || got[5].Parts[0].Text != folded || got[5].Parts[0].Images != nil {
		t.Errorf("screenshots folded as %+v", got)
	}

	// A conversation with no repeat is itself, as the server has it cached.
	plain := msgs[:5]
	if again := foldRepeats(plain); &again[0] != &plain[0] {
		t.Errorf("a conversation with no repeat was copied")
	}
}

func TestTheSummaryInstructionDoesNotGrow(t *testing.T) {
	// The most bytes the instruction to summarise may take, its reason
	// aside. What the record puts back after a summary is not asked of the
	// model, so the instruction stays within it.
	const most = 528
	if n := len(summaryAsk) - len("%s"); n > most {
		t.Errorf("the instruction to summarise takes %d bytes, more than %d", n, most)
	}
	for _, want := range []string{"calling no tool", "the runtime's record of the task, checklist and calls made", "last, the next step, said exactly"} {
		if !strings.Contains(summaryAsk, want) {
			t.Errorf("the instruction does not say %q", want)
		}
	}
}
