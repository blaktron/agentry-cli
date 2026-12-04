package toolsrv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/runnerimage/webscan"
)

// quietTime is how long a test waits to see that nothing more happens.
const quietTime = 200 * time.Millisecond

// liveServer is a tools server answering on a pipe: each request line is sent as
// it is written, and each response arrives on resps as it leaves.
type liveServer struct {
	t     *testing.T
	in    *os.File
	resps chan map[string]any
	seen  map[float64]map[string]any
}

// responseLines hands each response line, written whole by writeMsg, to
// resps.
type responseLines chan map[string]any

func (l responseLines) Write(b []byte) (int, error) {
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return 0, err
	}
	l <- m
	return len(b), nil
}

func serveLive(t *testing.T, s *server) *liveServer {
	t.Helper()
	// A pipe of the system's, so a request is written whether or not the
	// server is reading.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	resps := make(chan map[string]any, 64)
	s.out = responseLines(resps)
	done := make(chan error, 1)
	go func() { done <- s.serve(pr) }()
	t.Cleanup(func() {
		_ = pw.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the server did not finish its calls")
		}
		_ = pr.Close()
	})
	return &liveServer{t: t, in: pw, resps: resps, seen: map[float64]map[string]any{}}
}

func (l *liveServer) send(id int, tool string, args map[string]any) {
	l.t.Helper()
	if _, err := io.WriteString(l.in, callLine(id, tool, args)+"\n"); err != nil {
		l.t.Fatal(err)
	}
}

// answer waits for the response to request id.
func (l *liveServer) answer(id int) map[string]any {
	l.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if m, ok := l.seen[float64(id)]; ok {
			return m
		}
		select {
		case m := <-l.resps:
			n, _ := m["id"].(float64)
			l.seen[n] = m
		case <-deadline:
			l.t.Fatalf("no answer to call %d", id)
			return nil
		}
	}
}

// none says no response arrives in the quiet time.
func (l *liveServer) none(what string) {
	l.t.Helper()
	select {
	case m := <-l.resps:
		l.t.Fatalf("%s, but call %v was answered", what, m["id"])
	case <-time.After(quietTime):
	}
}

// heldChecks holds every call at the point between the check of a name and
// its use (afterCheck): the call reports itself on entered and goes on once
// it takes a release. Once the test ends every call goes on.
type heldChecks struct {
	entered chan string
	release chan struct{}
	free    chan struct{}
	freed   sync.Once
}

func holdChecks(t *testing.T, s *server) *heldChecks {
	t.Helper()
	h := &heldChecks{entered: make(chan string, 64), release: make(chan struct{}), free: make(chan struct{})}
	s.afterCheck = func(root string) {
		h.entered <- root
		select {
		case <-h.release:
		case <-h.free:
		}
	}
	return h
}

// let lets one held call go on.
func (h *heldChecks) let(t *testing.T) {
	t.Helper()
	select {
	case h.release <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("no call was held to let go on")
	}
}

// letGo lets every call held, and every later one, go on.
func (h *heldChecks) letGo() { h.freed.Do(func() { close(h.free) }) }

// arrive waits for n calls to reach their check.
func (h *heldChecks) arrive(t *testing.T, n int) {
	t.Helper()
	for i := range n {
		select {
		case <-h.entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("%d of %d calls reached their check", i, n)
		}
	}
}

// noMore says no further call reaches its check in the quiet time.
func (h *heldChecks) noMore(t *testing.T, what string) {
	t.Helper()
	select {
	case root := <-h.entered:
		t.Fatalf("%s, but a call checked a name in %s", what, root)
	case <-time.After(quietTime):
	}
}

// workspaceServer is a tools server that reads and writes the workspace,
// which holds the files named.
func workspaceServer(t *testing.T, files ...string) *server {
	t.Helper()
	spec := baseSpec(t)
	spec.FSRead = Access{Enabled: true}
	spec.FSWrite = Access{Enabled: true}
	for _, f := range files {
		mustWrite(t, filepath.Join(spec.WorkspaceDir, f), []byte("text of "+f))
	}
	return newTestServer(t, spec)
}

