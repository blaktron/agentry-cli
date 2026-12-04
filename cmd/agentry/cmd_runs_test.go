package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
)

// writeRun leaves a run's output folder under work/agentry-out: its envelope
// and the receipts' timing.
func writeRun(t *testing.T, work, rel string, env receipt.Envelope, meta string) {
	t.Helper()
	dir := filepath.Join(work, "agentry-out", rel)
	if err := os.MkdirAll(filepath.Join(dir, "receipts"), 0o755); err != nil {
		t.Fatal(err)
	}
	env.Agentry, env.OutDir = receipt.EnvelopeVersion, dir
	if err := env.Write(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "receipts", "meta.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
}

// outputDirWithRuns is a working folder whose agentry-out holds one finished
// and one failed run.
func outputDirWithRuns(t *testing.T) string {
	t.Helper()
	work := t.TempDir()
	t.Chdir(work)
	write := func(rel string, env receipt.Envelope, meta string) { writeRun(t, work, rel, env, meta) }
	write("acme-weekly-3f9a1c2e", receipt.Envelope{Status: "ok", RunID: "3f9a1c2e", Ref: "acme/weekly@1.0.0", Usage: receipt.Usage{WallMS: 72_000},
		Deliverables: &receipt.Deliverables{Files: []receipt.Deliverable{{Path: "reports/summary.md"}}}},
		`{"started":"2026-10-31T10:00:00Z","ended":"2026-10-31T10:01:12Z"}`)
	write("acme-weekly-7b2d0e11", receipt.Envelope{Status: "error", ExitCode: 13, RunID: "7b2d0e11", Ref: "acme/weekly@1.0.0", Error: "gateway did not start"},
		`{"started":"2026-10-31T12:00:00Z","ended":"2026-10-31T12:00:05Z"}`)
	return work
}

func TestRunsListsTheRunsNewestFirst(t *testing.T) {
	isolateEnv(t)
	work := outputDirWithRuns(t)
	stdout, _, err := runCLI(t, nil, "runs")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "STARTED") {
		t.Fatalf("listing:\n%s", stdout)
	}
	if !strings.Contains(lines[1], "gateway") || !strings.Contains(lines[1], "7b2d0e11") || !strings.Contains(lines[1], "5s") {
		t.Errorf("the newest run first, with its class and duration: %q", lines[1])
	}
	if !strings.Contains(lines[2], "ok") || !strings.Contains(lines[2], "1m12s") || !strings.Contains(lines[2], "acme/weekly@1.0.0") {
		t.Errorf("the finished run: %q", lines[2])
	}

	// Each column is the run's own: when it started (in local time), its
	// outcome, how long it took, its QuickAgent and its folder.
	started := func(h int) string {
		return time.Date(2026, 10, 31, h, 0, 0, 0, time.UTC).Local().Format("2006-01-02 15:04")
	}
	if got, want := strings.Fields(lines[0]), []string{"STARTED", "OUTCOME", "TOOK", "QUICKAGENT", "FOLDER"}; !slices.Equal(got, want) {
		t.Errorf("header = %q, want %q", got, want)
	}
	if got, want := strings.Join(strings.Fields(lines[1]), " "), started(12)+" gateway 5s acme/weekly@1.0.0 "+filepath.Join("agentry-out", "acme-weekly-7b2d0e11"); got != want {
		t.Errorf("the failed run = %q, want %q", got, want)
	}
	if got, want := strings.Join(strings.Fields(lines[2]), " "), started(10)+" ok 1m12s acme/weekly@1.0.0 "+filepath.Join("agentry-out", "acme-weekly-3f9a1c2e"); got != want {
		t.Errorf("the finished run = %q, want %q", got, want)
	}

	stdout, _, err = runCLI(t, nil, "--json", "runs")
	if err != nil {
		t.Fatal(err)
	}
	var out runsOutput
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, stdout)
	}
	if out.Dir != "agentry-out" || len(out.Runs) != 2 || out.Runs[0].ExitClass != "gateway" || !out.Runs[0].RetryLikelyHelps || out.Runs[0].ExitClassMeaning == "" {
		t.Errorf("runs --json: %+v", out)
	}
	if out.Runs[1].Deliverables[0] != "reports/summary.md" {
		t.Errorf("deliverables: %v", out.Runs[1].Deliverables)
	}

	// What a folder says of itself is cleaned for the terminal and for the
	// columns; a run that recorded no end has no duration to show.
	writeRun(t, work, "acme-backwards-dddd4444", receipt.Envelope{Status: "ok", RunID: "dddd4444", Ref: "acme/backwards@1.0.0"},
		`{"started":"2026-10-31T07:00:10Z","ended":"2026-10-31T07:00:00Z"}`)
	if runtime.GOOS != "windows" { // a folder name with control characters
		writeRun(t, work, "acme-odd\tfolder\x1b[31m-eeee5555", receipt.Envelope{Status: "ok", RunID: "eeee5555", Ref: "acme/odd@1.0.0"}, `{"started":"2026-10-31T06:00:00Z"}`)
	}
	writeRun(t, work, "acme-slow-bbbb2222", receipt.Envelope{Status: "ok", RunID: "bbbb2222", Ref: "acme/slow@1.0.0", Usage: receipt.Usage{WallMS: 90_000}},
		`{"started":"2026-10-31T08:00:00Z","ended":"2026-10-31T08:00:03Z"}`)
	writeRun(t, work, "acme-evil-aaaa1111", receipt.Envelope{Status: "ok", RunID: "aaaa1111", Ref: "acme/evil\x1b[31m\tred@1.0.0\nnext"},
		`{"started":"2026-10-31T09:00:00Z"}`)
	stdout, _, err = runCLI(t, nil, "runs")
	if err != nil {
		t.Fatal(err)
	}
	lines = strings.Split(strings.TrimSpace(stdout), "\n")
	wantLines := 5 + 1
	if runtime.GOOS != "windows" {
		wantLines++
	}
	if len(lines) != wantLines || strings.ContainsAny(stdout, "\x1b\t") {
		t.Fatalf("a hostile ref broke the listing:\n%q", stdout)
	}
	if got := strings.Fields(lines[3]); len(got) < 5 || got[0]+" "+got[1] != started(9) || got[2] != "ok" || got[3] != "-" || got[len(got)-1] != filepath.Join("agentry-out", "acme-evil-aaaa1111") {
		t.Errorf("the run that recorded no end = %q", got)
	}
	// The measured duration is the one shown, whatever the timestamps span.
	if got, want := strings.Join(strings.Fields(lines[4]), " "), started(8)+" ok 1m30s acme/slow@1.0.0 "+filepath.Join("agentry-out", "acme-slow-bbbb2222"); got != want {
		t.Errorf("the run with a measured duration = %q, want %q", got, want)
	}
	if got := strings.Fields(lines[5]); len(got) != 6 || got[3] != "-" || got[4] != "acme/backwards@1.0.0" {
		t.Errorf("a run that ended before it started = %q", got)
	}
	if runtime.GOOS != "windows" {
		if got := lines[6]; !strings.Contains(got, "acme-odd folder?[31m-eeee5555") {
			t.Errorf("a folder name with control characters = %q", got)
		}
	}
	if fields := strings.Fields(lines[3]); !strings.Contains(strings.Join(fields[4:len(fields)-1], " "), "red@1.0.0 next") || !strings.Contains(lines[3], "?[31m red@1.0.0 next ") {
		t.Errorf("the hostile ref = %q: its tab and line break are single spaces inside its own cell", lines[3])
	}
}

