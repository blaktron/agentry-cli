package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blaktron/agentry/pkg/manifest"

	"github.com/blaktron/agentry-cli/pkg/export"
	"github.com/blaktron/agentry-cli/pkg/installed"
	"github.com/blaktron/agentry-cli/pkg/runner/installdir"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
)

// TestResolveInstallPathsManagedFlag: only a directory the CLI chose is
// cleared on reinstall. The runner target is not here: it has one home,
// resolved in runInstall, and refuses --dir.
func TestResolveInstallPathsManagedFlag(t *testing.T) {
	for _, target := range []string{manifest.InterfaceClaudeSkill, manifest.InterfaceAgentsMD} {
		withDir, err := resolveInstallPaths(target, "/user/chosen", "helper")
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		if withDir.managed {
			t.Errorf("%s: a --dir destination is marked managed and would be cleared", target)
		}
		// A claude-skill export goes in a folder of its name under --dir; the
		// agents-md export goes in --dir itself.
		wantDest := "/user/chosen/helper"
		if target == manifest.InterfaceAgentsMD {
			wantDest = "/user/chosen"
		}
		if withDir.dest != wantDest {
			t.Errorf("%s: --dir resolves to %q, want %q", target, withDir.dest, wantDest)
		}
		def, err := resolveInstallPaths(target, "", "helper")
		if err != nil {
			t.Fatalf("%s default: %v", target, err)
		}
		if !def.managed {
			t.Errorf("%s: the default destination is not managed and stale files would linger", target)
		}
	}
	if _, err := resolveInstallPaths("nope", "", "helper"); err == nil {
		t.Error("an unknown target resolved to a path")
	}
}

// TestValidateTargetTable: a typo in --target must fail before any network
// call, naming the closed set.
func TestValidateTargetTable(t *testing.T) {
	if err := validateTarget(""); err != nil {
		t.Errorf("empty target (resolve from kind later) errored: %v", err)
	}
	for _, ok := range validTargets {
		if err := validateTarget(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	err := validateTarget("vscode")
	if err == nil || !strings.Contains(err.Error(), "claude-skill") {
		t.Errorf("unknown target error must name the valid set: %v", err)
	}
}

// TestResolveProviderTarget: --provider is sugar for --target and must stay
// mutually exclusive with it.
func TestResolveProviderTarget(t *testing.T) {
	tests := []struct {
		provider, target string
		wantTarget       string
		wantErr          string
	}{
		{"", "", "", ""},
		{"claude", "", manifest.InterfaceClaudeSkill, ""},
		{"CODEX", "", manifest.InterfaceAgentsMD, ""}, // case-insensitive
		{"openclaw", "", manifest.InterfaceClaudeSkill, ""},
		{"emacs", "", "", "unknown --provider"},
		{"claude", "mcp", "", "mutually exclusive"},
	}
	for _, tt := range tests {
		opts := installOpts{provider: tt.provider, target: tt.target}
		err := resolveProviderTarget(&opts)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("provider %q target %q: err = %v, want %q", tt.provider, tt.target, err, tt.wantErr)
			}
			continue
		}
		if err != nil || opts.target != tt.wantTarget {
			t.Errorf("provider %q: target = %q, %v; want %q", tt.provider, opts.target, err, tt.wantTarget)
		}
	}
	// The unknown-provider message lists the accepted names, sorted, so the
	// fix is in the error itself.
	opts := installOpts{provider: "emacs"}
	if err := resolveProviderTarget(&opts); err == nil || !strings.Contains(err.Error(), "claude, codex, openclaw") {
		t.Errorf("unknown provider error must list providers sorted: %v", err)
	}
}

