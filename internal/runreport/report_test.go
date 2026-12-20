package runreport

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// dockerAgentEvents is a recording of a whole run on the default harness,
// kept with the adapter it pins.
const dockerAgentEvents = "../../pkg/runner/adapter/testdata/conformance/docker-agent/events.ndjson"

// runFolder is a copy of the recorded run folder testdata/name, so a test
// that writes into it leaves the recording alone. The Agentry harness's
// events are a run of the harness on a scripted model, recorded by
// internal/harnesstest (go test ./internal/harnesstest -record).
func runFolder(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	src := filepath.Join("testdata", name)
	for _, f := range []string{resultFile, taskFile, metaFile, eventsFile} {
		from := filepath.Join(src, f)
		if name == "docker-agent" && f == eventsFile {
			from = dockerAgentEvents
		}
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// shown is a run's report in each of its forms, with the folder's own path,
// which differs from one test run to the next, written as its name.
func shown(t *testing.T, dir string) (text, doc, transcript string) {
	t.Helper()
	r, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	r.Run.Dir = filepath.Base(dir)
	var b bytes.Buffer
	if err := r.Text(&b); err != nil {
		t.Fatal(err)
	}
	j, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return b.String(), string(j) + "\n", r.Transcript()
}

func golden(t *testing.T, path, got string) {
	t.Helper()
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil { //nolint:gosec // a golden file
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs (go test -update rewrites it):\n%s", path, got)
	}
}

func TestARecordedRunOfTheAgentryHarnessIsShownInFull(t *testing.T) {
	text, doc, transcript := shown(t, runFolder(t, "agentry-harness"))
	golden(t, "testdata/agentry-harness/show.txt", text)
	golden(t, "testdata/agentry-harness/show.json", doc)
	golden(t, "testdata/agentry-harness/transcript.md", transcript)

	var r Report
	if err := json.Unmarshal([]byte(doc), &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Unavailable) != 0 {
		t.Errorf("a run of the Agentry harness leaves out: %+v", r.Unavailable)
	}
	// The recording holds one of each thing a reader looks for.
	if len(r.Repeats) != 1 || r.Repeats[0].Tool != "fs_read" || r.Repeats[0].Calls != 3 || r.Repeats[0].Results != 1 {
		t.Errorf("repeats: %+v", r.Repeats)
	}
	if len(r.Summaries) != 1 || r.Summaries[0].Reason != "threshold" || r.Summaries[0].AfterRequest != 7 ||
		len(r.Summaries[0].Requests) != 1 || r.Summaries[0].Requests[0] != 8 || !strings.Contains(r.Summaries[0].Text, "missing.txt does not exist") {
		t.Errorf("summaries: %+v", r.Summaries)
	}
	if r.Requests[5].Cut != "answer" {
		t.Errorf("the reply cut at its limit: %+v", r.Requests[5])
	}
	failed := 0
	for _, tool := range r.Tools {
		failed += tool.Failed
	}
	if failed != 1 {
		t.Errorf("%d failed calls, want 1: %+v", failed, r.Tools)
	}
	if re := r.Reasoning; re == nil || re.Replies != 9 || re.With != 5 || len(re.Without) != 4 {
		t.Errorf("reasoning: %+v", r.Reasoning)
	}
}

func TestARecordedRunOfAnotherHarnessIsShownAsFarAsItsEventsGo(t *testing.T) {
	text, doc, transcript := shown(t, runFolder(t, "docker-agent"))
	golden(t, "testdata/docker-agent/show.txt", text)
	golden(t, "testdata/docker-agent/show.json", doc)
	golden(t, "testdata/docker-agent/transcript.md", transcript)

	var r Report
	if err := json.Unmarshal([]byte(doc), &r); err != nil {
		t.Fatal(err)
	}
	// What needs the Agentry harness's record is named as left out, and
	// the report holds no figure in its place.
	if r.Repeats != nil || r.Reasoning != nil {
		t.Errorf("repeats %+v and reasoning %+v were made up for a harness whose events do not hold them", r.Repeats, r.Reasoning)
	}
	for _, q := range r.Requests {
		if q.Started != nil || q.Reasoning != nil || q.TextBytes != nil || len(q.Calls) != 0 {
			t.Errorf("request %d holds what the events do not say: %+v", q.N, q)
		}
	}
	var left []string
	for _, u := range r.Unavailable {
		left = append(left, u.What)
		if !strings.Contains(u.Why, "docker-agent") {
			t.Errorf("%q does not say which harness made the run: %s", u.What, u.Why)
		}
	}
	for _, want := range []string{
		"when each request was sent and answered", "how long each tool took", "the calls made again with the same arguments",
		"the replies that carried no reasoning", "what was added to the conversation", "each summary's text",
	} {
		if !strings.Contains(strings.Join(left, "\n"), want) {
			t.Errorf("the report does not say it leaves out %q: %v", want, left)
		}
	}
	if len(r.Requests) != 3 || len(r.Tools) == 0 {
		t.Errorf("the requests and the tools its events do hold: %+v %+v", r.Requests, r.Tools)
	}
}

// edit rewrites one file of a run folder.
func edit(t *testing.T, dir, file string, change func(string) string) {
	t.Helper()
	path := filepath.Join(dir, file)
	b, err := os.ReadFile(path) //nolint:gosec // a test's own folder
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(change(string(b))), 0o600); err != nil {
		t.Fatal(err)
	}
}

func left(r *Report) string {
	var out []string
	for _, u := range r.Unavailable {
		out = append(out, u.What+": "+u.Why)
	}
	return strings.Join(out, "\n")
}

func TestARunThatHasNotFinishedOrIsNotThereIsNamedAsSuch(t *testing.T) {
	out := t.TempDir()
	working := filepath.Join(out, "weekly-3f9a1c2e")
	if err := os.MkdirAll(filepath.Join(working, "receipts"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{working, "weekly-3f9a1c2e"} {
		if _, err := Find(out, name); err == nil || !strings.Contains(err.Error(), "still working") || !strings.Contains(err.Error(), "result.json") {
			t.Errorf("a run with no result yet, named %s: %v", name, err)
		}
	}
	if _, err := Find(out, "0000aaaa"); err == nil || !strings.Contains(err.Error(), `no run "0000aaaa"`) {
		t.Errorf("a run id that names no run: %v", err)
	}
	if _, err := Find(out, ""); err == nil {
		t.Error("no name was taken as a run")
	}
	// A folder that is no run folder at all is not taken for a run under way.
	if err := os.MkdirAll(filepath.Join(out, "notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := Find(out, "notes"); err == nil || strings.Contains(err.Error(), "still working") {
		t.Errorf("a folder with no receipts: %v", err)
	}

	done := runFolder(t, "agentry-harness")
	if r, err := Find(filepath.Dir(done), "4f2c9a1e"); err != nil || r.Dir != done {
		t.Errorf("a finished run by the start of its id: %+v %v", r, err)
	}
}

func TestARunWhoseFilesArePartlyMissingSaysWhichAndShowsTheRest(t *testing.T) {
	t.Run("no events", func(t *testing.T) {
		dir := runFolder(t, "agentry-harness")
		if err := os.Remove(filepath.Join(dir, eventsFile)); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "receipts/events.ndjson") || !strings.Contains(err.Error(), "nothing to show") {
			t.Errorf("a run folder without its events: %v", err)
		}
	})
	t.Run("no result", func(t *testing.T) {
		dir := runFolder(t, "agentry-harness")
		if err := os.Remove(filepath.Join(dir, resultFile)); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "result.json") {
			t.Errorf("a run folder without its result: %v", err)
		}
	})
	t.Run("no task and no timing", func(t *testing.T) {
		dir := runFolder(t, "agentry-harness")
		for _, f := range []string{taskFile, metaFile} {
			if err := os.Remove(filepath.Join(dir, f)); err != nil {
				t.Fatal(err)
			}
		}
		r, err := Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := left(r); !strings.Contains(got, "the task: the run folder has no receipts/task.txt") {
			t.Errorf("left out: %s", got)
		}
		if len(r.Requests) != 10 || !strings.Contains(r.Transcript(), "## Runner\n\nNo task was given.") {
			t.Errorf("the rest of the run was not shown: %d requests\n%s", len(r.Requests), r.Transcript())
		}
	})
	t.Run("events cut short and a line that is none", func(t *testing.T) {
		dir := runFolder(t, "agentry-harness")
		edit(t, dir, eventsFile, func(s string) string {
			lines := strings.SplitAfter(s, "\n")
			// The writer was stopped in the middle of the last line.
			last := lines[len(lines)-2]
			return strings.Join(lines[:len(lines)-2], "") + "not an event\n" + last[:len(last)/2]
		})
		r, err := Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		got := left(r)
		if !strings.Contains(got, "1 lines of receipts/events.ndjson are not events") || !strings.Contains(got, "ends in the middle of a line") {
			t.Errorf("left out: %s", got)
		}
		if len(r.Requests) != 10 || r.Ending.Reason != "" {
			t.Errorf("%d requests and the ending %q, of events that stop before the turn's end", len(r.Requests), r.Ending.Reason)
		}
		var b bytes.Buffer
		if err := r.Text(&b); err != nil || !strings.Contains(b.String(), "The events do not say why the last turn ended.") {
			t.Errorf("the text form: %v\n%s", err, b.String())
		}
	})
	t.Run("a harness this version does not read", func(t *testing.T) {
		dir := runFolder(t, "agentry-harness")
		edit(t, dir, resultFile, func(s string) string {
			return strings.Replace(s, `"adapter": "agentry-harness"`, `"adapter": "some-other"`, 1)
		})
		if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), `"some-other"`) {
			t.Errorf("a run of an unknown harness: %v", err)
		}
	})
}