func TestRunsWithNoRunsSaysSo(t *testing.T) {
	isolateEnv(t)
	t.Chdir(t.TempDir())
	stdout, _, err := runCLI(t, nil, "runs")
	if err != nil || !strings.Contains(stdout, "no runs under agentry-out") {
		t.Fatalf("(%q, %v)", stdout, err)
	}
	stdout, _, err = runCLI(t, nil, "--json", "runs", "--dir", "elsewhere")
	if err != nil || !strings.Contains(stdout, `"runs":[]`) || !strings.Contains(stdout, `"dir":"elsewhere"`) {
		t.Fatalf("(%q, %v)", stdout, err)
	}
	stdout, _, err = runCLI(t, nil, "runs", "--dir", "elsewhere")
	if err != nil || stdout != "no runs under elsewhere\n" {
		t.Fatalf("(%q, %v)", stdout, err)
	}
	// A directory that cannot be read is no empty listing.
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = runCLI(t, nil, "runs", "--dir", file)
	wantClassified(t, err, engine.ExitCLI)
}

func TestOpenFindsTheRunAndHandsItToTheFileManager(t *testing.T) {
	isolateEnv(t)
	work := outputDirWithRuns(t)
	var opened string
	saved := openFolder
	openFolder = func(path string) error { opened = path; return nil }
	t.Cleanup(func() { openFolder = saved })

	stdout, _, err := runCLI(t, nil, "open", "3f9a")
	want := filepath.Join(work, "agentry-out", "acme-weekly-3f9a1c2e")
	if err != nil || strings.TrimSpace(stdout) != want || opened != want {
		t.Fatalf("open: (%q, %v), opened %q, want %q", stdout, err, opened, want)
	}

	opened = ""
	stdout, _, err = runCLI(t, nil, "open", "--print", "acme-weekly-7b2d0e11")
	if err != nil || !strings.HasSuffix(strings.TrimSpace(stdout), "acme-weekly-7b2d0e11") || opened != "" {
		t.Fatalf("open --print: (%q, %v), opened %q", stdout, err, opened)
	}

	_, _, err = runCLI(t, nil, "open", "nonesuch")
	wantClassified(t, err, engine.ExitUsage)
	if !strings.Contains(err.Error(), "agentry runs lists them") {
		t.Errorf("error = %v", err)
	}

	// A file manager that fails is named with the path and its own error.
	openFolder = func(string) error { return errors.New("no display") }
	_, _, err = runCLI(t, nil, "open", "7b2d0e11")
	wantClassified(t, err, engine.ExitCLI)
	if want := "open " + filepath.Join(work, "agentry-out", "acme-weekly-7b2d0e11") + ": no display"; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}

	openFolder = func(string) error { return &exec.Error{Name: "xdg-open", Err: exec.ErrNotFound} }
	stdout, _, err = runCLI(t, nil, "open", "7b2d0e11")
	wantClassified(t, err, engine.ExitCLI)
	if !strings.Contains(err.Error(), "no program to open a folder") || !strings.Contains(stdout, "acme-weekly-7b2d0e11") {
		t.Errorf("without a file manager the path is still printed: %q, %v", stdout, err)
	}
}

