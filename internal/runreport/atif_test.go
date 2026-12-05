package runreport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// exported is a run's trajectory as the export writes it, and what it says
// the run's record did not hold.
func exported(t *testing.T, dir string) (doc []byte, gaps []Unavailable) {
	t.Helper()
	tr, gaps, err := LoadTrajectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	doc, err = json.MarshalIndent(tr, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(doc, '\n'), gaps
}

// atifSchema is the JSON Schema of the format, generated from the models
// that define it.
func atifSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "atif", "atif-v1.8.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	doc, err := jsonschema.UnmarshalJSON(f)
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("atif.json", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("atif.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// validATIF checks a trajectory against the format's schema and against the
// rules its models check beyond the schema: steps numbered in order from
// one, each result answering a call of its own step, and the fields only a
// reply has only on replies.
func validATIF(t *testing.T, doc []byte) {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	if err := atifSchema(t).Validate(v); err != nil {
		t.Errorf("the trajectory does not meet the format's schema: %v", err)
	}
	var tr Trajectory
	if err := json.Unmarshal(doc, &tr); err != nil {
		t.Fatal(err)
	}
	if tr.SchemaVersion != ATIFVersion {
		t.Errorf("schema_version %q", tr.SchemaVersion)
	}
	ids := map[string]bool{}
	for i, s := range tr.Steps {
		if s.StepID != i+1 {
			t.Errorf("step %d has the id %d", i+1, s.StepID)
		}
		if s.Source != SourceAgent && (s.ModelName != "" || s.ReasoningContent != "" || s.ToolCalls != nil || s.Metrics != nil) {
			t.Errorf("step %d, from %s, has a reply's fields: %+v", s.StepID, s.Source, s)
		}
		if s.Timestamp != "" {
			if _, err := time.Parse(time.RFC3339Nano, s.Timestamp); err != nil {
				t.Errorf("step %d: %v", s.StepID, err)
			}
		}
		calls := map[string]bool{}
		for _, c := range s.ToolCalls {
			if ids[c.ToolCallID] {
				t.Errorf("step %d: the call id %q is used twice", s.StepID, c.ToolCallID)
			}
			ids[c.ToolCallID], calls[c.ToolCallID] = true, true
		}
		if s.Observation == nil {
			continue
		}
		for _, r := range s.Observation.Results {
			if r.SourceCallID != "" && !calls[r.SourceCallID] {
				t.Errorf("step %d: a result answers %q, which is no call of the step", s.StepID, r.SourceCallID)
			}
		}
	}
	if tr.FinalMetrics == nil || tr.FinalMetrics.TotalSteps != len(tr.Steps) {
		t.Errorf("final_metrics %+v for %d steps", tr.FinalMetrics, len(tr.Steps))
	}
}

func gapsText(gaps []Unavailable) string {
	var b strings.Builder
	for _, g := range gaps {
		b.WriteString(g.What + ": " + g.Why + "\n")
	}
	return b.String()
}

// A run of the Agentry harness is written out whole: the task, each reply
// with its reasoning, calls, results, tokens and cost, and what the
// runtime did between them.
func TestARecordedRunOfTheAgentryHarnessIsExportedWhole(t *testing.T) {
	doc, gaps := exported(t, runFolder(t, "agentry-harness"))
	golden(t, filepath.Join("testdata", "agentry-harness", "trajectory.atif.json"), string(doc))
	validATIF(t, doc)
	if got := gapsText(gaps); got != "the tools' definitions: a run's record names the tools a reply called, not how each was described to the model\n" {
		t.Errorf("left out:\n%s", got)
	}
	for _, want := range []string{
		`"reasoning_content": "I will look at the folder first."`,
		`"request": "summary"`,
		`"notice": "loop_nudge"`,
		`"compaction": true`,
		`"function_name": "write_report"`,
	} {
		if !bytes.Contains(doc, []byte(want)) {
			t.Errorf("the trajectory has no %s", want)
		}
	}
}

// A run of a harness whose record is thinner is written out as far as its
// events go, and says what is missing.
func TestARecordedRunOfAnotherHarnessIsExportedAsFarAsItsEventsGo(t *testing.T) {
	doc, gaps := exported(t, runFolder(t, "docker-agent"))
	golden(t, filepath.Join("testdata", "docker-agent", "trajectory.atif.json"), string(doc))
	validATIF(t, doc)
	got := gapsText(gaps)
	for _, want := range []string{"the calls' arguments: ", "the model's reasoning: ", "when each request was sent: "} {
		if !strings.Contains(got, want) {
			t.Errorf("left out does not name %q:\n%s", want, got)
		}
	}
	if !bytes.Contains(doc, []byte(`"notes": "Not in the run's record, so not in this trajectory: `)) || !bytes.Contains(doc, []byte(`"arguments_recorded": false`)) {
		t.Errorf("the trajectory does not say what it lacks:\n%s", doc)
	}
}

// A session is written out from the session's own events: each turn of the
// person's is a step of theirs, and no task is put before them.
func TestASessionIsExportedFromItsTurns(t *testing.T) {
	dir := runFolder(t, "agentry-harness")
	asSession(t, dir)
	doc, _ := exported(t, dir)
	validATIF(t, doc)
	var tr Trajectory
	if err := json.Unmarshal(doc, &tr); err != nil {
		t.Fatal(err)
	}
	if s := tr.Steps[0]; s.Source != SourceUser || s.Message != "Read notes.txt and write a report of what it holds." || s.Timestamp != "2026-12-03T21:28:20.000000Z" {
		t.Errorf("the first step: %+v", s)
	}
	for _, s := range tr.Steps[1:] {
		if s.Source == SourceUser {
			t.Errorf("a second turn of the person's: %+v", s)
		}
	}

	other := runFolder(t, "docker-agent")
	edit(t, other, resultFile, func(s string) string {
		return strings.Replace(s, `"harness": {`, `"harness": {"mode": "interactive",`, 1)
	})
	edit(t, other, eventsFile, func(string) string {
		return strings.Join([]string{
			`{"kind":"user_turn","time":"2026-10-30T21:26:27Z","text":"please make the report"}`,
			`{"kind":"tool_call","time":"2026-10-30T21:26:28Z","text":"fs_read","raw":{"jsonrpc":"2.0","method":"session/update"}}`,
			`{"kind":"usage","time":"2026-10-30T21:26:29Z","inputTokens":9632,"outputTokens":76}`,
			`{"kind":"assistant_turn","time":"2026-10-30T21:26:30Z","text":"hello from the workspace"}`,
			`{"kind":"session_end","time":"2026-10-30T21:26:31Z","reason":"quit"}`,
		}, "\n") + "\n"
	})
	doc, gaps := exported(t, other)
	validATIF(t, doc)
	if !strings.Contains(gapsText(gaps), "the calls' results: a session of the harness docker-agent") {
		t.Errorf("left out:\n%s", gapsText(gaps))
	}
	if !bytes.Contains(doc, []byte(`"message": "hello from the workspace"`)) || !bytes.Contains(doc, []byte(`"function_name": "fs_read"`)) {
		t.Errorf("the session's reply or call is missing:\n%s", doc)
	}
}

// Two calls the events gave one id are two calls in the trajectory, each
// with an id of its own and each answered by its own result; a result that
// answers no call is kept and said to be so.
func TestCallsThatShareAnIdAreToldApart(t *testing.T) {
	dir := runFolder(t, "agentry-harness")
	edit(t, dir, eventsFile, func(string) string {
		return strings.Join([]string{
			`{"v":2,"seq":1,"type":"text","text":"Reading."}`,
			`{"v":2,"seq":2,"type":"usage","usage":{"input":10,"output":5,"costUsd":0.000123}}`,
			`{"v":2,"seq":3,"type":"tool_call","callId":"same","tool":"fs_read","arguments":{"path":"a"}}`,
			`{"v":2,"seq":4,"type":"tool_call","callId":"same","tool":"fs_read","arguments":"b"}`,
			`{"v":2,"seq":5,"type":"tool_result","callId":"same","tool":"fs_read","text":"A"}`,
			`{"v":2,"seq":6,"type":"tool_result","callId":"same","tool":"fs_read","text":"B","failed":true}`,
			`{"v":2,"seq":7,"type":"tool_result","callId":"other","tool":"fs_list","unchanged":true}`,
			`{"v":2,"seq":8,"type":"usage","usage":{"input":20,"output":5,"costUsd":0.000246}}`,
			`{"v":2,"seq":9,"type":"turn_end","reason":"answered"}`,
		}, "\n") + "\n"
	})
	doc, gaps := exported(t, dir)
	validATIF(t, doc)
	var tr Trajectory
	if err := json.Unmarshal(doc, &tr); err != nil {
		t.Fatal(err)
	}
	s := tr.Steps[1]
	var args bytes.Buffer
	if len(s.ToolCalls) == 2 {
		_ = json.Compact(&args, s.ToolCalls[1].Arguments)
	}
	if len(s.ToolCalls) != 2 || s.ToolCalls[0].ToolCallID != "same" || s.ToolCalls[1].ToolCallID != "call-2" || args.String() != `{"value":"b"}` {
		t.Fatalf("the calls: %+v", s.ToolCalls)
	}
	r := s.Observation.Results
	if len(r) != 3 || r[0].SourceCallID != "same" || *r[0].Content != "A" || r[1].SourceCallID != "call-2" || r[1].Extra["failed"] != true || r[2].SourceCallID != "" || r[2].Content != nil {
		t.Errorf("the results: %s", doc)
	}
	if s.Metrics.CostUSD == nil || *s.Metrics.CostUSD != 0.000123 || *tr.Steps[2].Metrics.CostUSD != 0.000123 || *tr.FinalMetrics.TotalCostUSD != 0.000246 {
		t.Errorf("the costs: %s", doc)
	}
	got := gapsText(gaps)
	if !strings.Contains(got, "the text of some results: 1 result was passed") || !strings.Contains(got, "which call some results answer: 1 result names no call") {
		t.Errorf("left out:\n%s", got)
	}
}

// A reply whose request failed and was sent again is in the trajectory
// once, as the reply that came back the second time.
func TestAReplyAskedForAgainIsExportedOnce(t *testing.T) {
	dir := runFolder(t, "agentry-harness")
	edit(t, dir, eventsFile, func(string) string {
		return strings.Join([]string{
			`{"v":2,"seq":1,"type":"reasoning","text":"first try"}`,
			`{"v":2,"seq":2,"type":"text","text":"Half a"}`,
			`{"v":2,"seq":3,"type":"warning","code":"retry","text":"The model's server failed; asking again."}`,
			`{"v":2,"seq":4,"type":"text","text":"The whole answer."}`,
			`{"v":2,"seq":5,"type":"usage","usage":{"input":10,"output":5}}`,
			`{"v":2,"seq":6,"type":"turn_end","reason":"answered"}`,
		}, "\n") + "\n"
	})
	doc, _ := exported(t, dir)
	validATIF(t, doc)
	if bytes.Contains(doc, []byte("first try")) || bytes.Contains(doc, []byte("Half a")) || !bytes.Contains(doc, []byte(`"message": "The whole answer."`)) {
		t.Errorf("%s", doc)
	}
}

// A reply whose calls are run one at a time has each result reported before
// its next call: the calls and their results are still that reply's, with
// its request's tokens.
func TestTheCallsOfOneReplyStayInItsStep(t *testing.T) {
	dir := runFolder(t, "agentry-harness")
	edit(t, dir, eventsFile, func(string) string {
		return strings.Join([]string{
			`{"v":2,"seq":1,"type":"reasoning","text":"List, then read."}`,
			`{"v":2,"seq":2,"type":"usage","usage":{"input":10,"output":5}}`,
			`{"v":2,"seq":3,"type":"tool_call","callId":"a","tool":"fs_list","arguments":{}}`,
			`{"v":2,"seq":4,"type":"tool_result","callId":"a","tool":"fs_list","text":"notes.txt"}`,
			`{"v":2,"seq":5,"type":"tool_call","callId":"b","tool":"fs_read","arguments":{"path":"notes.txt"}}`,
			`{"v":2,"seq":6,"type":"tool_result","callId":"b","tool":"fs_read","text":"hello"}`,
			`{"v":2,"seq":7,"type":"warning","code":"loop_nudge","text":"Try another way.","tool":"fs_read","count":3}`,
			`{"v":2,"seq":8,"type":"tool_call","callId":"c","tool":"fs_read","arguments":{"path":"x"}}`,
			`{"v":2,"seq":9,"type":"tool_result","callId":"c","tool":"fs_read","text":"x"}`,
			`{"v":2,"seq":10,"type":"text","text":"Done."}`,
			`{"v":2,"seq":11,"type":"usage","usage":{"input":20,"output":5}}`,
			`{"v":2,"seq":12,"type":"turn_end","reason":"answered"}`,
		}, "\n") + "\n"
	})
	doc, _ := exported(t, dir)
	validATIF(t, doc)
	var tr Trajectory
	if err := json.Unmarshal(doc, &tr); err != nil {
		t.Fatal(err)
	}
	var shape []string
	for _, s := range tr.Steps {
		calls := []string{}
		for _, c := range s.ToolCalls {
			calls = append(calls, c.FunctionName)
		}
		results := 0
		if s.Observation != nil {
			results = len(s.Observation.Results)
		}
		shape = append(shape, fmt.Sprintf("%s %v %d %v", s.Source, calls, results, s.Metrics != nil))
	}
	want := []string{"user [] 0 false", "agent [fs_list fs_read] 2 true", "system [] 0 false", "agent [fs_read] 1 false", "agent [] 0 true"}
	if strings.Join(shape, "\n") != strings.Join(want, "\n") {
		t.Errorf("the steps:\n%s\nwant:\n%s", strings.Join(shape, "\n"), strings.Join(want, "\n"))
	}
}