// A run made before the harness timed its requests and marked its summary
// requests is read all the same: the times are named as left out, and the
// request right before a summary is still known for what it was.
func TestARunOfAnEarlierVersionOfTheHarnessIsReadWithWhatItKept(t *testing.T) {
	dir := runFolder(t, "agentry-harness")
	edit(t, dir, eventsFile, func(s string) string {
		var out []string
		for _, line := range strings.SplitAfter(s, "\n") {
			var ev map[string]any
			if json.Unmarshal([]byte(line), &ev) != nil {
				continue
			}
			delete(ev, "durationMs")
			delete(ev, "summary")
			if u, ok := ev["usage"].(map[string]any); ok {
				for _, k := range []string{"started", "firstByte", "ended", "request", "model"} {
					delete(u, k)
				}
			}
			b, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, string(b)+"\n")
		}
		return strings.Join(out, "")
	})
	r, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := left(r)
	for _, want := range []string{"when each request was sent and answered", "how long each tool took"} {
		if !strings.Contains(got, want+": the version of agentry that made this run") {
			t.Errorf("left out: %s\nwant %q", got, want)
		}
	}
	if q := r.Requests[7]; q.Request != "summary" || q.Reasoning != nil || q.Started != nil {
		t.Errorf("the summary request: %+v", q)
	}
	if s := r.Summaries; len(s) != 1 || s[0].AfterRequest != 7 || len(s[0].Requests) != 1 || s[0].Requests[0] != 8 || s[0].Text != "" {
		t.Errorf("summaries: %+v", s)
	}
	if re := r.Reasoning; re == nil || re.Replies != 9 || re.With != 5 {
		t.Errorf("reasoning: %+v", re)
	}
	var b bytes.Buffer
	if err := r.Text(&b); err != nil || strings.Contains(b.String(), "waited") || strings.Contains(b.String(), "longest") {
		t.Errorf("the text form has a column no row fills: %v\n%s", err, b.String())
	}
}

