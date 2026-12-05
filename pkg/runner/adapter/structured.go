package adapter

import (
	"strconv"
	"strings"

	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// hostedStructured gives the runner's own harness the provider's structured
// output for a run's answer and strict tools, where the provider has them
// for the model:
//
//   - Anthropic's own API, for a model that takes structured outputs (Opus
//     4.5, Sonnet 4.6 and Haiku 4.5 and later, every Fable and Mythos): the
//     answer's schema and strict tools;
//   - OpenAI's own Responses API: the answer's schema and strict tools;
//   - Google's own Gemini API, for Gemini 3 and later, which take a
//     response schema beside declared tools: the answer's schema;
//   - a server of the person's own that the endpoint check found keeps to
//     a response schema: the answer's schema.
//
// A router or a gateway at an address of the person's own gets neither:
// what it passes on is not known. schema is the QuickAgent's output schema,
// nil when it has none. The answer is checked against it by the runner
// whatever the provider promised.
func hostedStructured(cfg *proto.Config, m policy.Model, found *spec.EndpointSpec, schema []byte) {
	answer, strict := false, false
	switch model := cfg.Model; {
	case model.API == proto.APIAnthropic && model.BaseURL == "" && m.Provider == policy.ProviderAnthropic:
		answer = claudeStructured(model.Name)
		strict = answer
	case model.API == proto.APIResponses && model.BaseURL == "" && m.Provider == policy.ProviderOpenAI:
		answer, strict = true, true
	case model.API == proto.APIGemini && model.BaseURL == "" && m.Provider == "google":
		if v := geminiVersion.FindStringSubmatch(model.Name); v != nil {
			major, _ := strconv.Atoi(v[1])
			answer = major >= 3
		}
	case model.API == proto.APIChat && m.OwnEndpoint() && found != nil:
		answer = found.StructuredOutput
	}
	cfg.Model.StrictTools = strict
	if answer && len(schema) > 0 {
		cfg.AnswerSchema = append([]byte(nil), schema...)
	}
}

// claudeStructured reports whether a Claude model takes structured
// outputs: Opus 4.5, Sonnet 4.6, Haiku 4.5 and later, and every Fable and
// Mythos, a versionless id of theirs included.
func claudeStructured(name string) bool {
	family, v, ok := claudeVersion(name)
	if !ok {
		return strings.Contains(name, "claude-fable-") || strings.Contains(name, "claude-mythos-")
	}
	switch family {
	case "fable", "mythos":
		return true
	case "opus", "haiku":
		return v >= 405
	case "sonnet":
		return v >= 406
	}
	return false
}
