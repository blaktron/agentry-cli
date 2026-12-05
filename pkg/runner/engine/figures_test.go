package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/internal/runreport"
	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
)

// usageMembers is a usage block as the envelope writes it, by member.
func usageMembers(t *testing.T, u receipt.Usage) map[string]string {
	t.Helper()
	raw, err := (&receipt.Envelope{Agentry: receipt.EnvelopeVersion, Status: "ok", Usage: u}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Usage map[string]json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k, v := range env.Usage {
		var b bytes.Buffer
		_ = json.Compact(&b, v)
		out[k] = b.String()
	}
	return out
}

// The figures the envelope gives of a run's tools, of its conversation's
// size and of the model server's cache.
var figureMembers = []string{"callsByTool", "toolErrors", "peakContextTokens", "cachedInputTokens", "cacheWriteInputTokens"}

func harnessCollector(t *testing.T, lines ...string) *eventCollector {
	t.Helper()
	ad, err := adapter.Get(adapter.AgentryHarnessAdapterName)
	if err != nil {
		t.Fatal(err)
	}
	c := &eventCollector{adapter: ad, events: io.Discard}
	c.consume(strings.NewReader(strings.Join(lines, "\n") + "\n"))
	return c
}

// A run on the runner's own harness: the envelope counts the calls of each
// tool and the results that were errors, and says how large the
// conversation got and how much of the input the server read from its
// cache and wrote to it.
func TestTheEnvelopeCountsARunsToolsItsLargestSizeAndItsCachedInput(t *testing.T) {
	c := harnessCollector(t,
		`{"v":2,"seq":1,"type":"ready","tools":["fetch","fs_read"]}`,
		`{"v":2,"seq":2,"type":"usage","usage":{"input":40,"cacheRead":0,"cacheWrite":900,"cacheReported":true,"output":30,"contextTokens":940,"contextLimit":200000}}`,
		`{"v":2,"seq":3,"type":"tool_call","callId":"c1","tool":"fs_read","arguments":{"path":"a"}}`,
		`{"v":2,"seq":4,"type":"tool_result","callId":"c1","tool":"fs_read","text":"hello","durationMs":3}`,
		`{"v":2,"seq":5,"type":"tool_call","callId":"c2","tool":"fetch","arguments":{"url":"https://example.com"}}`,
		`{"v":2,"seq":6,"type":"tool_result","callId":"c2","tool":"fetch","text":"refused","failed":true,"durationMs":40}`,
		`{"v":2,"seq":7,"type":"usage","usage":{"input":12,"cacheRead":940,"cacheWrite":60,"cacheReported":true,"output":9,"contextTokens":1012,"contextLimit":200000}}`,
		`{"v":2,"seq":8,"type":"tool_call","callId":"c3","tool":"fs_read","arguments":{"path":"b"}}`,
		`{"v":2,"seq":9,"type":"tool_result","callId":"c3","tool":"fs_read","text":"sea","durationMs":0}`,
		// The size after a summary is smaller, and is no request.
		`{"v":2,"seq":10,"type":"usage","usage":{"input":0,"cacheRead":0,"cacheWrite":0,"output":0,"contextTokens":300,"compacted":true}}`,
		`{"v":2,"seq":11,"type":"usage","usage":{"input":310,"cacheRead":0,"cacheWrite":0,"cacheReported":true,"output":5,"contextTokens":310}}`,
	)
	u := c.usage()
	if u.Turns != 3 || !reflect.DeepEqual(u.CallsByTool, map[string]int{"fs_read": 2, "fetch": 1}) {
		t.Errorf("turns %d, calls by tool %v", u.Turns, u.CallsByTool)
	}
	if u.ToolErrors == nil || *u.ToolErrors != 1 {
		t.Errorf("tool errors: %v", u.ToolErrors)
	}
	if u.PeakContextTokens != 1012 {
		t.Errorf("the conversation's largest size: %d", u.PeakContextTokens)
	}
	if u.InputTokens != 940+1012+310 || u.CachedInputTokens == nil || *u.CachedInputTokens != 940 || u.CacheWriteInputTokens != 960 {
		t.Errorf("input %d, of which cached %v and written to the cache %d", u.InputTokens, u.CachedInputTokens, u.CacheWriteInputTokens)
	}
	got := usageMembers(t, u)
	want := map[string]string{"callsByTool": `{"fetch":1,"fs_read":2}`, "toolErrors": "1", "peakContextTokens": "1012", "cachedInputTokens": "940", "cacheWriteInputTokens": "960"}
	for _, m := range figureMembers {
		if got[m] != want[m] {
			t.Errorf("usage.%s is written as %q, want %q", m, got[m], want[m])
		}
	}
}

// A figure the harness did not report is left out of the envelope: a zero
// there would read as a count. A count that was reported and is zero is
// written, since it says something: no result failed, nothing was read from
// the cache.
func TestAFigureTheHarnessDidNotReportIsLeftOutOfTheEnvelope(t *testing.T) {
	t.Run("a harness that reports tokens and calls with no name", func(t *testing.T) {
		c := &eventCollector{adapter: tokenAdapter{}, events: io.Discard}
		c.consume(strings.NewReader("in=10 out=5\ntool\nin=20 out=7\ntool\n"))
		u := c.usage()
		if u.Turns != 2 || u.InputTokens != 30 {
			t.Fatalf("usage %+v", u)
		}
		got := usageMembers(t, u)
		for _, m := range figureMembers {
			if v, ok := got[m]; ok {
				t.Errorf("usage.%s is written as %s, and the harness reported no such figure", m, v)
			}
		}
	})
	t.Run("a model server that says nothing of its cache", func(t *testing.T) {
		c := harnessCollector(t,
			`{"v":2,"seq":1,"type":"usage","usage":{"input":500,"cacheRead":0,"cacheWrite":0,"output":30,"contextTokens":500}}`,
			`{"v":2,"seq":2,"type":"usage","usage":{"input":900,"cacheRead":0,"cacheWrite":0,"output":9,"contextTokens":900}}`,
		)
		got := usageMembers(t, c.usage())
		for _, m := range []string{"cachedInputTokens", "cacheWriteInputTokens", "callsByTool", "toolErrors"} {
			if v, ok := got[m]; ok {
				t.Errorf("usage.%s is written as %s", m, v)
			}
		}
		if got["peakContextTokens"] != "900" || got["inputTokens"] != "1400" {
			t.Errorf("usage: %v", got)
		}
	})
	t.Run("counts that were reported and are zero", func(t *testing.T) {
		c := harnessCollector(t,
			`{"v":2,"seq":1,"type":"usage","usage":{"input":500,"cacheRead":0,"cacheWrite":0,"cacheReported":true,"output":30,"contextTokens":500}}`,
			`{"v":2,"seq":2,"type":"tool_call","callId":"c1","tool":"fs_read","arguments":{}}`,
			`{"v":2,"seq":3,"type":"tool_result","callId":"c1","tool":"fs_read","text":"ok"}`,
		)
		got := usageMembers(t, c.usage())
		if got["cachedInputTokens"] != "0" || got["toolErrors"] != "0" {
			t.Errorf("usage: %v", got)
		}
		if v, ok := got["cacheWriteInputTokens"]; ok {
			t.Errorf("usage.cacheWriteInputTokens is written as %s", v)
		}
	})
}

// A tool's name in the envelope is a tool's name and nothing else. The model
// writes it, so it can be any text: one that is not shaped like a name, one
// that holds a secret of the run and every name past a fixed number of them
// are counted together under one key.
func TestTheEnvelopeKeepsNoTextOfTheModelsAsAToolsName(t *testing.T) {
	// Built from pieces, so no file holds a value of a key's shape.
	held := strings.Join([]string{"sk", "live", "0123456789abcdef"}, "-")
	call := func(name string) string {
		line, _ := json.Marshal(map[string]any{"v": 2, "seq": 1, "type": "tool_call", "callId": "c", "tool": name, "arguments": map[string]any{}})
		return string(line)
	}
	lines := []string{call("fs_read"), call("please run: rm -rf /"), call("fs_read_" + held), call(held), call(strings.Repeat("a", 200)), call("server:tool/v1.2-x")}
	ad, err := adapter.Get(adapter.AgentryHarnessAdapterName)
	if err != nil {
		t.Fatal(err)
	}
	c := &eventCollector{adapter: ad, events: io.Discard, redact: newRedactor("", map[string]string{"KEY": held}, nil)}
	c.consume(strings.NewReader(strings.Join(lines, "\n") + "\n"))
	u := c.usage()
	if want := map[string]int{"fs_read": 1, "server:tool/v1.2-x": 1, receipt.OtherTools: 4}; !reflect.DeepEqual(u.CallsByTool, want) {
		t.Errorf("calls by tool %v, want %v", u.CallsByTool, want)
	}
	if raw, _ := json.Marshal(u); strings.Contains(string(raw), held) || strings.Contains(string(raw), "rm -rf") {
		t.Errorf("the usage block holds the model's text: %s", raw)
	}

	var many []string
	for i := range receipt.MaxToolNames + 40 {
		many = append(many, call(fmt.Sprintf("tool_%03d", i)))
	}
	many = append(many, call("tool_000"), call("tool_150"))
	c = &eventCollector{adapter: ad, events: io.Discard}
	c.consume(strings.NewReader(strings.Join(many, "\n") + "\n"))
	u = c.usage()
	if len(u.CallsByTool) != receipt.MaxToolNames+1 || u.CallsByTool["tool_000"] != 2 || u.CallsByTool[receipt.OtherTools] != 41 {
		t.Errorf("%d keys, tool_000 %d, other %d", len(u.CallsByTool), u.CallsByTool["tool_000"], u.CallsByTool[receipt.OtherTools])
	}
	total := 0
	for _, n := range u.CallsByTool {
		total += n
	}
	if total != u.Turns {
		t.Errorf("the calls by tool add up to %d of %d turns", total, u.Turns)
	}
}

// A harness that was started again reports its figures from nothing each
// time. The envelope's are the run's: the counts of every start added up,
// and the largest size any of them saw.
func TestAStartedAgainHarnesssFiguresAreTheRuns(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	two := 2
	base := receipt.Usage{Turns: 5, CallsByTool: map[string]int{"fs_read": 4, "grep": 1}, ToolErrors: &two, PeakContextTokens: 9000, CachedInputTokens: n(700), CacheWriteInputTokens: 50}
	c := harnessCollector(t,
		`{"v":2,"seq":1,"type":"usage","usage":{"input":40,"cacheRead":300,"cacheWrite":0,"cacheReported":true,"output":30,"contextTokens":340}}`,
		`{"v":2,"seq":2,"type":"tool_call","callId":"c1","tool":"fs_read","arguments":{}}`,
		`{"v":2,"seq":3,"type":"tool_result","callId":"c1","tool":"fs_read","text":"no","failed":true}`,
	)
	c.base = base
	u := c.usage()
	three := 3
	want := receipt.Usage{InputTokens: 340, OutputTokens: 30, Turns: 6, CallsByTool: map[string]int{"fs_read": 5, "grep": 1}, ToolErrors: &three,
		PeakContextTokens: 9000, CachedInputTokens: n(1000), CacheWriteInputTokens: 50}
	if !reflect.DeepEqual(u, want) {
		t.Errorf("usage %+v\nwant  %+v", u, want)
	}
	// What a driver is handed shares nothing with what goes on counting.
	u.CallsByTool["fs_read"] = 99
	*u.ToolErrors = 99
	if again := c.usage(); again.CallsByTool["fs_read"] != 5 || *again.ToolErrors != 3 || base.CallsByTool["fs_read"] != 4 || *base.ToolErrors != 2 {
		t.Errorf("a usage block handed out was changed, and the count with it: %+v, base %+v", again, base)
	}
	// An earlier start that reported a figure keeps it reported when a
	// later one reports nothing.
	quiet := &eventCollector{adapter: tokenAdapter{}, events: io.Discard, base: base}
	quiet.consume(strings.NewReader("in=1 out=1\n"))
	if u := quiet.usage(); u.ToolErrors == nil || *u.ToolErrors != 2 || u.CachedInputTokens == nil || *u.CachedInputTokens != 700 || u.PeakContextTokens != 9000 {
		t.Errorf("usage %+v", u)
	}
}

// What each harness's recorded run gives the envelope of these figures.
// Every harness names the tools it calls and says which results failed;
// only the runner's own harness says how large the conversation got.
func TestWhichFiguresEachHarnesssRecordedRunReports(t *testing.T) {
	for _, tc := range []struct{ harness, line, want string }{
		{adapter.AgentryHarnessAdapterName, "usage", `callsByTool={"fs_list":1,"fs_read":1,"write_report":1} toolErrors=0 peakContextTokens=10556`},
		{"docker-agent", "token_usage", `callsByTool={"fs_list":1,"fs_read":1,"write_report":1} toolErrors=0`},
		{"claude", "result", `callsByTool={"mcp__gateway__fs_list":1,"mcp__gateway__fs_read":1,"mcp__gateway__list_inputs":1,"mcp__gateway__write_report":1} toolErrors=0`},
		{"codex", "turn.completed", `callsByTool={"fs_list":1,"fs_read":3,"list_inputs":1,"list_mcp_resources":1,"write_report":2} toolErrors=2`},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			c, _ := recordedUsage(t, tc.harness, tc.line)
			got := usageMembers(t, c.usage())
			var have []string
			for _, m := range figureMembers {
				if v, ok := got[m]; ok {
					have = append(have, m+"="+v)
				}
			}
			if s := strings.Join(have, " "); s != tc.want {
				t.Errorf("the recorded run reports\n %s\nwant\n %s", s, tc.want)
			}
		})
	}
}

