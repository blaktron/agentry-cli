package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

// hubParams is a persistent plan whose browser AI Review reads.
func hubParams(t *testing.T) (Params, *runDirs, *dockerx.Fake) {
	t.Helper()
	p, f := fixtureEdited(t, nil, nil)
	p.Plan.Browser = &spec.BrowserSpec{Image: "ghcr.io/x/agentry-browser@sha256:aa", Hub: true}
	p.Plan.Capabilities.Browser = &spec.BrowserCap{Public: true, Agreed: true, Persistent: true, Reviewed: true}
	rd := &runDirs{cfg: t.TempDir(), root: t.TempDir(), engine: dockerx.LocalDockerEngine()}
	rd.browser = &browserRun{proxy: "agentry-hub0000-browse-proxy"}
	if err := os.MkdirAll(filepath.Join(rd.cfg, "gateway"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rd.browserOutDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	ts := toolsrv.Spec{SpecVersion: toolsrv.SpecVersion, WorkspaceDir: "/w", OutDir: "/out", BrowserHub: &toolsrv.BrowserHub{Dir: spec.BrowserOutMount}}
	b, _ := json.Marshal(ts)
	if err := os.WriteFile(filepath.Join(rd.cfg, "gateway", "toolspec.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	f.LogsByName = map[string]string{"agentry-hub0000-browser": "Listening on http://localhost:8931\n"}
	return p, rd, f
}

func TestTheBrowserHubRunsTheServerAloneBesideTheProxy(t *testing.T) {
	p, rd, f := hubParams(t)
	td := &teardown{d: f, stderr: os.Stderr}
	if err := startBrowserHub(context.Background(), f, p, rd, td, "hub0000"); err != nil {
		t.Fatal(err)
	}
	net := "agentry-hub0000-browser"
	if !slices.ContainsFunc(f.NetworkState(), func(n dockerx.Labeled) bool { return n.Name == net }) {
		t.Fatalf("no browser network: %+v", f.NetworkState())
	}
	proxy, ok := f.FindRun("-browse-proxy")
	if !ok || proxy.Network != net || !strings.Contains(strings.Join(proxy.Argv, " "), "--browse-public") {
		t.Fatalf("the browse proxy: %+v", proxy)
	}
	server, ok := f.FindRun("-browser")
	if !ok {
		t.Fatal("no browser server")
	}
	argv := strings.Join(server.Argv, " ")
	for _, want := range []string{"--port 8931", "--proxy-server http://agentry-hub0000-browse-proxy:3128", "--output-dir /out-browser"} {
		if !strings.Contains(argv, want) {
			t.Errorf("browser argv %q lacks %q", argv, want)
		}
	}
	if strings.Contains(argv, "--secrets") {
		t.Errorf("the browser is given a secrets file: %s", argv)
	}
	// It is on its own internal network alone, with no capability, a read-only
	// root, and nothing of the agent's: its one writable folder is its own.
	if server.Network != net || len(server.ExtraNetworks) != 0 || !server.ReadOnly || !slices.Contains(server.CapDrop, "ALL") || !server.NoNewPrivileges || server.SeccompProfile == "" {
		t.Errorf("the browser server: %+v", server)
	}
	for _, m := range server.Mounts {
		switch m.Target {
		case "/etc/agentry-run/browser.json":
			if !m.ReadOnly {
				t.Error("the config is writable")
			}
		case "/out-browser":
			if m.ReadOnly || m.Source != rd.browserOutDir() {
				t.Errorf("the output folder: %+v", m)
			}
		default:
			t.Errorf("the browser server is given %+v", m)
		}
	}
	if len(server.Env) != 1 || server.Env["HOME"] == "" {
		t.Errorf("the browser's environment: %v", server.Env)
	}
	// The route out is the proxy's, through the default bridge; the browser
	// is never connected to it.
	var connected []string
	for _, c := range f.Calls {
		if c.Op == "NetworkConnect" {
			connected = append(connected, c.Arg)
		}
	}
	if len(connected) != 1 || !strings.Contains(connected[0], "browse-proxy") {
		t.Errorf("networks connected: %v", connected)
	}
	// The tools server is told where the browser is.
	b, _ := os.ReadFile(filepath.Join(rd.cfg, "gateway", "toolspec.json"))
	var ts toolsrv.Spec
	if err := json.Unmarshal(b, &ts); err != nil || ts.BrowserHub == nil || !strings.HasPrefix(ts.BrowserHub.URL, "http://172.30.0.") || !strings.HasSuffix(ts.BrowserHub.URL, ":8931/mcp") {
		t.Errorf("the tools spec's hub: %+v (%v)", ts.BrowserHub, err)
	}
}

func TestTheBrowserHubIsNotStartedForAGatewayBrowser(t *testing.T) {
	p, rd, f := hubParams(t)
	p.Plan.Browser.Hub = false
	if err := startBrowserHub(context.Background(), f, p, rd, &teardown{d: f}, "hub0000"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.FindRun("-browser"); ok || len(f.NetworkState()) != 0 {
		t.Error("a browser the gateway runs was started by the engine")
	}
}

func TestTheBrowserHubStopsWhenTheServerNeverListens(t *testing.T) {
	p, rd, f := hubParams(t)
	delete(f.LogsByName, "agentry-hub0000-browser")
	prev := browserHubReadyWait
	browserHubReadyWait = 1
	t.Cleanup(func() { browserHubReadyWait = prev })
	err := startBrowserHub(context.Background(), f, p, rd, &teardown{d: f}, "hub0000")
	if err == nil || !strings.Contains(err.Error(), "did not start listening") {
		t.Fatalf("got %v", err)
	}
}

func TestAReviewedBrowserNeedsTheScannerAndTheFilter(t *testing.T) {
	p, _, _ := hubParams(t)
	p.Plan.Capabilities.Browser = &spec.BrowserCap{Public: true, Agreed: true, Persistent: true, Reviewed: true}
	if !webNeeded(p.Plan.Capabilities) {
		t.Error("a reviewed browser needs no scanner")
	}
	p.Web = nil
	if err := checkWeb(p); err == nil || !strings.Contains(err.Error(), "no scanner") {
		t.Errorf("a reviewed browser with no scanner: %v", err)
	}
	p.Web = &WebRun{Scan: toolsrv.WebScanUnreviewed}
	if err := checkWeb(p); err == nil {
		t.Error("a reviewed browser run with the unreviewed scanner")
	}
	p.Web = &WebRun{Scan: toolsrv.WebScanJev, JevKey: "k"}
	if err := checkWeb(p); err != nil {
		t.Errorf("a reviewed browser with a key: %v", err)
	}
	if !p.Plan.Capabilities.ToolsReachPastHost() {
		t.Error("the tools server that reads the browser has no way to AI Review")
	}
	if browserHubNetworkOf(p.Plan, "r") != "agentry-r-browser" || browserNetworkOf(p.Plan, "r") != "" || p.Plan.GatewayBrowser() != nil {
		t.Error("a reviewed browser is on the gateway's relay path")
	}
}

func TestTheReceiptCountsTheBrowsersResultsAIReviewRead(t *testing.T) {
	dir := t.TempDir()
	ledger := `{"tool":"browser_navigate","source":"page","bytes":120,"verdict":"pass"}
{"tool":"browser_snapshot","source":"page","bytes":900,"verdict":"withheld","flagged":["injection"]}
{"tool":"browser_click","source":"page","bytes":10,"verdict":"not_scanned"}
`
	if err := os.WriteFile(filepath.Join(dir, WebLedgerFile), []byte(ledger), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := webRecord(dir, &WebRun{Scan: toolsrv.WebScanJev})
	if rec == nil || rec.Read != 3 || rec.Passed != 1 || rec.Withheld != 1 || rec.NotScanned != 1 {
		t.Fatalf("the receipt: %+v", rec)
	}
	if line := webLine(rec); !strings.Contains(line, "3 read") || !strings.Contains(line, "1 withheld as flagged") {
		t.Errorf("the line: %s", line)
	}
	if got := browserReviewLine(&spec.BrowserCap{Persistent: true}, Params{}); !strings.Contains(got, "reached the agent unread") {
		t.Errorf("the bypass's line: %q", got)
	}
	if got := browserReviewLine(&spec.BrowserCap{Persistent: true, Reviewed: true}, Params{Web: &WebRun{Scan: toolsrv.WebScanJev}}); !strings.Contains(got, "AI Review read every text result") || !strings.Contains(got, "holds none") {
		t.Errorf("the reviewed line: %q", got)
	}
}
