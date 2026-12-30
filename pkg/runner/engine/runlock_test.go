package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/owner"
)

// holdRunLockEnv makes this test binary a run that takes its directory's
// lock, writes the files a run's teardown must delete, says "ready" and
// waits to be killed (TestMain).
const holdRunLockEnv = "AGENTRY_TEST_HOLD_RUN_LOCK"

// playLockedRun is the process holdRunLockEnv asks for: the run directory
// is the variable's value, its run id the directory's name, and a second
// variable says whether the run keeps its directory.
func playLockedRun(root string) int {
	lock, err := holdRunLock(root, filepath.Base(root), os.Getenv(holdRunLockEnv+"_KEEP") != "")
	if err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		return 2
	}
	writeRunSecrets(root)
	// The lock is held as a run holds it, referenced for the run's life: an
	// unreferenced lock's file is closed by its finalizer at a collection,
	// which lets the lock go. A collection before "ready" proves it holds.
	runtime.GC()
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	_, _ = os.Stdout.WriteString("ready\n")
	time.Sleep(time.Hour)
	runtime.KeepAlive(lock)
	return 1
}

// writeRunSecrets writes what a live run holds in its directory: the
// secrets file, a connection's token, a model sign-in's token, and a
// workspace file that only an unkept run's teardown removes.
func writeRunSecrets(root string) {
	rd := runDirsAt(root)
	for path, body := range map[string]string{
		rd.secretsPath: "ENGINE_TEST_TOKEN=sekret-value-1234\n",
		filepath.Join(rd.connections(), "a-server", "me@agentry.invalid.json"): `{"access_token":"at-1234"}`,
		filepath.Join(rd.modelSignInDir(), "token"):                            "signin-1234",
		filepath.Join(rd.hostsDir(), "web1", "password"):                       "host-signin-1234",
		filepath.Join(rd.browserDir(), "secrets.env"):                          "SITE_PASSWORD='browser-1234'\n",
		filepath.Join(rd.knowledge, "notes", "pages", "topic.md"):              "# A page of the attached pack, in the clear\n",
		filepath.Join(rd.workspace, "SKILL.md"):                                "Do the test.\n",
	} {
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		_ = os.WriteFile(path, []byte(body), 0o600)
	}
}

// startLockedRun starts a run as a separate process that holds its run
// directory's lock and has written its secrets, and returns it once it
// says so.
func startLockedRun(t *testing.T, root string, keep bool) *exec.Cmd {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), holdRunLockEnv+"="+root)
	if keep {
		cmd.Env = append(cmd.Env, holdRunLockEnv+"_KEEP=1")
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, _ := bufio.NewReader(out).ReadString('\n')
	if strings.TrimSpace(line) != "ready" {
		t.Fatalf("the run process did not start: %q, stderr %q", line, stderr.String())
	}
	return cmd
}

// killRun ends a run the way no teardown sees, and waits until it is gone.
func killRun(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
}

func pathExists(path string) bool { _, err := os.Lstat(path); return err == nil }

// TestSweepRemovesTheSecretsOfAKilledRunAndNeverALiveOnes: a run killed
// after its secrets are written leaves its run directory; while it is
// still alive the sweep leaves every file, and once it is killed the next
// sweep removes the secrets file, the connections' and the sign-in's
// tokens, and, the run not kept, the whole directory.
func TestSweepRemovesTheSecretsOfAKilledRunAndNeverALiveOnes(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "runs", "dead0001")
	cmd := startLockedRun(t, root, false)
	rd := runDirsAt(root)

	var out bytes.Buffer
	sweepRunDirs(home, home, nil, &out)
	if !pathExists(rd.secretsPath) || !pathExists(rd.connections()) || !pathExists(rd.modelSignInDir()) || !pathExists(rd.knowledge) {
		t.Fatalf("the sweep removed a live run's files: %s", out.String())
	}
	if out.Len() != 0 {
		t.Errorf("the sweep reported something for a live run: %q", out.String())
	}

	killRun(t, cmd)
	sweepRunDirs(home, home, nil, &out)
	if pathExists(root) {
		t.Errorf("the killed run's directory is still there")
	}
	if pathExists(rd.knowledge) {
		t.Errorf("the killed run's copy of an attached pack is still there")
	}
	if !strings.Contains(out.String(), "dead0001") {
		t.Errorf("the sweep did not say what it removed: %q", out.String())
	}
}

