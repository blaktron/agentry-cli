package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/blaktron/agentry-cli/internal/runreport"
)

// The environment the bench reads the model from.
const (
	envProvider = "HARNESS_BENCH_PROVIDER"
	envModel    = "HARNESS_BENCH_MODEL"
	envBaseURL  = "HARNESS_BENCH_BASE_URL"
	envKeyEnv   = "HARNESS_BENCH_KEY_ENV"
	envWindow   = "HARNESS_BENCH_CONTEXT_WINDOW"
	// defaultKeyEnv is the variable that holds the key when envKeyEnv names
	// no other.
	defaultKeyEnv = "HARNESS_BENCH_KEY"
	customModel   = "custom"
)

// model is the model server the runs are made on.
type model struct {
	provider, name, baseURL string
	// keyEnv is the name of the variable that holds the key, and key its
	// value, which is read only to keep it out of what the bench writes.
	keyEnv, key string
	window      int
}

func modelFromEnv(getenv func(string) string) (model, error) {
	m := model{provider: getenv(envProvider), name: getenv(envModel), baseURL: getenv(envBaseURL), keyEnv: getenv(envKeyEnv)}
	if m.provider == "" {
		m.provider = customModel
	}
	if m.keyEnv == "" {
		m.keyEnv = defaultKeyEnv
	}
	m.key = getenv(m.keyEnv)
	if m.name == "" {
		return m, fmt.Errorf("%s names no model", envModel)
	}
	if m.provider == customModel && m.baseURL == "" {
		return m, fmt.Errorf("%s names no model server", envBaseURL)
	}
	if m.baseURL != "" {
		if u, err := url.Parse(m.baseURL); err != nil || u.Host == "" || u.User != nil {
			return m, fmt.Errorf("%s is not the address of a model server", envBaseURL)
		}
	}
	if w := getenv(envWindow); w != "" {
		n, err := strconv.Atoi(w)
		if err != nil || n <= 0 {
			return m, fmt.Errorf("%s is not a number of tokens", envWindow)
		}
		m.window = n
	}
	return m, nil
}

// hosted reports whether a run on m is paid for by its tokens: every model
// but one on a server of the person's own, at an address no one else can
// reach.
func (m model) hosted() bool {
	if m.provider != customModel {
		return true
	}
	u, err := url.Parse(m.baseURL)
	if err != nil {
		return true
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		_, shared, _ := net.ParseCIDR("100.64.0.0/10")
		return !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() && !shared.Contains(ip)
	}
	if host == "localhost" || !strings.Contains(host, ".") {
		return false
	}
	for _, suffix := range []string{".localhost", ".local", ".lan", ".internal", ".home.arpa", ".ts.net"} {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	return true
}

// secrets is what must never be in what the bench writes: the model
// server's address, its host, and the key.
func (m model) secrets() []string {
	var out []string
	if m.baseURL != "" {
		out = append(out, m.baseURL)
		if u, err := url.Parse(m.baseURL); err == nil && u.Host != "" {
			out = append(out, u.Host, u.Hostname())
		}
	}
	if m.key != "" {
		out = append(out, m.key)
	}
	return out
}

// Row is one trial as the bench keeps it.
type Row struct {
	Set     string `json:"set"`
	Task    string `json:"task"`
	Harness string `json:"harness"`
	Trial   int    `json:"trial"`
	Model   string `json:"model"`
	CLI     string `json:"cli,omitempty"`

	ExitCode  int     `json:"exitCode"`
	ExitClass string  `json:"exitClass,omitempty"`
	Finished  bool    `json:"finished"`
	Checks    []Check `json:"checks"`

	WallMS int64 `json:"wallMs"`
	// Requests is the model requests the run's events hold, absent when
	// they could not be read.
	Requests  *int `json:"requests,omitempty"`
	ToolCalls int  `json:"toolCalls"`
	// InputTokens is all the input the server processed. CachedInputTokens
	// is the part read from its cache, absent when the harness did not say,
	// and CacheWriteInputTokens the part written to it.
	InputTokens           int64   `json:"inputTokens"`
	CachedInputTokens     *int64  `json:"cachedInputTokens,omitempty"`
	CacheWriteInputTokens int64   `json:"cacheWriteInputTokens"`
	OutputTokens          int64   `json:"outputTokens"`
	CostUSD               float64 `json:"costUsd"`
}

func (r Row) key() string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d", r.Set, r.Task, r.Harness, r.Trial)
}

// resultsFile is the rows the bench keeps, one a line, in its output folder.
const resultsFile = "results.jsonl"

