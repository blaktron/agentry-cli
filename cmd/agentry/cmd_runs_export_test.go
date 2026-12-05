package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/engine"
)

// recordedExport is the export of the recorded run that the report's own
// tests check against the format.
func recordedExport(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(repoPath(t, "internal/runreport/testdata/agentry-harness/trajectory.atif.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunsExportWritesAFinishedRunAsATrajectory(t *testing.T) {
	isolateEnv(t)
	src, want := recordedRunFolder(t), recordedExport(t)
	work := t.TempDir()
	t.Chdir(work)
	dir := recordedRun(t, src, work, "notes-report-4f2c9a1e")
	inFolder := filepath.Join(dir, "receipts", "trajectory.atif.json")

	// Into the run's folder, by the start of its id.
	stdout, _, err := runCLI(t, nil, "runs", "export", "4f2c9a1e")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stdout, "Wrote "+inFolder+" (ATIF-v1.8, 14 steps)\nNot in the run's record, so not in the export:\n  the tools' definitions: ") {
		t.Errorf("stdout:\n%s", stdout)
	}
	if got, _ := os.ReadFile(inFolder); string(got) != want {
		t.Errorf("the export differs from the recorded one:\n%s", got)
	}

	// To a file of the person's, as data.
	named := filepath.Join(work, "trajectory.json")
	stdout, _, err = runCLI(t, nil, "--json", "runs", "export", dir, "--out", named)
	if err != nil {
		t.Fatal(err)
	}
	var got runsExportOutput
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("%v: %s", err, stdout)
	}
	if got.Path != named || got.Format != "atif" || got.SchemaVersion != "ATIF-v1.8" || got.Steps != 14 || len(got.NotInRecord) != 1 {
		t.Errorf("--json: %+v", got)
	}
	if b, _ := os.ReadFile(named); string(b) != want {
		t.Errorf("the named file differs from the recorded export:\n%s", b)
	}

	// To standard output, with what is missing on standard error.
	stdout, stderr, err := runCLI(t, nil, "runs", "export", "4f2c9a1e", "--out", "-")
	if err != nil {
		t.Fatal(err)
	}
	if stdout != want || !strings.Contains(stderr, "the tools' definitions") {
		t.Errorf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if _, stderr, _ = runCLI(t, nil, "--quiet", "runs", "export", "4f2c9a1e", "--out", "-"); stderr != "" {
		t.Errorf("--quiet still said: %s", stderr)
	}
}

func TestRunsExportRefusesWhatItCannotDo(t *testing.T) {
	isolateEnv(t)
	src := recordedRunFolder(t)
	work := t.TempDir()
	t.Chdir(work)
	dir := recordedRun(t, src, work, "notes-report-4f2c9a1e")

	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"runs", "export", "4f2c9a1e", "--format", "otel"}, engine.ExitUsage, `"otel" is not a format runs export writes; the formats are: atif`},
		{[]string{"--json", "runs", "export", "4f2c9a1e", "--out", "-"}, engine.ExitUsage, "--json prints where the export was written"},
		{[]string{"runs", "export", "0000aaaa"}, engine.ExitUsage, ""},
		{[]string{"runs", "export", "4f2c9a1e", "--out", filepath.Join(work, "no-such-folder", "t.json")}, engine.ExitCLI, "write the export"},
	} {
		_, _, err := runCLI(t, nil, c.args...)
		if exitCode(err) != c.code || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v", c.args, err)
		}
	}

	// A run that has not written its result is not exported.
	if err := os.Remove(filepath.Join(dir, "result.json")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, nil, "runs", "export", "4f2c9a1e"); exitCode(err) != engine.ExitUsage || !strings.Contains(err.Error(), "still working") {
		t.Errorf("an unfinished run: %v", err)
	}
}

// The export in a run's folder is never written through a link: the folder
// may have come from someone else.
func TestRunsExportWritesNothingThroughALink(t *testing.T) {
	isolateEnv(t)
	src := recordedRunFolder(t)
	work := t.TempDir()
	t.Chdir(work)
	dir := recordedRun(t, src, work, "notes-report-4f2c9a1e")
	outside := filepath.Join(work, "outside.txt")
	const kept = "a file outside the run folder\n"
	if err := os.WriteFile(outside, []byte(kept), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "receipts", "trajectory.atif.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	if _, _, err := runCLI(t, nil, "runs", "export", "4f2c9a1e"); exitCode(err) != engine.ExitCLI || !strings.Contains(err.Error(), "not a file of its own") {
		t.Errorf("an export that is a link: %v", err)
	}
	if got, _ := os.ReadFile(outside); string(got) != kept {
		t.Errorf("the file outside was written through the link: %q", got)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}

	away := filepath.Join(work, "elsewhere")
	if err := os.Rename(filepath.Join(dir, "receipts"), away); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(away, filepath.Join(dir, "receipts")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, nil, "runs", "export", "4f2c9a1e"); exitCode(err) != engine.ExitCLI {
		t.Errorf("receipts that are a link out of the folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(away, "trajectory.atif.json")); err == nil {
		t.Error("an export was written outside the run folder")
	}
}

// Exporting a run opens no network connection: every way the command could
// reach a server, the CLI's own client, the default transport, a proxy the
// environment names and a container engine over TCP, is watched.
func TestRunsExportOpensNoNetworkConnection(t *testing.T) {
	isolateEnv(t)
	src := recordedRunFolder(t)
	work := t.TempDir()
	t.Chdir(work)
	recordedRun(t, src, work, "notes-report-4f2c9a1e")

	var requests, accepted atomic.Int32
	refuse := roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("this test allows no request")
	})
	wasClient, wasTransport := httpClient, http.DefaultTransport
	httpClient, http.DefaultTransport = &http.Client{Transport: refuse}, refuse
	t.Cleanup(func() { httpClient, http.DefaultTransport = wasClient, wasTransport })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	addr := ln.Addr().String()
	for _, v := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(v, "http://"+addr)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("DOCKER_HOST", "tcp://"+addr)

	for _, args := range [][]string{
		{"runs", "export", "4f2c9a1e"},
		{"runs", "export", "4f2c9a1e", "--out", "-"},
		{"--json", "runs", "export", "4f2c9a1e", "--out", filepath.Join(work, "t.json")},
	} {
		if _, _, err := runCLI(t, nil, args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if n, m := requests.Load(), accepted.Load(); n != 0 || m != 0 {
		t.Errorf("the export made %d requests and %d connections", n, m)
	}
}
