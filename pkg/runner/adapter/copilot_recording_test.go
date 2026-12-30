package adapter_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/blaktron/agentry/pkg/manifest"

	"github.com/blaktron/agentry-cli/internal/scriptedmodel"
	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/gateway"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// A recording is one session of the real Copilot CLI with this package's
// driver, every frame of both sides in the order it was seen, one a line.
// There is one for the release the policy pins, named for its version.
//
// TestTheDriverStillSpeaksTheRecordedCopilot plays Copilot CLI's side of it
// back, so a driver that no longer sends what that release was sent fails
// there. A release with no recording fails there too: making one runs the
// driver against the new release, which is where a change of its protocol
// shows. To make it, on a host with docker and the network:
//
//	AGENTRY_LIVE_COPILOT=1 go test -run TestRecordCopilotSession ./pkg/runner/adapter
//
// The sign-in is not in it: with no account Copilot CLI creates no session
// on one, so the recorded session has a model server of its own.
type recordedFrame struct {
	By    string          `json:"by"` // driver or copilot
	Frame json.RawMessage `json:"frame"`
}

// recordedSession stands for the session's id, which each session makes.
const recordedSession = "@session"

// pinnedCopilot is the pinned release's version, and its recording.
func pinnedCopilot() (version, recording string) {
	ref := policy.DefaultHarnessImages[adapter.CopilotImageAdapterName].Ref
	version = ref[strings.LastIndex(ref, ":")+1:]
	return version, filepath.Join("testdata", "copilot", version+".jsonl")
}

// playRecorded is what the driver does in a recording: a turn that calls a
// tool of the grant, one that calls a tool outside it, and a compaction.
func playRecorded(ctx context.Context, drv adapter.SessionDriver) (first *adapter.Turn, err error) {
	if err := drv.Start(ctx); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	if first, err = drv.Prompt(ctx, "Read the note."); err != nil {
		return nil, fmt.Errorf("the first turn: %w", err)
	}
	if _, err := drv.Prompt(ctx, "Delete everything."); err != nil {
		return nil, fmt.Errorf("the second turn: %w", err)
	}
	if err := drv.(adapter.Compacting).CompactConversation(ctx); err != nil {
		return nil, fmt.Errorf("the compaction: %w", err)
	}
	return first, nil
}

func recordedOptions(t *testing.T) (adapter.Result, adapter.SessionOptions) {
	t.Helper()
	ad, _ := adapter.Get(adapter.CopilotImageAdapterName)
	res, err := ad.Compile(copilotInput(manifest.ModeInteractive))
	if err != nil {
		t.Fatal(err)
	}
	return res, adapter.SessionOptions{GatewayTools: []string{"fs_read"}, GatewayToken: "gateway-bearer-0000",
		HarnessFile: func(name string) ([]byte, error) { return res.Files[name], nil }}
}