// bench is one invocation of run.
type bench struct {
	agentry   string
	work, out string
	set       string
	trials    int
	harnesses []string
	tasks     []Task
	// ceiling is the most the runs whose rows the output folder holds may
	// cost in all, in US dollars. It counts only with capped.
	ceiling float64
	capped  bool
	model   model
	environ []string
	log     io.Writer
}

// errCeiling says the runs stopped because the ceiling was reached.
var errCeiling = errors.New("the ceiling is spent")

// leastLimit is the smallest cost limit a run is started with. agentry run
// takes its limit to four places, and a limit of zero as none at all.
const leastLimit = 0.0001

// run makes every trial the output folder does not hold yet, a row each.
// Trials go round the tasks and the harnesses in turn, so that a server
// that slows over hours slows every harness alike.
func (b *bench) run(ctx context.Context) error {
	if b.model.hosted() && !b.capped {
		return fmt.Errorf("the model is a hosted one, paid for by its tokens: name the most these runs may cost with -ceiling-usd")
	}
	for _, dir := range []string{b.work, b.out} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	have, err := readRows(b.out)
	if err != nil {
		return err
	}
	// What the rows already kept cost counts against the ceiling too.
	done := map[string]bool{}
	spent, left := 0.0, 0
	for _, r := range have {
		done[r.key()] = true
		spent += r.CostUSD
	}
	cli := b.version(ctx)
	policies := map[string]string{}
	for trial := 1; trial <= b.trials; trial++ {
		for _, task := range b.tasks {
			for _, harness := range b.harnesses {
				row := Row{Set: b.set, Task: task.Name, Harness: harness, Trial: trial, Model: b.model.name, CLI: cli}
				if done[row.key()] {
					continue
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if b.capped && b.ceiling-spent < leastLimit {
					left++
					continue
				}
				policy, ok := policies[harness]
				if !ok {
					if policy, err = b.setup(ctx, harness); err != nil {
						return err
					}
					policies[harness] = policy
				}
				say(b.log, "%s: trial %d of %s on %s\n", b.set, trial, task.Name, harness)
				reported, err := b.trial(ctx, task, policy, b.ceiling-spent, &row)
				if err != nil {
					return err
				}
				if err := appendRow(b.out, row, b.model.secrets()); err != nil {
					return err
				}
				spent += row.CostUSD
				switch {
				case !b.model.hosted():
				case !reported:
					return fmt.Errorf("a run on a hosted model ended with no result, so what it cost is not known and the ceiling cannot be held: no further run is started")
				case row.CostUSD == 0 && row.InputTokens+row.OutputTokens > 0:
					return fmt.Errorf("a run on a hosted model reported tokens and no cost, so the ceiling cannot be held: no further run is started")
				}
				verdict := "not finished"
				if row.Finished {
					verdict = "finished"
				}
				say(b.log, "  %s in %s\n", verdict, seconds(row.WallMS))
			}
		}
	}
	if left > 0 {
		say(b.log, "%d run(s) were not started: $%.2f of the $%.2f ceiling is spent\n", left, spent, b.ceiling)
		return errCeiling
	}
	return nil
}

// home is a harness's own runner home and policy under the work folder, so
// that neither harness reads what the other built.
func (b *bench) home(harness string) string { return filepath.Join(b.work, "home-"+harness) }

// env is the environment a run is given: the bench's own with nothing of
// the person's Agentry settings in it.
func (b *bench) env(harness string) []string {
	var out []string
	for _, kv := range b.environ {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "PATH", "HOME", "USER", "LANG", "TMPDIR", "DOCKER_HOST", "DOCKER_CONFIG", "CONTAINER_HOST", "XDG_RUNTIME_DIR",
			"SystemRoot", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "TEMP", b.model.keyEnv:
			out = append(out, kv)
		}
	}
	return append(out,
		"AGENTRY_CONFIG_DIR="+filepath.Join(b.work, "config"),
		"AGENTRY_RUNNER_HOME="+b.home(harness),
	)
}

// command runs agentry in dir and returns its exit code. Its output goes
// to files under the work folder, never to the bench's own.
func (b *bench) command(ctx context.Context, harness, dir, stdout, stderr string, args ...string) (int, error) {
	outFile, err := os.Create(stdout)
	if err != nil {
		return 0, err
	}
	defer func() { _ = outFile.Close() }()
	errFile, err := os.Create(stderr)
	if err != nil {
		return 0, err
	}
	defer func() { _ = errFile.Close() }()
	cmd := exec.CommandContext(ctx, b.agentry, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, b.env(harness), outFile, errFile
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case errors.As(err, &exit):
		return exit.ExitCode(), nil
	}
	return 0, err
}

