package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/browser"
	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/sockfilter"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

// A persistent agent's browser whose results AI Review reads. The runner,
// not the gateway, starts the browser server: on an internal network of the
// run's own, beside the browse proxy that holds its scope and nothing else.
// The browser holds no key, no share and no data volume: its one writable
// folder is its own output folder. The tools server, which holds the key and
// the scanner, is joined to that network by the docker filter and proxies the
// browser's tools, reading every result before the agent sees it
// (toolsrv/browserhub.go). The proxy's way out is the daemon's default bridge,
// as the page renderer's is; the browser never joins it.

// browserHubName is the browser server's container.
func browserHubName(runID string) string { return containerName(runID, "browser") }

// browserHubReadyWait bounds the wait for the server to listen.
var browserHubReadyWait = 90 * time.Second

// browserHubResolvConf is the browse proxy's own resolv.conf under the run's
// cfg, where the policy names name servers.
const browserHubResolvConf = "browser-resolv.conf"

// startBrowserHub starts the browse proxy and the browser server, and
// stamps the server's address into the run's tools spec. It does nothing for
// a plan whose browser is the gateway's.
func startBrowserHub(ctx context.Context, d dockerx.Client, p Params, rd *runDirs, td *teardown, runID string) error {
	if !p.Plan.Browser.Hubbed() {
		return nil
	}
	b := rd.browser
	if b == nil {
		return Classify(ExitCLI, errors.New("the plan's browser was not readied"))
	}
	net := browserNetwork(runID)
	labels := runLabels(runID)
	if err := d.NetworkCreate(ctx, net, true, labels); err != nil {
		return Classify(ExitGateway, fmt.Errorf("create the browser's network %s: %w", net, err))
	}
	td.add(func(c context.Context) { _ = d.NetworkRemove(c, net) })
	td.networks = append(td.networks, net)

	proxy := dockerx.RunSpec{
		Name:    b.proxy,
		Image:   p.Plan.Proxy.Image,
		Argv:    browseProxyArgs(p.Plan.Capabilities.Browser, b),
		Network: net,
		Labels:  labels,
	}
	if rs := renderProxyResolvers(ctx, d, p); len(rs) > 0 {
		conf := filepath.Join(rd.cfg, browserHubResolvConf)
		if err := os.WriteFile(conf, renderResolvConfBody(rs), 0o644); err != nil { //nolint:gosec // name servers, no secret
			return Classify(ExitCLI, fmt.Errorf("the browse proxy's name servers: %w", err))
		}
		proxy.Mounts = append(proxy.Mounts, dockerx.Mount{Source: conf, Target: policy.ResolvConfTarget, ReadOnly: true, Relabel: true})
	}
	proxy = readOnlyRoot(hardened(proxy, p.limits()), "/tmp")
	td.add(func(c context.Context) { _ = d.RemoveForce(c, b.proxy) })
	if err := d.RunDetached(ctx, proxy); err != nil {
		return Classify(ExitGateway, fmt.Errorf("start the browse proxy: %w", err))
	}
	// Its route out. The browser itself never joins it.
	if err := d.NetworkConnect(ctx, "bridge", b.proxy); err != nil {
		return Classify(ExitGateway, fmt.Errorf("connect the browse proxy to the daemon's default network: %w", err))
	}
	runtime := p.Plan.Runtime()
	proxyIP, err := d.ContainerIP(ctx, b.proxy, net)
	if err != nil {
		return Classify(ExitGateway, fmt.Errorf("the browse proxy's address: %w", err))
	}
	b.proxyIP = proxyIP

	user := rd.personUser()
	if user == "" {
		user = browser.ImageUser
	}
	uid, gid, ok := strings.Cut(user, ":")
	if !ok {
		gid = uid // a rootless engine's "0"
	}
	server := dockerx.RunSpec{
		Name:    browserHubName(runID),
		Image:   p.Plan.Browser.Image,
		Argv:    browser.HubArgs(b.proxy),
		Network: net,
		Env:     map[string]string{"HOME": browser.Home},
		User:    user,
		Runtime: runtime,
		Labels:  labels,
		Mounts: []dockerx.Mount{
			{Source: filepath.Join(rd.cfg, "gateway", "browser.json"), Target: browser.ConfigMount, ReadOnly: true, Relabel: true},
			{Source: rd.browserOutDir(), Target: browser.OutMount, Relabel: true},
		},
	}
	if runtime != "" {
		// A sandboxed runtime's network stack does not reach docker's DNS:
		// the proxy's name is pinned to its address.
		server.ExtraHosts = []string{b.proxy + ":" + proxyIP}
	} else {
		profile, err := sockfilter.BrowserSeccomp()
		if err != nil {
			return Classify(ExitCLI, err)
		}
		file := filepath.Join(rd.cfg, "browser-seccomp.json")
		if err := os.WriteFile(file, []byte(profile), 0o644); err != nil { //nolint:gosec // a seccomp profile, no secret
			return Classify(ExitCLI, fmt.Errorf("the browser's seccomp profile: %w", err))
		}
		server.SeccompProfile = file
	}
	server = readOnlyRoot(hardened(server, p.limits()),
		browser.Home+":"+browserHomeTmpfs+",uid="+uid+",gid="+gid,
		"/tmp:"+browserTmpTmpfs)
	td.add(func(c context.Context) { _ = d.RemoveForce(c, server.Name) })
	if err := d.RunDetached(ctx, server); err != nil {
		return Classify(ExitGateway, fmt.Errorf("start the browser server: %w", err))
	}
	if err := waitBrowserHub(ctx, d, server.Name); err != nil {
		return err
	}
	ip, err := d.ContainerIP(ctx, server.Name, net)
	if err != nil {
		return Classify(ExitGateway, fmt.Errorf("the browser server's address: %w", err))
	}
	b.hubURL = fmt.Sprintf("http://%s:%d/mcp", ip, browser.HubPort)
	if err := grantBrowserHub(filepath.Join(rd.cfg, "gateway"), b.hubURL); err != nil {
		return Classify(ExitCLI, fmt.Errorf("configure the browser: %w", err))
	}
	return nil
}

