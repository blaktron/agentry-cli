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
// A server that reports no build, or only its software's name in a Server
// header, is asked again after UnknownBuildAge, since nothing else says it
// changed. A check that could not ask is not made again for FailureAge, so a
// busy server does not hold up every run. At most storeMax are kept, the
// oldest dropped first.
const (
	UnknownBuildAge = 7 * 24 * time.Hour
	FailureAge      = 10 * time.Minute
	storeMax        = 64
)

// Kept is one server's findings for one model, and the last check that could
// not ask it, when that came after them.
type Kept struct {
	Endpoint string   `json:"endpoint"`
	Model    string   `json:"model"`
	Findings Findings `json:"findings"`
	Failure  *Failure `json:"failure,omitempty"`
}

// Failure is a check that could not ask the server.
type Failure struct {
	Build  string    `json:"build,omitempty"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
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
		if k.Endpoint != where || k.Model != model || k.Findings.Checked.IsZero() || k.Findings.Build != build {
			continue
		}
		if (build == "" || strings.HasSuffix(build, headerSource)) && s.now().Sub(k.Findings.Checked) > UnknownBuildAge {
			return Findings{}, false
		}
		return k.Findings, true
	}
	return Findings{}, false
}

// RecentFailure is why the last check of the server at baseURL, model and
// build could not ask it, when that was within FailureAge.
func (s Store) RecentFailure(baseURL, model, build string) (Failure, bool) {
	where := Where(baseURL)
	for _, k := range s.read() {
		if k.Endpoint == where && k.Model == model && k.Failure != nil && k.Failure.Build == build && s.now().Sub(k.Failure.At) < FailureAge {
			return *k.Failure, true
		}
	}
	return Failure{}, false
}

// Latest is the newest findings kept for the server at baseURL and model,
// whatever its build.
func (s Store) Latest(baseURL, model string) (Findings, bool) {
	where := Where(baseURL)
	var out Findings
	found := false
	for _, k := range s.read() {
		if k.Endpoint == where && k.Model == model && !k.Findings.Checked.IsZero() && (!found || k.Findings.Checked.After(out.Checked)) {
			out, found = k.Findings, true
		}
	}
	return out, found
}

// Keep records f for the server at baseURL and model, in place of what was
// kept for them before.
func (s Store) Keep(baseURL, model string, f Findings) error {
	return s.put(baseURL, model, func(*Kept) Kept { return Kept{Findings: f} })
}

// KeepFailure records that a check of the server at baseURL, model and build
// could not ask it, keeping the findings from before.
func (s Store) KeepFailure(baseURL, model, build, reason string) error {
	return s.put(baseURL, model, func(was *Kept) Kept {
		k := Kept{Failure: &Failure{Build: build, At: s.now().UTC(), Reason: reason}}
		if was != nil {
			k.Findings = was.Findings
		}
		return k
	})
}

// put replaces the entry for the server at baseURL and model with what next
// makes of it (nil when there was none).
func (s Store) put(baseURL, model string, next func(was *Kept) Kept) error {
	where := Where(baseURL)
	all := s.read()
	var was *Kept
	if i := slices.IndexFunc(all, func(k Kept) bool { return k.Endpoint == where && k.Model == model }); i >= 0 {
		k := all[i]
		was = &k
	}
	all = slices.DeleteFunc(all, func(k Kept) bool { return k.Endpoint == where && k.Model == model })
	k := next(was)
	k.Endpoint, k.Model = where, model
	all = append(all, k)
	slices.SortStableFunc(all, func(a, b Kept) int { return a.changed().Compare(b.changed()) })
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

// changed is when the entry last changed.
func (k Kept) changed() time.Time {
	if k.Failure != nil && k.Failure.At.After(k.Findings.Checked) {
		return k.Failure.At
	}
	return k.Findings.Checked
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
	for i := range out {
		out[i] += "; once it is changed, agentry models check asks the server again"
	}
	return out
}
