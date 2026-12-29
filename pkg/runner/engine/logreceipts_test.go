package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// longLog is more lines than any receipt was ever cut to, the first one
// telling.
func longLog(first string) string {
	var b strings.Builder
	b.WriteString(first + "\n")
	for i := range 25000 {
		fmt.Fprintf(&b, "allow host-%d.example:443\n", i)
	}
	return b.String()
}

func receiptIs(t *testing.T, dir, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(got) != want {
		t.Errorf("%s holds %d bytes (%v), want the whole log of %d", name, len(got), err, len(want))
	}
}

// The receipts hold the whole of what the proxies and the gateway logged,
// however long the run was.
func TestARunKeepsItsWholeLogs(t *testing.T) {
	p, f := browserFixture(t)
	happyFake(f)
	proxy, gateway, browse := longLog("deny first.example:443"), longLog("- first call"), longLog("deny first.example:443 (out of scope)")
	f.LogsByName["agentry-cafe0000-proxy"] = proxy
	f.LogsByName["agentry-cafe0000-gateway"] = gateway
	f.LogsByName["agentry-cafe0000-browse-proxy"] = browse
	env, err := Run(context.Background(), f, p)
	if err != nil {
		t.Fatal(err)
	}
	receipts := filepath.Join(p.OutDir, "receipts")
	receiptIs(t, receipts, "proxy.log", proxy)
	receiptIs(t, receipts, "gateway.log", gateway)
	receiptIs(t, receipts, "browser-proxy.log", browse)
	if got := env.CapabilitiesEnforced["browser.proxy"]; !strings.HasPrefix(got, "1 connections refused") {
		t.Errorf("browser.proxy = %q, want the first line's refusal counted", got)
	}
}

// A session keeps them too, when its end is cancelled as when it is not.
func TestASessionKeepsItsWholeLogs(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		s, _, p, f := startFixture(t)
		_, done := collect(s)
		proxy, gateway := longLog("deny first.example:443"), longLog("- first call")
		f.LogsByName["agentry-5e5510-proxy"] = proxy
		f.LogsByName["agentry-5e5510-gateway"] = gateway
		ctx, cancel := context.WithCancel(context.Background())
		if cancelled {
			cancel()
		}
		if _, err := s.End(ctx, false); err != nil {
			t.Fatalf("cancelled %v: %v", cancelled, err)
		}
		cancel()
		<-done
		receipts := filepath.Join(p.OutDir, "receipts")
		receiptIs(t, receipts, "proxy.log", proxy)
		receiptIs(t, receipts, "gateway.log", gateway)
	}
}