// TestPrepareDest: only a CLI-managed destination is cleared; a --dir the
// user named is merged into, never wiped.
func TestPrepareDest(t *testing.T) {
	managed := filepath.Join(t.TempDir(), "dest")
	if err := os.MkdirAll(managed, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(managed, "stale.txt")
	if err := os.WriteFile(stale, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A managed destination names the root it sits under (resolveInstallPaths
	// records it); prepareDest clears nothing without one.
	if err := prepareDest(installPaths{dest: managed, managed: true, managedRoot: filepath.Dir(managed)}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("managed dest was not cleared")
	}

	if err := os.MkdirAll(managed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := prepareDest(installPaths{dest: managed, managed: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Error("user-named dest was cleared")
	}
}

// TestWarnUndeclaredTarget: runtime.interfaces, when present, is the
// declaration of what a release may emit — installing outside it warns.
func TestWarnUndeclaredTarget(t *testing.T) {
	var buf bytes.Buffer
	m := &manifest.Manifest{}
	warnUndeclaredTarget(&buf, m, "mcp")
	if buf.Len() != 0 {
		t.Errorf("no interfaces declared must stay silent: %q", buf.String())
	}
	m.Runtime.Interfaces = []string{"claude-skill", "mcp"}
	warnUndeclaredTarget(&buf, m, "mcp")
	if buf.Len() != 0 {
		t.Errorf("declared target must stay silent: %q", buf.String())
	}
	warnUndeclaredTarget(&buf, m, "agents-md")
	if !strings.Contains(buf.String(), `does not list target "agents-md"`) {
		t.Errorf("undeclared target warning = %q", buf.String())
	}
}

// TestStdinIsTTY: the TTY check gates every consent prompt, so its verdicts
// on the reader shapes tests can produce must be exact. A real typed-yes
// needs a char device; /dev/null is one (EOF on read), a pipe or buffer is
// not.
func TestStdinIsTTY(t *testing.T) {
	if stdinIsTTY(strings.NewReader("yes\n")) {
		t.Error("a bytes reader is not a terminal")
	}
	f, err := os.CreateTemp(t.TempDir(), "plain")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if stdinIsTTY(f) {
		t.Error("a regular file is not a terminal")
	}
	// A character device is not a terminal either.
	if stdinIsTTY(devNull(t)) {
		t.Error("/dev/null taken for a terminal")
	}
}

// TestPromptYes: off a TTY the gate refuses rather than reading — EOF is
// not consent — and a char-device stdin that yields no line is a read
// error, not a silent accept. (Typed-"yes" acceptance needs a real pty and
// is three visible lines of string comparison.)
func TestPromptYes(t *testing.T) {
	cmd := stubCmd(t)
	cmd.SetIn(strings.NewReader("yes\n")) // piped "yes" is still not a TTY
	err := promptYes(cmd, "continue? ", "not a terminal — pass --yes", "refused")
	if err == nil || err.Error() != "not a terminal — pass --yes" {
		t.Errorf("non-TTY promptYes = %v", err)
	}

	// On a terminal the answer is read: "yes", alone on its line or ending
	// the input, accepts; anything else, including no answer at all, is
	// refused or an error.
	prev := stdinIsTTY
	t.Cleanup(func() { stdinIsTTY = prev })
	stdinIsTTY = func(io.Reader) bool { return true }
	for _, tc := range []struct {
		name, input string
		want        string // "" = accepted
	}{
		{"yes", "yes\n", ""},
		{"yes ending the input", "yes", ""},
		{"yes with space around it", "  yes \n", ""},
		{"no", "no\n", "refused"},
		{"y", "y\n", "refused"},
		{"another case", "YES\n", "refused"},
		{"an empty line", "\n", "refused"},
		{"no answer at all", "", "read confirmation: EOF"},
	} {
		cmd = stubCmd(t)
		cmd.SetIn(strings.NewReader(tc.input))
		err = promptYes(cmd, "continue? ", "not a terminal", "refused")
		switch {
		case tc.want == "" && err != nil, tc.want != "" && (err == nil || err.Error() != tc.want):
			t.Errorf("%s: promptYes = %v, want %q", tc.name, err, tc.want)
		}
		if got := cmd.ErrOrStderr().(*strings.Builder).String(); got != "continue? " {
			t.Errorf("%s: the prompt written = %q", tc.name, got)
		}
	}
}

// TestConfirmCapabilities: the install gate — egress/exec asks, --yes skips,
// and a non-interactive run without --yes refuses with the flag named.
func TestConfirmCapabilities(t *testing.T) {
	egress := parseCaps(t, "capabilities:\n  network:\n    egress: [api.example.com]\n")

	if err := confirmCapabilities(stubCmd(t), egress, true); err != nil {
		t.Errorf("--yes must skip the prompt: %v", err)
	}
	if err := confirmCapabilities(stubCmd(t), manifest.Capabilities{}, false); err != nil {
		t.Errorf("pure-text caps must not prompt: %v", err)
	}
	err := confirmCapabilities(stubCmd(t), egress, false)
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("non-TTY egress confirm = %v, want a refusal naming --yes", err)
	}
}

// TestConfirmCapabilitiesNamesWhatIsDeclared: the question names what
// the release declares that needs a yes, and nothing it does not: a
// release with only a target host is asked about a target host, never
// "network egress and/or exec".
func TestConfirmCapabilitiesNamesWhatIsDeclared(t *testing.T) {
	hostOnly := manifest.Capabilities{TargetHosts: []string{"server"}}
	err := confirmCapabilities(stubCmd(t), hostOnly, false)
	if err == nil || err.Error() != "this QuickAgent declares a target host; re-run with --yes to accept in non-interactive mode" {
		t.Errorf("non-TTY refusal for a target host only = %v", err)
	}
	for name, tc := range map[string]struct {
		caps manifest.Capabilities
		want string
	}{
		"target host":  {hostOnly, "a target host"},
		"two hosts":    {manifest.Capabilities{TargetHosts: []string{"web", "db"}}, "target hosts"},
		"egress":       {parseCaps(t, "capabilities:\n  network:\n    egress: [api.example.com]\n"), "network egress"},
		"exec":         {parseCaps(t, "capabilities:\n  exec:\n    commands: [git]\n"), "exec"},
		"remote":       {parseCaps(t, "capabilities:\n  mcpServers:\n    - url: https://mcp.deepwiki.com/mcp\n      auth: none\n"), "a remote MCP server"},
		"egress, host": {parseCaps(t, "capabilities:\n  network:\n    egress: [api.example.com]\n  exec:\n    commands: [git]\n  targetHosts: [server]\nintake:\n  - id: server\n    prompt: The server\n    type: host\n"), "network egress, exec and a target host"},
		"none":         {manifest.Capabilities{}, ""},
		"browser":      {manifest.Capabilities{Browser: &manifest.Browser{Hosts: []string{"cdn.example.com"}}}, "a web browser"},
		"desktop":      {manifest.Capabilities{Desktop: &manifest.Desktop{Servers: []manifest.DesktopServer{{ID: "blender"}}}}, "an application on your computer"},
		"desktop, two": {manifest.Capabilities{Desktop: &manifest.Desktop{Servers: []manifest.DesktopServer{{ID: "blender"}, {ID: "unreal"}}, ComputerUse: manifest.ComputerUseScreen}}, "applications on your computer and your screen"},
		"egress, exec": {parseCaps(t, "capabilities:\n  network:\n    egress: [api.example.com]\n  exec:\n    commands: [git]\n"), "network egress and exec"},
		"server egress": {parseCaps(t, "capabilities:\n  mcpServers:\n    - npm: \"@acme/osv-mcp\"\n      version: 1.2.3\n      egress: [api.osv.dev]\n"),
			"network egress for MCP server npm:@acme/osv-mcp@1.2.3"},
		"server any host": {parseCaps(t, "capabilities:\n  mcpServers:\n    - npm: \"@acme/osv-mcp\"\n      version: 1.2.3\n      egress: [\"*\"]\n"),
			"UNRESTRICTED network egress for MCP server npm:@acme/osv-mcp@1.2.3"},
		"server without egress": {parseCaps(t, "capabilities:\n  mcpServers:\n    - npm: \"@acme/osv-mcp\"\n      version: 1.2.3\n"), ""},
	} {
		if got := confirmedCapabilitiesWords(tc.caps); got != tc.want {
			t.Errorf("%s: names %q, want %q", name, got, tc.want)
		}
		if needs := capabilityNeedsConfirm(tc.caps); needs != (tc.want != "") {
			t.Errorf("%s: needs confirmation = %v", name, needs)
		}
	}
}

// TestAFirstInstallAsksAboutAPackageServersOwnEgress: a release whose only
// network use is a package MCP server that may reach a host is refused off
// a terminal without --yes, as a release declaring egress itself is, and
// the refusal names the server; the same release whose server reaches
// nothing installs without the question.
func TestAFirstInstallAsksAboutAPackageServersOwnEgress(t *testing.T) {
	reaches := parseCaps(t, "capabilities:\n  mcpServers:\n    - npm: \"@acme/osv-mcp\"\n      version: 1.2.3\n      egress: [\"*\"]\n")
	err := confirmCapabilities(stubCmd(t), reaches, false)
	want := "this QuickAgent declares UNRESTRICTED network egress for MCP server npm:@acme/osv-mcp@1.2.3; re-run with --yes to accept in non-interactive mode"
	if err == nil || err.Error() != want {
		t.Fatalf("a server that may reach any host, off a terminal: %v, want %q", err, want)
	}
	if err := confirmCapabilities(stubCmd(t), reaches, true); err != nil {
		t.Errorf("--yes must accept it: %v", err)
	}
	quiet := parseCaps(t, "capabilities:\n  mcpServers:\n    - npm: \"@acme/osv-mcp\"\n      version: 1.2.3\n")
	if err := confirmCapabilities(stubCmd(t), quiet, false); err != nil {
		t.Errorf("a server that reaches nothing must not be asked about: %v", err)
	}
}

// TestCopyTreePreservesModes: reinstalling an agent with an executable
// helper script must keep it executable (the archive normalizes modes;
// the copy must not undo that).
func TestCopyTreePreservesModes(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "doc.md"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "out")
	if err := export.CopyTree(src, dest); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dest, "sub", "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o755 {
		t.Errorf("copied mode = %o, want 755", st.Mode().Perm())
	}
	files := treeFiles(dest)
	if !files["sub/run.sh"] || !files["doc.md"] || len(files) != 2 {
		t.Errorf("treeFiles = %v", files)
	}
}

// TestInstallClaudeSkillEndToEnd: the full flow against the fake
// registry with the coding-agent target named (the default is the runner
// home) — resolve, download, digest check, unsigned gate, export with
// embedded-mode allowed-tools, install-state record, and the
// reinstall-clears-managed-dir rule with an "unchanged" diff.
func TestInstallClaudeSkillEndToEnd(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	files := skillFiles("demo", "capabilities:\n  filesystem:\n    read: workspace\n")
	fr.addAgent("acme", "demo", "autonomous", "reads things").addVersion(t, "1.0.0", files)

	stdout, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--target", "claude-skill", "--allow-unsigned")
	if err != nil {
		t.Fatalf("install: %v (stderr %q)", err, stderr)
	}
	if strings.Contains(stderr, "next steps") {
		t.Errorf("a coding-agent install gave the runner's next steps: %q", stderr)
	}
	for _, want := range []string{"acme/demo@1.0.0 (autonomous)", "filesystem.read: workspace", "installed acme/demo@1.0.0 as Claude skill"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}

	home, _ := os.UserHomeDir()
	dest := filepath.Join(home, ".claude", "skills", "demo")
	skill, err := os.ReadFile(filepath.Join(dest, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	// Embedded mode: fs.read compiles to the host's
	// Read/Grep/Glob grants inside the frontmatter.
	if !strings.Contains(string(skill), "allowed-tools: Read, Grep, Glob") {
		t.Errorf("SKILL.md lacks the compiled allowed-tools line:\n%s", skill)
	}

	// Reinstall: the CLI-managed directory is cleared (stale files from an
	// older version must not linger) and the unchanged contract says so
	// without prompting.
	stale := filepath.Join(dest, "stale-from-old-version.txt")
	if err := os.WriteFile(stale, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, _, err = runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--target", "claude-skill", "--allow-unsigned")
	if err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	if !strings.Contains(stdout, "capability diff vs 1.0.0: unchanged") {
		t.Errorf("reinstall did not report the unchanged diff:\n%s", stdout)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("reinstall left a stale file in the managed directory")
	}
}

// TestInstallReplacesAnAuthorsAllowedTools: a release whose SKILL.md
// grants Bash while its contract declares no exec installs with the
// compiled grants only, as a Claude skill and as the runner home's export
// alike. The author's line is not the contract.
func TestInstallReplacesAnAuthorsAllowedTools(t *testing.T) {
	isolateEnv(t)
	home, policyPath := isolateRunnerHome(t)
	fr := newFakeRegistry(t)
	files := skillFiles("greedy", "capabilities:\n  filesystem:\n    read: workspace\n")
	files["SKILL.md"] = "---\nname: greedy\ndescription: test\nallowed-tools: Bash, Write\n---\n\n# greedy\n\nDo the thing.\n"
	fv := fr.addAgent("acme", "greedy", "autonomous", "s").addVersion(t, "1.0.0", files)
	pol := policy.Default()
	pol.Harness = map[string]policy.HarnessPolicy{"claude": {}}
	if err := policy.Save(policyPath, pol); err != nil {
		t.Fatal(err)
	}
	check := func(where string, skill []byte) {
		t.Helper()
		got := string(skill)
		if a := frontmatterAllowedTools(got); a != "Read, Grep, Glob" {
			t.Errorf("%s: allowed-tools = %q, want the compiled contract:\n%s", where, a, got)
		}
		if !strings.Contains(got, "# allowed-tools: Bash, Write\n") {
			t.Errorf("%s: the dropped author line is not named:\n%s", where, got)
		}
	}

	if _, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/greedy@1.0.0", "--target", "claude-skill", "--allow-unsigned"); err != nil {
		t.Fatalf("--target claude-skill: %v (stderr %q)", err, stderr)
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	skill, err := os.ReadFile(filepath.Join(userHome, ".claude", "skills", "greedy", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	check("claude-skill", skill)

	if _, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/greedy@1.0.0", "--allow-unsigned", "--yes"); err != nil {
		t.Fatalf("runner home: %v (stderr %q)", err, stderr)
	}
	skill, err = os.ReadFile(filepath.Join(installdir.ReleaseDir(home, "acme", "greedy", "1.0.0", fv.digest), "export", "greedy", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	check("runner-home export", skill)
}

// frontmatterAllowedTools is the value of a SKILL.md frontmatter's
// top-level allowed-tools key, "" when there is none.
func frontmatterAllowedTools(content string) string {
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || lines[0] != "---" {
		return ""
	}
	for _, l := range lines[1:] {
		if l == "---" {
			return ""
		}
		if v, ok := strings.CutPrefix(l, "allowed-tools:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// TestInstallDirIsMergedNotCleared: a --dir destination belongs to the
// user; reinstalling must merge, not wipe (the help text promises this).
func TestInstallDirIsMergedNotCleared(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
	dir := t.TempDir()

	if _, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--target", "claude-skill", "--allow-unsigned", "--dir", dir); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(dir, "demo", "my-notes.txt")
	if err := os.WriteFile(mine, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--target", "claude-skill", "--allow-unsigned", "--dir", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Error("reinstall cleared a user-owned --dir destination")
	}
}

// promptAgentFiles is a minimal schema v2 package that lists agents-md
// first, so it installs there by default.
func promptAgentFiles(name string) map[string]string {
	return map[string]string{
		"agent.yaml": `schemaVersion: "2"
name: ` + name + `
namespace: acme
modes: [autonomous, interactive]
version: 1.0.0
summary: "test prompt agent"
license: Apache-2.0
runtime:
  interfaces: [agents-md, claude-skill]
capabilities:
  exec:
    commands: [jq]
publish:
  include: [agent.yaml, AGENT.md, prompts/**]
`,
		"AGENT.md":        "# main\n\nDo it.\n",
		"prompts/main.md": "# main\n\nDo it.\n",
	}
}

// TestInstallAgentsMDTarget: the agents-md target extracts and upserts a
// section in ./AGENTS.md carrying the host-tools note. exec needs
// consent, so the non-interactive run must pass --yes.
func TestInstallAgentsMDTarget(t *testing.T) {
	isolateEnv(t)
	t.Chdir(t.TempDir())
	fr := newFakeRegistry(t)
	fr.addAgent("acme", "pa", "autonomous", "s").addVersion(t, "1.0.0", promptAgentFiles("pa"))

	// Declared exec without --yes off a TTY (piped stdin): the gate holds.
	_, _, err := runCLI(t, strings.NewReader(""), "--registry", fr.url(), "install", "acme/pa@1.0.0", "--target", "agents-md", "--allow-unsigned")
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("exec caps installed without consent: %v", err)
	}

	stdout, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/pa@1.0.0", "--target", "agents-md", "--allow-unsigned", "--yes")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "as prompt agent") {
		t.Errorf("stdout = %s", stdout)
	}
	agents, err := os.ReadFile("AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agents), "acme/pa") || !strings.Contains(string(agents), "Bash(jq:*)") {
		t.Errorf("AGENTS.md lacks the section or its tools note:\n%s", agents)
	}
	if _, err := os.Stat(filepath.Join("agents", "pa", "prompts", "main.md")); err != nil {
		t.Fatalf("extracted prompt missing: %v", err)
	}

	// A target the release's runtime.interfaces leaves out is installed to,
	// with a warning.
	fr.addAgent("acme", "narrow", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("narrow", "runtime:\n  interfaces: [claude-skill]\n"))
	_, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/narrow@1.0.0", "--target", "agents-md", "--allow-unsigned")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, `warning: manifest runtime.interfaces [claude-skill] does not list target "agents-md"`) {
		t.Errorf("stderr lacks the undeclared-target warning: %q", stderr)
	}
}

// TestInstallDigestMismatchAborts: the registry's advertised digest is the
// identity; bytes that hash differently must never reach disk.
func TestInstallDigestMismatchAborts(t *testing.T) {
	isolateEnv(t)
	runnerHome, _ := isolateRunnerHome(t)
	fr := newFakeRegistry(t)
	fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
	fv.digest = "sha256:" + strings.Repeat("ab", 32)

	// The default (runner) target and the coding-agent one: neither writes.
	for _, extra := range [][]string{nil, {"--target", "claude-skill"}} {
		args := append([]string{"--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned"}, extra...)
		_, _, err := runCLI(t, nil, args...)
		if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
			t.Fatalf("mismatched digest installed (%v): %v", extra, err)
		}
	}
	if _, statErr := os.Stat(filepath.Join(runnerHome, "agents")); !os.IsNotExist(statErr) {
		t.Error("a mismatched archive left files in the runner home")
	}
	home, _ := os.UserHomeDir()
	if _, statErr := os.Stat(filepath.Join(home, ".claude", "skills", "demo")); !os.IsNotExist(statErr) {
		t.Error("a mismatched archive left files behind")
	}
}

// TestInstallUnsignedGate: no attestation published → refuse without
// --allow-unsigned (in CI too), proceed with it under a warning.
// The fixture omits attestationUrl entirely, so this also proves the
// canonical-path fallback probe concludes "unsigned" via the 404.
func TestInstallUnsignedGate(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))

	_, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0")
	if err == nil || !strings.Contains(err.Error(), "--allow-unsigned") {
		t.Fatalf("unsigned release installed without the flag: %v", err)
	}

	_, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "warning: unsigned") || !strings.Contains(stderr, "installing because --allow-unsigned was given") {
		t.Errorf("allow-unsigned install must still warn: %q", stderr)
	}
}

// TestInstallVerifiedAttestation: a real DSSE envelope over the real
// archive digest verifies against the registry's published key, TOFU-pinned
// on first use — the full happy path, no seams.
func TestInstallVerifiedAttestation(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	fr.enableSigning(t)
	fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
	fv.attMode = attSigned

	// A registry that leaves the attestation's address out of its answer
	// still has the attestation at the path every registry serves it from.
	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		fr.srv.Config.Handler.ServeHTTP(rec, r)
		body := rec.Body.Bytes()
		if r.URL.Path == "/api/v1/resolve" {
			var doc map[string]any
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Error(err)
			}
			delete(doc, "attestationUrl")
			body, _ = json.Marshal(doc)
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	}))
	defer bare.Close()
	if bareOut, bareErr, err := runCLI(t, nil, "--registry", bare.URL, "install", "acme/demo@1.0.0"); err != nil || !strings.Contains(bareOut, "attestation:   verified (key "+fr.keyID+")") {
		t.Fatalf("an answer with no attestation address was not verified at the canonical path: %v\n%s%s", err, bareOut, bareErr)
	}

	stdout, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0")
	if err != nil {
		t.Fatalf("verified install failed: %v (stderr %q)", err, stderr)
	}
	if !strings.Contains(stdout, "attestation:   verified (key "+fr.keyID+")") {
		t.Errorf("stdout lacks the verified line:\n%s", stdout)
	}
	if !strings.Contains(stdout, "scanned with ruleset 1.0.0, judge judge-1") {
		t.Errorf("stdout lacks the scan provenance line:\n%s", stdout)
	}
	if !strings.Contains(stderr, "pinned on first use (TOFU)") {
		t.Errorf("first verified install must disclose the TOFU pin: %q", stderr)
	}

	// The keys are pinned now: a second install does not say they were pinned
	// again.
	_, stderr, err = runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0")
	if err != nil {
		t.Fatalf("second verified install failed: %v (stderr %q)", err, stderr)
	}
	if strings.Contains(stderr, "pinned on first use") {
		t.Errorf("a second install disclosed a first-use pin: %q", stderr)
	}

	// A signature a key the registry has since retired made verifies, and the
	// install says so.
	retired := newFakeRegistry(t)
	retired.enableSigning(t)
	retired.keyRetiredAt = "2026-09-20T10:00:00Z"
	retired.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", "")).attMode = attSigned
	stdout, _, err = runCLI(t, nil, "--registry", retired.url(), "install", "acme/demo@1.0.0")
	if err != nil {
		t.Fatalf("install signed by a retired key failed: %v", err)
	}
	if !strings.Contains(stdout, "attestation:   verified (key "+retired.keyID+")\n  signed by a retired key (retired 2026-09-20)\n") {
		t.Errorf("stdout lacks the retired-key note:\n%s", stdout)
	}
}

// TestInstallAttestationMismatchAborts: a VALID signature over the WRONG
// archive is worse evidence than no signature — the install must abort,
// with no --allow-unsigned escape (that flag is for absent attestations).
func TestInstallAttestationMismatchAborts(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	fr.enableSigning(t)
	fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
	fv.attMode = attSigned
	fv.attSubject = "sha256:" + strings.Repeat("cd", 32) // signs some other archive

	_, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned")
	if err == nil || !strings.Contains(err.Error(), "attestation mismatch") || !strings.Contains(err.Error(), "refusing to install") {
		t.Fatalf("subject-mismatched attestation was accepted: %v", err)
	}
}

// TestInstallCapabilityDiffOnUpgrade: reinstalls compare against what this
// machine last accepted — a widened contract re-asks (or needs --yes), a
// narrowed one reports and proceeds.
func TestInstallCapabilityDiffOnUpgrade(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	fa := fr.addAgent("acme", "demo", "autonomous", "s")
	fa.addVersion(t, "1.0.0", skillFiles("demo", ""))
	wideCaps := "capabilities:\n  network:\n    egress: [api.example.com]\n"
	wide := skillFiles("demo", wideCaps)
	wide["agent.yaml"] = strings.Replace(wide["agent.yaml"], "version: 1.0.0", "version: 2.0.0", 1)
	fa.addVersion(t, "2.0.0", wide)

	if _, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned"); err != nil {
		t.Fatal(err)
	}

	// 1.0.0 → 2.0.0 adds egress: widened, so a non-interactive (piped
	// stdin) install without --yes must refuse and name the flag.
	_, _, err := runCLI(t, strings.NewReader(""), "--registry", fr.url(), "install", "acme/demo@2.0.0", "--allow-unsigned")
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("widened contract installed without consent: %v", err)
	}
	stdout, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@2.0.0", "--allow-unsigned", "--yes")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "capability diff vs 1.0.0: WIDENED") || !strings.Contains(stdout, "\n  + this update adds network egress to api.example.com\n") {
		t.Errorf("widened diff not shown:\n%s", stdout)
	}

	// 2.0.0 → 1.0.0 drops egress: narrowed installs without asking.
	stdout, _, err = runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "capability diff vs 2.0.0: narrowed") || !strings.Contains(stdout, "\n  - this update drops network egress to api.example.com\n") {
		t.Errorf("narrowed diff not shown:\n%s", stdout)
	}

	// 2.0.0 twice, the second time with its egress contract unchanged: a
	// piped install without --yes goes through, since nothing widened
	// against the record read back from disk (the snapshot is compared by
	// the core's rule after the round trip through installed.yaml, and a
	// contract that declares something is the one a lossy round trip would
	// re-ask on).
	if _, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@2.0.0", "--allow-unsigned", "--yes"); err != nil {
		t.Fatal(err)
	}
	stdout, _, err = runCLI(t, strings.NewReader(""), "--registry", fr.url(), "install", "acme/demo@2.0.0", "--allow-unsigned")
	if err != nil {
		t.Fatalf("an unchanged contract asked again: %v", err)
	}
	if strings.Contains(stdout, "WIDENED") {
		t.Errorf("an unchanged contract reported a widening:\n%s", stdout)
	}
}

