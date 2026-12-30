package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// The gateway's secrets file is one KEY=value line a secret, as
// docker/mcp-gateway v0.44.3 reads it (pkg/gateway/configuration.go
// readSecretsFromFile): each line trimmed, and at the first line with no
// "=", or too long for its reader, no secret of the file kept. A gateway
// bump re-checks both.

// maxSecretLine is the longest line that reader takes, its line end
// included.
const maxSecretLine = 64 << 10

// secretLines are the file's lines for keys, or the refusal of the values
// it cannot carry: one of them would take every other secret with it.
func secretLines(plan *spec.Plan, keys []string, values map[string]string) (string, error) {
	names := secretNames(plan)
	named := func(key string) string {
		if n := names[key]; n != "" {
			return n
		}
		return key
	}
	broken, long := map[string]bool{}, map[string]bool{}
	var b strings.Builder
	for _, k := range keys {
		// The gateway drops the space at a line's end, so a value stored
		// with its line end is as good as one without.
		line := k + "=" + strings.TrimRightFunc(values[k], unicode.IsSpace) + "\n"
		switch {
		case strings.ContainsAny(line[:len(line)-1], "\n\x00"):
			broken[named(k)] = true
		case len(line) > maxSecretLine:
			long[named(k)] = true
		}
		b.WriteString(line)
	}
	list := func(set map[string]bool) string { return strings.Join(slices.Sorted(maps.Keys(set)), ", ") }
	var errs []error
	if len(broken) > 0 {
		errs = append(errs, fmt.Errorf("secret(s) with a line break or a NUL inside the value: %s; a run hands its servers secrets of one line, so store each as one line, in a form its server reads", list(broken)))
	}
	if len(long) > 0 {
		errs = append(errs, fmt.Errorf("secret(s) too long: %s; a run hands its servers secrets of at most %d KiB", list(long), maxSecretLine>>10))
	}
	if len(errs) > 0 {
		return "", Classify(ExitPolicy, errors.Join(errs...))
	}
	return b.String(), nil
}

// secretNames maps each secret's key in the file to its declared name.
func secretNames(plan *spec.Plan) map[string]string {
	names := map[string]string{}
	eachPlanSecret(plan, func(name, key string) { names[key] = name })
	return names
}

// checkSecretsFound reads the gateway's startup log for the line it writes
// when it starts a server without a secret the catalog names, giving it a
// placeholder instead (pkg/gateway/clientpool.go), and names the secret and
// the server: the server would answer every call as unauthorized.
func checkSecretsFound(logs string, plan *spec.Plan) error {
	for _, line := range strings.Split(logs, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "Warning: Secret '")
		if !ok {
			continue
		}
		key, rest, ok := strings.Cut(rest, "' not found for server '")
		server, _, end := strings.Cut(rest, "'")
		if !ok || !end {
			continue
		}
		name := key
		if n := secretNames(plan)[key]; n != "" {
			name = n
		}
		return fmt.Errorf("the gateway started the server %s without its secret %s, which it did not find in the run's secrets", server, name)
	}
	return nil
}