// Whatever a run folder holds is shown on a terminal as text: a control
// sequence in a tool's name or a model's words does not reach it.
func TestWhatIsReadFromTheRunFolderIsMadeSafeForATerminal(t *testing.T) {
	dir := runFolder(t, "agentry-harness")
	edit(t, dir, eventsFile, func(s string) string {
		s = strings.Replace(s, `"tool":"grep"`, `"tool":"grep\u001b[2J"`, 2)
		s = strings.Replace(s, `"tool":"fs_list"`, `"tool":"fs_list\nFORGED\ta row"`, 2)
		return strings.Replace(s, "3 identical rounds", `3 \u001b]0;title\u0007identical\nFORGED rounds`, 1)
	})
	edit(t, dir, resultFile, func(s string) string { return strings.Replace(s, "example/notes-report", `example/notes\u001b[31m`, 1) })
	r, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := r.Text(&b); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(b.String(), "\x1b\x07") {
		t.Errorf("the text form carries a control character:\n%q", b.String())
	}
	// Nor can a value start a line of its own, which could pass for a row.
	if strings.Contains(b.String(), "\nFORGED") || !strings.Contains(b.String(), "fs_list FORGED a row") {
		t.Errorf("a value read from the folder drew a line of its own:\n%s", b.String())
	}
}