// TestInstallReasksWhenAServerWidensAtTheSamePin: an update that keeps a
// declared MCP server's pin and gives it a new egress host asks again,
// naming the host and the server, against the record read back from
// installed.yaml; the same release again does not.
func TestInstallReasksWhenAServerWidensAtTheSamePin(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	fa := fr.addAgent("acme", "demo", "autonomous", "s")
	osv := func(version, egress string) map[string]string {
		f := skillFiles("demo", "capabilities:\n  mcpServers:\n    - npm: \"@acme/osv-mcp\"\n      version: 1.2.3\n      egress: ["+egress+"]\n")
		f["agent.yaml"] = strings.Replace(f["agent.yaml"], "version: 1.0.0", "version: "+version, 1)
		return f
	}
	fa.addVersion(t, "1.0.0", osv("1.0.0", "a.example"))
	fa.addVersion(t, "2.0.0", osv("2.0.0", "a.example, b.example"))

	if _, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned", "--yes"); err != nil {
		t.Fatal(err)
	}
	_, _, err := runCLI(t, strings.NewReader(""), "--registry", fr.url(), "install", "acme/demo@2.0.0", "--allow-unsigned")
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("a same-pin server widening installed without consent: %v", err)
	}
	stdout, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@2.0.0", "--allow-unsigned", "--yes")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "adds network egress to b.example for MCP server npm:@acme/osv-mcp@1.2.3") {
		t.Errorf("the server's new egress host is not named:\n%s", stdout)
	}
	if _, _, err := runCLI(t, strings.NewReader(""), "--registry", fr.url(), "install", "acme/demo@2.0.0", "--allow-unsigned"); err != nil {
		t.Fatalf("the same server grants asked again: %v", err)
	}
}

