package adapter

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// A run with an output schema gets the provider's structured output for
// its answer, and strict tools, only where the provider has them for the
// model: Anthropic's and OpenAI's own APIs, Google's for Gemini 3 and
// later, and a server of the person's own the endpoint check found keeps
// to a response schema. A router or an address of the person's own gets
// neither. The schema still reaches the model in its instructions.
func TestTheProvidersStructuredOutputIsUsedWhereItHasOne(t *testing.T) {
	schema := []byte(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
	kept := &spec.EndpointSpec{StructuredOutput: true}
	own := policy.Model{Provider: "custom", Name: "Qwen3.6-35B-A3B", BaseURL: "http://agentry-host.internal:1234/v1", APIKeyEnv: "K", ContextWindow: 65536}
	cases := []struct {
		name           string
		model          policy.Model
		found          *spec.EndpointSpec
		answer, strict bool
	}{
		{"Opus 5.5", policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-opus-5-5"}, nil, true, true},
		{"Opus 4.5", policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-opus-4-5"}, nil, true, true},
		{"Sonnet 4.6", policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-sonnet-4-6"}, nil, true, true},
		{"Haiku 4.5", policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-haiku-4-5-20251001"}, nil, true, true},
		{"a Fable with no version", policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-fable-preview"}, nil, true, true},
		{"Mythos 5.2", policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-mythos-5-2"}, nil, true, true},
		{"Opus 4.1", policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-opus-4-1"}, nil, false, false},
		{"Sonnet 4.5", policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-sonnet-4-5"}, nil, false, false},
		{"Claude at a gateway", policy.Model{Provider: policy.ProviderAnthropic, Name: "claude-opus-5-5", BaseURL: "https://gateway.example"}, nil, false, false},
		{"OpenAI", policy.Model{Provider: policy.ProviderOpenAI, Name: "gpt-6-sol"}, nil, true, true},
		{"Gemini 3", policy.Model{Provider: "google", Name: "gemini-3-pro"}, nil, true, false},
		{"Gemini 3.1", policy.Model{Provider: "google", Name: "gemini-3.1-flash"}, nil, true, false},
		{"Gemini 2.5", policy.Model{Provider: "google", Name: "gemini-2.5-flash"}, nil, false, false},
		{"Gemini at an address of its own", policy.Model{Provider: "google", Name: "gemini-3-pro", BaseURL: "https://gateway.example"}, nil, false, false},
		{"a server that keeps to a schema", own, kept, true, false},
		{"a server that does not", own, &spec.EndpointSpec{OneCallAReply: true}, false, false},
		{"a server not checked", own, nil, false, false},
		{"a router", policy.Model{Provider: policy.ProviderOpenRouter, Name: "anthropic/claude-opus-5-5"}, kept, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := agentryHarnessInput()
			in.Model, in.Endpoint, in.SchemaJSON = tc.model, tc.found, schema
			if in.Model.APIKeyEnv == "" {
				in.Model.APIKeyEnv = "K"
			}
			r, err := (&agentryHarnessAdapter{}).Compile(in)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
			if err != nil {
				t.Fatalf("the harness would refuse this configuration: %v", err)
			}
			if got := len(cfg.AnswerSchema) > 0; got != tc.answer {
				t.Errorf("the answer's shape asked for: %v, want %v", got, tc.answer)
			}
			var compact bytes.Buffer
			_ = json.Compact(&compact, cfg.AnswerSchema)
			if tc.answer && !bytes.Equal(compact.Bytes(), schema) {
				t.Errorf("the answer's schema %s, want the package's own %s", cfg.AnswerSchema, schema)
			}
			if cfg.Model.StrictTools != tc.strict {
				t.Errorf("strict tools %v, want %v", cfg.Model.StrictTools, tc.strict)
			}
			if r.ResultKind != "json" || !strings.Contains(cfg.System, `"answer"`) {
				t.Errorf("the schema left the instructions: result kind %q", r.ResultKind)
			}
		})
	}
}

// A run with no output schema asks for no shape, and keeps strict tools.
func TestARunWithNoSchemaAsksForNoShape(t *testing.T) {
	in := agentryHarnessInput()
	in.Model.Name = "claude-opus-5-5"
	r, err := (&agentryHarnessAdapter{}).Compile(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proto.DecodeConfig(bytes.NewReader(r.Files["harness.json"]))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.AnswerSchema) != 0 || !cfg.Model.StrictTools || r.ResultKind != "text" {
		t.Errorf("answer schema %s, strict tools %v, result kind %q", cfg.AnswerSchema, cfg.Model.StrictTools, r.ResultKind)
	}
}
