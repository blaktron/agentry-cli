package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/endpointcheck"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
)

// fakeEndpointCheck answers the endpoint check with found, and the build
// with *build, counting the checks made and keeping what each was sent.
func fakeEndpointCheck(t *testing.T, found endpointcheck.Findings, build *string) *[]endpointcheck.Endpoint {
	t.Helper()
	var asked []endpointcheck.Endpoint
	prevCheck, prevBuild := checkEndpoint, endpointBuild
	checkEndpoint = func(_ context.Context, e endpointcheck.Endpoint) (endpointcheck.Findings, error) {
		asked = append(asked, e)
		f := found
		f.Checked = time.Now().UTC()
		return f, nil
	}
	endpointBuild = func(context.Context, string, string) string { return *build }
	t.Cleanup(func() { checkEndpoint, endpointBuild = prevCheck, prevBuild })
	return &asked
}

// A saved model on a server of the person's own is shown what the server
// does, in text and in --json, from a check made once for the server's
// address, model and build and made again when any of them changes.
func TestTheModelsCommandShowsWhatTheServerDoes(t *testing.T) {
	_, _ = modelsFixture(t)
	build := "0.13.1 (/version)"
	asked := fakeEndpointCheck(t, endpointcheck.Findings{
		ToolCalls: endpointcheck.CallsParsed, CallsTogether: true, CallIDs: true,
		ReasoningField: "reasoning", Replay: endpointcheck.ReplayDropped,
	}, &build)
	srv := modelEndpoint(t, 32768, "Qwen3.6-35B-A3B", "llama4")
	cli(t, "providers", "add", "custom", "--name", "Lab", "--base-url", srv.URL+"/v1")

	_, errOut, err := runCLI(t, strings.NewReader(""), "models", "add", "Qwen", "--provider", "custom-lab", "--model", "Qwen3.6-35B-A3B")
	if err != nil {
		t.Fatalf("a save the check warns about was refused: %v\n%s", err, errOut)
	}
	for _, want := range []string{"endpoint check:", "tool calls: parsed, two in one reply, with ids", "reasoning: in reasoning; dropped when sent back", "server build: 0.13.1 (/version)", "warning: " + srv.URL + "/v1 drops the reasoning sent back to Qwen3.6-35B-A3B"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("the save says nothing of %q:\n%s", want, errOut)
		}
	}
	if len(*asked) != 1 || (*asked)[0].Model != "Qwen3.6-35B-A3B" || !strings.Contains(string((*asked)[0].ExtraBody), `"preserve_thinking":true`) {
		t.Fatalf("the check was asked %+v", *asked)
	}

	if out := cli(t, "models", "list"); !strings.Contains(out, "  tool calls: parsed") || len(*asked) != 1 {
		t.Errorf("models list shows %d checks and:\n%s", len(*asked), out)
	}
	// A check asks again, as after the server's settings changed.
	out := cli(t, "models", "check", "Qwen")
	if len(*asked) != 2 {
		t.Errorf("models check asked %d times in all, want 2", len(*asked))
	}
	if !strings.Contains(out, "ok: ") || !strings.Contains(out, "  reasoning: in reasoning; dropped when sent back") {
		t.Errorf("models check:\n%s", out)
	}
	var checked struct {
		Model savedModelOut
		OK    bool
	}
	if err := json.Unmarshal([]byte(cli(t, "--json", "models", "check", "Qwen")), &checked); err != nil || !checked.OK || checked.Model.Endpoint == nil ||
		checked.Model.Endpoint.Replay != endpointcheck.ReplayDropped || len(checked.Model.Warnings) != 1 {
		t.Fatalf("models check --json: %+v (%v)", checked, err)
	}
	var list struct{ Models []savedModelOut }
	if err := json.Unmarshal([]byte(cli(t, "--json", "models", "list")), &list); err != nil {
		t.Fatal(err)
	}
	for _, m := range list.Models {
		if (m.Name == "Qwen") != (m.Endpoint != nil) {
			t.Errorf("models list --json: %s has findings %+v", m.Name, m.Endpoint)
		}
	}
	cli(t, "models", "add", "Llama", "--provider", "custom-lab", "--model", "llama4")
	if len(*asked) != 4 {
		t.Errorf("a new model is asked: %d checks in all, want 4", len(*asked))
	}
}

