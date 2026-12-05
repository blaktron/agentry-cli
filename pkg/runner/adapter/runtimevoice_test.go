package adapter

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// Every message the runner writes into the Agentry harness's conversation on
// its own reaches the model as the runtime's: an answer to a turn that would
// end (the harness marks it), the notice sent into a turn under way, and the
// last ask. Only the task is the person's. A framer added to the interfaces
// the engine writes through fails here until it is placed.
func TestEveryMessageTheRunnerWritesIsTheRuntimes(t *testing.T) {
	a := &agentryHarnessAdapter{}
	commands := func(b []byte) []proto.Command {
		t.Helper()
		var out []proto.Command
		for _, line := range bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n")) {
			var c proto.Command
			if err := json.Unmarshal(line, &c); err != nil {
				t.Fatalf("%q: %v", line, err)
			}
			out = append(out, c)
		}
		return out
	}
	framers := map[string][]proto.Command{
		"PromptCommand":   commands(a.PromptCommand([]byte("Read a."))),
		"EndingAnswer":    append(commands(a.EndingAnswer("Go on.")), commands(a.EndingAnswer(""))...),
		"WordsAnswer":     commands(a.WordsAnswer("Answer now.")),
		"SteerCommand":    commands(a.SteerCommand("Time is short.")),
		"LastAskCommands": commands(a.LastAskCommands("Answer now.")),
	}
	for _, it := range []reflect.Type{reflect.TypeFor[Gated](), reflect.TypeFor[WindsDown]()} {
		for i := range it.NumMethod() {
			if name := it.Method(i).Name; framers[name] == nil {
				t.Errorf("%s.%s frames commands this test does not place", it.Name(), name)
			}
		}
	}
	for name, cs := range framers {
		for _, c := range cs {
			var runtime bool
			switch c.Type {
			case proto.CmdPrompt:
				// The last ask is answered in words only, and the harness
				// takes it as the runtime's; any other prompt is the task.
				runtime = c.NoCalls
			case proto.CmdContinue:
				runtime = true
			case proto.CmdSteer:
				runtime = c.Runtime
			case proto.CmdAccept, proto.CmdInterrupt:
				continue
			default:
				t.Errorf("%s: a %s command", name, c.Type)
			}
			if runtime != (name != "PromptCommand") {
				t.Errorf("%s: %+v reaches the model as the runtime's: %v", name, c, runtime)
			}
		}
	}
}

// The runtime's messages go as system messages on a Claude model of
// Anthropic's own API that takes them, and on no other.
func TestOnlyAClaudeModelThatTakesThemGetsSystemNotes(t *testing.T) {
	for _, tc := range []struct {
		api, name, provider, baseURL string
		want                         bool
	}{
		{proto.APIAnthropic, "claude-opus-4-8", policy.ProviderAnthropic, "", true},
		{proto.APIAnthropic, "claude-opus-5-5", policy.ProviderAnthropic, "", true},
		{proto.APIAnthropic, "claude-sonnet-5-5", policy.ProviderAnthropic, "", true},
		{proto.APIAnthropic, "claude-haiku-5-5", policy.ProviderAnthropic, "", true},
		{proto.APIAnthropic, "claude-fable-5-2", policy.ProviderAnthropic, "", true},
		{proto.APIAnthropic, "claude-mythos-5", policy.ProviderAnthropic, "", true},
		{proto.APIAnthropic, "claude-fable-preview", policy.ProviderAnthropic, "", true},
		{proto.APIAnthropic, "claude-mythos-preview", policy.ProviderAnthropic, "", true},
		{proto.APIAnthropic, "claude-opus-4-7", policy.ProviderAnthropic, "", false},
		{proto.APIAnthropic, "claude-sonnet-5", policy.ProviderAnthropic, "", false},
		{proto.APIAnthropic, "claude-sonnet-4-6", policy.ProviderAnthropic, "", false},
		{proto.APIAnthropic, "claude-haiku-4-5", policy.ProviderAnthropic, "", false},
		{proto.APIAnthropic, "claude-opus-5-5", policy.ProviderAnthropic, "https://gateway.example", false},
		{proto.APIAnthropic, "claude-opus-5-5", policy.ProviderOpenRouter, "", false},
		{proto.APIChat, "anthropic/claude-opus-5-5", policy.ProviderOpenRouter, "", false},
		{proto.APIAnthropic, "some-model", policy.ProviderAnthropic, "", false},
	} {
		m := proto.Model{API: tc.api, Name: tc.name, BaseURL: tc.baseURL}
		hostedSystemNotes(&m, tc.provider)
		if m.SystemNotes != tc.want {
			t.Errorf("%s %s on %s at %q: system notes %v", tc.api, tc.name, tc.provider, tc.baseURL, m.SystemNotes)
		}
	}
}
