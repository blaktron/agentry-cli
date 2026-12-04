package harnesstest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/convo"
)

// summarisedRun is a run whose fourth reply takes the conversation past the
// threshold of a 1000-token window: a checklist kept, a request made with a
// key in its headers, and a.txt read twice to the same result.
func summarisedRun(t *testing.T, dir, task string) (*scriptedmodel.Server, string) {
	t.Helper()
	// Built from pieces, so no file holds a value of the shape.
	token := strings.Join([]string{"gh", "p_", strings.Repeat("a1B2", 9)}, "")
	small := scriptedmodel.Usage{Input: 100, Output: 10}
	model := scriptedmodel.New(t,
		asks("c1", "checklist", `{"items":["read a.txt","say what it holds"]}`).WithUsage(small),
		asks("c2", "http_get", `{"url":"https://api.example/items","headers":{"X-Key":"`+token+`"}}`).WithUsage(small),
		asks("c3", "fs_read", `{"path":"a.txt"}`).WithUsage(small),
		asks("c4", "fs_read", `{ "path": "a.txt" }`).WithUsage(scriptedmodel.Usage{Input: 600, Output: 10}),
		scriptedmodel.Text("SUMMARY: a.txt holds ok.").WithUsage(scriptedmodel.Usage{Input: 700, Output: 10}),
		scriptedmodel.Text("It holds ok.").WithUsage(small),
	)
	g := newGateway(t, "checklist", "http_get", "fs_read")
	g.call = func(_ context.Context, name string, _ json.RawMessage) (string, string) {
		if name == "checklist" {
			return textResult("- [x] read a.txt\n- [ ] say what it holds"), ""
		}
		return textResult("ok"), ""
	}
	code, _, stderr := run(t, model, g, runOpts{dir: dir, task: task, configEdit: both(compaction(1000), set("scrub", map[string]any{}))})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	if n := len(model.Requests()); n != 6 {
		t.Fatalf("%d requests, want 6", n)
	}
	return model, token
}

func TestWhatASummaryCouldLoseFollowsItFromTheRecord(t *testing.T) {
	task := "Read a.txt and say what it holds.\n  Keep it to one line, as  written."
	model, token := summarisedRun(t, t.TempDir(), task)
	after := model.Requests()[5].Messages[0].Text

	// The summary is followed by the task word for word, the checklist as
	// its tool last gave it, and the record's ledger of the calls, each
	// marked as the runtime's; the key the model put in a call is not.
	want := runtimeNote + "the conversation up to this point was replaced by this summary of it, to stay inside what the model can read at once.\n\n" +
		"SUMMARY: a.txt holds ok.\n\n" +
		runtimeNote + "the task as the person gave it, word for word:\n\n" + task + "\n\n" +
		runtimeNote + "the checklist as its tool last gave it:\n\n- [x] read a.txt\n- [ ] say what it holds\n\n" +
		runtimeNote + "the calls made so far, from the runtime's record rather than from the summary. " +
		"Each distinct call is listed once with how many times it was made; a call that gave the same result each time will give it again.\n" +
		`- checklist {"items":["read a.txt","say what it holds"]}: once` + "\n" +
		`- http_get {"headers":{"X-Key":"[secret removed]"},"url":"https://api.example/items"}: once` + "\n" +
		`- fs_read {"path":"a.txt"}: 2 times, the same result each time` + "\n" +
		"Files read: a.txt.\n\n" +
		"Your notes are in checklist.md in your scratch folder: read that file before anything else, then go on from where it says you are, and keep it up to date.\n\n" +
		"Carry on with the task from where the summary says you are."
	if after != want {
		t.Errorf("the request after the summary opens with:\n%s\n\nwant:\n%s", after, want)
	}
	if strings.Contains(after, token) {
		t.Errorf("the ledger carries the key")
	}
}

func TestAConversationSummarisedWithoutTheRecordAfterItCarriesOn(t *testing.T) {
	dir := t.TempDir()
	summarisedRun(t, dir, "Read a.txt.")

	// A record whose summary is not followed by the task, the checklist and
	// the ledger holds the summary alone.
	path := filepath.Join(dir, "run-1.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := runtimeNote + "the conversation up to this point was replaced by this summary of it, to stay inside what the model can read at once.\n\n" +
		"SUMMARY: a.txt holds ok.\n\nCarry on with the task from where the summary says you are."
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var e convo.Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e.Kind == convo.KindCompaction {
			e.Text = old
			b, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			line = string(b)
		}
		lines = append(lines, line)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	again := scriptedmodel.New(t, asks("d1", "fs_read", `{"path":"b.txt"}`), scriptedmodel.Text("Still ok."))
	code, _, stderr := run(t, again, newGateway(t, "fs_read"), runOpts{dir: dir, task: "And b.txt?", configEdit: compaction(1000)})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	reqs := again.Requests()
	if len(reqs) != 2 || reqs[0].Messages[0].Text != old {
		t.Fatalf("the conversation carried on with %d requests, opening with: %+v", len(reqs), reqs[0].Messages[0])
	}
	if err := scriptedmodel.PrefixOf(reqs[0], reqs[1]); err != nil {
		t.Errorf("the conversation does not carry on: %v", err)
	}
}

func TestAPromptTheConversationKeepsAfterASummaryIsNotPutBackAsWell(t *testing.T) {
	dir := t.TempDir()
	first := scriptedmodel.New(t,
		asks("c1", "fs_read", `{"path":"big.txt"}`),
		scriptedmodel.Text("It is a long list."),
	)
	g := newGateway(t, "fs_read")
	g.call = func(context.Context, string, json.RawMessage) (string, string) {
		return textResult(strings.Repeat("line of the file\n", 1200)), ""
	}
	if code, _, stderr := run(t, first, g, runOpts{dir: dir, task: "Read big.txt."}); code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}

	// The next turn's first request is refused as too long: the summary
	// keeps the prompt that closes the conversation.
	again := scriptedmodel.New(t,
		scriptedmodel.Overflow(scriptedmodel.LlamaCpp, 4096),
		scriptedmodel.Text("SUMMARY: big.txt is a long list."),
		scriptedmodel.Text("Lines."),
	)
	code, _, stderr := run(t, again, g, runOpts{dir: dir, task: "And what is in it?", configEdit: both(chatNoWindow(again), set("compaction", map[string]any{"threshold": 0.7}))})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	reqs := again.Requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests, want 3", len(reqs))
	}
	body := string(reqs[2].Body)
	if n := strings.Count(body, "And what is in it?"); n != 1 || !strings.Contains(body, "word for word:\\n\\nRead big.txt.") {
		t.Errorf("the request after the summary holds the closing prompt %d times: %s", n, reqs[2].Messages[0].Text)
	}
}