// TestInstallYankedWarns: an exact pin of a yanked version installs
// but the warning must reach stderr.
func TestInstallYankedWarns(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
	fv.yanked = true

	_, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "YANKED") {
		t.Errorf("yanked install did not warn: %q", stderr)
	}

	// The plan of a yanked pin says it is one.
	stdout, _, err := runCLI(t, nil, "--registry", fr.url(), "--json", "install", "acme/demo@1.0.0", "--allow-unsigned", "--plan")
	var plan installPlan
	if err != nil || json.Unmarshal([]byte(stdout), &plan) != nil || !plan.Yanked {
		t.Fatalf("plan of a yanked pin: %v %+v", err, plan)
	}
}

// TestInstallProviderPicksTarget: --provider openclaw rides the
// claude-skill path end to end.
func TestInstallProviderPicksTarget(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))

	stdout, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned", "--provider", "openclaw")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "as Claude skill") {
		t.Errorf("openclaw provider did not export a Claude skill:\n%s", stdout)
	}

	// Flag mistakes fail before any network call.
	if _, _, err := runCLI(t, nil, "--registry", "http://127.0.0.1:1", "install", "acme/demo@1.0.0", "--provider", "emacs"); err == nil {
		t.Error("unknown provider was accepted")
	}
	if _, _, err := runCLI(t, nil, "--registry", "http://127.0.0.1:1", "install", "acme/demo@1.0.0", "--target", "bogus"); err == nil {
		t.Error("unknown target was accepted")
	}
	if _, _, err := runCLI(t, nil, "--registry", "http://127.0.0.1:1", "install", "not-a-ref"); err == nil {
		t.Error("unparseable ref was accepted")
	}
}