func TestTwoCallsWithTheSameArgumentsWrittenAnotherWayAreOneRepeat(t *testing.T) {
	for _, same := range [][2]string{
		{`{"path":"a.txt","limit":10}`, `{ "limit" : 10, "path" : "a.txt" }`},
		{`{"n":12345678901234567890}`, `{"n": 12345678901234567890}`},
	} {
		if canonical(json.RawMessage(same[0])) != canonical(json.RawMessage(same[1])) {
			t.Errorf("%s and %s are read as different arguments", same[0], same[1])
		}
	}
	if canonical(json.RawMessage(`{"path":"a.txt"}`)) == canonical(json.RawMessage(`{"path":"b.txt"}`)) {
		t.Error("different arguments are read as the same")
	}
}

// asSession rewrites a run folder as a session's: each event of the harness
// becomes the session's event that holds it, between a turn of the person's
// and the session's end, and the envelope names the mode.
func asSession(t *testing.T, dir string) {
	t.Helper()
	edit(t, dir, resultFile, func(s string) string {
		return strings.Replace(s, `"harness": {`, `"harness": {"mode": "interactive",`, 1)
	})
	edit(t, dir, eventsFile, func(s string) string {
		out := []string{`{"kind":"user_turn","time":"2026-12-03T21:28:20Z","text":"Read notes.txt and write a report of what it holds."}`}
		for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
			var ev struct {
				Type string `json:"type"`
				Tool string `json:"tool"`
			}
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatal(err)
			}
			kind := map[string]string{"text": "assistant_text", "tool_call": "tool_call", "usage": "usage", "error": "error"}[ev.Type]
			if kind == "" {
				kind = "other"
			}
			wrapped := `{"kind":"` + kind + `","time":"2026-12-03T21:28:20Z","raw":` + line + `}`
			out = append(out, wrapped)
			if ev.Type == "usage" {
				// One event of the harness told twice.
				out = append(out, strings.Replace(wrapped, `"kind":"usage"`, `"kind":"other"`, 1))
			}
		}
		out = append(out, `{"kind":"session_end","time":"2026-12-03T21:28:21Z","reason":"finished"}`)
		return strings.Join(out, "\n") + "\n"
	})
}

func TestASessionOfTheAgentryHarnessIsShownLikeARun(t *testing.T) {
	run, err := Load(runFolder(t, "agentry-harness"))
	if err != nil {
		t.Fatal(err)
	}
	dir := runFolder(t, "agentry-harness")
	asSession(t, dir)
	if err := os.Remove(filepath.Join(dir, taskFile)); err != nil {
		t.Fatal(err)
	}
	r, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !r.HasOwnTranscript() || run.HasOwnTranscript() {
		t.Error("a session writes its own transcript, and an autonomous run does not")
	}
	same := func(what string, a, b any) {
		t.Helper()
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		if string(x) != string(y) {
			t.Errorf("%s of the session:\n%s\nof the run:\n%s", what, x, y)
		}
	}
	same("the requests", r.Requests, run.Requests)
	same("the tools", r.Tools, run.Tools)
	same("the repeats", r.Repeats, run.Repeats)
	same("the summaries", r.Summaries, run.Summaries)
	same("the notices", r.Notices, run.Notices)
	if len(r.Unavailable) != 0 || r.Ending.Session != "finished" || r.Ending.Reason != "answered" {
		t.Errorf("left out %+v, ending %+v", r.Unavailable, r.Ending)
	}
	got := r.Transcript()
	if !strings.Contains(got, "· interactive ·") || !strings.Contains(got, "## User\n\nRead notes.txt and write a report of what it holds.\n\n- tool call: fs_list\n") ||
		!strings.HasSuffix(got, "\n_Session ended: finished._\n") {
		t.Errorf("the session's transcript:\n%s", got)
	}
}