// TestSweepKeepsAKilledKeptRunsDirectoryButNotItsSecrets: a run killed
// with --keep-run-dir keeps its directory for debugging, as its teardown
// would have, and loses its secrets, as its teardown would have. Its lock
// goes too, so no later sweep takes it for a run again.
func TestSweepKeepsAKilledKeptRunsDirectoryButNotItsSecrets(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "runs", "dead0002")
	killRun(t, startLockedRun(t, root, true))
	rd := runDirsAt(root)

	sweepRunDirs(home, home, nil, nil)
	for _, gone := range []string{rd.secretsPath, rd.connections(), rd.modelSignInDir(), rd.knowledge, rd.hostsDir(), rd.browserDir(), filepath.Join(root, RunLockFile)} {
		if pathExists(gone) {
			t.Errorf("%s survived the sweep of a killed kept run", gone)
		}
	}
	if !pathExists(filepath.Join(rd.workspace, "SKILL.md")) {
		t.Error("the sweep removed a kept run's workspace")
	}
}

// TestSweepLeavesARunDirectoryItCannotJudge: a lock file with no record
// (a run that died, or is starting, between creating it and writing it:
// nothing sensitive is written before the record), and a directory with no
// lock file that the container sweep does not name dead, are left alone.
// A directory without a lock that the container sweep does name dead loses
// its sensitive files only, since whether it was kept is not known.
func TestSweepLeavesARunDirectoryItCannotJudge(t *testing.T) {
	home := t.TempDir()
	starting := filepath.Join(home, "runs", "abcd0001")
	unknown := filepath.Join(home, "runs", "abcd0002")
	noLockDead := filepath.Join(home, "runs", "abcd0003")
	for _, root := range []string{starting, unknown, noLockDead} {
		writeRunSecrets(root)
	}
	if err := os.WriteFile(filepath.Join(starting, RunLockFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sweepRunDirs(home, home, map[string]bool{"abcd0003": true}, nil)
	for _, root := range []string{starting, unknown} {
		if !pathExists(runDirsAt(root).secretsPath) {
			t.Errorf("%s: the sweep removed a run's secrets it could not prove dead", root)
		}
	}
	if pathExists(runDirsAt(noLockDead).secretsPath) || pathExists(runDirsAt(noLockDead).connections()) ||
		pathExists(runDirsAt(noLockDead).hostsDir()) || pathExists(runDirsAt(noLockDead).browserDir()) {
		t.Error("a run the container sweep proved dead kept its secrets")
	}
	if !pathExists(filepath.Join(runDirsAt(noLockDead).workspace, "SKILL.md")) {
		t.Error("a run directory whose keep is unknown lost more than its secrets")
	}
	t.Run("a link, another run's name, a record it cannot read", sweepJudgesOnlyARunDirectoryOfItsOwnWhoseRecordItCanRead)
}

// A run directory the sweep reaches through a link, whose lock record names
// another run, or whose record is longer than the sweep reads, is not a
// dead run it can judge; a record at exactly the length it reads is.
func sweepJudgesOnlyARunDirectoryOfItsOwnWhoseRecordItCanRead(t *testing.T) {
	home := t.TempDir()
	elsewhere := t.TempDir()
	// A dead run standing outside the runs folder, linked into it under its
	// own name.
	outside := filepath.Join(elsewhere, "dead0010")
	killRun(t, startLockedRun(t, outside, false))
	if err := os.MkdirAll(filepath.Join(home, "runs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "runs", "dead0010")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	// A dead run in a directory that carries another run's name.
	renamed := filepath.Join(home, "runs", "dead0012")
	killRun(t, startLockedRun(t, filepath.Join(home, "runs", "dead0011"), false))
	if err := os.Rename(filepath.Join(home, "runs", "dead0011"), renamed); err != nil {
		t.Fatal(err)
	}
	// A dead run whose record sits past the bytes the sweep reads, and one
	// whose record ends exactly at the last of them.
	long, exact := filepath.Join(home, "runs", "dead0013"), filepath.Join(home, "runs", "dead0014")
	for _, root := range []string{long, exact} {
		killRun(t, startLockedRun(t, root, false))
	}
	for root, pad := range map[string]int{long: 4097 - len(`{"run_id":"dead0013","keep":false}`), exact: 4096 - len(`{"run_id":"dead0014","keep":false}`)} {
		rec := strings.Repeat(" ", pad) + `{"run_id":"` + filepath.Base(root) + `","keep":false}`
		if err := os.WriteFile(filepath.Join(root, RunLockFile), []byte(rec), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A dead run's lock file reached through a link standing in the place
	// of a run directory's own.
	lockLinked := filepath.Join(home, "runs", "dead0016")
	killRun(t, startLockedRun(t, filepath.Join(elsewhere, "dead0016"), false))
	writeRunSecrets(lockLinked)
	if err := os.Symlink(filepath.Join(elsewhere, "dead0016", RunLockFile), filepath.Join(lockLinked, RunLockFile)); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	// An empty run root is no run root: the sweep does not read the runs
	// folder of the directory it happens to run in.
	here := t.TempDir()
	killRun(t, startLockedRun(t, filepath.Join(here, "runs", "dead0017"), false))
	t.Chdir(here)
	sweepRunDirs("", "", nil, nil)
	if !pathExists(runDirsAt(filepath.Join(here, "runs", "dead0017")).secretsPath) {
		t.Error("an empty run root swept the runs folder of the working directory")
	}
	t.Chdir(home)
	sweepRunDirs(home, home, nil, nil)
	if !pathExists(runDirsAt(lockLinked).secretsPath) {
		t.Error("the sweep took a lock file that is a link for a dead run's")
	}
	for _, root := range []string{outside, renamed, long} {
		if !pathExists(runDirsAt(root).secretsPath) {
			t.Errorf("the sweep removed the secrets of %s, a run it could not judge", root)
		}
	}
	if pathExists(exact) {
		t.Error("a record that ends at the last byte read was not taken for a dead run's")
	}

	// A runs folder that is a link to one holding a dead run is not followed.
	other := t.TempDir()
	linkedRuns := filepath.Join(other, "real")
	killRun(t, startLockedRun(t, filepath.Join(linkedRuns, "runs", "dead0015"), false))
	linkRoot := filepath.Join(other, "link")
	if err := os.MkdirAll(linkRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(linkedRuns, "runs"), filepath.Join(linkRoot, "runs")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	sweepRunDirs(linkRoot, linkRoot, nil, nil)
	if !pathExists(runDirsAt(filepath.Join(linkedRuns, "runs", "dead0015")).secretsPath) {
		t.Error("the sweep followed a link standing in the place of the runs folder")
	}
}

// TestRunSweepsAKilledRunsFilesAndLeavesNoLock: Run starts by sweeping the
// install's run directories, so a killed run's secrets go with the next
// run of the same install; and a run that ends leaves no lock behind,
// kept directory or not.
func TestRunSweepsAKilledRunsFilesAndLeavesNoLock(t *testing.T) {
	for _, keep := range []bool{false, true} {
		p, f := fixture(t)
		happyFake(f)
		p.KeepRunDir = keep
		dead := filepath.Join(p.RunRoot, "runs", "dead0003")
		killRun(t, startLockedRun(t, dead, false))
		if _, err := Run(context.Background(), f, p); err != nil {
			t.Fatalf("keep=%v: Run: %v", keep, err)
		}
		if pathExists(dead) {
			t.Errorf("keep=%v: the killed run's directory survived the next run", keep)
		}
		own := filepath.Join(p.RunRoot, "runs", "cafe0000")
		if pathExists(filepath.Join(own, RunLockFile)) {
			t.Errorf("keep=%v: the run left its lock behind", keep)
		}
		if pathExists(own) != keep {
			t.Errorf("keep=%v: the run's directory exists = %v", keep, pathExists(own))
		}
	}
}

// TestSweepLeavesALiveRunOfThisProcessAlone: a run that this same process
// holds (two runs of one desktop, one MCP server) is as live to the sweep
// as another process's, and a second lock on its directory is refused.
func TestSweepLeavesALiveRunOfThisProcessAlone(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "runs", "live0001")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := holdRunLock(root, "live0001", false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release(false)
	writeRunSecrets(root)
	sweepRunDirs(home, home, map[string]bool{"live0001": true}, nil)
	if !pathExists(runDirsAt(root).secretsPath) {
		t.Fatal("the sweep removed the secrets of a run this process holds")
	}
	if err := os.Remove(filepath.Join(root, RunLockFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, RunLockFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := holdRunLock(root, "live0001", false); err == nil {
		t.Error("a run directory whose lock file exists was locked again")
	}
}

// TestSweepRetriesAKeptRunsSecretItCouldNotDelete: a kept run's secret the
// sweep cannot delete leaves the lock and its record in place, so the next
// sweep tries again, and the one after that finds nothing to do.
func TestSweepRetriesAKeptRunsSecretItCouldNotDelete(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("a read-only directory keeps its files only off Windows, and not from root")
	}
	home := t.TempDir()
	root := filepath.Join(home, "runs", "dead0004")
	killRun(t, startLockedRun(t, root, true))
	gw := filepath.Dir(runDirsAt(root).secretsPath)
	if err := os.Chmod(gw, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(gw, 0o755) })
	var out bytes.Buffer
	sweepRunDirs(home, home, nil, &out)
	if !strings.Contains(out.String(), "secrets.env") || !pathExists(filepath.Join(root, RunLockFile)) {
		t.Fatalf("a secret the sweep could not delete was not named, or its lock went: %q", out.String())
	}
	if err := os.Chmod(gw, 0o755); err != nil {
		t.Fatal(err)
	}
	sweepRunDirs(home, home, nil, nil)
	if pathExists(runDirsAt(root).secretsPath) || pathExists(filepath.Join(root, RunLockFile)) {
		t.Error("the next sweep did not finish the kept run's secrets and lock")
	}
}

// TestStartSessionSweepsAKilledRunsFiles: an interactive session sweeps the
// install's run directories as a run does.
func TestStartSessionSweepsAKilledRunsFiles(t *testing.T) {
	p, f := sessionFixture(t)
	happyFake(f)
	h := &fakeHarness{}
	f.Foreground["-agent"] = &dockerx.FakeForeground{Handler: h.handler}
	dead := filepath.Join(p.RunRoot, "runs", "dead0005")
	killRun(t, startLockedRun(t, dead, false))
	s, err := StartSession(context.Background(), f, p)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	_, done := collect(s)
	if _, err := s.End(context.Background(), false); err != nil {
		t.Logf("end: %v", err)
	}
	<-done
	if pathExists(dead) {
		t.Error("the killed run's directory survived the session's start")
	}
}

// TestRunsInUseNamesTheRunsALiveProcessHolds: a run another process holds
// and one this process holds are in use; a killed run's directory and a
// directory with no lock are not.
func TestRunsInUseNamesTheRunsALiveProcessHolds(t *testing.T) {
	home := t.TempDir()
	startLockedRun(t, filepath.Join(home, "runs", "aaaa0001"), false)
	killRun(t, startLockedRun(t, filepath.Join(home, "runs", "aaaa0002"), false))
	own := filepath.Join(home, "runs", "aaaa0003")
	if err := os.MkdirAll(own, 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := holdRunLock(own, "aaaa0003", false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release(false)
	writeRunSecrets(own)
	writeRunSecrets(filepath.Join(home, "runs", "aaaa0004"))
	// A live run reached through a link standing in a run directory's place
	// is not listed.
	if err := os.Symlink(filepath.Join(home, "runs", "aaaa0001"), filepath.Join(home, "runs", "aaaa0005")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	// So is one whose lock file is a link to a live run's.
	if err := os.MkdirAll(filepath.Join(home, "runs", "aaaa0006"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "runs", "aaaa0001", RunLockFile), filepath.Join(home, "runs", "aaaa0006", RunLockFile)); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	got := RunsInUse(home)
	if strings.Join(got, ",") != "aaaa0001,aaaa0003" {
		t.Errorf("RunsInUse = %v, want the two live runs", got)
	}
	// Asking takes nothing from the run that holds it.
	sweepRunDirs(home, home, nil, nil)
	if !pathExists(runDirsAt(own).secretsPath) {
		t.Error("asking which runs are in use released one")
	}
}

// TestSweepRemovesTheNetworksOfARunKilledBeforeItsContainers: a run killed
// after it made its networks but before any container existed leaves
// nothing the container sweep can find; its free lock proves it dead, so
// the next run's sweep removes its networks, the labelled one among them,
// and its volumes. A live run's networks stay.
func TestSweepRemovesTheNetworksOfARunKilledBeforeItsContainers(t *testing.T) {
	home := t.TempDir()
	killRun(t, startLockedRun(t, filepath.Join(home, "runs", "dead0006"), false))
	startLockedRun(t, filepath.Join(home, "runs", "live0006"), false)
	labels := func(r string) map[string]string { return map[string]string{runLabel: r} }
	f := &dockerx.Fake{Networks: []dockerx.Labeled{
		{Name: networkName("dead0006"), Labels: labels("dead0006")},
		{Name: sourceNetworkName("dead0006", "repo"), Labels: labels("dead0006")},
		{Name: networkName("live0006"), Labels: labels("live0006")},
	}}
	sweepAbandonedRun(context.Background(), f, home, home, nil)

	ops := f.Ops()
	relayIn, relayOut := relayNetworks("dead0006")
	for _, want := range []string{"NetworkRemove:" + networkName("dead0006"), "NetworkRemove:" + sourceNetworkName("dead0006", "repo"), "VolumeRemove:" + sessionVolumeName("dead0006"),
		"NetworkRemove:" + proxyEgressNetwork("dead0006"), "NetworkRemove:" + webNetwork("dead0006"), "NetworkRemove:" + relayIn, "NetworkRemove:" + relayOut} {
		if !slices.Contains(ops, want) {
			t.Errorf("missing %s in %v", want, ops)
		}
	}
	for _, op := range ops {
		if strings.Contains(op, "live0006") {
			t.Errorf("the sweep touched a live run: %s", op)
		}
	}
	if got := f.NetworkState(); len(got) != 1 || got[0].Name != networkName("live0006") {
		t.Errorf("networks left = %v, want the live run's only", got)
	}
}

// TestSweepRemovesTheContainersOfARunItsLockProvesDead: where no owner
// labels judge a container (off Linux), a run killed with its containers
// standing leaves them holding its networks. Its free lock proves it dead,
// so the next run's sweep removes the containers carrying its run label,
// the gateway's helpers among them, and only then its networks. A live
// run's containers stay.
func TestSweepRemovesTheContainersOfARunItsLockProvesDead(t *testing.T) {
	home := t.TempDir()
	killRun(t, startLockedRun(t, filepath.Join(home, "runs", "dead0007"), false))
	startLockedRun(t, filepath.Join(home, "runs", "live0007"), false)
	labels := func(r string) map[string]string { return map[string]string{runLabel: r} }
	f := &dockerx.Fake{
		Networks: []dockerx.Labeled{
			{Name: networkName("dead0007"), Labels: labels("dead0007")},
			{Name: networkName("live0007"), Labels: labels("live0007")},
		},
		ByLabel: map[string][]string{
			runLabel + "=dead0007": {containerName("dead0007", "gateway"), "docker-mcp-l4proxy-dead"},
			runLabel + "=live0007": {containerName("live0007", "gateway")},
		},
	}
	var out strings.Builder
	sweepAbandonedRun(context.Background(), f, home, home, &out)

	ops := f.Ops()
	gateway := slices.Index(ops, "RemoveForce:"+containerName("dead0007", "gateway"))
	helper := slices.Index(ops, "RemoveForce:docker-mcp-l4proxy-dead")
	network := slices.Index(ops, "NetworkRemove:"+networkName("dead0007"))
	if gateway < 0 || helper < 0 || network < 0 || network < gateway || network < helper {
		t.Fatalf("want the dead run's containers removed, then its network: %v", ops)
	}
	for _, op := range ops {
		if strings.Contains(op, "live0007") && !strings.HasPrefix(op, "PSByLabel:") && !strings.HasPrefix(op, "NetworksByLabel:") {
			t.Errorf("the sweep touched a live run: %s", op)
		}
	}
	if !strings.Contains(out.String(), "removed 2 container(s) of 1 run(s) whose process had died: dead0007") {
		t.Errorf("the sweep said %q", out.String())
	}
	t.Run("a container docker would not remove", theSweepTellsAContainerDockerWouldNotRemove)
	t.Run("a run the container sweep took by its owner labels", aRunSweptByItsContainersIsNotSweptAgainByItsLock)
}

// A container docker will not remove is told as one left behind, never as
// removed.
func theSweepTellsAContainerDockerWouldNotRemove(t *testing.T) {
	home := t.TempDir()
	killRun(t, startLockedRun(t, filepath.Join(home, "runs", "dead0107"), false))
	f := &removeFails{Fake: &dockerx.Fake{ByLabel: map[string][]string{
		runLabel + "=dead0107": {containerName("dead0107", "gateway"), "docker-mcp-l4proxy-stuck"},
	}}, name: "docker-mcp-l4proxy-stuck"}
	var out strings.Builder
	sweepAbandonedRun(context.Background(), f, home, home, &out)
	if !strings.Contains(out.String(), "removed 1 container(s) of 1 run(s) whose process had died: dead0107") {
		t.Errorf("the sweep said %q", out.String())
	}
	if !strings.Contains(out.String(), "warning: could not remove 1 container(s) a run whose process had died left behind: docker-mcp-l4proxy-stuck (docker rm -fv <name>)") {
		t.Errorf("the sweep did not name the container it could not remove: %q", out.String())
	}
}

// removeFails is a client that cannot remove one container.
type removeFails struct {
	*dockerx.Fake
	name string
}

func (r *removeFails) RemoveForce(ctx context.Context, name string) error {
	if name == r.name {
		return errors.New("the daemon would not remove it")
	}
	return r.Fake.RemoveForce(ctx, name)
}

// A run the container sweep already took by its owner labels is not swept
// again by its free lock.
func aRunSweptByItsContainersIsNotSweptAgainByItsLock(t *testing.T) {
	dead := deadOwner(t)
	home := t.TempDir()
	killRun(t, startLockedRun(t, filepath.Join(home, "runs", "dead0108"), false))
	f := &dockerx.Fake{Containers: []dockerx.Labeled{{Name: containerName("dead0108", "gateway"), Labels: withRun(dead, "dead0108")}}}
	sweepAbandonedRun(context.Background(), f, home, home, nil)
	var removed, listed int
	for _, op := range f.Ops() {
		switch {
		case op == "NetworkRemove:"+networkName("dead0108"):
			removed++
		case op == "PSByLabel:"+runLabel+"=dead0108":
			listed++
		}
	}
	if removed != 1 || listed != 0 {
		t.Errorf("the run's network was removed %d time(s) and its containers listed %d time(s) again by the lock sweep, want 1 and 0: %v", removed, listed, f.Ops())
	}
}

// TestSweepRemovesARunOfAServiceContainerThatWasReplaced: a service that
// runs the CLI in a container of its own, and is replaced while a run is on,
// leaves the run's containers labelled by a pid namespace nothing can judge
// any more. The runner home outlives the service, and the run's free lock
// there proves it dead: its model proxy and its relays go, then its relay
// networks. A run of the old container that is still on holds its lock, and
// keeps everything.
func TestSweepRemovesARunOfAServiceContainerThatWasReplaced(t *testing.T) {
	home := t.TempDir()
	killRun(t, startLockedRun(t, filepath.Join(home, "runs", "dead0009"), false))
	startLockedRun(t, filepath.Join(home, "runs", "live0009"), false)
	replaced := map[string]string{owner.LabelHost: "boot.another-namespace.0.65532", owner.LabelPID: "7", owner.LabelStart: "1"}
	f := &dockerx.Fake{ByLabel: map[string][]string{}}
	for _, r := range []string{"dead0009", "live0009"} {
		proxy, relay := containerName(r, "proxy"), "docker-mcp-l4proxy-"+r
		f.Containers = append(f.Containers, dockerx.Labeled{Name: proxy, Labels: withRun(replaced, r)}, relayOf(relay, r))
		f.ByLabel[runLabel+"="+r] = []string{proxy, relay}
		internal, out := relayNetworks(r)
		for _, n := range []string{internal, out} {
			f.Networks = append(f.Networks, dockerx.Labeled{Name: n, Labels: map[string]string{runLabel: r}})
		}
	}
	sweepAbandonedRun(context.Background(), f, home, home, nil)

	ops := f.Ops()
	internal, out := relayNetworks("dead0009")
	last := max(slices.Index(ops, "RemoveForce:"+containerName("dead0009", "proxy")), slices.Index(ops, "RemoveForce:docker-mcp-l4proxy-dead0009"))
	for _, want := range []string{"RemoveForce:" + containerName("dead0009", "proxy"), "RemoveForce:docker-mcp-l4proxy-dead0009"} {
		if !slices.Contains(ops, want) {
			t.Errorf("missing %s in %v", want, ops)
		}
	}
	for _, n := range []string{internal, out} {
		if at := slices.Index(ops, "NetworkRemove:"+n); at < last {
			t.Errorf("%s removed at %d, want it after the run's containers at %d: %v", n, at, last, ops)
		}
	}
	for _, op := range ops {
		if strings.Contains(op, "live0009") {
			t.Errorf("the sweep touched a live run: %s", op)
		}
	}
	if pathExists(filepath.Join(home, "runs", "dead0009")) {
		t.Error("the dead run's directory is still there, with nothing of the run left")
	}
}

// TestADeadRunIsNotForgottenWhileItsContainersStand: the run's directory and
// its lock are all that name it, so they stay while docker will not remove a
// container or cannot list them, without the run's secrets; the next sweep
// finds the run again, and takes the directory once the containers are gone.
func TestADeadRunIsNotForgottenWhileItsContainersStand(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "runs", "dead0010")
	killRun(t, startLockedRun(t, dir, false))
	relay := "docker-mcp-l4proxy-dead0010"
	f := &dockerx.Fake{ByLabel: map[string][]string{runLabel + "=dead0010": {relay}}}
	for name, d := range map[string]dockerx.Client{
		"a container docker would not remove": &removeFails{Fake: f, name: relay},
		"a docker that cannot list":           listFails{Fake: f, label: runLabel + "=dead0010"},
	} {
		sweepAbandonedRun(context.Background(), d, home, home, nil)
		if !pathExists(filepath.Join(dir, RunLockFile)) {
			t.Fatalf("%s: the run's lock is gone, and nothing names the run any more", name)
		}
		if pathExists(runDirsAt(dir).secretsPath) {
			t.Errorf("%s: the run's secrets are still there", name)
		}
	}
	sweepAbandonedRun(context.Background(), f, home, home, nil)
	if !slices.Contains(f.Ops(), "RemoveForce:"+relay) {
		t.Errorf("the next sweep did not remove the relay: %v", f.Ops())
	}
	if pathExists(dir) {
		t.Error("the directory stayed after the run's last container went")
	}
}

// TestSweepReachesTheRunsOfEveryInstallInTheRunnerHome: a run that died
// under an earlier install of the release (a new built-in version installs
// beside the old one) is swept by a start from the new install: its files,
// its containers, then its networks. A live run under any other install
// keeps everything.
func TestSweepReachesTheRunsOfEveryInstallInTheRunnerHome(t *testing.T) {
	home := t.TempDir()
	install := func(name, ver string) string { return filepath.Join(home, "agents", "agentry", name, ver) }
	oldInstall, newInstall := install("assistant", "1.6.0-aaaaaaaaaaaa"), install("assistant", "1.7.0-bbbbbbbbbbbb")
	dead := filepath.Join(oldInstall, "runs", "dead0008")
	killRun(t, startLockedRun(t, dead, false))
	live := filepath.Join(install("coder", "1.3.0-cccccccccccc"), "runs", "live0008")
	startLockedRun(t, live, false)
	if err := os.MkdirAll(filepath.Join(newInstall, "runs"), 0o755); err != nil {
		t.Fatal(err)
	}
	labels := func(r string) map[string]string { return map[string]string{runLabel: r} }
	f := &dockerx.Fake{
		Networks: []dockerx.Labeled{
			{Name: networkName("dead0008"), Labels: labels("dead0008")},
			{Name: networkName("live0008"), Labels: labels("live0008")},
		},
		ByLabel: map[string][]string{
			runLabel + "=dead0008": {containerName("dead0008", "gateway")},
			runLabel + "=live0008": {containerName("live0008", "gateway")},
		},
	}
	// A delivery folder an earlier process left, older than any delivery in
	// flight, goes with the same sweep.
	oldDelivery := filepath.Join(newInstall, "delivery-123456")
	if err := os.Mkdir(oldDelivery, 0o755); err != nil {
		t.Fatal(err)
	}
	longAgo := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldDelivery, longAgo, longAgo); err != nil {
		t.Fatal(err)
	}
	// Dead runs reached only through a link standing in the place of the
	// install's namespace, name, version or runs folder are not followed.
	linked := map[string]string{}
	for i, link := range []string{
		filepath.Join(home, "agents", "ns-link"),
		filepath.Join(home, "agents", "agentry", "name-link"),
		filepath.Join(home, "agents", "agentry", "name-real", "ver-link"),
		filepath.Join(home, "agents", "agentry", "name-real", "ver-real", "runs"),
	} {
		id := "dead010" + strconv.Itoa(i)
		target := filepath.Join(home, "elsewhere"+strconv.Itoa(i))
		runsDir := filepath.Join(target, "runs", id)
		switch i {
		case 0:
			runsDir = filepath.Join(target, "name", "ver", "runs", id)
		case 1:
			runsDir = filepath.Join(target, "ver", "runs", id)
		case 3:
			runsDir = filepath.Join(target, id)
		}
		killRun(t, startLockedRun(t, runsDir, false))
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("no symbolic links here: %v", err)
		}
		linked[id] = runsDir
		f.ByLabel[runLabel+"="+id] = []string{containerName(id, "gateway")}
	}
	sweepAbandonedRun(context.Background(), f, newInstall, home, nil)
	if pathExists(oldDelivery) {
		t.Error("a stale delivery folder survived the run sweep")
	}
	for id, dir := range linked {
		if !pathExists(filepath.Join(dir, "cfg", "gateway", "secrets.env")) || slices.Contains(f.Ops(), "RemoveForce:"+containerName(id, "gateway")) {
			t.Errorf("the sweep followed a link out of the runner home to the dead run %s", id)
		}
	}

	ops := f.Ops()
	gateway := slices.Index(ops, "RemoveForce:"+containerName("dead0008", "gateway"))
	network := slices.Index(ops, "NetworkRemove:"+networkName("dead0008"))
	if gateway < 0 || network < gateway {
		t.Fatalf("want the earlier install's dead run's container removed, then its network: %v", ops)
	}
	if pathExists(dead) {
		t.Error("the earlier install's dead run directory survived")
	}
	if !pathExists(live) {
		t.Error("another install's live run directory was removed")
	}
	for _, op := range ops {
		if strings.Contains(op, "live0008") && !strings.HasPrefix(op, "PSByLabel:") && !strings.HasPrefix(op, "NetworksByLabel:") {
			t.Errorf("the sweep touched a live run: %s", op)
		}
	}
}