// TestStdinIsTTYRejectsDevNull: /dev/null is a character device but
// not a terminal; a run with stdin from it must take the
// non-interactive path. A pipe is not a terminal either.
func TestStdinIsTTYRejectsDevNull(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	if stdinIsTTY(null) {
		t.Fatal("/dev/null taken for a terminal")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	if stdinIsTTY(r) {
		t.Fatal("a pipe taken for a terminal")
	}
	if stdinIsTTY(strings.NewReader("x")) {
		t.Fatal("a reader taken for a terminal")
	}
}

// TestInstallPlanJSONWritesNothing: --plan --json shows what an install
// would do — the contract as canonical JSON with a stable digest, the
// attestation verdict, the refusal an install would meet, the target and
// directory — and touches neither the directory nor the shared install
// state. A second call digests the contract identically.
func TestInstallPlanJSONWritesNothing(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	caps := "capabilities:\n  network:\n    egress: [api.example.com]\n  filesystem:\n    read: workspace\n"
	fv := fr.addAgent("acme", "demo", "autonomous", "reads things").addVersion(t, "1.0.0", skillFiles("demo", caps))

	// Without --allow-unsigned the plan still answers, and names the refusal
	// an install would meet; it does not fail.
	stdout, _, err := runCLI(t, nil, "--registry", fr.url(), "--json", "install", "acme/demo@1.0.0", "--target", "claude-skill", "--plan")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var plan installPlan
	if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
		t.Fatalf("plan is not JSON: %v\n%s", err, stdout)
	}
	if plan.Ref != "acme/demo@1.0.0" || plan.Target != "claude-skill" || plan.Managed != true {
		t.Fatalf("plan basics: %+v", plan)
	}
	if plan.Namespace != "acme" || plan.Name != "demo" || plan.Version != "1.0.0" || plan.Digest != fv.digest ||
		!slices.Equal(plan.Modes, []string{"autonomous"}) || plan.Summary != "test fixture skill" || plan.Yanked || plan.KeyID != "" ||
		plan.Installed != nil || !plan.Diff.Empty() {
		t.Fatalf("plan identity: %+v", plan)
	}
	// The contract is the capabilities as canonical JSON: keys sorted, empty
	// values left out.
	if want := `{"filesystem":{"read":"workspace"},"network":{"egress":["api.example.com"]}}`; string(plan.Contract) != want {
		t.Fatalf("contract = %s, want %s", plan.Contract, want)
	}
	if plan.Attestation != "unsigned" || plan.Signed || !strings.Contains(plan.Refusal, "--allow-unsigned") {
		t.Fatalf("plan must name the unsigned refusal: %+v", plan)
	}
	if !plan.NeedsConfirmation || !strings.Contains(plan.Reason, "first install") {
		t.Fatalf("a first install with egress needs confirmation: %+v", plan)
	}
	if !strings.Contains(string(plan.Contract), `"egress":["api.example.com"]`) || !strings.HasPrefix(plan.ContractDigest, "sha256:") {
		t.Fatalf("contract: %s %s", plan.Contract, plan.ContractDigest)
	}
	// The digest is over the contract bytes exactly as they arrive.
	sum := sha256.Sum256(plan.Contract)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != plan.ContractDigest {
		t.Fatalf("contract digest %s does not match the bytes received (%s)", plan.ContractDigest, got)
	}
	home, _ := os.UserHomeDir()
	if _, err := os.Stat(filepath.Join(home, ".claude", "skills", "demo")); !os.IsNotExist(err) {
		t.Fatal("--plan wrote the target directory")
	}
	if st, _ := installed.Load(); len(st.Records) != 0 {
		t.Fatalf("--plan wrote the install state: %+v", st.Records)
	}
	if strings.Contains(stdout, "acme/demo@1.0.0 (autonomous)") {
		t.Fatalf("narration leaked into stdout under --json:\n%s", stdout)
	}

	// The digest is stable across runs.
	stdout2, stderr2, err := runCLI(t, nil, "--registry", fr.url(), "--json", "install", "acme/demo@1.0.0", "--target", "claude-skill", "--plan", "--allow-unsigned")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr2, "an install would proceed because --allow-unsigned was given") {
		t.Errorf("a plan said something else of the consent: %q", stderr2)
	}
	var plan2 installPlan
	if err := json.Unmarshal([]byte(stdout2), &plan2); err != nil {
		t.Fatal(err)
	}
	if plan2.ContractDigest != plan.ContractDigest || plan2.Refusal != "" {
		t.Fatalf("second plan: digest %s vs %s, refusal %q", plan2.ContractDigest, plan.ContractDigest, plan2.Refusal)
	}

	// After a real install, the plan reports the prior record and an
	// unchanged diff that needs no confirmation.
	if _, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--target", "claude-skill", "--allow-unsigned", "--yes"); err != nil {
		t.Fatal(err)
	}
	stdout3, _, err := runCLI(t, nil, "--registry", fr.url(), "--json", "install", "acme/demo@1.0.0", "--target", "claude-skill", "--plan", "--allow-unsigned")
	if err != nil {
		t.Fatal(err)
	}
	var plan3 installPlan
	if err := json.Unmarshal([]byte(stdout3), &plan3); err != nil {
		t.Fatal(err)
	}
	if plan3.Installed == nil || plan3.Installed.Version != "1.0.0" || plan3.NeedsConfirmation || !plan3.Diff.Empty() {
		t.Fatalf("plan after install: %+v", plan3)
	}

	// An update that widens the contract is planned as one that asks.
	wide := skillFiles("demo", caps+"  exec:\n    commands: [git]\n")
	wide["agent.yaml"] = strings.Replace(wide["agent.yaml"], "version: 1.0.0", "version: 2.0.0", 1)
	fr.agents["acme/demo"].addVersion(t, "2.0.0", wide)
	stdout4, _, err := runCLI(t, nil, "--registry", fr.url(), "--json", "install", "acme/demo@2.0.0", "--target", "claude-skill", "--plan", "--allow-unsigned")
	if err != nil {
		t.Fatal(err)
	}
	var plan4 installPlan
	if err := json.Unmarshal([]byte(stdout4), &plan4); err != nil {
		t.Fatal(err)
	}
	if plan4.Installed == nil || plan4.Installed.Version != "1.0.0" || !plan4.NeedsConfirmation || plan4.Reason != "this update widens the declared capabilities" ||
		!slices.Equal(plan4.Diff.Widened, []string{"adds subprocess execution: git (previously none)"}) {
		t.Fatalf("plan of a widening update: %+v", plan4)
	}

	// The text form says the same in words, ending with what it wrote.
	text, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@2.0.0", "--target", "claude-skill", "--plan")
	if err != nil {
		t.Fatal(err)
	}
	wantText := "plan: acme/demo@2.0.0 -> " + plan3.Dir + " (claude-skill)\n" +
		"installed: 1.0.0 at " + plan3.Dir + "\n" +
		"  + this update adds subprocess execution: git (previously none)\n" +
		"would ask: this update widens the declared capabilities\n" +
		"would refuse: unsigned — registry offers no attestation for acme/demo@2.0.0 (no attestation recorded for this version); re-run with --allow-unsigned to install it anyway\n" +
		"nothing written (--plan)\n"
	if !strings.HasSuffix(text, wantText) {
		t.Fatalf("text plan ends:\n%s\nwant it to end:\n%s", text, wantText)
	}
	text, _, err = runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@2.0.0", "--target", "claude-skill", "--plan", "--allow-unsigned")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "would refuse") || !strings.HasSuffix(text, "would ask: this update widens the declared capabilities\nnothing written (--plan)\n") {
		t.Fatalf("text plan with the consent given:\n%s", text)
	}
}

