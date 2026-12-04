package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the expected table")

// The test binary stands in for agentry when it is started as the bench
// starts agentry: with setup, run or --version as its first argument.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "setup", "run", "--version":
			os.Exit(fakeAgentry(os.Args[1:]))
		}
	}
	os.Exit(m.Run())
}

// What the tests name as the model server. Neither may be in anything the
// bench writes to its output folder.
const (
	fakeAddress = "http://10.20.30.40:8000/v1"
	fakeHost    = "10.20.30.40:8000"
	fakeKey     = "sk-fake-key-0123456789"
)

// fakeAgentry is an agentry that makes no run. Its setup writes a policy
// that names the model and its server. Its run copies the folder its
// --file names to its --out, as the run's output, prints that folder's
// result, and writes the server's address and the key it was given where a
// real run's logs hold them. A model named unpriced reports tokens and no
// cost, one named priced reports two cents a run, and one named silent
// ends with no result.
func fakeAgentry(args []string) int {
	value := func(flag string) string {
		for i, a := range args {
			if a == flag && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	home := os.Getenv("AGENTRY_RUNNER_HOME")
	switch args[0] {
	case "--version":
		fmt.Println("agentry version 0.0.0-fake")
		return 0
	case "setup":
		policy := fmt.Sprintf("model:\n  provider: %s\n  name: %s\n  baseUrl: %s\n  apiKey: $%s\n",
			value("--provider"), value("--model"), value("--base-url"), value("--api-key-env"))
		if err := os.WriteFile(value("--policy"), []byte(policy), 0o600); err != nil {
			return 1
		}
		fmt.Println("the policy names the model server at", value("--base-url"))
		return 0
	}
	log, _ := os.OpenFile(filepath.Join(home, "runs.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	say(log, "%s\n", strings.Join(args, " "))
	_ = log.Close()

	policy, _ := os.ReadFile(value("--policy"))
	if strings.Contains(string(policy), "name: silent") {
		return 70
	}
	out, kept := value("--out"), value("--file")
	if task, err := os.ReadFile(value("--input")); err == nil && strings.Contains(string(task), "poorly on "+value("--adapter")) {
		kept = filepath.Join(filepath.Dir(kept), "bad")
	}
	if err := os.CopyFS(out, os.DirFS(kept)); err != nil {
		say(os.Stderr, "%v\n", err)
		return 1
	}
	_ = os.MkdirAll(filepath.Join(out, "receipts"), 0o700)
	leak := fmt.Sprintf("CONNECT %s with the key %s\n", fakeHost, os.Getenv("HARNESS_BENCH_KEY"))
	_ = os.WriteFile(filepath.Join(out, "receipts", "proxy.log"), []byte(leak), 0o600)
	say(os.Stderr, "%s", leak)

	raw, _ := os.ReadFile(filepath.Join(out, "result.json"))
	var result map[string]any
	_ = json.Unmarshal(raw, &result)
	usage, _ := result["usage"].(map[string]any)
	switch {
	case strings.Contains(string(policy), "name: priced"):
		usage["costUsd"] = 0.02
	case strings.Contains(string(policy), "name: unpriced"):
		usage["costUsd"] = 0
	}
	result["policy"] = map[string]any{"baseUrl": fakeAddress}
	raw, _ = json.Marshal(result)
	_ = os.WriteFile(filepath.Join(out, "result.json"), raw, 0o600)
	fmt.Println(string(raw))
	code, _ := result["exitCode"].(float64)
	return int(code)
}

// rig is a bench set up on the fake agentry in a folder of its own.
type rig struct {
	t         *testing.T
	out, work string
	tasks     string
	env       []string
}

func newRig(t *testing.T, env ...string) *rig {
	t.Helper()
	dir := t.TempDir()
	r := &rig{t: t, out: filepath.Join(dir, "out"), work: filepath.Join(dir, "work"), tasks: filepath.Join(dir, "tasks")}
	if err := os.MkdirAll(r.tasks, 0o700); err != nil {
		t.Fatal(err)
	}
	good, err := filepath.Abs("testdata/good")
	if err != nil {
		t.Fatal(err)
	}
	// One task every harness finishes, and one docker-agent does not.
	for name, text := range map[string]string{
		"advisories": "Audit every lockfile.",
		"licenses":   "Audit the licences. (The stand-in does this poorly on docker-agent.)",
	} {
		task := fmt.Sprintf(`{"name":%q,"run":["--local","{dir}/agent","--file",%q],"task":%q,
			"grade":{"names":[{"label":"direct dependencies","names":["marked","mongodb","ms"],"atLeast":3}]}}`, name, good, text)
		if err := os.WriteFile(filepath.Join(r.tasks, name+".json"), []byte(task), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "AGENTRY_CONFIG_DIR=/the/persons/own", "SOMETHING_ELSE=x"}, env...)
	return r
}

// own is the environment of a model on a server of the person's own.
var own = []string{"HARNESS_BENCH_MODEL=local-test", "HARNESS_BENCH_BASE_URL=" + fakeAddress, "HARNESS_BENCH_KEY=" + fakeKey}

func (r *rig) bench(args ...string) (code int, stdout, stderr string) {
	r.t.Helper()
	var o, e bytes.Buffer
	code = command(context.Background(), args, &o, &e, r.env)
	return code, o.String(), e.String()
}

func (r *rig) run(extra ...string) (int, string) {
	r.t.Helper()
	args := append([]string{"run", "-tasks", r.tasks, "-out", r.out, "-work", r.work, "-agentry", os.Args[0]}, extra...)
	code, _, stderr := r.bench(args...)
	return code, stderr
}

func (r *rig) rows() []Row {
	r.t.Helper()
	rows, err := readRows(r.out)
	if err != nil {
		r.t.Fatal(err)
	}
	return rows
}

// started is the runs the fake agentry was asked for, each as its
// arguments.
func (r *rig) started() []string {
	var out []string
	logs, _ := filepath.Glob(filepath.Join(r.work, "home-*", "runs.log"))
	for _, l := range logs {
		raw, _ := os.ReadFile(l)
		out = append(out, strings.Split(strings.TrimSpace(string(raw)), "\n")...)
	}
	return out
}

// holding is the files under dir that hold s.
func holding(t *testing.T, dir, s string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err == nil && bytes.Contains(raw, []byte(s)) {
			found = append(found, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestARunKeepsARowForEveryTrialAndNeitherTheServersAddressNorItsKey(t *testing.T) {
	r := newRig(t, own...)
	code, stderr := r.run("-trials", "2")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	rows := r.rows()
	if len(rows) != 8 {
		t.Fatalf("%d rows, want 2 tasks on 2 harnesses 2 times", len(rows))
	}
	for _, row := range rows {
		want := row.Task != "licenses" || row.Harness != "docker-agent"
		if row.Finished != want {
			t.Errorf("%s on %s, trial %d: finished %v, checks %+v", row.Task, row.Harness, row.Trial, row.Finished, row.Checks)
		}
		if row.Set != "1" || row.Model != "local-test" || row.CLI != "agentry version 0.0.0-fake" {
			t.Errorf("row %+v", row)
		}
		if !row.Finished {
			continue
		}
		if row.WallMS != 241000 || row.ToolCalls != 2 || row.InputTokens != 48000 || row.OutputTokens != 2100 ||
			row.CachedInputTokens == nil || *row.CachedInputTokens != 36000 || row.Requests == nil || *row.Requests != 3 {
			t.Errorf("a finished run's figures: %+v", row)
		}
	}

	// The fake wrote both where a run's own files hold them, and the bench
	// carried neither into its output folder or what it printed.
	for _, secret := range []string{fakeAddress, fakeHost, fakeKey} {
		if len(holding(t, r.work, secret)) == 0 {
			t.Errorf("the work folder does not hold %q, so this test proves nothing", secret)
		}
		if found := holding(t, r.out, secret); len(found) > 0 {
			t.Errorf("%q is in the output folder: %v", secret, found)
		}
		if strings.Contains(stderr, secret) {
			t.Errorf("%q was printed: %s", secret, stderr)
		}
	}
	code, table, stderr := r.bench("report", "-out", r.out)
	if code != 0 || strings.Contains(table, fakeHost) || strings.Contains(table, fakeKey) {
		t.Errorf("report: exit %d, %s%s", code, table, stderr)
	}

	// Each harness ran in a home of its own, on the policy made for it,
	// with nothing of the person's own settings.
	for _, line := range r.started() {
		for _, want := range []string{"--yes", "--output-format json", "--input ", "--out "} {
			if !strings.Contains(line, want) {
				t.Errorf("a run was started without %s: %s", want, line)
			}
		}
		if strings.Contains(line, "--max-cost") {
			t.Errorf("a run on a server of one's own was given a cost limit: %s", line)
		}
	}
	for _, h := range []string{"agentry-harness", "docker-agent"} {
		raw, err := os.ReadFile(filepath.Join(r.work, "home-"+h, "runs.log"))
		if err != nil || strings.Count(string(raw), "--adapter "+h) != 4 || strings.Count(string(raw), filepath.Join("home-"+h, "policy.yaml")) != 4 {
			t.Errorf("%s: %v\n%s", h, err, raw)
		}
	}
}

func TestARunGoesOnFromTheRowsItHas(t *testing.T) {
	r := newRig(t, own...)
	if code, stderr := r.run("-trials", "1"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if code, stderr := r.run("-trials", "2"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if n := len(r.started()); n != 8 {
		t.Errorf("%d runs were started for 8 trials", n)
	}
	// A second set is the same runs again, under its own name.
	if code, stderr := r.run("-trials", "2", "-set", "2"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	sets := map[string]int{}
	for _, row := range r.rows() {
		sets[row.Set]++
	}
	if sets["1"] != 8 || sets["2"] != 8 {
		t.Errorf("rows by set: %v", sets)
	}
}

func TestTasksAreTakenFromEveryPathNamed(t *testing.T) {
	r := newRig(t, own...)
	apart := filepath.Join(t.TempDir(), "more")
	if err := os.MkdirAll(apart, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(r.tasks, "licenses.json"), filepath.Join(apart, "licenses.json")); err != nil {
		t.Fatal(err)
	}
	r.tasks += "," + filepath.Join(apart, "licenses.json")
	if code, stderr := r.run("-trials", "1", "-harness", "agentry-harness"); code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	var tasks []string
	for _, row := range r.rows() {
		tasks = append(tasks, row.Task)
	}
	if got := strings.Join(tasks, " "); got != "advisories licenses" {
		t.Errorf("the rows are of %q, want a task from the folder and the one from the file", got)
	}
}

func TestAHostedModelIsNotRunWithoutACeiling(t *testing.T) {
	for name, env := range map[string][]string{
		"a provider's own model":              {"HARNESS_BENCH_PROVIDER=anthropic", "HARNESS_BENCH_MODEL=priced", "HARNESS_BENCH_KEY=" + fakeKey},
		"a custom server at a public address": {"HARNESS_BENCH_MODEL=priced", "HARNESS_BENCH_BASE_URL=https://models.example.com/v1"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, env...)
			code, stderr := r.run("-trials", "1")
			if code != 1 || !strings.Contains(stderr, "-ceiling-usd") {
				t.Errorf("exit %d: %s", code, stderr)
			}
			if _, err := os.Stat(r.work); err == nil || len(r.started()) != 0 {
				t.Errorf("something was run: %v", r.started())
			}
		})
	}
}

func TestTheRunsStopAtTheCeiling(t *testing.T) {
	r := newRig(t, "HARNESS_BENCH_PROVIDER=anthropic", "HARNESS_BENCH_MODEL=priced", "HARNESS_BENCH_KEY="+fakeKey)
	// Two cents a run: the third run takes the spend past five cents.
	code, stderr := r.run("-trials", "2", "-ceiling-usd", "0.05")
	if code != 3 || !strings.Contains(stderr, "5 run(s) were not started") {
		t.Errorf("exit %d: %s", code, stderr)
	}
	started := r.started()
	if len(started) != 3 || len(r.rows()) != 3 {
		t.Fatalf("%d runs started, %d rows", len(started), len(r.rows()))
	}
	// Each run may spend only what is left.
	var limits []string
	for _, row := range r.rows() {
		dir := filepath.Join(r.work, "home-"+row.Harness, "runs.log")
		raw, _ := os.ReadFile(dir)
		for _, line := range strings.Split(string(raw), "\n") {
			if _, after, ok := strings.Cut(line, "--max-cost "); ok && strings.Contains(line, filepath.Join(row.Task, row.Harness)) {
				limits = append(limits, strings.Fields(after)[0])
			}
		}
	}
	if got := strings.Join(limits, " "); got != "0.0500 0.0300 0.0100" {
		t.Errorf("the runs' cost limits: %s", got)
	}
}

func TestTheCeilingCoversEveryRowTheOutputFolderHolds(t *testing.T) {
	r := newRig(t, "HARNESS_BENCH_PROVIDER=anthropic", "HARNESS_BENCH_MODEL=priced", "HARNESS_BENCH_KEY="+fakeKey)
	if code, stderr := r.run("-trials", "1", "-ceiling-usd", "0.05"); code != 3 || len(r.rows()) != 3 {
		t.Fatalf("exit %d, %d rows: %s", code, len(r.rows()), stderr)
	}
	// The same ceiling again starts nothing: the rows kept have spent it.
	if code, stderr := r.run("-trials", "1", "-ceiling-usd", "0.05"); code != 3 || len(r.started()) != 3 {
		t.Errorf("exit %d after %d runs in all: %s", code, len(r.started()), stderr)
	}
	// A cent more is one more run, with what is left as its limit, and
	// never a limit that rounds to none.
	if code, stderr := r.run("-trials", "1", "-ceiling-usd", "0.07"); code != 0 || len(r.started()) != 4 {
		t.Fatalf("exit %d after %d runs in all: %s", code, len(r.started()), stderr)
	}
	for _, line := range r.started() {
		if strings.Contains(line, "--max-cost 0.0000") {
			t.Errorf("a run was started with no cost limit: %s", line)
		}
	}
}

func TestACeilingThatIsNoAmountIsRefused(t *testing.T) {
	for _, ceiling := range []string{"NaN", "+Inf", "-1", "a lot", "0x"} {
		r := newRig(t, "HARNESS_BENCH_PROVIDER=anthropic", "HARNESS_BENCH_MODEL=priced", "HARNESS_BENCH_KEY="+fakeKey)
		if code, stderr := r.run("-trials", "1", "-ceiling-usd", ceiling); code != 2 || len(r.started()) != 0 {
			t.Errorf("-ceiling-usd %s: exit %d, %d run(s): %s", ceiling, code, len(r.started()), stderr)
		}
	}
	// A ceiling of nothing starts nothing.
	r := newRig(t, "HARNESS_BENCH_PROVIDER=anthropic", "HARNESS_BENCH_MODEL=priced", "HARNESS_BENCH_KEY="+fakeKey)
	if code, stderr := r.run("-trials", "1", "-ceiling-usd", "0"); code != 3 || len(r.started()) != 0 {
		t.Errorf("-ceiling-usd 0: exit %d, %d run(s): %s", code, len(r.started()), stderr)
	}
	// What is left of a ceiling is never passed on as a limit of zero,
	// which agentry run takes as none.
	if got := strconv.FormatFloat(max(0.00004, leastLimit), 'f', 4, 64); got != "0.0001" {
		t.Errorf("the least limit is passed as %s", got)
	}
}

func TestAHostedRunWhoseCostIsNotKnownEndsTheRuns(t *testing.T) {
	r := newRig(t, "HARNESS_BENCH_PROVIDER=anthropic", "HARNESS_BENCH_MODEL=unpriced", "HARNESS_BENCH_KEY="+fakeKey)
	code, stderr := r.run("-trials", "2", "-ceiling-usd", "1")
	if code != 1 || !strings.Contains(stderr, "reported tokens and no cost") || len(r.started()) != 1 {
		t.Errorf("exit %d after %d run(s): %s", code, len(r.started()), stderr)
	}
	// A run that ends with no result at all has a cost no one knows.
	r = newRig(t, "HARNESS_BENCH_PROVIDER=anthropic", "HARNESS_BENCH_MODEL=silent", "HARNESS_BENCH_KEY="+fakeKey)
	code, stderr = r.run("-trials", "2", "-ceiling-usd", "1")
	if code != 1 || !strings.Contains(stderr, "ended with no result") || len(r.started()) != 1 || len(r.rows()) != 1 || r.rows()[0].Finished {
		t.Errorf("exit %d after %d run(s), rows %+v: %s", code, len(r.started()), r.rows(), stderr)
	}
}

func TestWhatTheModelIsReadFrom(t *testing.T) {
	env := func(kv ...string) func(string) string {
		return func(key string) string {
			for i := 0; i+1 < len(kv); i += 2 {
				if kv[i] == key {
					return kv[i+1]
				}
			}
			return ""
		}
	}
	m, err := modelFromEnv(env(envModel, "qwen", envBaseURL, "http://192.168.1.20:8000/v1", envKeyEnv, "MY_KEY", "MY_KEY", "abc", envWindow, "65536"))
	if err != nil || m.provider != "custom" || m.keyEnv != "MY_KEY" || m.key != "abc" || m.window != 65536 || m.hosted() {
		t.Errorf("%+v, %v", m, err)
	}
	for _, bad := range [][]string{
		{envBaseURL, "http://192.168.1.20:8000/v1"},                           // no model
		{envModel, "qwen"},                                                    // a custom model with no server
		{envModel, "qwen", envBaseURL, "192.168.1.20:8000"},                   // no address
		{envModel, "qwen", envBaseURL, "http://someone:secret@192.168.1.20/"}, // a key in the address
		{envModel, "qwen", envBaseURL, "http://192.168.1.20/", envWindow, "large"},
	} {
		if _, err := modelFromEnv(env(bad...)); err == nil {
			t.Errorf("%v was taken", bad)
		}
	}
	hosted := map[string]bool{
		"http://127.0.0.1:8000/v1":         false,
		"http://localhost:1234/v1":         false,
		"http://[::1]:8000/v1":             false,
		"http://192.168.1.20:8000/v1":      false,
		"http://10.0.0.5/v1":               false,
		"http://100.101.102.103:8000/v1":   false,
		"http://studio:8000/v1":            false,
		"http://studio.local:8000/v1":      false,
		"http://studio.tail1234.ts.net/v1": false,
		"http://8.8.8.8/v1":                true,
		"https://api.example.com/v1":       true,
		"https://internal.example.com/v1":  true,
	}
	for address, want := range hosted {
		if got := (model{provider: "custom", baseURL: address}).hosted(); got != want {
			t.Errorf("%s: hosted %v, want %v", address, got, want)
		}
	}
	if !(model{provider: "openai", baseURL: "http://127.0.0.1:8000/v1"}).hosted() {
		t.Error("a provider other than custom was taken for a server of one's own")
	}
}

func TestARowThatHoldsTheServersAddressIsNotWritten(t *testing.T) {
	out := t.TempDir()
	m := model{baseURL: fakeAddress, key: fakeKey}
	for _, held := range []string{fakeAddress, fakeHost, "10.20.30.40", fakeKey} {
		row := Row{Set: "1", Task: "advisories", Harness: "agentry-harness", Trial: 1, Checks: []Check{{Name: "report", Detail: "see " + held}}}
		if err := appendRow(out, row, m.secrets()); err == nil {
			t.Errorf("a row that holds %q was written", held)
		}
	}
	if rows, _ := readRows(out); len(rows) != 0 {
		t.Errorf("rows: %+v", rows)
	}
}

func TestTheGraderOnAKeptGoodResultAndAKeptBadOne(t *testing.T) {
	task, err := loadTask("testdata/tasks/advisories.json")
	if err != nil {
		t.Fatal(err)
	}
	failed := func(dir string) (bool, string) {
		var env envelope
		raw, err := os.ReadFile(filepath.Join(dir, "result.json"))
		if err != nil || json.Unmarshal(raw, &env) != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		finished, checks := task.Grade.grade(dir, env.ExitCode, env)
		var names []string
		for _, c := range checks {
			if !c.Pass {
				names = append(names, c.Name)
			}
		}
		if len(checks) != 7 {
			t.Errorf("%s: %d checks, want 7: %+v", dir, len(checks), checks)
		}
		return finished, strings.Join(names, "; ")
	}
	if finished, not := failed("testdata/good"); !finished || not != "" {
		t.Errorf("the good result: finished %v, failed %s", finished, not)
	}
	// The bad result ended well and wrote a report, and fails on what the
	// report holds.
	finished, not := failed("testdata/bad")
	if want := `file reports/*.pdf; names vulnerable packages; names direct dependencies; pattern (?i)\bcritical\b; checklist`; finished || not != want {
		t.Errorf("the bad result: finished %v, failed %s", finished, not)
	}
	// A full report from a run that was stopped is not a finished task.
	if finished, not := failed("testdata/unfinished"); finished || not != "exit" {
		t.Errorf("the stopped run's result: finished %v, failed %s", finished, not)
	}

	// The same folder gives the same grade.
	var first string
	for i := 0; i < 3; i++ {
		_, checks := task.Grade.grade("testdata/good", 0, envelope{})
		raw, _ := json.Marshal(checks)
		if i == 0 {
			first = string(raw)
		} else if string(raw) != first {
			t.Errorf("grade %d differs: %s", i+1, raw)
		}
	}

	// The command prints each check and exits by the grade.
	r := &rig{t: t}
	if code, out, _ := r.bench("grade", "testdata/tasks/advisories.json", "testdata/good"); code != 0 || !strings.HasSuffix(out, "\nfinished\n") {
		t.Errorf("grade of the good result: exit %d\n%s", code, out)
	}
	if code, out, _ := r.bench("grade", "testdata/tasks/advisories.json", "testdata/bad"); code != 1 || !strings.Contains(out, "FAIL names direct dependencies  1 of 3 named, at least 3 asked; not named: marked, ms") {
		t.Errorf("grade of the bad result: exit %d\n%s", code, out)
	}
}

// Every task kept in tasks/ has a result that finishes it and one that does
// not, and its grader tells them apart by the checks named here.
func TestEachKeptTaskGradesItsKeptGoodAndBadResult(t *testing.T) {
	failing := map[string]string{
		"applicability-check": `file reports/applicability.json; names advisories of marked 0.3.5; pattern server\.js:\d+; pattern memos\.html:\d+`,
		"reachability-audit":  `file reports/*.pdf; names vulnerable direct dependencies; names vulnerable packages; pattern c5cb68a; pattern [\w/.-]+\.(?:js|json|html|yml):\d+; pattern (?i)\b(?:reachable|not-used)\b`,
	}
	tasks, err := loadTasks([]string{"tasks"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != len(failing) {
		t.Errorf("tasks/ holds %d tasks and %d have kept results named here", len(tasks), len(failing))
	}
	for _, task := range tasks {
		grade := func(kind string) (bool, string) {
			dir := filepath.Join("testdata/kept", task.Name, kind)
			var env envelope
			raw, err := os.ReadFile(filepath.Join(dir, "result.json"))
			if err != nil || json.Unmarshal(raw, &env) != nil {
				t.Fatalf("%s: %v", dir, err)
			}
			finished, checks := task.Grade.grade(dir, env.ExitCode, env)
			var names []string
			for _, c := range checks {
				if !c.Pass {
					names = append(names, c.Name)
				}
			}
			return finished, strings.Join(names, "; ")
		}
		if finished, not := grade("good"); !finished {
			t.Errorf("%s: the good result is not finished: %s", task.Name, not)
		}
		// The bad result ended well and left a report: it fails on what
		// the report holds.
		if finished, not := grade("bad"); finished || not != failing[task.Name] {
			t.Errorf("%s: the bad result: finished %v, failed %s", task.Name, finished, not)
		}
	}
}

func TestAReportOutsideTheOutputFolderIsNotRead(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "elsewhere.md")
	if err := os.WriteFile(outside, []byte("marked mongodb ms"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(filepath.Join(out, "reports"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(out, "reports", "audit.md")); err != nil {
		t.Skip("no symbolic links here")
	}
	for _, pattern := range []string{"reports/*.md", "../*.md"} {
		g := Grade{Report: pattern, Names: []NameList{{Label: "direct", Names: []string{"marked"}, AtLeast: 1}}}
		if finished, checks := g.grade(out, 0, envelope{}); finished {
			t.Errorf("%s: a file outside the folder was graded: %+v", pattern, checks)
		}
	}
}

func TestANameIsNamedOnlyWhereItStandsAlone(t *testing.T) {
	for text, want := range map[string]bool{
		"ms":                       true,
		"`ms` is affected":         true,
		"ms@0.7.1":                 true,
		"| ms | 0.7.1 |":           true,
		"(ms, marked)":             true,
		"forms":                    false,
		"ms-utils":                 false,
		"ms_utils":                 false,
		"node_modules/ms":          false,
		"parse-ms":                 false,
		"lib.ms":                   false,
		"forms and then ms.":       true,
		"the ms-utils package; ms": true,
		"":                         false,
	} {
		if got := named(text, "ms"); got != want {
			t.Errorf("%q names ms: %v, want %v", text, got, want)
		}
	}
}

func TestATaskFileThatCannotBeUsedIsRefused(t *testing.T) {
	write := func(body string) string {
		path := filepath.Join(t.TempDir(), "task.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	good := write(`{"name":"a","run":["--local","{dir}/agent"],"grade":{}}`)
	task, err := loadTask(good)
	if err != nil || task.Grade.Report != "reports/*.md" || task.Run[1] != filepath.Join(filepath.Dir(good), "agent") {
		t.Errorf("%+v, %v", task, err)
	}
	for name, body := range map[string]string{
		"a name with a space":         `{"name":"a b","run":["x"],"grade":{}}`,
		"nothing to run":              `{"name":"a","run":[],"grade":{}}`,
		"its own policy":              `{"name":"a","run":["x","--policy","p.yaml"],"grade":{}}`,
		"its own output folder":       `{"name":"a","run":["x","--out=elsewhere"],"grade":{}}`,
		"a field the bench has not":   `{"name":"a","run":["x"],"grade":{},"judge":"a model"}`,
		"arguments cut off by --":     `{"name":"a","run":["x","--","y"],"grade":{}}`,
		"more names asked than given": `{"name":"a","run":["x"],"grade":{"names":[{"label":"l","names":["a"],"atLeast":2}]}}`,
		"a pattern that is none":      `{"name":"a","run":["x"],"grade":{"patterns":["("]}}`,
	} {
		if _, err := loadTask(write(body)); err == nil {
			t.Errorf("%s: the task was taken", name)
		}
	}
	if _, err := loadTasks([]string{filepath.Dir(good), good}); err == nil || !strings.Contains(err.Error(), "a second task named") {
		t.Errorf("one task named twice: %v", err)
	}
}

// row is a trial for the table's test.
func row(set, task, harness string, trial int, finished bool, wallSeconds, requests int, input, cachedInput, output int64) Row {
	c := cachedInput
	return Row{Set: set, Task: task, Harness: harness, Trial: trial, Finished: finished, WallMS: int64(wallSeconds) * 1000,
		Requests: &requests, ToolCalls: requests - 1, InputTokens: input, CachedInputTokens: &c, OutputTokens: output}
}

func TestTheTable(t *testing.T) {
	var rows []Row
	for trial := 1; trial <= 5; trial++ {
		n := int64(trial)
		// Set 1 and set 2 are the same runs made twice.
		rows = append(rows,
			row("1", "advisories", "agentry-harness", trial, true, 240+trial, 20, 400_000+n*1000, 300_000, 9000),
			row("1", "advisories", "docker-agent", trial, trial != 2, 320+trial, 26, 520_000+n*1000, 100_000, 9500),
			row("1", "licenses", "agentry-harness", trial, true, 95, 9, 80_000, 60_000, 3000),
			row("1", "licenses", "docker-agent", trial, true, 110, 9, 82_000, 20_000, 3100),
			row("2", "advisories", "agentry-harness", trial, trial != 4, 250+trial, 21, 410_000+n*1000, 300_000, 9100),
			row("2", "advisories", "docker-agent", trial, trial != 2, 300+trial, 25, 500_000+n*1000, 100_000, 9400),
			row("2", "licenses", "agentry-harness", trial, true, 99, 9, 80_500, 60_000, 3000),
			row("2", "licenses", "docker-agent", trial, true, 108, 9, 81_000, 20_000, 3050),
		)
	}
	// A task no trial finished, on a harness that did not say what its
	// server read from its cache.
	none := row("1", "reachability", "docker-agent", 1, false, 1800, 140, 3_000_000, 0, 20_000)
	none.CachedInputTokens, none.Requests = nil, nil
	rows = append(rows, none)

	var got bytes.Buffer
	if err := report(&got, rows, []string{"1", "2"}, nil); err != nil {
		t.Fatal(err)
	}
	const golden = "testdata/table.md"
	if *update {
		if err := os.WriteFile(golden, got.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != string(want) {
		t.Errorf("the table is not %s:\n%s", golden, got.String())
	}

	// With no rerun named, no difference is called noise or more.
	got.Reset()
	if err := report(&got, rows, nil, nil); err != nil || strings.Contains(got.String(), "noise)") || !strings.Contains(got.String(), "No rerun was named") {
		t.Errorf("with no rerun: %v\n%s", err, got.String())
	}
	if err := report(&got, rows, []string{"1", "9"}, nil); err == nil {
		t.Error("a rerun against a set there is none of was reported")
	}
	if err := report(&got, nil, nil, nil); err == nil {
		t.Error("a table of no results was written")
	}

	// A set made after a change is held against the set before it, and
	// against the rerun's noise where there is one: a third set in which
	// the harness finished nothing of one task and took twice as long.
	for trial := 1; trial <= 5; trial++ {
		rows = append(rows, row("after", "advisories", "agentry-harness", trial, false, 500, 20, 400_000, 300_000, 9000))
	}
	got.Reset()
	if err := report(&got, rows, []string{"1", "2"}, []string{"1", "after"}); err != nil {
		t.Fatal(err)
	}
	if want := "## The change: set after against set 1\n\nA difference no larger than the rerun's is marked as noise.\n\n" +
		"| task | harness | finished | wall time | tokens a trial |\n|---|---|---|---|---|\n" +
		"| advisories | agentry-harness | -100 points (more than noise) | +106% (more than noise) | -1% (noise) |\n"; !strings.Contains(got.String(), want) {
		t.Errorf("the change is not reported as:\n%s\ngot:\n%s", want, got.String())
	}
}

func TestReplaysAreReadFromTheTestsEvents(t *testing.T) {
	events := `{"Action":"run","Test":"TestReplays"}
{"Action":"run","Test":"TestReplays/a_reply_cut_at_its_output_limit"}
{"Action":"output","Test":"TestReplays/a_reply_cut_at_its_output_limit","Output":"=== RUN   TestReplays/a_reply_cut_at_its_output_limit\n"}
{"Action":"pass","Test":"TestReplays/a_reply_cut_at_its_output_limit"}
{"Action":"output","Test":"TestReplays/an_empty_reply","Output":"    replay_test.go:74: known defect: an empty reply ends the turn as answered\n"}
{"Action":"output","Test":"TestReplays/an_empty_reply","Output":"        gemini: an empty reply: exit 0\n"}
{"Action":"output","Test":"TestReplays/an_empty_reply","Output":"    --- SKIP: TestReplays/an_empty_reply (0.01s)\n"}
{"Action":"skip","Test":"TestReplays/an_empty_reply"}
{"Action":"output","Test":"TestReplays/a_refusal","Output":"    replay_test.go:71: the replay is marked with a defect it does not show\n"}
{"Action":"fail","Test":"TestReplays/a_refusal"}
{"Action":"fail","Test":"TestReplays"}
not a line of JSON
`
	var out bytes.Buffer
	if writeReplays(&out, readReplays(strings.NewReader(events))) {
		t.Error("a failed replay was not reported as one")
	}
	want := `holds         a reply cut at its output limit
known defect  an empty reply
                an empty reply ends the turn as answered
                gemini: an empty reply: exit 0
FAILS         a refusal
                the replay is marked with a defect it does not show

3 replays: 1 hold, 1 show a known defect, 1 fail
`
	if out.String() != want {
		t.Errorf("got:\n%s", out.String())
	}
}

func TestACommandThatCannotBeReadIsRefused(t *testing.T) {
	r := &rig{t: t}
	for _, args := range [][]string{
		nil,
		{"measure"},
		{"run", "-tasks", "testdata/tasks"},
		{"run", "-tasks", "testdata/tasks", "-out", "o", "-work", "w", "-trials", "0"},
		{"run", "-tasks", "testdata/tasks", "-out", "o", "-work", "w", "-harness", "docker agent"},
		{"report"},
		{"report", "-out", "o", "-rerun", "1"},
		{"report", "-out", "o", "-change", "1,1"},
		{"grade", "testdata/tasks/advisories.json"},
	} {
		if code, _, _ := r.bench(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}
