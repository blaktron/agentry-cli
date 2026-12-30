package validate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAPersistentOnlyReleaseDeclaresNoMCPServers: a persistent agent's
// servers are the ones on its roster. A release that is nothing but one and
// declares a server is refused, naming the server and the roster; a release
// that also runs keeps its servers for its runs, and the check notes that its
// persistent agent is not given them.
func TestAPersistentOnlyReleaseDeclaresNoMCPServers(t *testing.T) {
	const pkg = "capabilities:\n  mcpServers:\n    - npm: \"@acme/lookup-mcp\"\n      version: 1.2.3\n"
	const remote = "capabilities:\n  mcpServers:\n    - url: https://mcp.example.com/mcp\n      auth: none\n"
	for _, tc := range []struct {
		name, modes, caps string
		names             string // the refusal's or the note's server
		refused, noted    bool
	}{
		{"a package server", "[persistent]", pkg, `"npm:@acme/lookup-mcp"`, true, false},
		{"a remote server", "[persistent]", remote, `"url:https://mcp.example.com/mcp"`, true, false},
		{"no server", "[persistent]", "", "", false, false},
		{"a release that also runs", "[autonomous, persistent]", pkg, `"npm:@acme/lookup-mcp"`, false, true},
		{"a release that only runs", "[autonomous]", pkg, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := workspace(t)
			raw, err := os.ReadFile(filepath.Join(dir, "agent.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Replace(string(raw), "modes: [autonomous]\n", "modes: "+tc.modes+"\n"+tc.caps, 1)
			if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			var notes strings.Builder
			r, err := Workspace(dir, Options{ErrOut: &notes})
			if err != nil {
				t.Fatal(err)
			}
			var found []Issue
			for _, is := range r.Issues {
				if is.Severity == "error" {
					found = append(found, is)
				}
			}
			if !tc.refused {
				if len(found) != 0 || !r.Passed {
					t.Errorf("issues %+v, passed %v, want none", found, r.Passed)
				}
			} else if len(found) != 1 || r.Passed || r.Counts.Errors != 1 || found[0].Rule != "V16" || found[0].Path != "capabilities.mcpServers" ||
				!strings.Contains(found[0].Message, tc.names) || !strings.Contains(found[0].Message, "agentry agent configure --add-server") {
				t.Errorf("issues %+v, passed %v, want the one refusal", found, r.Passed)
			}
			if noted := strings.Contains(notes.String(), "it is not given them") && strings.Contains(notes.String(), tc.names); noted != tc.noted {
				t.Errorf("notes %q, want a note of the servers: %v", notes.String(), tc.noted)
			}
		})
	}
}