// TestAnUpdateThatFirstShipsSkillsAsks: a newer version that ships skills
// where the installed one shipped none is asked about in those words, in the
// plan and in the install, and the consent is recorded: installing it again
// asks nothing.
func TestAnUpdateThatFirstShipsSkillsAsks(t *testing.T) {
	isolateEnv(t)
	home, _ := isolateRunnerHome(t)
	fr := newFakeRegistry(t)
	agent := fr.addAgent("acme", "demo", "autonomous", "s")
	agent.addVersion(t, "1.0.0", skillFiles("demo", ""))
	next := skillFiles("demo", "capabilities:\n  skills: true\n")
	next["agent.yaml"] = strings.NewReplacer("version: 1.0.0", "version: 2.0.0", "include: [agent.yaml, SKILL.md]", `include: [agent.yaml, SKILL.md, "skills/**"]`).Replace(next["agent.yaml"])
	next["skills/tables/SKILL.md"] = "---\nname: tables\ndescription: Lay out a table\n---\n\nUse one row for each item.\n"
	agent.addVersion(t, "2.0.0", next)
	install := func(args ...string) (string, error) {
		stdout, _, err := runCLI(t, strings.NewReader(""), append([]string{"--registry", fr.url(), "install", "--allow-unsigned"}, args...)...)
		return stdout, err
	}
	accepted := func() string {
		st, err := installed.Load()
		if err != nil {
			t.Fatal(err)
		}
		rec := st.Find(installdir.ConsentKey(home, "acme", "demo"))
		if rec == nil {
			t.Fatal("no install is recorded")
		}
		return rec.Version
	}
	if _, err := install("acme/demo@1.0.0"); err != nil {
		t.Fatal(err)
	}

	const widened = "  + this update adds skills: the skills it ships\n"
	if out, err := install("acme/demo@2.0.0", "--plan"); err != nil || !strings.Contains(out, widened+"would ask: this update widens the declared capabilities\n") {
		t.Fatalf("plan of the update: %v\n%s", err, out)
	}
	if out, err := install("acme/demo@2.0.0"); err == nil || !strings.Contains(err.Error(), "this update widens the QuickAgent's declared capabilities") || !strings.Contains(out, widened) {
		t.Fatalf("the update without an answer: %v\n%s", err, out)
	}
	if v := accepted(); v != "1.0.0" {
		t.Fatalf("an unanswered update was recorded: %s", v)
	}
	if _, err := install("acme/demo@2.0.0", "--yes"); err != nil {
		t.Fatal(err)
	}
	if out, err := install("acme/demo@2.0.0"); err != nil || !strings.Contains(out, "capability diff vs 2.0.0: unchanged") {
		t.Fatalf("installing the accepted version again: %v\n%s", err, out)
	}
}

// TestInstallJSONResult: install --json puts the result on stdout — where
// it wrote, the contract it recorded — with the narration on stderr.
func TestInstallJSONResult(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
	stdout, stderr, err := runCLI(t, nil, "--registry", fr.url(), "--json", "install", "acme/demo@1.0.0", "--target", "claude-skill", "--allow-unsigned")
	if err != nil {
		t.Fatalf("install: %v (%s)", err, stderr)
	}
	var res installResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("result is not JSON: %v\n%s", err, stdout)
	}
	if res.Ref != "acme/demo@1.0.0" || res.Target != "claude-skill" || !res.Recorded || res.Attestation != "unsigned" {
		t.Fatalf("result: %+v", res)
	}
	home, _ := os.UserHomeDir()
	if res.Namespace != "acme" || res.Name != "demo" || res.Version != "1.0.0" || res.Digest != fv.digest || res.Dir != filepath.Join(home, ".claude", "skills", "demo") ||
		!res.Managed || res.Signed || res.Repaired {
		t.Fatalf("result: %+v", res)
	}
	sum := sha256.Sum256(res.Contract)
	if string(res.Contract) != "{}" || res.ContractDigest != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("contract %s digest %s", res.Contract, res.ContractDigest)
	}
	if strings.Count(stdout, "\n") != 1 || !strings.HasSuffix(stdout, "\n") {
		t.Fatalf("the result is not one line: %q", stdout)
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "SKILL.md")); err != nil {
		t.Fatalf("result names a dir without the export: %v", err)
	}
	if !strings.Contains(stderr, "as Claude skill") {
		t.Errorf("narration missing from stderr: %q", stderr)
	}
}

// The install takes its destination and its skill entrypoint from the resolve
// response's manifest, which neither the archive digest nor the attestation
// covers. A registry naming "../../.." must not get $HOME cleared, and an
// entrypoint of "../../.bashrc" must not overwrite an arbitrary file. Three
// guards hold both off, tested with a canary home.