func readArgs(path string) map[string]any { return map[string]any{"path": path} }

// Eight reads sent at once are all under way together, so seven come back
// while the eighth is held open: the batch takes the longest read's time.
func TestReadsSentTogetherAreAnsweredSideBySide(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	s := workspaceServer(t, names...)
	h := holdChecks(t, s)
	l := serveLive(t, s)
	defer h.letGo()
	for i, n := range names {
		l.send(i+1, ToolFSRead, readArgs(n))
	}
	h.arrive(t, len(names))
	for range len(names) - 1 {
		h.let(t)
	}
	answered := 0
	for answered < len(names)-1 {
		select {
		case m := <-l.resps:
			if r := resultOf(t, m); r["isError"] != false {
				t.Fatalf("a read failed: %v", r)
			}
			answered++
		case <-time.After(5 * time.Second):
			t.Fatalf("%d reads answered while one was held", answered)
		}
	}
	l.none("one read is still held")
	h.let(t)
	if r := resultOf(t, <-l.resps); r["isError"] != false {
		t.Fatalf("the held read: %v", r)
	}
}

// No more than maxSharedCalls reads run at once; the next starts when one
// ends.
func TestAtMostEightReadsRunAtOnce(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
	s := workspaceServer(t, names...)
	h := holdChecks(t, s)
	l := serveLive(t, s)
	defer h.letGo()
	for i, n := range names {
		l.send(i+1, ToolFSRead, readArgs(n))
	}
	h.arrive(t, maxSharedCalls)
	h.noMore(t, fmt.Sprintf("%d reads are running", maxSharedCalls))
	h.let(t)
	h.arrive(t, 1)
	h.noMore(t, "one read ended and one began")
}

// A call that can change the tree runs alone: reads sent after a held
// write check nothing until it has returned, and a write sent after a held
// read checks nothing until the read has.
func TestNoNameIsCheckedWhileAWriteRuns(t *testing.T) {
	t.Run("reads wait for a write", func(t *testing.T) {
		s := workspaceServer(t, "a", "b", "c")
		h := holdChecks(t, s)
		l := serveLive(t, s)
		defer h.letGo()
		l.send(1, ToolFSWrite, map[string]any{"path": "a", "content": "new"})
		for i, n := range []string{"a", "b", "c"} {
			l.send(i+2, ToolFSRead, readArgs(n))
		}
		h.arrive(t, 1)
		h.noMore(t, "the write is held")
		l.none("the write is held")
		h.let(t)
		if r := resultOf(t, l.answer(1)); r["isError"] != false {
			t.Fatalf("the write: %v", r)
		}
		h.arrive(t, 3)
		for range 3 {
			h.let(t)
		}
		// A read sent after the write reads what it wrote.
		if text := firstText(t, l.answer(2)); !strings.Contains(text, "new") {
			t.Fatalf("the read after the write = %q", text)
		}
		l.answer(3)
		l.answer(4)
	})
	t.Run("a write waits for reads", func(t *testing.T) {
		s := workspaceServer(t, "a", "b")
		h := holdChecks(t, s)
		l := serveLive(t, s)
		defer h.letGo()
		l.send(1, ToolFSRead, readArgs("a"))
		l.send(2, ToolFSRead, readArgs("b"))
		l.send(3, ToolFSWrite, map[string]any{"path": "a", "content": "new"})
		l.send(4, ToolFSRead, readArgs("a"))
		h.arrive(t, 2)
		h.noMore(t, "two reads are held")
		h.let(t)
		h.noMore(t, "one read is still held")
		h.let(t)
		l.answer(1)
		l.answer(2)
		h.arrive(t, 1)
		h.noMore(t, "the write is held")
		h.let(t)
		l.answer(3)
		h.arrive(t, 1)
		h.let(t)
		if text := firstText(t, l.answer(4)); !strings.Contains(text, "new") {
			t.Fatalf("the read after the write = %q", text)
		}
	})
}