func TestASessionOfAnotherHarnessIsShownFromTheSessionsOwnEvents(t *testing.T) {
	dir := runFolder(t, "docker-agent")
	edit(t, dir, resultFile, func(s string) string {
		return strings.Replace(s, `"harness": {`, `"harness": {"mode": "interactive",`, 1)
	})
	edit(t, dir, eventsFile, func(string) string {
		return strings.Join([]string{
			`{"kind":"user_turn","time":"2026-10-30T21:26:27Z","text":"please make the report"}`,
			`{"kind":"tool_call","time":"2026-10-30T21:26:28Z","text":"fs_read","raw":{"jsonrpc":"2.0","method":"session/update"}}`,
			`{"kind":"usage","time":"2026-10-30T21:26:29Z","totalTokens":9708}`,
			`{"kind":"usage","time":"2026-10-30T21:26:29Z","inputTokens":9632,"outputTokens":76}`,
			`{"kind":"assistant_turn","time":"2026-10-30T21:26:30Z","text":"hello from the workspace"}`,
			`{"kind":"session_end","time":"2026-10-30T21:26:31Z","reason":"quit"}`,
		}, "\n") + "\n"
	})
	r, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Requests) != 1 || r.Requests[0].InputTokens != 9632 || len(r.Tools) != 1 || r.Tools[0].Calls != 1 || r.Ending.Session != "quit" {
		t.Errorf("requests %+v, tools %+v, ending %+v", r.Requests, r.Tools, r.Ending)
	}
	if got := left(r); !strings.Contains(got, "how many calls failed: a session of the harness docker-agent") || strings.Contains(got, "how long each tool took") {
		t.Errorf("left out: %s", got)
	}
	var b bytes.Buffer
	if err := r.Text(&b); err != nil || !strings.Contains(b.String(), "\nTools: 1 call\n") || strings.Contains(b.String(), "failed") && !strings.Contains(b.String(), "how many calls failed") {
		t.Errorf("the text form: %v\n%s", err, b.String())
	}
	if got := r.Transcript(); !strings.Contains(got, "## User\n\nplease make the report\n\n- tool call: fs_read\n## Assistant\n\nhello from the workspace\n\n\n_Session ended: quit._\n") {
		t.Errorf("the transcript:\n%s", got)
	}
}

// A reply whose request failed midway is asked for again: what was read of
// the first try is in neither the reply's size nor the transcript.
func TestAReplyThatWasAskedForAgainIsCountedOnce(t *testing.T) {
	dir := runFolder(t, "agentry-harness")
	edit(t, dir, eventsFile, func(string) string {
		return strings.Join([]string{
			`{"v":2,"seq":1,"type":"ready","conversation":"run-1"}`,
			`{"v":2,"seq":2,"type":"reasoning","text":"Thinking it over."}`,
			`{"v":2,"seq":3,"type":"text","text":"The notes say he"}`,
			`{"v":2,"seq":4,"type":"warning","code":"retry","class":"transport","count":1,"text":"The model request failed (transport) and is sent again in 1s, attempt 1 of 3."}`,
			`{"v":2,"seq":5,"type":"text","text":"The notes say hello."}`,
			`{"v":2,"seq":6,"type":"usage","usage":{"input":100,"cacheRead":0,"cacheWrite":0,"output":9,"contextTokens":100}}`,
			`{"v":2,"seq":7,"type":"turn_end","text":"The notes say hello.","reason":"answered","conversation":"run-1"}`,
		}, "\n") + "\n"
	})
	r, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	q := r.Requests[0]
	if len(r.Requests) != 1 || *q.TextBytes != len("The notes say hello.") || *q.Reasoning {
		t.Errorf("the request: %+v", q)
	}
	if got := r.Transcript(); strings.Contains(got, "say he\n") || strings.Contains(got, "say heThe") || !strings.Contains(got, "## Assistant\n\nThe notes say hello.\n") {
		t.Errorf("the transcript:\n%s", got)
	}
	if len(r.Notices) != 1 || r.Notices[0].Code != "retry" || r.Notices[0].Class != "transport" || r.Notices[0].AfterRequest != 0 {
		t.Errorf("notices: %+v", r.Notices)
	}
	for _, a := range r.Conversation.Added {
		if a.What == AddedReasoning || a.What == AddedAnswer && a.Bytes != int64(len("The notes say hello.")) {
			t.Errorf("added to the conversation: %+v", a)
		}
	}
}