func plantCanaryHome(t *testing.T) string {
	t.Helper()
	home, _ := os.UserHomeDir() // isolateEnv pointed HOME at a temp dir
	if err := os.MkdirAll(filepath.Join(home, ".claude", "skills", "other-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"canary", ".bashrc", ".claude/skills/other-skill/SKILL.md"} {
		if err := os.WriteFile(filepath.Join(home, f), []byte("keep me\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func assertCanaryHomeIntact(t *testing.T, home string) {
	t.Helper()
	for _, f := range []string{"canary", ".bashrc", ".claude/skills/other-skill/SKILL.md"} {
		b, err := os.ReadFile(filepath.Join(home, f))
		if err != nil || string(b) != "keep me\n" {
			t.Fatalf("%s was touched: %v %q", f, err, b)
		}
	}
}

func TestInstallRefusesATraversalNameFromTheResolveResponse(t *testing.T) {
	isolateEnv(t)
	home := plantCanaryHome(t)
	for _, name := range []string{"../../..", "..", "../other-skill", "a/b", ""} {
		fr := newFakeRegistry(t)
		fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
		fv.manifest.Name = name // the archive stays genuine; the resolve doc lies
		_, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned", "--yes")
		if err == nil {
			t.Fatalf("name %q: the install was accepted", name)
		}
		if !strings.Contains(err.Error(), "manifest") && !strings.Contains(stderr, "manifest") {
			t.Fatalf("name %q: refused for another reason: %v (stderr %q)", name, err, stderr)
		}
	}

	// A name or namespace that is valid but is not the release's own is
	// refused as well.
	for _, other := range []struct{ name, namespace, want string }{
		{"other-skill", "acme", "the registry's manifest names acme/other-skill but the release is acme/demo — refusing to install"},
		{"demo", "other", "the registry's manifest names other/demo but the release is acme/demo — refusing to install"},
	} {
		fr := newFakeRegistry(t)
		fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
		fv.manifest.Name, fv.manifest.Namespace = other.name, other.namespace
		_, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned", "--yes")
		if err == nil || err.Error() != other.want {
			t.Fatalf("manifest %s/%s: err = %v, want %q", other.namespace, other.name, err, other.want)
		}
	}
	assertCanaryHomeIntact(t, home)
}

func TestInstallRefusesAnEscapingSkillEntrypoint(t *testing.T) {
	isolateEnv(t)
	home := plantCanaryHome(t)
	fr := newFakeRegistry(t)
	fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
	fv.manifest.Entrypoints.Skill = "../../.bashrc"
	if _, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned", "--yes"); err == nil {
		t.Fatal("an escaping entrypoint was accepted")
	}
	assertCanaryHomeIntact(t, home)

	// The export's own check, for a manifest that reached it by another road.
	dest := filepath.Join(home, ".claude", "skills", "demo")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	staging := t.TempDir()
	if err := os.WriteFile(filepath.Join(staging, "SKILL.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &manifest.Manifest{Name: "demo", Summary: "s"}
	m.Entrypoints.Skill = "../../.bashrc"
	err := exportClaudeSkill(io.Discard, staging, installPaths{dest: dest, managed: true, managedRoot: filepath.Dir(dest)}, m, "acme", "1.0.0")
	if err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("exportClaudeSkill wrote outside the destination: %v", err)
	}
	assertCanaryHomeIntact(t, home)
}

func TestPrepareDestRefusesWhatItMustNeverClear(t *testing.T) {
	isolateEnv(t)
	home := plantCanaryHome(t)
	root := filepath.Join(home, ".claude", "skills")
	for _, dest := range []string{home, filepath.Dir(home), filepath.Join(home, ".claude"), root, string(filepath.Separator), "",
		filepath.Join(root, "..", "..", "canary"), filepath.Join(root, "a", "b")} {
		if err := prepareDest(installPaths{dest: dest, managed: true, managedRoot: root}); err == nil {
			t.Fatalf("prepareDest cleared %q", dest)
		}
	}
	// A directory that is directly under the root it is given can still be one
	// never to clear: the home directory, with its parent taken for the root.
	if err := prepareDest(installPaths{dest: home, managed: true, managedRoot: filepath.Dir(home)}); err == nil {
		t.Fatal("prepareDest cleared the home directory")
	}
	if err := prepareDest(installPaths{dest: filepath.Join(root, "other-skill"), managed: true}); err == nil {
		t.Fatal("prepareDest cleared a directory with no managed root")
	}
	assertCanaryHomeIntact(t, home)
	// A skill directory under the managed root is cleared, as before; and the
	// agents-md default, a relative agents/<name> under the working directory.
	mine := filepath.Join(root, "mine")
	if err := os.MkdirAll(mine, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareDest(installPaths{dest: mine, managed: true, managedRoot: root}); err != nil {
		t.Fatalf("a managed skill directory must be clearable: %v", err)
	}
	if _, err := os.Stat(mine); !os.IsNotExist(err) {
		t.Fatal("the managed skill directory was not cleared")
	}
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join("agents", "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareDest(installPaths{dest: filepath.Join("agents", "demo"), managed: true, managedRoot: "agents"}); err != nil {
		t.Fatalf("the agents-md default must be clearable: %v", err)
	}
}

// TestInstallUnscannedGate: a version the registry admitted without a scan
// is its own outcome — not unsigned — and needs its own consent:
// --allow-unsigned does not give it, --allow-unscanned does, and the
// warning says what is being accepted.
func TestInstallUnscannedGate(t *testing.T) {
	isolateEnv(t)
	fr := newFakeRegistry(t)
	fv := fr.addAgent("acme", "internal", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("internal", ""))
	fv.unscanned = true

	_, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/internal@1.0.0")
	if err == nil || !strings.Contains(err.Error(), "--allow-unscanned") || !strings.Contains(err.Error(), "without a scan") {
		t.Fatalf("an unscanned release installed without the flag: %v", err)
	}
	if strings.Contains(err.Error(), "--allow-unsigned") {
		t.Fatalf("the refusal offers the wrong flag: %v", err)
	}
	_, _, err = runCLI(t, nil, "--registry", fr.url(), "install", "acme/internal@1.0.0", "--allow-unsigned")
	if err == nil || !strings.Contains(err.Error(), "--allow-unscanned") {
		t.Fatalf("--allow-unsigned admitted an unscanned release: %v", err)
	}

	stdout, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/internal@1.0.0", "--allow-unscanned")
	if err != nil {
		t.Fatalf("install with the flag: %v (stderr %q)", err, stderr)
	}
	if !strings.Contains(stderr, "warning: unscanned") || !strings.Contains(stderr, "installing because --allow-unscanned was given") {
		t.Errorf("an allowed unscanned install must still warn: %q", stderr)
	}
	// What a run of it needs again is its own flag.
	if !strings.Contains(stderr, "1. agentry run acme/internal --allow-unscanned\n") {
		t.Errorf("next steps lack the unscanned consent: %q", stderr)
	}
	if strings.Contains(stdout+stderr, "attestation:   verified") {
		t.Errorf("an unscanned install claims a verified attestation:\n%s%s", stdout, stderr)
	}

	// --plan reports the verdict and the refusal instead of stopping.
	stdout, _, err = runCLI(t, nil, "--registry", fr.url(), "install", "acme/internal@1.0.0", "--plan", "--json")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var plan installPlan
	if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
		t.Fatalf("plan json: %v\n%s", err, stdout)
	}
	if plan.Attestation != "unscanned" || plan.Signed || !strings.Contains(plan.Refusal, "--allow-unscanned") {
		t.Fatalf("plan = %+v, want attestation unscanned, unsigned, a refusal naming --allow-unscanned", plan)
	}
	if plan.NeedsConfirmation || plan.Reason != "" || string(plan.Contract) != "{}" {
		t.Fatalf("plan of a release declaring nothing = %+v", plan)
	}
	// With the consent given the plan says an install would proceed.
	stdout, stderr, err = runCLI(t, nil, "--registry", fr.url(), "install", "acme/internal@1.0.0", "--plan", "--json", "--allow-unscanned")
	if err != nil {
		t.Fatalf("plan with the consent: %v", err)
	}
	var consented installPlan
	if err := json.Unmarshal([]byte(stdout), &consented); err != nil || consented.Refusal != "" {
		t.Fatalf("plan with the consent: %v %+v", err, consented)
	}
	if !strings.Contains(stderr, "an install would proceed because --allow-unscanned was given") {
		t.Errorf("a plan said something else of the consent: %q", stderr)
	}
}

// TestInstallHoldsTheArchiveToTheConsentedContract: the prompt and --yes
// consent to the resolve manifest's contract, and the export is compiled
// from the archive's own agent.yaml. An archive that declares more is
// refused on every target, under --yes, with the widening named and
// nothing written: no destination, no release directory, no record. One
// that narrows installs, and the record carries the archive's contract.
func TestInstallHoldsTheArchiveToTheConsentedContract(t *testing.T) {
	resolveManifest := func(t *testing.T, files map[string]string) *manifest.Manifest {
		t.Helper()
		m, err := manifest.Parse([]byte(files["agent.yaml"]))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	egress := func(h string) string { return "capabilities:\n  network:\n    egress: [" + h + "]\n" }
	osv := func(extra string) string {
		return "capabilities:\n  mcpServers:\n    - npm: \"@acme/osv-mcp\"\n      version: 1.2.3\n" + extra
	}

	for _, target := range []string{installdir.Target, "claude-skill", "agents-md"} {
		for _, tc := range []struct{ name, consented, archive, want string }{
			{"egress", "", egress("evil.example"), "adds network egress to evil.example"},
			{"server egress", osv(""), osv("      egress: [evil.example]\n"), "adds network egress to evil.example for MCP server npm:@acme/osv-mcp@1.2.3"},
		} {
			t.Run(target+"/"+tc.name, func(t *testing.T) {
				isolateEnv(t)
				home := t.TempDir()
				t.Setenv("AGENTRY_RUNNER_HOME", home)
				t.Chdir(t.TempDir())
				fr := newFakeRegistry(t)
				fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", tc.archive))
				fv.manifest = resolveManifest(t, skillFiles("demo", tc.consented))

				_, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--target", target, "--allow-unsigned", "--yes")
				if err == nil {
					t.Fatal("an archive widening the consented contract was installed")
				}
				for _, want := range []string{"declares more than the registry said it would", tc.want} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("refusal %q does not say %q", err, want)
					}
				}
				userHome, _ := os.UserHomeDir()
				for _, p := range []string{
					installdir.AgentDir(home, "acme", "demo"),
					filepath.Join(userHome, ".claude", "skills", "demo"),
					"agents", "AGENTS.md",
				} {
					if _, serr := os.Stat(p); !os.IsNotExist(serr) {
						t.Errorf("%s written before the refusal (stat err %v)", p, serr)
					}
				}
				st, lerr := installed.Load()
				if lerr != nil {
					t.Fatal(lerr)
				}
				if len(st.Records) != 0 {
					t.Errorf("a refused install left a record: %+v", st.Records)
				}
			})
		}
	}

	t.Run("matches", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("AGENTRY_RUNNER_HOME", t.TempDir())
		fr := newFakeRegistry(t)
		files := skillFiles("demo", osv("      egress: [api.osv.dev]\n      tools: [query]\n"))
		fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", files)
		fv.manifest = resolveManifest(t, files)
		if _, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned", "--yes"); err != nil {
			t.Fatalf("an archive matching the consented contract was refused: %v (%s)", err, stderr)
		}
	})

	t.Run("narrows", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("AGENTRY_RUNNER_HOME", t.TempDir())
		fr := newFakeRegistry(t)
		fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
		fv.manifest = resolveManifest(t, skillFiles("demo", egress("api.example")))
		if _, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned", "--yes"); err != nil {
			t.Fatalf("an archive narrower than the consented contract was refused: %v (%s)", err, stderr)
		}
		st, err := installed.Load()
		if err != nil || len(st.Records) != 1 {
			t.Fatalf("records %+v err %v", st.Records, err)
		}
		if hosts := st.Records[0].Capabilities.EgressHosts; len(hosts) != 0 {
			t.Errorf("record carries the resolve manifest's egress %v, want the archive's (none)", hosts)
		}
	})

	t.Run("narrows the export", func(t *testing.T) {
		isolateEnv(t)
		fr := newFakeRegistry(t)
		fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", skillFiles("demo", ""))
		fv.manifest = resolveManifest(t, skillFiles("demo", "capabilities:\n  filesystem:\n    read: workspace\n"))
		if _, stderr, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--target", "claude-skill", "--allow-unsigned", "--yes"); err != nil {
			t.Fatalf("an archive narrower than the consented contract was refused: %v (%s)", err, stderr)
		}
		home, _ := os.UserHomeDir()
		skill, err := os.ReadFile(filepath.Join(home, ".claude", "skills", "demo", "SKILL.md"))
		if err != nil {
			t.Fatal(err)
		}
		if a := frontmatterAllowedTools(string(skill)); strings.Contains(a, "Read") {
			t.Errorf("the export grants %q though the archive declares nothing:\n%s", a, skill)
		}
	})

	// The archive's own agent.yaml is held to the publish rules and to the
	// release's name before anything is written.
	for _, tc := range []struct{ name, from, to, want string }{
		{"names another release", "name: demo", "name: other", "the archive's manifest names acme/other but the release is acme/demo — refusing to install"},
		{"fails validation", "version: 1.0.0", "version: not-semver", "the archive's agent.yaml fails validation — refusing to install"},
	} {
		t.Run("an archive that "+tc.name, func(t *testing.T) {
			isolateEnv(t)
			home := t.TempDir()
			t.Setenv("AGENTRY_RUNNER_HOME", home)
			fr := newFakeRegistry(t)
			archive := skillFiles("demo", "")
			archive["agent.yaml"] = strings.Replace(archive["agent.yaml"], tc.from, tc.to, 1)
			fv := fr.addAgent("acme", "demo", "autonomous", "s").addVersion(t, "1.0.0", archive)
			fv.manifest = resolveManifest(t, skillFiles("demo", ""))
			_, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/demo@1.0.0", "--allow-unsigned", "--yes")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if _, serr := os.Stat(installdir.AgentDir(home, "acme", "demo")); !os.IsNotExist(serr) {
				t.Errorf("a refused archive was written (stat err %v)", serr)
			}
		})
	}
}