func firstText(t *testing.T, resp map[string]any) string {
	t.Helper()
	text, _ := resultOf(t, resp)["content"].([]any)[0].(map[string]any)["text"].(string)
	return text
}

// What every call records holds when many run at once: each call has one
// line in the calls ledger, and of the reads of one page in one turn exactly
// one is answered with the page and the others with the stub. The first
// eight reads are held until all are under way, so they run together.
func TestWhatCallsRecordHoldsWhenTheyRunTogether(t *testing.T) {
	spec := callsSpec(t)
	spec.FSRead = Access{Enabled: true}
	spec.TurnFile = filepath.Join(t.TempDir(), "turn")
	mustWrite(t, spec.TurnFile, []byte("1"))
	files := []string{"a", "b", "c", "d"}
	for _, f := range files {
		mustWrite(t, filepath.Join(spec.WorkspaceDir, f), []byte("text of "+f))
	}
	s := newTestServer(t, spec)
	h := holdChecks(t, s)
	l := serveLive(t, s)
	defer h.letGo()
	const each = 6
	calls := each * len(files)
	for i := range calls {
		l.send(i+1, ToolFSRead, readArgs(files[i%len(files)]))
	}
	h.arrive(t, maxSharedCalls)
	h.letGo()
	pages, stubs := map[string]int{}, map[string]int{}
	for i := range calls {
		f := files[i%len(files)]
		switch text := firstText(t, l.answer(i+1)); {
		case strings.HasPrefix(text, RereadStub):
			stubs[f]++
		case strings.Contains(text, "text of "+f):
			pages[f]++
		default:
			t.Fatalf("call %d answered %q", i+1, text)
		}
	}
	for _, f := range files {
		if pages[f] != 1 || stubs[f] != each-1 {
			t.Errorf("%s: %d pages and %d stubs, want 1 and %d", f, pages[f], stubs[f], each-1)
		}
	}
	got := readCalls(t, spec.Calls.Ledger)
	if len(got) != calls {
		t.Fatalf("the ledger has %d lines for %d calls", len(got), calls)
	}
	for _, e := range got {
		if e != (CallEntry{Tool: ToolFSRead, OK: true}) {
			t.Errorf("ledger line %+v", e)
		}
	}
}

// blockingScanner holds every scan until released and counts them.
type blockingScanner struct {
	scans   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (b *blockingScanner) Scan(_ context.Context, _ webscan.Source, _ string) webscan.Result {
	b.scans.Add(1)
	b.entered <- struct{}{}
	<-b.release
	return passAll
}

// Two reads of one input at once spend one scan of the person's key: the
// second waits for the first's verdict.
func TestTwoReadsOfAnInputAtOnceScanItOnce(t *testing.T) {
	sc := &blockingScanner{entered: make(chan struct{}, 4), release: make(chan struct{})}
	s, spec := reviewServer(t, sc, &fakeAsker{})
	mustWrite(t, filepath.Join(spec.InputsDir, "notes.md"), []byte("plain notes"))
	l := serveLive(t, s)
	var once sync.Once
	defer once.Do(func() { close(sc.release) })
	l.send(1, ToolReadInput, readArgs("notes.md"))
	l.send(2, ToolReadInput, readArgs("notes.md"))
	select {
	case <-sc.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no scan began")
	}
	select {
	case <-sc.entered:
		t.Fatal("a second scan of the same input began")
	case <-time.After(quietTime):
	}
	once.Do(func() { close(sc.release) })
	for _, id := range []int{1, 2} {
		if text := firstText(t, l.answer(id)); !strings.Contains(text, "plain notes") && !strings.HasPrefix(text, RereadStub) {
			t.Errorf("read %d = %q", id, text)
		}
	}
	if n := sc.scans.Load(); n != 1 {
		t.Fatalf("%d scans", n)
	}
	if led := reviewLedgerOf(t, spec); len(led) != 1 {
		t.Fatalf("review ledger %+v", led)
	}
}