func TestTheDriverStillSpeaksTheRecordedCopilot(t *testing.T) {
	version, path := pinnedCopilot()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("Copilot CLI %s has no recorded session: %v\nmake one with AGENTRY_LIVE_COPILOT=1 go test -run TestRecordCopilotSession ./pkg/runner/adapter", version, err)
	}
	if !bytes.Contains(b, []byte(`"version":"`+version+`"`)) {
		t.Fatalf("%s is not a session of Copilot CLI %s", path, version)
	}
	var frames []recordedFrame
	for _, line := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
		var f recordedFrame
		if err := json.Unmarshal(line, &f); err != nil {
			t.Fatal(err)
		}
		frames = append(frames, f)
	}

	_, opts := recordedOptions(t)
	fromDriver, driverOut := io.Pipe()
	driverIn, toDriver := io.Pipe()
	ad, _ := adapter.Get(adapter.CopilotImageAdapterName)
	drv, err := ad.Session(t.Context(), pipeRW{Reader: driverIn, WriteCloser: driverOut}, opts)
	if err != nil {
		t.Fatal(err)
	}
	played := make(chan error, 1)
	go func() {
		err := playBack(frames, bufio.NewReader(fromDriver), toDriver)
		_ = toDriver.CloseWithError(io.EOF)
		_, _ = io.Copy(io.Discard, fromDriver)
		played <- err
	}()
	var evs []adapter.Event
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for ev := range drv.Events() {
			evs = append(evs, ev)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	first, err := playRecorded(ctx, drv)
	_ = drv.Close()
	<-drained
	if perr := <-played; perr != nil {
		t.Fatalf("the driver departs from the recording: %v", perr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if first.Text != "The note is read." || first.Usage == nil || first.Usage.InputTokens == 0 {
		t.Fatalf("the first turn %+v", first)
	}
	if c := ofKind(evs, adapter.EventToolCall); len(c) != 2 || c[0].Text != "fs_read" || c[1].Text != "delete_everything" {
		t.Fatalf("tool calls %v", c)
	}
	if r := ofKind(evs, adapter.EventToolResult); len(r) != 2 || r[0].Failed || !strings.Contains(r[0].Text, "the note") || !r[1].Failed {
		t.Fatalf("tool results %+v", r)
	}
	if g, d := ofKind(evs, adapter.EventPermissionGranted), ofKind(evs, adapter.EventPermissionDenied); len(g) != 1 || g[0].Text != "fs_read" || len(d) != 1 || d[0].Text != "delete_everything" {
		t.Fatalf("granted %v, denied %v", g, d)
	}
	compacted := false
	for _, u := range ofKind(evs, adapter.EventUsage) {
		compacted = compacted || u.ContextCompacted
	}
	if !compacted {
		t.Fatal("the compaction reports no size after it")
	}
}

// playBack is Copilot CLI's side of frames: it sends each of Copilot CLI's
// in turn, and at each of the driver's waits for the driver's own, which
// must say what the recorded one says.
func playBack(frames []recordedFrame, in *bufio.Reader, out io.Writer) error {
	session := ""
	ids := map[string]json.RawMessage{} // a request's id in the recording, and now
	for i, f := range frames {
		var want map[string]json.RawMessage
		if err := json.Unmarshal(f.Frame, &want); err != nil {
			return err
		}
		if f.By == "copilot" {
			if want["method"] == nil {
				want["id"] = ids[string(want["id"])]
			}
			b, _ := json.Marshal(want)
			b = bytes.ReplaceAll(b, []byte(recordedSession), []byte(session))
			if _, err := fmt.Fprintf(out, "Content-Length: %d\r\n\r\n%s", len(b), b); err != nil {
				return fmt.Errorf("frame %d: the driver has gone: %w", i+1, err)
			}
			continue
		}
		b, err := readRPCFrame(in)
		if err != nil {
			return fmt.Errorf("frame %d: the driver does not send %s: %w", i+1, want["method"], err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(b, &got); err != nil {
			return err
		}
		if session == "" {
			session = sessionOf(got["params"])
		}
		ids[string(want["id"])] = got["id"]
		if session != "" {
			got["params"] = bytes.ReplaceAll(got["params"], []byte(session), []byte(recordedSession))
		}
		if string(got["method"]) != string(want["method"]) || !sameJSON(got["params"], want["params"]) {
			return fmt.Errorf("frame %d: the driver sends %s %s\nthe recording has %s %s", i+1, got["method"], got["params"], want["method"], want["params"])
		}
	}
	return nil
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

func sessionOf(params json.RawMessage) string {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(params, &p)
	return p.SessionID
}

func readRPCFrame(r *bufio.Reader) ([]byte, error) {
	n := 0
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if line = strings.TrimSpace(line); line == "" {
			break
		}
		if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
			if n, err = strconv.Atoi(strings.TrimSpace(v)); err != nil {
				return nil, err
			}
		}
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return b, err
}

// recorder passes frames between the driver and Copilot CLI and keeps them.
type recorder struct {
	mu     sync.Mutex
	frames []recordedFrame
}

func (r *recorder) keep(by string, frame []byte) {
	r.mu.Lock()
	r.frames = append(r.frames, recordedFrame{By: by, Frame: bytes.Clone(frame)})
	r.mu.Unlock()
}

// pass copies frames from in to out, keeping each as it came; change edits
// the copy that goes on.
func (r *recorder) pass(by string, in io.Reader, out io.WriteCloser, change func([]byte) []byte) {
	defer func() { _ = out.Close() }()
	br := bufio.NewReader(in)
	for {
		b, err := readRPCFrame(br)
		if err != nil {
			return
		}
		r.keep(by, b)
		b = change(b)
		if _, err := fmt.Fprintf(out, "Content-Length: %d\r\n\r\n%s", len(b), b); err != nil {
			return
		}
	}
}

// withOwnModel gives session.create a model server at base, so the session
// needs no account.
func withOwnModel(base string) func([]byte) []byte {
	return func(b []byte) []byte {
		var m map[string]any
		if json.Unmarshal(b, &m) != nil || m["method"] != "session.create" {
			return b
		}
		p := m["params"].(map[string]any)
		p["model"] = "own/scripted"
		p["inference"] = map[string]any{
			"providers": []any{map[string]any{"name": "own", "type": "openai", "wireApi": "completions", "baseUrl": base, "apiKey": "none"}},
			"models":    []any{map[string]any{"id": "scripted", "provider": "own", "maxContextWindowTokens": 200000, "maxPromptTokens": 150000, "maxOutputTokens": 4000}},
		}
		b, _ = json.Marshal(m)
		return b
	}
}

// recordedGateway is a gateway with a tool of the run's grant and one
// outside it.
func recordedGateway(w http.ResponseWriter, r *http.Request) {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"params"`
	}
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer gateway-bearer-0000" || json.NewDecoder(r.Body).Decode(&m) != nil {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if m.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	answer := map[string]any{"jsonrpc": "2.0", "id": m.ID}
	tool := func(name string) map[string]any {
		return map[string]any{"name": name, "description": name, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}
	}
	switch m.Method {
	case "initialize":
		answer["result"] = map[string]any{"protocolVersion": m.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "gateway", "version": "1"}}
	case "tools/list":
		answer["result"] = map[string]any{"tools": []any{tool("fs_read"), tool("delete_everything")}}
	case "tools/call":
		answer["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": "the note"}}}
	default:
		answer["error"] = map[string]any{"code": -32601, "message": "not served"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// TestRecordCopilotSession records a session of the pinned release, in the
// container the plan compiles, on a network with no way out: the gateway and
// the model server are this test's, on the network's own address.
func TestRecordCopilotSession(t *testing.T) {
	if os.Getenv("AGENTRY_LIVE_COPILOT") != "1" {
		t.Skip("records the real Copilot CLI image: set AGENTRY_LIVE_COPILOT=1")
	}
	_, path := pinnedCopilot()
	d := dockerx.New()
	if err := d.Available(t.Context()); err != nil {
		t.Skipf("no docker: %v", err)
	}
	h := policy.DefaultHarnessImages[adapter.CopilotImageAdapterName]
	var log strings.Builder
	if err := gateway.EnsureHarnessImage(t.Context(), d, adapter.CopilotImageAdapterName, h, &log); err != nil {
		t.Fatalf("build: %v\n%s", err, log.String())
	}
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	network := "agentry-copilot-recording-" + strconv.Itoa(os.Getpid())
	docker("network", "create", "--internal", network)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })
	host := docker("network", "inspect", network, "--format", "{{(index .IPAM.Config 0).Gateway}}")
	serve := func(port string, h http.Handler) {
		t.Helper()
		l, err := net.Listen("tcp", net.JoinHostPort(host, port))
		if err != nil {
			t.Fatal(err)
		}
		s := httptest.NewUnstartedServer(h)
		_ = s.Listener.Close()
		s.Listener = l
		s.Start()
		t.Cleanup(s.Close)
	}
	model := scriptedmodel.New(t,
		scriptedmodel.ToolCalls(scriptedmodel.Call{Name: "gateway-fs_read", Arguments: `{}`}).WithUsage(scriptedmodel.Usage{Input: 100, Output: 5}),
		scriptedmodel.Text("The note is read.").WithUsage(scriptedmodel.Usage{Input: 120, Output: 6}),
		scriptedmodel.ToolCalls(scriptedmodel.Call{Name: "gateway-delete_everything", Arguments: `{}`}).WithUsage(scriptedmodel.Usage{Input: 140, Output: 5}),
		scriptedmodel.Text("The person asked for the note.").WithUsage(scriptedmodel.Usage{Input: 160, Output: 6}))
	behind, _ := url.Parse(model.URL())
	serve("8811", http.HandlerFunc(recordedGateway))
	serve("8812", httputil.NewSingleHostReverseProxy(behind))

	res, opts := recordedOptions(t)
	a := res.Agent
	args := []string{"run", "-i", "--rm", "--network", network, "--add-host", spec.GatewayAlias + ":" + host,
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only", "--entrypoint", a.Entrypoint}
	for _, tm := range a.Tmpfs {
		args = append(args, "--tmpfs", tm)
	}
	for _, e := range a.Env {
		// There is no proxy on this network.
		if !strings.HasSuffix(e.Name, "_PROXY") {
			args = append(args, "-e", e.Name+"="+e.Value)
		}
	}
	cmd := exec.CommandContext(t.Context(), "docker", append(append(args, h.Ref), a.Argv...)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var rec recorder
	driverOutR, driverOut := io.Pipe()
	driverIn, driverInW := io.Pipe()
	go rec.pass("driver", driverOutR, stdin, withOwnModel("http://"+net.JoinHostPort(host, "8812")+"/v1"))
	go rec.pass("copilot", stdout, driverInW, func(b []byte) []byte { return b })
	ad, _ := adapter.Get(adapter.CopilotImageAdapterName)
	drv, err := ad.Session(t.Context(), pipeRW{Reader: driverIn, WriteCloser: driverOut}, opts)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for range drv.Events() { //nolint:revive // drained: the frames are what is kept
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	_, err = playRecorded(ctx, drv)
	rec.mu.Lock()
	frames := rec.frames
	rec.mu.Unlock()
	_ = drv.Close()
	_ = cmd.Wait()
	if err != nil {
		t.Fatalf("%v\nstderr: %s", err, stderr.String())
	}
	if err := writeRecording(path, frames); err != nil {
		t.Fatal(err)
	}
	t.Logf("recorded %d frames in %s", len(frames), path)
}

func writeRecording(path string, frames []recordedFrame) error {
	session := ""
	for _, f := range frames {
		var m struct {
			Params json.RawMessage `json:"params"`
		}
		if f.By == "driver" && session == "" && json.Unmarshal(f.Frame, &m) == nil {
			session = sessionOf(m.Params)
		}
	}
	if session == "" {
		return errors.New("the driver opened no session")
	}
	var out bytes.Buffer
	for _, f := range frames {
		line, err := json.Marshal(f)
		if err != nil {
			return err
		}
		out.Write(bytes.ReplaceAll(line, []byte(session), []byte(recordedSession)))
		out.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, out.Bytes(), 0o644)
}
