package endpointcheck

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// headerSource marks a build read from a Server header, which names the
// server's software and may stay the same while what it serves changes.
const headerSource = "(Server header)"

// buildTimeout bounds each request that asks a server its version, and
// buildBudget all of them.
const (
	buildTimeout = 5 * time.Second
	buildBudget  = 10 * time.Second
)

// Build is the server's version as the common servers report it: vLLM's
// /version, Ollama's /api/version, llama.cpp's build in /props, else the
// Server header its models listing answers with. It says where it read it,
// and is "" when the server reports none.
func Build(ctx context.Context, baseURL, key string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if _, err := chatBase(base); err != nil {
		return ""
	}
	root := strings.TrimSuffix(base, "/v1")
	ctx, cancel := context.WithTimeout(ctx, buildBudget)
	defer cancel()
	tries := []struct {
		path, member string
	}{
		{"/version", "version"},
		{"/api/version", "version"},
		{"/props", "build_info"},
	}
	for _, t := range tries {
		body, _, ok := get(ctx, root+t.path, key)
		if !ok {
			continue
		}
		var o map[string]json.RawMessage
		var v string
		if json.Unmarshal(body, &o) == nil && json.Unmarshal(o[t.member], &v) == nil {
			if v = oneLine(v); v != "" {
				return v + " (" + t.path + ")"
			}
		}
	}
	if _, h, ok := get(ctx, base+"/models", key); ok {
		if v := oneLine(h.Get("Server")); v != "" {
			return v + " " + headerSource
		}
	}
	return ""
}

// get makes one GET and returns a 200's body and headers.
func get(ctx context.Context, endpoint, key string) ([]byte, http.Header, bool) {
	ctx, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, false
	}
	req.Header.Set("Accept", "application/json")
	if k := strings.TrimSpace(key); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	return b, resp.Header, err == nil
}

// oneLine is a server's word, short, printable and on one line.
func oneLine(s string) string { return Printable(s, 80) }
