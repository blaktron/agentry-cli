package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/endpointcheck"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
)

// checkEndpoint and endpointBuild ask a server of the person's own what it
// does and what build it is; seams, so tests reach no server.
var (
	checkEndpoint = endpointcheck.Check
	endpointBuild = endpointcheck.Build
)

// endpointFindings is what the server of the person's own does for m: the
// findings kept in the runner home for its address, model and build, else a
// check made now, said on w first, and kept. fresh asks the server again
// whatever is kept. A check that could not ask is not made again within
// endpointcheck.FailureAge unless fresh, so a busy server does not hold
// every run up.
func endpointFindings(ctx context.Context, w io.Writer, m policy.Model, key string, fresh bool) (endpointcheck.Findings, error) {
	home, err := policy.Home()
	if err != nil {
		return endpointcheck.Findings{}, err
	}
	store := endpointcheck.StoreIn(home)
	build := endpointBuild(ctx, m.BaseURL, key)
	if !fresh {
		if f, ok := store.Lookup(m.BaseURL, m.Name, build); ok {
			return f, nil
		}
		if failed, ok := store.RecentFailure(m.BaseURL, m.Name, build); ok {
			return endpointcheck.Findings{}, fmt.Errorf("%s (at %s; asked again after %s)", failed.Reason, failed.At.Local().Format("15:04"), failed.At.Add(endpointcheck.FailureAge).Local().Format("15:04"))
		}
	}
	_, _ = fmt.Fprintf(w, "checking what %s does with %s's tool calls, reasoning and output limit (a few small requests, kept for this server build)…\n", endpointcheck.Where(m.BaseURL), m.Name)
	f, err := checkEndpoint(ctx, endpointcheck.Endpoint{BaseURL: m.BaseURL, Model: m.Name, Key: key, ExtraBody: adapter.CheckExtraBody(m)})
	if err != nil {
		if kerr := store.KeepFailure(m.BaseURL, m.Name, build, err.Error()); kerr != nil {
			_, _ = fmt.Fprintf(w, "warning: the endpoint check's failure is not kept: %v\n", kerr)
		}
		return endpointcheck.Findings{}, err
	}
	f.Build = build
	if err := store.Keep(m.BaseURL, m.Name, f); err != nil {
		_, _ = fmt.Fprintf(w, "warning: the endpoint check's findings are not kept, so the next run asks again: %v\n", err)
	}
	return f, nil
}

// runEndpointCheck settles what the model's server does, for a run on the
// Agentry harness against a server of the person's own, and returns what of
// it the harness's configuration follows. A server that returns calls as
// text, refuses tools, or drops reasoning the model needs is warned about on
// w; nothing refuses the run, and a server that cannot be asked leaves the
// run as configured.
func runEndpointCheck(ctx context.Context, w io.Writer, pol *policy.Policy, adapterName string) *spec.EndpointSpec {
	m := pol.Model
	if adapterName != adapter.AgentryHarnessAdapterName || !m.OwnEndpoint() || strings.TrimSpace(m.Name) == "" {
		return nil
	}
	f, err := endpointFindings(ctx, w, m, runModelKey(m), false)
	if err != nil {
		_, _ = fmt.Fprintf(w, "endpoint check of %s: could not ask the server: %v; the run goes on as configured\n", m.Name, err)
		return nil
	}
	for _, s := range endpointWarnings(f, m) {
		_, _ = fmt.Fprintln(w, "warning: "+s)
	}
	return endpointcheck.ForHarness(f)
}

// findingsLines are the findings in words, one line each.
func findingsLines(f endpointcheck.Findings) []string {
	var calls string
	switch f.ToolCalls {
	case endpointcheck.CallsParsed:
		calls = "parsed"
		if f.CallsTogether {
			calls += ", two in one reply"
		} else {
			calls += ", one a reply"
		}
		if f.CallIDs {
			calls += ", with ids"
		} else {
			calls += ", without ids"
		}
	case endpointcheck.CallsText:
		calls = "returned as text in the reply"
	case endpointcheck.CallsRefused:
		calls = "refused: the server will not take a request that offers tools"
	default:
		calls = "none made when asked for"
	}
	reasoning := "none seen in a reply's reasoning members"
	if f.ReasoningField != "" {
		reasoning = "in " + f.ReasoningField
		switch f.Replay {
		case endpointcheck.ReplayTaken:
			reasoning += "; read back from " + f.ReplayField
		case endpointcheck.ReplayDropped:
			reasoning += "; dropped when sent back, in every member"
		}
	}
	limit := fmt.Sprintf("none below %d tokens", endpointcheck.LimitBound)
	if f.DefaultOutputLimit > 0 {
		limit = fmt.Sprintf("%d tokens when a request sets none", f.DefaultOutputLimit)
	}
	build := f.Build
	if build == "" {
		build = "not reported"
	}
	shape := "not found kept to: a QuickAgent's answer is not asked for in its schema's shape"
	if f.StructuredOutput {
		shape = "kept to: a QuickAgent's answer is asked for in its schema's shape"
	}
	return []string{
		"tool calls: " + calls,
		"reasoning: " + reasoning,
		"output limit: " + limit,
		"response schema: " + shape,
		"server build: " + build + ", checked " + f.Checked.UTC().Format("2006-01-02 15:04 UTC"),
	}
}

// sayEndpointFindings prints the findings, indented under a model's line,
// and the warnings a run on m would give.
func sayEndpointFindings(w io.Writer, f endpointcheck.Findings, m policy.Model) {
	for _, l := range findingsLines(f) {
		_, _ = fmt.Fprintln(w, "  "+l)
	}
	for _, s := range endpointWarnings(f, m) {
		_, _ = fmt.Fprintln(w, "  warning: "+s)
	}
}

// keptFindings is the newest findings kept for a saved model on a server of
// the person's own, with the model as a run reads it.
func keptFindings(pol *policy.Policy, sm policy.SavedModel) (policy.Model, endpointcheck.Findings, bool) {
	view, err := pol.ModelView(sm)
	if err != nil || !view.OwnEndpoint() {
		return policy.Model{}, endpointcheck.Findings{}, false
	}
	home, err := policy.Home()
	if err != nil {
		return policy.Model{}, endpointcheck.Findings{}, false
	}
	f, ok := endpointcheck.StoreIn(home).Latest(view.BaseURL, view.Name)
	return view, f, ok
}

// endpointWarnings are the warnings a run on m gives for f.
func endpointWarnings(f endpointcheck.Findings, m policy.Model) []string {
	return endpointcheck.Warnings(f, m.Name, m.BaseURL, adapter.ReplaysReasoning(m))
}
