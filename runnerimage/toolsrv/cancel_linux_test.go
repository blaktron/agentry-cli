//go:build linux

package toolsrv

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// cancelLine is the notice that the call with request id is cancelled.
func cancelLine(id int, reason string) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled",
		"params": map[string]any{"requestId": id, "reason": reason}})
	return string(b)
}

func (l *liveServer) cancel(id int, reason string) {
	l.t.Helper()
	if _, err := io.WriteString(l.in, cancelLine(id, reason)+"\n"); err != nil {
		l.t.Fatal(err)
	}
}

// running says whether process pid is alive: a zombie, killed and not yet
// reaped, is not.
func running(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// The state follows the command's closing parenthesis.
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i < 0 || i+2 >= len(s) || s[i+2] != 'Z'
}

// pidsIn waits for n process ids, one a line, in file.
func pidsIn(t *testing.T, file string, n int) []int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, _ := os.ReadFile(file)
		var pids []int
		for f := range strings.FieldsSeq(string(b)) {
			if pid, err := strconv.Atoi(f); err == nil {
				pids = append(pids, pid)
			}
		}
		if len(pids) >= n {
			return pids[:n]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the command did not write %d process ids", n)
	return nil
}

func execServer(t *testing.T) *server {
	t.Helper()
	spec := baseSpec(t)
	spec.FSWrite = Access{Enabled: true}
	spec.Exec = Exec{Commands: []string{"sh", "sleep"}}
	s := newTestServer(t, spec)
	s.confine = confinement{}
	return s
}

// anyServer runs any program the image holds.
func anyServer(t *testing.T) *server {
	t.Helper()
	spec := baseSpec(t)
	spec.FSWrite = Access{Enabled: true}
	spec.Exec = Exec{Any: true, ImagePath: true}
	s := newTestServer(t, spec)
	s.confine = confinement{}
	return s
}

// A cancelled run_command ends its program and everything the program
// started, and the call is answered as stopped, whether it runs a declared
// command or any program.
func TestACancelledCommandIsEndedWithWhatItStarted(t *testing.T) {
	for name, server := range map[string]func(*testing.T) *server{"a declared command": execServer, "any program": anyServer} {
		t.Run(name, func(t *testing.T) {
			s := server(t)
			pids := filepath.Join(s.spec.WorkspaceDir, "pids")
			l := serveLive(t, s)
			l.send(1, "run_command", map[string]any{"command": "sh", "args": []string{"-c",
				`echo started; echo $$ > "$1"; sleep 300 & echo $! >> "$1"; sleep 300`, "sh", pids}})
			started := pidsIn(t, pids, 2)
			l.cancel(1, "the turn was stopped")
			resp := l.answer(1)
			r := resultOf(t, resp)
			if r["isError"] != true || !strings.Contains(firstText(t, resp), `"sh" was stopped before it finished: the turn was stopped`) ||
				!strings.Contains(firstText(t, resp), "started") {
				t.Errorf("the answer: %v", r)
			}
			deadline := time.Now().Add(3 * time.Second)
			for _, pid := range started {
				for running(pid) && time.Now().Before(deadline) {
					time.Sleep(20 * time.Millisecond)
				}
				if running(pid) {
					t.Errorf("process %d still runs after the call was cancelled", pid)
				}
			}
		})
	}
}

// A call cancelled while it waits for a call before it is answered without
// running; a cancel notice for a call already answered does nothing.
func TestACallCancelledBeforeItStartsIsNotRun(t *testing.T) {
	s := execServer(t)
	pids := filepath.Join(s.spec.WorkspaceDir, "pids")
	l := serveLive(t, s)
	l.cancel(9, "for no call")
	l.send(1, "run_command", map[string]any{"command": "sh", "args": []string{"-c", `echo $$ > "$1"; sleep 300`, "sh", pids}})
	pidsIn(t, pids, 1)
	// A write waits behind the command, which holds the server alone.
	l.send(2, "fs_write", map[string]any{"path": "late.txt", "content": "written"})
	l.none("the write was answered while the command ran")
	l.cancel(2, "the turn was stopped")
	l.cancel(1, "the turn was stopped")
	if got := firstText(t, l.answer(2)); !strings.Contains(got, "fs_write: not run: it was cancelled before it started (the turn was stopped)") {
		t.Errorf("the waiting call's answer: %q", got)
	}
	l.answer(1)
	// A notice for a call already answered does nothing: the next call
	// runs.
	l.cancel(1, "again")
	l.send(3, "fs_write", map[string]any{"path": "after.txt", "content": "written"})
	if r := resultOf(t, l.answer(3)); r["isError"] == true {
		t.Errorf("the call after a stale notice: %v", r)
	}
	if _, err := os.Stat(filepath.Join(s.spec.WorkspaceDir, "late.txt")); !os.IsNotExist(err) {
		t.Errorf("the cancelled write ran: %v", err)
	}
}
