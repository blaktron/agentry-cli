package main

import (
	"bytes"
	"context"
	"encoding/json"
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

	out := cli(t, "models", "check", "Qwen")
	if len(*asked) != 1 {
		t.Errorf("the same server, model and build was checked again")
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
	if !strings.Contains(cli(t, "models", "list"), "  tool calls: parsed") {
		t.Error("models list shows no findings")
	}

	build = "0.14.0 (/version)"
	cli(t, "models", "check", "Qwen")
	cli(t, "models", "add", "Llama", "--provider", "custom-lab", "--model", "llama4")
	if len(*asked) != 3 {
		t.Errorf("a new build and a new model are asked %d times in all, want 3", len(*asked))
	}
}

// A run on the Agentry harness against a server of the person's own is told
// what the server gets wrong and goes on, its harness following what was
// found; any other harness, and any hosted model, asks nothing.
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
	hosted := &policy.Policy{Model: policy.Model{Provider: policy.ProviderOpenRouter, Name: "x/y", APIKeyEnv: "K"}}
	if runEndpointCheck(context.Background(), &w, own, adapter.DefaultName) != nil || runEndpointCheck(context.Background(), &w, hosted, adapter.AgentryHarnessAdapterName) != nil || w.Len() != 0 || len(*asked) != 1 {
		t.Errorf("another harness or a hosted model was checked: %q, %d checks", w.String(), len(*asked))
	}
}