// recordedRunFolder is the recorded run of the Agentry harness that the
// report's own tests read. It is found from the test's own folder, so it is
// asked for before a test moves to another.
func recordedRunFolder(t *testing.T) string {
	t.Helper()
	return repoPath(t, "internal/runreport/testdata/agentry-harness")
}

// recordedRun copies the recorded run at src into work/agentry-out, as the
// run folder name.
func recordedRun(t *testing.T, src, work, name string) string {
	t.Helper()
	dir := filepath.Join(work, "agentry-out", name)
	for _, f := range []string{"result.json", "receipts/events.ndjson", "receipts/task.txt", "receipts/meta.json"} {
		b, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(f)))
		if err != nil {
			t.Fatal(err)
		}
		to := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRunsShowSaysWhatAFinishedRunDid(t *testing.T) {
	isolateEnv(t)
	src := recordedRunFolder(t)
	work := t.TempDir()
	t.Chdir(work)
	dir := recordedRun(t, src, work, "notes-report-4f2c9a1e")
	transcript := filepath.Join(dir, "receipts", "transcript.md")

	// By the start of its id, as text.
	stdout, _, err := runCLI(t, nil, "runs", "show", "4f2c9a1e")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Run 4f2c9a1e77b04d21  example/notes-report@1.0.0",
		"Model requests: 10 (1 for a summary)",
		"Tools: 7 calls, 1 failed",
		"Calls made again with the same arguments: 1",
		"5 of 9 replies carried reasoning.",
		"Summaries: 1",
		"Notices from the runtime: 2",
		"The model answered with no call left to run (answered).",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the report lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "Not available") || strings.Contains(stdout, "Transcript:") {
		t.Errorf("a run of the Agentry harness, with no transcript asked for:\n%s", stdout)
	}
	if _, err := os.Stat(transcript); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("showing a run wrote into its folder: %v", err)
	}

	// The same as one document, by the folder's path.
	stdout, _, err = runCLI(t, nil, "--json", "runs", "show", dir)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Agentry string `json:"agentry"`
		Run     struct {
			RunID   string `json:"runId"`
			Harness string `json:"harness"`
		} `json:"run"`
		Requests   []map[string]any `json:"requests"`
		Repeats    []map[string]any `json:"repeats"`
		Summaries  []map[string]any `json:"summaries"`
		Transcript string           `json:"transcript"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, stdout)
	}
	if doc.Agentry != "run-report/v1" || doc.Run.RunID != "4f2c9a1e77b04d21" || doc.Run.Harness != "agentry-harness" ||
		len(doc.Requests) != 10 || len(doc.Repeats) != 1 || len(doc.Summaries) != 1 || doc.Transcript != "" {
		t.Errorf("runs show --json: %+v", doc)
	}

	// --transcript writes the conversation beside the run's receipts, in
	// the form a session's has, and says where.
	stdout, _, err = runCLI(t, nil, "runs", "show", "notes-report-4f2c9a1e", "--transcript")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "Transcript: "+filepath.Join("agentry-out", "notes-report-4f2c9a1e", "receipts", "transcript.md")) {
		t.Errorf("where the transcript is:\n%s", stdout)
	}
	got, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(src, "transcript.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("the transcript written:\n%s", got)
	}
	stdout, _, err = runCLI(t, nil, "--json", "runs", "show", "4f2c9a1e", "--transcript")
	if err != nil || json.Unmarshal([]byte(stdout), &doc) != nil || !strings.HasSuffix(doc.Transcript, "transcript.md") {
		t.Errorf("runs show --json --transcript: %v\n%s", err, stdout)
	}
}

func TestRunsShowLeavesASessionsOwnTranscriptAsItIs(t *testing.T) {
	isolateEnv(t)
	src := recordedRunFolder(t)
	work := t.TempDir()
	t.Chdir(work)
	dir := recordedRun(t, src, work, "notes-report-4f2c9a1e")
	result := filepath.Join(dir, "result.json")
	b, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(result, []byte(strings.Replace(string(b), `"harness": {`, `"harness": {"mode": "interactive",`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(dir, "receipts", "transcript.md")
	const own = "# Transcript: the session's own\n"
	if err := os.WriteFile(transcript, []byte(own), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := runCLI(t, nil, "runs", "show", "4f2c9a1e", "--transcript")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(transcript); string(got) != own || !strings.Contains(stdout, "Transcript: ") {
		t.Errorf("a session's transcript after runs show --transcript: %q\n%s", got, stdout)
	}
}

// A run folder can come from someone else. Its transcript is written inside
// it or not at all, and its name cannot draw a line of its own.
func TestRunsShowWritesNoTranscriptThroughALinkAndPrintsAFoldersNameOnOneLine(t *testing.T) {
	isolateEnv(t)
	src := recordedRunFolder(t)
	work := t.TempDir()
	t.Chdir(work)
	dir := recordedRun(t, src, work, "notes-report-4f2c9a1e")
	const kept = "a file outside the run folder\n"
	for _, target := range []string{filepath.Join(work, "outside.txt"), filepath.Join(dir, "result.json")} {
		before := kept
		if b, err := os.ReadFile(target); err == nil {
			before = string(b)
		} else if err := os.WriteFile(target, []byte(kept), 0o644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "receipts", "transcript.md")
		_ = os.Remove(link)
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("no symbolic links here: %v", err)
		}
		_, _, err := runCLI(t, nil, "runs", "show", "4f2c9a1e", "--transcript")
		if exitCode(err) != engine.ExitCLI || !strings.Contains(err.Error(), "write the transcript") {
			t.Errorf("a transcript that is a link to %s: %v", target, err)
		}
		if got, _ := os.ReadFile(target); string(got) != before {
			t.Errorf("%s was written through the link: %q", target, got)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}

	// The receipts folder itself a link out of the run folder.
	away := filepath.Join(work, "elsewhere")
	if err := os.Rename(filepath.Join(dir, "receipts"), away); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(away, filepath.Join(dir, "receipts")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, nil, "runs", "show", "4f2c9a1e", "--transcript"); exitCode(err) != engine.ExitCLI {
		t.Errorf("receipts that are a link out of the folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(away, "transcript.md")); err == nil {
		t.Error("a transcript was written outside the run folder")
	}

	named := recordedRun(t, src, work, "notes\nFORGED-5a5a5a5a")
	stdout, _, err := runCLI(t, nil, "runs", "show", named, "--transcript")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout, "\nFORGED") || !strings.Contains(stdout, "Transcript: ") {
		t.Errorf("a folder's name drew a line of its own:\n%s", stdout)
	}
	if err := os.Remove(filepath.Join(named, "result.json")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, nil, "runs", "show", named); err == nil || strings.Contains(err.Error(), "\n") {
		t.Errorf("an unfinished run whose folder's name has a line break: %q", err)
	}
}

func TestRunsShowSaysWhatIsWrongWithARunItCannotShow(t *testing.T) {
	isolateEnv(t)
	src := recordedRunFolder(t)
	work := t.TempDir()
	t.Chdir(work)
	recordedRun(t, src, work, "notes-report-4f2c9a1e")

	// A run id that names no run.
	_, _, err := runCLI(t, nil, "runs", "show", "0000aaaa")
	if exitCode(err) != engine.ExitUsage || !strings.Contains(err.Error(), `no run "0000aaaa"`) || !strings.Contains(err.Error(), "agentry runs lists them") {
		t.Errorf("an unknown run: %v", err)
	}

	// A run that is still working has its receipts and no result.
	if err := os.MkdirAll(filepath.Join(work, "agentry-out", "weekly-3f9a1c2e", "receipts"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err = runCLI(t, nil, "runs", "show", "weekly-3f9a1c2e")
	if exitCode(err) != engine.ExitUsage || !strings.Contains(err.Error(), "still working") {
		t.Errorf("a run that is still working: %v", err)
	}

	// A finished run whose events are gone.
	if err := os.Remove(filepath.Join(work, "agentry-out", "notes-report-4f2c9a1e", "receipts", "events.ndjson")); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := runCLI(t, nil, "runs", "show", "4f2c9a1e")
	if exitCode(err) != engine.ExitCLI || !strings.Contains(err.Error(), "receipts/events.ndjson") || stdout != "" {
		t.Errorf("a run with no events: %v\n%s", err, stdout)
	}

	if _, _, err := runCLI(t, nil, "runs", "show"); err == nil {
		t.Error("runs show with no run named was taken")
	}
}
