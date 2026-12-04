package endpointcheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// StoreFile is the file under the runner home that keeps the findings.
const StoreFile = "endpoint-checks.json"

// Kept findings are used again for the same server address, model and build.
// A server that reports no build is asked again after UnknownBuildAge, since
// nothing else says it changed; at most storeMax are kept, the oldest
// dropped first.
const (
	UnknownBuildAge = 7 * 24 * time.Hour
	storeMax        = 64
)

// Kept is one server's findings for one model.
type Kept struct {
	Endpoint string   `json:"endpoint"`
	Model    string   `json:"model"`
	Findings Findings `json:"findings"`
}

// Store is the kept findings in the file at Path.
type Store struct {
	Path string
	// Now is the time; nil is the clock.
	Now func() time.Time
}

// StoreIn is the store in the runner home dir.
func StoreIn(home string) Store { return Store{Path: filepath.Join(home, StoreFile)} }

func (s Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// read is every kept entry; a file that is missing or unreadable keeps none,
// so the check is made again.
func (s Store) read() []Kept {
	b, err := os.ReadFile(s.Path)
	if err != nil {
		return nil
	}
	var all []Kept
	if json.Unmarshal(b, &all) != nil {
		return nil
	}
	return all
}

// Lookup is the findings kept for the server at baseURL, model and build,
// if they may be used again.
func (s Store) Lookup(baseURL, model, build string) (Findings, bool) {
	where := Where(baseURL)
	for _, k := range s.read() {
		if k.Endpoint != where || k.Model != model || k.Findings.Build != build {
			continue
		}
		if build == "" && s.now().Sub(k.Findings.Checked) > UnknownBuildAge {
			return Findings{}, false
		}
		return k.Findings, true
	}
	return Findings{}, false
}

// Latest is the newest findings kept for the server at baseURL and model,
// whatever its build.
func (s Store) Latest(baseURL, model string) (Findings, bool) {
	where := Where(baseURL)
	var out Findings
	found := false
	for _, k := range s.read() {
		if k.Endpoint == where && k.Model == model && (!found || k.Findings.Checked.After(out.Checked)) {
			out, found = k.Findings, true
		}
	}
	return out, found
}

// Keep records f for the server at baseURL and model, in place of what was
// kept for them before.
func (s Store) Keep(baseURL, model string, f Findings) error {
	where := Where(baseURL)
	all := slices.DeleteFunc(s.read(), func(k Kept) bool { return k.Endpoint == where && k.Model == model })
	all = append(all, Kept{Endpoint: where, Model: model, Findings: f})
	slices.SortStableFunc(all, func(a, b Kept) int { return a.Findings.Checked.Compare(b.Findings.Checked) })
	if len(all) > storeMax {
		all = all[len(all)-storeMax:]
	}
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return fmt.Errorf("endpoint checks: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return fmt.Errorf("endpoint checks: %w", err)
	}
	// Written whole and renamed into place, so a reader never sees half.
	tmp, err := os.CreateTemp(filepath.Dir(s.Path), ".endpoint-checks-*")
	if err != nil {
		return fmt.Errorf("endpoint checks: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("endpoint checks: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("endpoint checks: %w", err)
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("endpoint checks: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.Path); err != nil {
		return fmt.Errorf("endpoint checks: %w", err)
	}
	return nil
}

// Warnings are what a person should be told before a run: a server that
// returns calls as text or refuses tools, and, for a model whose family
// needs its earlier reasoning (replayWanted), a server that drops it. Each
// names the setting to look at. None refuses a run.
func Warnings(f Findings, model, baseURL string, replayWanted bool) []string {
	where := Where(baseURL)
	var out []string
	switch f.ToolCalls {
	case CallsText:
		out = append(out, fmt.Sprintf("%s on %s returns tool calls as text in its reply, so a run's calls are not made: turn on the server's tool-call parsing (llama.cpp: --jinja; vLLM: --enable-auto-tool-choice with the model's --tool-call-parser; LM Studio, Ollama: a model build whose chat template supports tools)", model, where))
	case CallsRefused:
		out = append(out, fmt.Sprintf("%s refuses a request that offers tools to %s, so a run cannot call any: turn on the server's tool calling (llama.cpp: --jinja; vLLM: --enable-auto-tool-choice with --tool-call-parser)", where, model))
	}
	if replayWanted && f.Replay == ReplayDropped {
		out = append(out, fmt.Sprintf("%s drops the reasoning sent back to %s in %s, and this model needs its earlier reasoning to keep reasoning through a run: look at the server's chat template and its reasoning settings (a template that reads earlier reasoning, the model's preserve_thinking switch, a reasoning parser)", where, model, strings.Join(ReasoningFields, ", ")))
	}
	return out
}