// A summary the loop ladder made says which streak set it off, and a reply
// slow to begin, though the server had read the conversation's beginning,
// is shown with its wait and the usual one.
func TestALoopSummarysStreakAndASlowFirstByteAreShown(t *testing.T) {
	dir := runFolder(t, "agentry-harness")
	edit(t, dir, eventsFile, func(s string) string {
		s = strings.Replace(s, `"code":"compaction","reason":"threshold"`, `"code":"compaction","reason":"loop","streak":"unreasoned"`, 1)
		lines := strings.SplitAfter(s, "\n")
		slow := `{"v":2,"seq":12,"type":"warning","text":"The reply's first byte came after 41.2s, against about 1.3s for the requests before it.","code":"first_byte_slow","count":1300,"waitMs":41200}` + "\n"
		return strings.Join(lines[:12], "") + slow + strings.Join(lines[12:], "")
	})
	text, doc, _ := shown(t, dir)
	var r Report
	if err := json.Unmarshal([]byte(doc), &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Summaries) != 1 || r.Summaries[0].Reason != "loop" || r.Summaries[0].Streak != "unreasoned" {
		t.Errorf("summaries: %+v", r.Summaries)
	}
	if !strings.Contains(text, "set off by: the model's replies stopped carrying reasoning (loop: unreasoned)") {
		t.Errorf("the summary's cause is not shown:\n%s", text)
	}
	var slow *Notice
	for i, n := range r.Notices {
		if n.Code == "first_byte_slow" {
			slow = &r.Notices[i]
		}
	}
	if slow == nil || slow.WaitMS != 41200 || slow.Count != 1300 || slow.AfterRequest != 3 {
		t.Fatalf("the slow first byte: %+v in %+v", slow, r.Notices)
	}
	if !strings.Contains(text, "first_byte_slow") || !strings.Contains(text, "first byte came after 41.2s") {
		t.Errorf("the slow first byte is not shown:\n%s", text)
	}
}

// A request the overseer made is no request of the conversation: the report
// of a run with one lists the same requests and window as without.
func TestAnOverseersRequestIsNoRequestOfTheConversation(t *testing.T) {
	plain := runFolder(t, "agentry-harness")
	with := runFolder(t, "agentry-harness")
	path := filepath.Join(with, eventsFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := `{"v":2,"seq":9999,"type":"usage","usage":{"input":9000,"output":90,"contextTokens":9000,"contextLimit":777,"role":"overseer","roleCostUsd":0.1,"request":"summary"}}` + "\n"
	if err := os.WriteFile(path, append(raw, line...), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := Load(plain)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Load(with)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Requests) != len(b.Requests) || a.Conversation.WindowTokens != b.Conversation.WindowTokens {
		t.Errorf("requests %d and %d, window %d and %d", len(a.Requests), len(b.Requests), a.Conversation.WindowTokens, b.Conversation.WindowTokens)
	}
}

func TestAnOverseersNotesAreListedAmongTheRuntimesNotices(t *testing.T) {
	dir := runFolder(t, "agentry-harness")
	path := filepath.Join(dir, eventsFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := `{"v":2,"seq":9998,"type":"warning","code":"overseer","reason":"guidance","text":"The overseer checked the run and sent guidance: list the folder first."}` + "\n" +
		`{"v":2,"seq":9999,"type":"warning","code":"overseer","reason":"cannot_be_met","text":"The file does not exist."}` + "\n"
	if err := os.WriteFile(path, append(raw, lines...), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range r.Notices {
		if n.Code == "overseer" {
			got = append(got, n.Reason+": "+n.Words)
		}
	}
	if len(got) != 2 || got[0] != "guidance: The overseer checked the run and sent guidance: list the folder first." || got[1] != "cannot_be_met: The file does not exist." {
		t.Errorf("the overseer's notices: %q", got)
	}
}