// A run on the Agentry harness against a server of the person's own is told
// what the server gets wrong and goes on, its harness following what was
// found; any other harness, and any hosted model, asks nothing.
// A check that could not ask is not made again before every run for a while,
// and the run goes on as configured.
func TestARunDoesNotWaitOnAServerThatCouldNotBeAskedJustNow(t *testing.T) {
	_, _ = isolateRunnerHome(t)
	calls := 0
	prevCheck, prevBuild := checkEndpoint, endpointBuild
	checkEndpoint = func(context.Context, endpointcheck.Endpoint) (endpointcheck.Findings, error) {
		calls++
		return endpointcheck.Findings{}, errors.New("endpoint check: the server answered 503: busy")
	}
	endpointBuild = func(context.Context, string, string) string { return "" }
	t.Cleanup(func() { checkEndpoint, endpointBuild = prevCheck, prevBuild })
	own := &policy.Policy{Model: policy.Model{Provider: policy.ProviderCustom, Name: "m", BaseURL: "http://127.0.0.1:1/v1"}}
	var w bytes.Buffer
	for range 2 {
		if got := runEndpointCheck(context.Background(), &w, own, adapter.AgentryHarnessAdapterName); got != nil {
			t.Fatalf("a failed check gave %+v", got)
		}
	}
	if calls != 1 || strings.Count(w.String(), "could not ask the server") != 2 || !strings.Contains(w.String(), "asked again after") {
		t.Errorf("%d checks; the runs said:\n%s", calls, w.String())
	}
}

func TestARunWarnsOfWhatTheServerGetsWrongAndGoesOn(t *testing.T) {
	_, _ = isolateRunnerHome(t)
	build := ""
	asked := fakeEndpointCheck(t, endpointcheck.Findings{ToolCalls: endpointcheck.CallsText, Replay: endpointcheck.ReplayNotAsked, DefaultOutputLimit: 300}, &build)
	own := &policy.Policy{Model: policy.Model{Provider: policy.ProviderCustom, Name: "gemma-4-31b", BaseURL: "http://127.0.0.1:1/v1", APIKeyEnv: "LAB_KEY"}}

	var w bytes.Buffer
	got := runEndpointCheck(context.Background(), &w, own, adapter.AgentryHarnessAdapterName)
	if got == nil || got.DefaultOutputLimit != 300 {
		t.Fatalf("the harness follows %+v", got)
	}
	if !strings.Contains(w.String(), "warning: gemma-4-31b on http://127.0.0.1:1/v1 returns tool calls as text") || !strings.Contains(w.String(), "--jinja") {
		t.Errorf("the run says:\n%s", w.String())
	}
	w.Reset()
	if again := runEndpointCheck(context.Background(), &w, own, adapter.AgentryHarnessAdapterName); again == nil || len(*asked) != 1 || !strings.Contains(w.String(), "warning:") || strings.Contains(w.String(), "checking what") {
		t.Errorf("the next run: %+v, %d checks, said:\n%s", again, len(*asked), w.String())
	}
	w.Reset()
	build = "b2"
	if runEndpointCheck(context.Background(), &w, own, adapter.AgentryHarnessAdapterName); len(*asked) != 2 {
		t.Errorf("a new build is not asked: %d checks", len(*asked))
	}
	w.Reset()
	hosted := &policy.Policy{Model: policy.Model{Provider: policy.ProviderOpenRouter, Name: "x/y", APIKeyEnv: "K"}}
	if runEndpointCheck(context.Background(), &w, own, adapter.DefaultName) != nil || runEndpointCheck(context.Background(), &w, hosted, adapter.AgentryHarnessAdapterName) != nil || w.Len() != 0 || len(*asked) != 2 {
		t.Errorf("another harness or a hosted model was checked: %q, %d checks", w.String(), len(*asked))
	}
}