// The summary a conversation was replaced by is a member of the harness's
// event like any other: a secret's value in it is masked in the run's event
// receipt, and so in what is later shown of the run.
func TestASecretInASummaryIsMaskedInTheReceiptAndInWhatIsShownOfTheRun(t *testing.T) {
	const held = "sekret-value-1234"
	ad, err := adapter.Get(adapter.AgentryHarnessAdapterName)
	if err != nil {
		t.Fatal(err)
	}
	var events bytes.Buffer
	c := &eventCollector{adapter: ad, events: &events, redact: newRedactor("", map[string]string{"KEY": held}, nil)}
	c.consume(strings.NewReader(strings.Join([]string{
		`{"v":2,"seq":1,"type":"usage","usage":{"input":900,"output":30,"contextTokens":930,"contextLimit":1000}}`,
		`{"v":2,"seq":2,"type":"tool_call","callId":"c1","tool":"fs_read","arguments":{"path":"keys/` + held + `.txt"}}`,
		`{"v":2,"seq":3,"type":"tool_result","callId":"c1","tool":"fs_read","text":"key=` + held + `"}`,
		`{"v":2,"seq":4,"type":"usage","usage":{"input":940,"output":40,"contextTokens":980,"request":"summary"}}`,
		`{"v":2,"seq":5,"type":"usage","usage":{"input":0,"output":0,"contextTokens":120,"compacted":true}}`,
		`{"v":2,"seq":6,"type":"warning","code":"compaction","reason":"threshold","text":"The conversation was replaced by a summary of it.","summary":"The key the tool printed was ` + held + `."}`,
	}, "\n") + "\n"))
	if got := events.String(); strings.Contains(got, held) || !strings.Contains(got, `"summary":"The key the tool printed was [redacted]."`) {
		t.Fatalf("the event receipt: %s", got)
	}

	dir := t.TempDir()
	env := receipt.Envelope{
		Agentry: receipt.EnvelopeVersion, Status: "ok", RunID: "run-1", Ref: "example/agent@1.0.0", OutDir: dir,
		Harness: receipt.Harness{Adapter: adapter.AgentryHarnessAdapterName},
	}
	if err := env.Write(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "receipts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "receipts", "events.ndjson"), events.Bytes(), 0o600); err != nil {
		t.Fatal(err)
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
	traj, _, err := runreport.LoadTrajectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := json.Marshal(traj)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{"the report": text.String(), "the report as JSON": string(doc), "the transcript": report.Transcript(), "the export": string(exported)} {
		if strings.Contains(got, held) {
			t.Errorf("%s carries the secret: %s", name, got)
		}
	}
	if !strings.Contains(text.String(), "The key the tool printed was [redacted].") {
		t.Errorf("the report lost the masked summary:\n%s", text.String())
	}
	for _, want := range []string{`"message":"The key the tool printed was [redacted]."`, `"arguments":{"path":"keys/[redacted].txt"}`, `"content":"key=[redacted]"`} {
		if !strings.Contains(string(exported), want) {
			t.Errorf("the export has no %s: %s", want, exported)
		}
	}
}

// The model's reasoning is kept in the run's event receipt, masked like any
// other line, and is never the run's answer or part of its report's text.
func TestReasoningIsKeptMaskedInTheReceiptAndIsNeverTheAnswer(t *testing.T) {
	const held = "sekret-value-5678"
	ad, err := adapter.Get(adapter.AgentryHarnessAdapterName)
	if err != nil {
		t.Fatal(err)
	}
	var events bytes.Buffer
	c := &eventCollector{adapter: ad, events: &events, redact: newRedactor("", map[string]string{"KEY": held}, nil)}
	c.consume(strings.NewReader(strings.Join([]string{
		`{"v":2,"seq":1,"type":"reasoning","text":"The tool printed the key ` + held + `, so I will not repeat it."}`,
		`{"v":2,"seq":2,"type":"text","text":"Done."}`,
		`{"v":2,"seq":3,"type":"usage","usage":{"input":90,"output":30,"contextTokens":120,"contextLimit":1000}}`,
		`{"v":2,"seq":4,"type":"turn_end","reason":"answered","text":"Done."}`,
	}, "\n") + "\n"))
	got := events.String()
	if strings.Contains(got, held) || !strings.Contains(got, `"text":"The tool printed the key [redacted], so I will not repeat it."`) {
		t.Fatalf("the event receipt: %s", got)
	}
	if c.lastText != "Done." {
		t.Errorf("the answer is %q", c.lastText)
	}

	dir := t.TempDir()
	env := receipt.Envelope{
		Agentry: receipt.EnvelopeVersion, Status: "ok", RunID: "run-1", Ref: "example/agent@1.0.0", OutDir: dir,
		Harness: receipt.Harness{Adapter: adapter.AgentryHarnessAdapterName},
	}
	if err := env.Write(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "receipts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "receipts", "events.ndjson"), events.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := runreport.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	if err := report.Text(&text); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]string{"the report": text.String(), "the transcript": report.Transcript()} {
		if strings.Contains(s, "will not repeat it") || strings.Contains(s, held) {
			t.Errorf("%s holds the model's reasoning: %s", name, s)
		}
	}
	// The export is a record of the run for a viewer, so it carries the
	// reasoning as the receipt keeps it: masked.
	traj, _, err := runreport.LoadTrajectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := json.Marshal(traj)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(exported), held) || !strings.Contains(string(exported), `"reasoning_content":"The tool printed the key [redacted], so I will not repeat it."`) {
		t.Errorf("the export: %s", exported)
	}
}
