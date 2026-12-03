package harnesstest

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/internal/runreport"
	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/runnerimage/harness"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

var record = flag.Bool("record", false, "rewrite the recorded run that internal/runreport's tests read")

// recordedRun is where the recording is kept: the events of a run folder
// another package's tests read as a finished run.
const recordedRun = "../runreport/testdata/agentry-harness/receipts/events.ndjson"

// One run that does each thing a reader of a finished run looks for: a call
// made again and again with the same result, a call that fails, a reply cut
// off at the output limit, a conversation replaced by a summary, and replies
// with and without reasoning. With -record its events are written out as the
// recording.
func TestARunWithRepeatsAFailedCallACutReplyAndASummary(t *testing.T) {
	usage := func(fresh, cached, out int) scriptedmodel.Usage {
		return scriptedmodel.Usage{Input: fresh, CacheRead: cached, Output: out}
	}
	notes := func(id string) scriptedmodel.Step { return asks(id, "fs_read", `{"path":"notes.txt"}`) }
	model := scriptedmodel.New(t,
		asks("call-1", "fs_list", `{}`).WithReasoning("I will look at the folder first.").
			WithUsage(scriptedmodel.Usage{Input: 12, CacheWrite: 900, Output: 31}).BodyAfter(30*time.Millisecond),
		notes("call-2").WithReasoning("notes.txt is the file the task names.").WithUsage(usage(48, 900, 27)),
		notes("call-3").WithUsage(usage(40, 948, 18)),
		notes("call-4").WithUsage(usage(40, 988, 18)),
		asks("call-5", "fs_read", `{"path":"missing.txt"}`).WithReasoning("Reading it again gains nothing. Is there a second file?").
			WithUsage(usage(96, 1028, 35)),
		scriptedmodel.Cut("The notes say hello from the workspace, and the second file").WithUsage(usage(44, 1124, 64)),
		asks("call-6", "grep", `{"pattern":"hello","path":"."}`).WithReasoning("A search will say where else the word is.").
			WithUsage(usage(72, 1168, 29)).After(20*time.Millisecond),
		// The summary, written to the request that asks for it.
		scriptedmodel.Text("The task is to report what notes.txt holds. It holds one line, hello from the workspace; "+
			"missing.txt does not exist; a search found the word in notes.txt and in log.txt. The report is not yet written.").
			WithUsage(usage(310, 1240, 52)),
		asks("call-7", "write_report", `{"path":"hello.md","content":"notes.txt holds: hello from the workspace\n"}`).
			WithReasoning("Everything needed is known; write the report.").WithUsage(usage(260, 0, 44)),
		scriptedmodel.Text("The report is written: notes.txt holds one line, hello from the workspace.").WithUsage(usage(36, 260, 21)),
	)
	g := newGateway(t, "fs_list", "fs_read", "grep", "write_report")
	g.call = func(_ context.Context, name string, args json.RawMessage) (string, string) {
		switch {
		case name == "fs_list":
			return textResult("log.txt\t5200\nnotes.txt\t25"), ""
		case name == "fs_read" && strings.Contains(string(args), "missing.txt"):
			return `{"content":[{"type":"text","text":"missing.txt: no such file"}],"isError":true}`, ""
		case name == "fs_read":
			return textResult("hello from the workspace\n"), ""
		case name == "grep":
			time.Sleep(25 * time.Millisecond)
			return textResult("notes.txt:1:hello from the workspace\n" + strings.Repeat("log.txt:7:hello again, and again\n", 160)), ""
		}
		return textResult("report written: reports/hello.md (41 bytes)"), ""
	}
	code, events, stderr := run(t, model, g, runOpts{
		task: "Read notes.txt and write a report of what it holds.",
		configEdit: both(compaction(4000), set("loop", map[string]any{"repeats": 3}), set("lengthRecoveries", 2),
			func(c map[string]any) { c["model"].(map[string]any)["maxOutputTokens"] = 64 }),
	})
	if code != harness.ExitAnswered {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}

	if w := warnings(events, proto.WarnLoopNudge); len(w) != 1 || w[0].Tool != "fs_read" || w[0].Count != 3 {
		t.Errorf("the repeated call: %+v", w)
	}
	if w := warnings(events, proto.WarnLengthRecovery); len(w) != 1 || w[0].Reason != proto.CutAnswer {
		t.Errorf("the cut reply: %+v", w)
	}
	// The summary's request is marked as one, and the warning carries the
	// text the conversation was replaced by.
	w := warnings(events, proto.WarnCompaction)
	if len(w) != 1 || w[0].Reason != proto.CompactionThreshold ||
		!strings.Contains(w[0].Summary, "missing.txt does not exist") || !strings.HasSuffix(w[0].Summary, "Carry on with the task from where the summary says you are.") {
		t.Errorf("the summary: %+v", w)
	}
	var failed, summaries, requests int
	for _, ev := range events {
		switch {
		case ev.Type == proto.TypeToolResult && ev.Failed:
			failed++
		case ev.Type == proto.TypeUsage && ev.Usage.Request == proto.RequestSummary:
			summaries++
		case ev.Type == proto.TypeUsage && !ev.Usage.Compacted && ev.Usage.Request == "":
			requests++
		case ev.Type == proto.TypeUsage && ev.Usage.Request != "":
			t.Errorf("a request marked %q", ev.Usage.Request)
		}
	}
	if failed != 1 || summaries != 1 || requests != 9 {
		t.Errorf("%d failed results, %d summary requests, %d requests of the conversation; want 1, 1 and 9", failed, summaries, requests)
	}

	if !*record {
		return
	}
	if err := os.MkdirAll(filepath.Dir(recordedRun), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recordedRun, lines(t, events), 0o644); err != nil { //nolint:gosec // a fixture other tests read
		t.Fatal(err)
	}
}

// lines is events as the harness wrote them: one JSON object a line.
func lines(t *testing.T, events []proto.Event) []byte {
	t.Helper()
	var out bytes.Buffer
	for _, ev := range events {
		line, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(append(line, '\n'))
	}
	return out.Bytes()
}

// shownOf is everything a reader is shown of a finished run that wrote
// these events: its report as text and as JSON, and its transcript.
func shownOf(t *testing.T, events []proto.Event, task string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "receipts"), 0o750); err != nil {
		t.Fatal(err)
	}
	env := receipt.Envelope{
		Agentry: receipt.EnvelopeVersion, Status: "ok", RunID: "run-1", Ref: "example/agent@1.0.0", OutDir: dir,
		Harness: receipt.Harness{Adapter: adapter.AgentryHarnessAdapterName, Model: "anthropic/claude-test"},
	}
	if err := env.Write(dir); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{"events.ndjson": lines(t, events), "task.txt": []byte(task)} {
		if err := os.WriteFile(filepath.Join(dir, "receipts", name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	report, err := runreport.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	if err := report.Text(&text); err != nil {
		t.Fatal(err)
	}
	doc, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return text.String() + "\n" + string(doc) + "\n" + report.Transcript()
}
