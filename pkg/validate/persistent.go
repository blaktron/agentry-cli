package validate

import (
	"strconv"
	"strings"

	"github.com/blaktron/agentry/pkg/manifest"
)

// persistentServersPath is where a manifest declares its MCP servers.
const persistentServersPath = "capabilities.mcpServers"

// PersistentServers is the finding against a release that is only ever a
// persistent agent and declares MCP servers; nil for any other. Those are
// the servers of a run. A persistent agent's are the ones on its roster,
// which the person adds and switches, so nothing would ever start what such
// a release declares. A release that runs in another mode too keeps its
// servers for those runs (RunServers).
func PersistentServers(m *manifest.Manifest) *manifest.Issue {
	if !m.IsPersistent() || len(m.SupportedModes()) > 1 || len(m.Capabilities.MCPServers) == 0 {
		return nil
	}
	return &manifest.Issue{Rule: "V16", Severity: manifest.SeverityError, Path: persistentServersPath,
		Message: "a persistent agent's MCP servers are the ones on its roster, never its manifest's: remove " + serverNames(m) +
			", and have the person add each with agentry agent configure --add-server"}
}

// RunServers names the servers m declares for its runs, which its persistent
// agent is not given; "" when m is no persistent release or declares none.
func RunServers(m *manifest.Manifest) string {
	if !m.IsPersistent() || len(m.Capabilities.MCPServers) == 0 {
		return ""
	}
	return serverNames(m)
}

// serverNames quotes each name: it is the manifest's own text, which no rule
// may have passed yet.
func serverNames(m *manifest.Manifest) string {
	names := make([]string, 0, len(m.Capabilities.MCPServers))
	for _, s := range m.Capabilities.MCPServers {
		names = append(names, strconv.Quote(s.SourceID()))
	}
	return strings.Join(names, ", ")
}

// withPersistentServers adds PersistentServers to a manifest's issues, unless
// the rules reported it already.
func withPersistentServers(m *manifest.Manifest, issues []error) []error {
	found := PersistentServers(m)
	if found == nil {
		return issues
	}
	for _, e := range issues {
		if is, ok := manifest.AsIssue(e); ok && is.Rule == found.Rule && is.Path == found.Path {
			return issues
		}
	}
	return append(issues, found)
}