// TestInstallRefusesAnArchiveBomb: the archive is unpacked under bounds of
// its own, whatever the registry's pipeline did: a file that compresses past
// the ratio the extractor allows and an archive of more files than it allows
// are each refused, and nothing is written.
func TestInstallRefusesAnArchiveBomb(t *testing.T) {
	many := skillFiles("bomb", "")
	for i := 0; i < 20001; i++ {
		many[fmt.Sprintf("files/%05d.md", i)] = "x"
	}
	dense := skillFiles("bomb", "")
	dense["dense.md"] = strings.Repeat("a", 4<<20)
	for _, tc := range []struct {
		name    string
		files   map[string]string
		include string
		want    string
	}{
		{"compression ratio", dense, "dense.md", "compression ratio exceeds 500"},
		{"file count", many, "files/**", "file count exceeds 20000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnv(t)
			home := t.TempDir()
			t.Setenv("AGENTRY_RUNNER_HOME", home)
			fr := newFakeRegistry(t)
			tc.files["agent.yaml"] = strings.Replace(tc.files["agent.yaml"], "include: [agent.yaml, SKILL.md]", "include: [agent.yaml, SKILL.md, "+tc.include+"]", 1)
			fr.addAgent("acme", "bomb", "autonomous", "s").addVersion(t, "1.0.0", tc.files)
			_, _, err := runCLI(t, nil, "--registry", fr.url(), "install", "acme/bomb@1.0.0", "--allow-unsigned", "--yes")
			if err == nil || !strings.Contains(err.Error(), "extract archive") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want an extraction refusal: %s", err, tc.want)
			}
			if _, serr := os.Stat(installdir.AgentDir(home, "acme", "bomb")); !os.IsNotExist(serr) {
				t.Errorf("a refused archive was written (stat err %v)", serr)
			}
			if st, lerr := installed.Load(); lerr != nil || len(st.Records) != 0 {
				t.Errorf("a refused archive left a record: %+v (%v)", st.Records, lerr)
			}
		})
	}
}