// waitBrowserHub waits for the server to say it listens.
func waitBrowserHub(ctx context.Context, d dockerx.Client, name string) error {
	ctx, cancel := context.WithTimeout(ctx, browserHubReadyWait)
	defer cancel()
	for {
		logs, _ := d.Logs(ctx, name, 50)
		if strings.Contains(logs, "Listening on") {
			return nil
		}
		select {
		case <-ctx.Done():
			return Classify(ExitGateway, fmt.Errorf("the browser server did not start listening%s", relayLogTail(logs)))
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// grantBrowserHub stamps the browser server's address into the run's own
// copy of the tools spec.
func grantBrowserHub(gatewayDir, url string) error {
	specPath := filepath.Join(gatewayDir, "toolspec.json")
	b, err := os.ReadFile(specPath) //nolint:gosec // our own rendered config
	if err != nil {
		return err
	}
	var ts toolsrv.Spec
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ts); err != nil {
		return fmt.Errorf("the rendered tools spec does not decode as the tools server reads it: %w", err)
	}
	if ts.BrowserHub == nil {
		return errors.New("this run's rendered tools spec grants no reviewed browser; remove the plan directory to recompile it with this CLI")
	}
	ts.BrowserHub.URL = url
	out, err := json.MarshalIndent(&ts, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(specPath, append(out, '\n'), 0o644) //nolint:gosec // read by the tools container
}

// browserReviewLine is the receipt's line for what reads the persistent
// browser's results.
func browserReviewLine(c *spec.BrowserCap, p Params) string {
	switch {
	case c.Hub():
		where := "the person's own TypeSafe key"
		if p.Web != nil && p.Web.Scan == toolsrv.WebScanRegistry {
			where = "the registry's model-input route, with the job's credential"
		}
		return "AI Review read every text result of the browser's tools before the agent, through " + where +
			", in the tools server, which holds the key: the browser server holds none. A result it flagged or could not scan was withheld; a screenshot or a saved file, which it cannot read, was not given. Each verdict is in receipts/" + WebLedgerFile
	case c.Persistent:
		return "AI Review read nothing: the person switched it off for this agent, so every result of the browser's tools reached the agent unread"
	}
	return ""
}