// version is the first line agentry says of itself, or nothing.
func (b *bench) version(ctx context.Context) string {
	cmd := exec.CommandContext(ctx, b.agentry, "--version")
	cmd.Env = b.env(b.harnesses[0])
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if len(line) > 80 {
		line = line[:80]
	}
	return line
}

// setup writes a harness's policy for the model with agentry setup, and
// returns its path.
func (b *bench) setup(ctx context.Context, harness string) (string, error) {
	home := b.home(harness)
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(b.work, "config"), 0o700); err != nil {
		return "", err
	}
	policy := filepath.Join(home, "policy.yaml")
	args := []string{"setup", "--yes", "--policy", policy, "--provider", b.model.provider, "--model", b.model.name, "--api-key-env", b.model.keyEnv}
	if b.model.baseURL != "" {
		args = append(args, "--base-url", b.model.baseURL)
	}
	if b.model.window > 0 {
		args = append(args, "--context-window", strconv.Itoa(b.model.window))
	}
	log := filepath.Join(home, "setup.log")
	code, err := b.command(ctx, harness, home, log, log+".err", args...)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("agentry setup for %s ended with exit %d: its output is in %s", harness, code, home)
	}
	return policy, nil
}

// trial makes one run and fills its row. left is what remains of the
// ceiling. reported is false when the run printed no result to read its
// cost from.
func (b *bench) trial(ctx context.Context, task Task, policy string, left float64, row *Row) (reported bool, err error) {
	dir := filepath.Join(b.work, "runs", row.Set, task.Name, row.Harness, strconv.Itoa(row.Trial))
	if err := os.RemoveAll(dir); err != nil {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	out := filepath.Join(dir, "out")
	args := append([]string{"run"}, task.Run...)
	args = append(args, "--policy", policy, "--adapter", row.Harness, "--yes", "--output-format", "json", "--out", out)
	if task.Task != "" {
		input := filepath.Join(dir, "task.txt")
		if err := os.WriteFile(input, []byte(task.Task), 0o600); err != nil {
			return false, err
		}
		args = append(args, "--input", input)
	}
	if task.TimeoutSeconds > 0 {
		args = append(args, "--timeout", strconv.Itoa(task.TimeoutSeconds))
	}
	if b.capped {
		args = append(args, "--max-cost", strconv.FormatFloat(max(left, leastLimit), 'f', 4, 64))
	}
	result := filepath.Join(dir, "result.json")
	code, err := b.command(ctx, row.Harness, dir, result, filepath.Join(dir, "stderr.log"), args...)
	if err != nil {
		return false, err
	}
	var env envelope
	if raw, err := os.ReadFile(result); err == nil {
		reported = json.Unmarshal(raw, &env) == nil && env.Agentry != ""
	}
	row.ExitCode = code
	if exitClass.MatchString(env.ExitClass) {
		row.ExitClass = env.ExitClass
	}
	row.Finished, row.Checks = task.Grade.grade(out, code, env)
	u := env.Usage
	row.WallMS, row.ToolCalls = u.WallMS, u.Turns
	row.InputTokens, row.CachedInputTokens, row.CacheWriteInputTokens, row.OutputTokens, row.CostUSD =
		u.InputTokens, u.CachedInputTokens, u.CacheWriteInputTokens, u.OutputTokens, u.CostUSD
	if report, err := runreport.Load(out); err == nil {
		n := len(report.Requests)
		row.Requests = &n
	}
	return reported, nil
}

// exitClass is the shape of the word a result classes its run's ending
// with. Nothing else of a result's text is kept in a row.
var exitClass = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)

// readRows reads the rows an output folder holds, none when it has no
// results yet.
func readRows(out string) ([]Row, error) {
	f, err := os.Open(filepath.Join(out, resultsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var rows []Row
	sc := lines(f)
	for n := 1; sc.Scan(); n++ {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var r Row
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", resultsFile, n, err)
		}
		rows = append(rows, r)
	}
	return rows, sc.Err()
}

// lines reads r a line at a time, however long a line is.
func lines(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	return sc
}

// appendRow adds a row to the output folder's results. A row that holds
// one of secrets is not written.
func appendRow(out string, row Row, secrets []string) error {
	line, err := json.Marshal(row)
	if err != nil {
		return err
	}
	for _, s := range secrets {
		if bytes.Contains(line, []byte(s)) {
			return fmt.Errorf("the row of trial %d of %s on %s holds the model server's address or key, and was not written", row.Trial, row.Task, row.Harness)
		}
	}
	f, err := os.OpenFile(filepath.Join(out, resultsFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
