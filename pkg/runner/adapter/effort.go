package adapter

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/blaktron/agentry-cli/pkg/runner/modelfacts"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
)

// The effort levels a hosted model takes, in the order of policy.Efforts.
var (
	effortsAll    = []string{"low", "medium", "high", "xhigh", "max"}
	effortsNoX    = []string{"low", "medium", "high", "max"}
	effortsToHigh = []string{"low", "medium", "high"}
	effortsToX    = []string{"low", "medium", "high", "xhigh"}
	effortsLowHi  = []string{"low", "high"}
)

var (
	gptVersion    = regexp.MustCompile(`^gpt-(\d+)(?:\.(\d+))?(?:-|$)`)
	oSeries       = regexp.MustCompile(`^o\d+(?:-|$)`)
	geminiVersion = regexp.MustCompile(`^gemini-(\d+)(?:\.(\d+))?-`)
	// OpenAI's chat models, its pro models (which take fewer levels, their
	// own default among them) and the o1 models that take no effort, and
	// Gemini's image and speech models: their levels are not the family's.
	openAIOwnLevels = regexp.MustCompile(`-chat(?:-|$)|-pro(?:-|$)|^o1-(?:mini|preview)`)
	geminiOwnLevels = regexp.MustCompile(`-image(?:-|$)|-tts(?:-|$)`)
)

// version is a model's major and minor version as one number: 4.6 is 406.
func version(major, minor string) int {
	a, _ := strconv.Atoi(major)
	b, _ := strconv.Atoi(minor)
	return a*100 + b
}

// hostedEfforts is the effort levels the model takes on api, and whether
// it returns its reasoning in words only when asked. A model it does not
// know takes none: what such a model does with the request is not
// documented, and it may refuse it.
func hostedEfforts(api, name string) (levels []string, show bool) {
	switch api {
	case proto.APIAnthropic:
		family, v, ok := claudeVersion(name)
		if !ok {
			// A Fable or Mythos id with no version number.
			if strings.Contains(name, "claude-fable-") || strings.Contains(name, "claude-mythos-") {
				return effortsAll, true
			}
			return nil, false
		}
		switch {
		case family == "fable" || family == "mythos",
			family == "opus" && v >= 407,
			family == "sonnet" && v >= 500,
			family == "haiku" && v >= 505:
			// Adaptive thinking at every level; the summary is empty
			// unless asked for.
			return effortsAll, true
		case (family == "opus" || family == "sonnet") && v == 406:
			// Adaptive thinking, no xhigh, and the summary by default.
			return effortsNoX, false
		}
		return nil, false
	case proto.APIResponses:
		if openAIOwnLevels.MatchString(name) {
			return nil, false
		}
		if m := gptVersion.FindStringSubmatch(name); m != nil {
			switch v := version(m[1], m[2]); {
			case v >= 505:
				return effortsAll, false
			case v >= 500:
				return effortsToHigh, false
			}
			return nil, false
		}
		if oSeries.MatchString(name) {
			return effortsToHigh, false
		}
		return nil, false
	case proto.APIGemini:
		m := geminiVersion.FindStringSubmatch(name)
		if m == nil || geminiOwnLevels.MatchString(name) {
			return nil, false
		}
		switch v := version(m[1], m[2]); {
		case v >= 400:
			if strings.Contains(name, "-neon") || strings.Contains(name, "-hydrogen") {
				return effortsToX, true
			}
			return effortsToHigh, true
		case name == "gemini-3-pro-preview":
			return effortsLowHi, true
		case v >= 300:
			return effortsToHigh, true
		}
		return nil, false
	}
	return nil, false
}

// hostedEffort sets what model, a hosted model on the runner's own harness,
// is asked for the policy's effort: the highest level it takes that is not
// above the one named, or nothing when it takes no effort at all. Every
// model that takes any takes low, the lowest a policy can name. A level
// the policy named that the model is not sent is kept as EffortAsked,
// which the harness reports.
func hostedEffort(model *proto.Model, named string) {
	asked := named
	if asked == "" {
		asked = policy.DefaultEffort
	}
	levels, show := hostedEfforts(model.API, model.Name)
	if len(levels) > 0 {
		at := slices.Index(policy.Efforts, asked)
		for _, l := range levels {
			if slices.Index(policy.Efforts, l) <= at {
				model.Effort = l
			}
		}
		model.ShowReasoning = show
	}
	if model.Effort != named {
		model.EffortAsked = named
	}
}

// anthropicFallbackTargets are the models Anthropic's own fallback answers
// with in a declined model's place. A request one of them answered is
// costed at its prices.
var anthropicFallbackTargets = []string{"claude-opus-4-8", "claude-opus-5", "claude-opus-5-5", "claude-sonnet-5"}

// hostedFallback asks Anthropic's own API, for a model whose declines it
// sends on to another model, to do so, and gives the harness the prices of
// the models that may answer. A gateway at an address of the person's own
// may not know the request's member, and a model with no fallback (Haiku
// 5.5 among them) is sent none.
func hostedFallback(model *proto.Model, provider string) {
	if model.API != proto.APIAnthropic || model.BaseURL != "" || provider != policy.ProviderAnthropic {
		return
	}
	family, v, ok := claudeVersion(model.Name)
	switch {
	case !ok:
		// A Fable or Mythos id with no version number.
		if !strings.Contains(model.Name, "claude-fable-") && !strings.Contains(model.Name, "claude-mythos-") {
			return
		}
	case family == "fable" || family == "mythos", family == "opus" && v >= 500, family == "sonnet" && v >= 505:
	default:
		return
	}
	model.Fallback = true
	for _, id := range anthropicFallbackTargets {
		if facts, ok := modelfacts.Lookup(policy.ProviderAnthropic, id); ok && facts.Priced && id != model.Name {
			if model.OtherPrices == nil {
				model.OtherPrices = map[string]proto.Prices{}
			}
			model.OtherPrices[id] = proto.Prices{Input: facts.Input, CacheRead: facts.CacheRead, CacheWrite: facts.CacheWrite, Output: facts.Output}
		}
	}
}

// hostedSystemNotes sends the runtime's own messages to a Claude model on
// Anthropic's own API as system messages inside the conversation, where the
// model takes them: Opus 4.8 and later, Sonnet and Haiku 5.5 and later,
// every Fable and Mythos. Another model refuses such a message, and a
// gateway at an address of the person's own may not pass it on, so they
// keep the runtime's messages in the user message, marked as every other
// API does.
func hostedSystemNotes(model *proto.Model, provider string) {
	if model.API != proto.APIAnthropic || model.BaseURL != "" || provider != policy.ProviderAnthropic {
		return
	}
	family, v, ok := claudeVersion(model.Name)
	switch {
	case !ok:
		// A Fable or Mythos id with no version number.
		model.SystemNotes = strings.Contains(model.Name, "claude-fable-") || strings.Contains(model.Name, "claude-mythos-")
	case family == "fable", family == "mythos", family == "opus" && v >= 408,
		family == "sonnet" && v >= 505, family == "haiku" && v >= 505:
		model.SystemNotes = true
	}
}
