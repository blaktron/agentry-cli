package engine

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blaktron/agentry-cli/internal/secretmask"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
)

// redactor masks the values that must never reach a receipt: the run's
// gateway token, every resolved secret value (the agent's and the declared
// servers', the same set writeSecretsFile writes) and the model API key. A
// session applies it to its transcript and events; a run and a session
// both apply it to the gateway and proxy logs, the agent's stderr receipt,
// the result text and the run's error — a declared server that prints its
// environment on failure would otherwise put a secret into gateway.log
// and, through the quoted tail, into result.json. A token renewed during
// the run is added while other goroutines mask, so the values are guarded.
type redactor struct {
	mu sync.RWMutex
	// whole are the values themselves; spellings are every way each can
	// stand in a receipt (secretmask.Spellings); values are what String
	// masks: the spellings, then the gateway's partial mask of each value.
	whole, spellings, values []string
}

// gatewayMask is how docker/mcp-gateway (v0.44.3, pkg/gateway/clientpool.go
// and pkg/mcp/remote.go maskSecret) lists a secret it injects at a server's
// start, verbose being its default: " - NAME: " + the value's first four
// characters + "****". Four characters are no whole value, so the redactor
// masks this form of every value it holds as well, and the line keeps the
// name and none of the value. A value shorter than redactMinLen is held by
// neither form, and is named in the receipt instead (withRedactionNote);
// redactMinLen >= 4 keeps the slice in range.
func gatewayMask(v string) string { return v[:4] + "****" }

// redactMinLen is the shortest value the redactor masks: a shorter one
// (`none`, `true`, a port) is a switch, not a credential, and masking it
// would garble every receipt that happens to contain the word.
const redactMinLen = 8

// redactedMask stands where a value was.
const redactedMask = "[redacted]"

func newRedactor(token string, secrets map[string]string, extra []string) *redactor {
	r := &redactor{}
	add := func(v string) {
		if len(v) >= redactMinLen {
			r.whole = append(r.whole, v)
		}
	}
	add(token)
	for _, v := range secrets {
		add(v)
	}
	for _, v := range extra {
		add(v)
	}
	r.order()
	return r
}

// order lays out what the redactor masks: every spelling of the whole
// values longest first, so a value that contains another is masked whole
// and a value inside JSON goes with its escapes, then the gateway's partial
// mask of each, so none of them can split a value that is masked whole.
func (r *redactor) order() {
	r.spellings = secretmask.Spellings(r.whole...)
	r.values = slices.Clone(r.spellings)
	for _, v := range r.whole {
		r.values = append(r.values, gatewayMask(v))
	}
}

// add masks one more value from now on: a connection's access token
// renewed mid-run. Nil-safe, as the rest.
func (r *redactor) add(v string) {
	if r == nil || len(v) < redactMinLen {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.Contains(r.whole, v) {
		return
	}
	r.whole = append(r.whole, v)
	r.order()
}

// pieceHold is how long an event that ends in what could be the start of a
// value waits for the next one before it is shown to a person watching:
// longer than the gap between a reply's pieces, and too short for them to
// miss the piece. The receipts have no such limit: however long the harness
// pauses, they take the event once what follows has decided.
var pieceHold = 250 * time.Millisecond

// stream masks the values that arrive in pieces, over the events of one
// harness: each entry is still masked with String as it leaves. limit is how
// long an entry can wait for the next one; zero is until that decides.
func (r *redactor) stream(limit time.Duration) *secretmask.Stream {
	return &secretmask.Stream{Mask: redactedMask, Limit: limit, Values: func() []string {
		if r == nil {
			return nil
		}
		r.mu.RLock()
		defer r.mu.RUnlock()
		return r.spellings
	}}
}

// withRedactionNote names, in the receipt's enforced capabilities, every
// declared secret whose resolved value is too short for the redactor to
// mask, so the receipt never implies a mask it did not apply. Declared
// names only: the value is the thing not being masked. secrets is
// secretValues' map, keyed as the gateway reads it.
func withRedactionNote(enforced map[string]string, p Params, secrets map[string]string) map[string]string {
	short := map[string]bool{}
	check := func(name, key string) {
		if v := secrets[key]; v != "" && len(v) < redactMinLen {
			short[name] = true
		}
	}
	eachPlanSecret(p.Plan, check)
	if len(short) == 0 {
		return enforced
	}
	names := slices.Sorted(maps.Keys(short))
	out := maps.Clone(enforced)
	if out == nil {
		out = map[string]string{}
	}
	out["redaction"] = fmt.Sprintf("secret values shorter than %d characters are not masked in receipts: %s", redactMinLen, strings.Join(names, ", "))
	return out
}

// newRedactor builds the run's redactor from the values a run knows once
// its token and secrets exist, and hangs it off the run's directories so
// every later phase masks with the same one.
func (rd *runDirs) newRedactor(p Params, token string, secrets map[string]string) *redactor {
	// Both harness kinds: the agent container's env and, for a host-run
	// harness (claude, codex), the process env the key travels in.
	vars := append([]spec.EnvVar(nil), p.Plan.Harness.Agent.Env...)
	if p.Plan.Harness.Host != nil {
		vars = append(vars, p.Plan.Harness.Host.Env...)
	}
	// A target host's sign-in is the run's own credential too.
	extra := append(append(hostSecretValues(vars), hostCredentialValues(p)...), inferenceSecrets(p)...)
	rd.redact = newRedactor(token, secrets, append(extra, calendarSessionValues(p)...))
	return rd.redact
}

// calendarSessionValues are the cookie values of the calendar feeds'
// browser sign-ins, each masked on its own as well as the sign-in whole, so
// a cookie quoted outside the sign-in's own text is masked too.
func calendarSessionValues(p Params) []string {
	g := p.Plan.Capabilities.Calendar
	if g == nil {
		return nil
	}
	var out []string
	for _, f := range g.Feeds {
		if f.SessionEnv != "" {
			out = append(out, toolsrv.CalendarSessionValues(p.CalendarURLs[f.SessionEnv])...)
		}
	}
	return out
}

// String masks every known value in s.
func (r *redactor) String(s string) string {
	if r == nil {
		return s
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, v := range r.values {
		s = strings.ReplaceAll(s, v, redactedMask)
	}
	return s
}

// Err masks every known value in an error's text, keeping its exit class.
// An error whose text carries nothing to mask is returned as is, so
// callers' errors.Is checks still see it.
func (r *redactor) Err(err error) error {
	if r == nil || err == nil {
		return err
	}
	msg := err.Error()
	masked := r.String(msg)
	if masked == msg {
		return err
	}
	var ce *ClassifiedError
	if errors.As(err, &ce) {
		return Classify(ce.Code, errors.New(masked))
	}
	return errors.New(masked)
}

// File rewrites a receipt file with every known value masked, and leaves
// it untouched — byte for byte — when there is nothing to mask. Used for
// the agent's stderr, which the harness process writes directly.
func (r *redactor) File(path string) {
	if r == nil {
		return
	}
	r.mu.RLock()
	empty := len(r.values) == 0
	r.mu.RUnlock()
	if empty {
		return
	}
	b, err := os.ReadFile(path) //nolint:gosec // our receipts file
	if err != nil {
		return
	}
	masked := r.String(string(b))
	if masked == string(b) {
		return
	}
	_ = os.WriteFile(path, []byte(masked), 0o644)
}
