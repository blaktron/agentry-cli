package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/compile"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// A secret the gateway's file cannot carry stops the run before any
// container starts, by its name and never its value: it would take every
// other server's secrets with it.
func TestASecretTheFileCannotCarryStopsTheRun(t *testing.T) {
	const key = "-----BEGIN KEY-----\nabcdefgh\n-----END KEY-----\n"
	for name, tc := range map[string]struct{ value, want string }{
		"line breaks": {key, "inside the value: ENGINE_TEST_TOKEN;"},
		"a NUL":       {"abc\x00defgh", "inside the value: ENGINE_TEST_TOKEN;"},
		"too long":    {strings.Repeat("x", 64<<10), "too long: ENGINE_TEST_TOKEN;"},
	} {
		t.Run(name, func(t *testing.T) {
			p, f := fixture(t)
			happyFake(f)
			p.SecretOverrides = map[string]string{"ENGINE_TEST_TOKEN": tc.value}
			_, err := Run(context.Background(), f, p)
			var ce *ClassifiedError
			if !errors.As(err, &ce) || ce.Code != ExitPolicy || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want exit %d with %q", err, ExitPolicy, tc.want)
			}
			if strings.Contains(err.Error(), tc.value[:3]) {
				t.Errorf("the error holds the value: %v", err)
			}
			for _, op := range f.Ops() {
				if strings.HasPrefix(op, "Run") || strings.HasPrefix(op, "Network") {
					t.Fatalf("a container or a network came before the refusal: %v", f.Ops())
				}
			}
		})
	}
}

// Every such secret is named, a server's own under its declared name; a
// value stored with its line end is written as one line; and what is at the
// limit goes through.
func TestSecretLines(t *testing.T) {
	plan := &spec.Plan{Secrets: []string{"A", "B"}, MCPServers: []spec.MCPServerSpec{{Name: "srv", Secrets: []string{"C", "D"}}}}
	a, b, c, d := compile.SecretKey("A"), compile.SecretKey("B"), compile.ServerSecretKey("srv", "C"), compile.ServerSecretKey("srv", "D")
	keys := []string{a, b, c, d}
	longest := strings.Repeat("x", maxSecretLine-len(b)-len("=\n"))
	got, err := secretLines(plan, keys, map[string]string{a: "one\r\n", b: longest, c: " x=y ", d: ""})
	if want := a + "=one\n" + b + "=" + longest + "\n" + c + "= x=y\n" + d + "=\n"; err != nil || got != want {
		t.Fatalf("lines of %d bytes, %v; want %d", len(got), err, len(want))
	}
	_, err = secretLines(plan, keys, map[string]string{a: "1\n2", b: longest + "x", c: "1\n2", d: "\nleading"})
	if err == nil || !strings.Contains(err.Error(), "value: A, C, D;") || !strings.Contains(err.Error(), "too long: B;") {
		t.Fatalf("err = %v, want each named", err)
	}
}

// A gateway that says it did not find a server's secret stops the run at
// its start: the server runs with a placeholder.
func TestAServerStartedWithoutItsSecretStopsTheRun(t *testing.T) {
	p, f := fixture(t)
	happyFake(f)
	line := "Warning: Secret '" + compile.SecretKey("ENGINE_TEST_TOKEN") + "' not found for server '" + spec.ToolServerName + "', setting ENGINE_TEST_TOKEN=<UNKNOWN>\n"
	// What a server prints itself is not the gateway's word.
	f.LogsByName = map[string]string{"agentry-cafe0000-gateway": "- srv: " + line}
	if _, err := Run(context.Background(), f, p); err != nil {
		t.Fatalf("a server's own output stopped the run: %v", err)
	}
	p, f = fixture(t)
	happyFake(f)
	f.LogsByName = map[string]string{"agentry-cafe0000-gateway": line}
	_, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitGateway || !strings.Contains(err.Error(), "server "+spec.ToolServerName+" without its secret ENGINE_TEST_TOKEN") {
		t.Fatalf("err = %v, want exit %d naming the secret", err, ExitGateway)
	}
	if _, err := os.Stat(filepath.Join(p.OutDir, "receipts", "agent-stderr.log")); err == nil {
		t.Error("the agent was started")
	}
}
