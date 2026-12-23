package relayproto

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMatchesTheRelaysOwn: this package is a copy of the relay's wire
// protocol package, kept here because the runner image's build context holds
// no module but its own. A relay and a device that disagree about a signed
// byte would refuse each other, so the copy must be the module's file, byte
// for byte, at the version the CLI is built against.
func TestMatchesTheRelaysOwn(t *testing.T) {
	gobin := "go"
	cmd := exec.Command(gobin, "list", "-m", "-f", "{{.Dir}}", "github.com/blaktron/agentry")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	dir := strings.TrimSpace(string(out))
	want, err := os.ReadFile(filepath.Join(dir, "pkg", "relayproto", "relayproto.go"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("relayproto.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, got) {
		t.Fatal("relayproto.go differs from the relay module's pkg/relayproto/relayproto.go at the pinned version: copy it again")
	}
}
