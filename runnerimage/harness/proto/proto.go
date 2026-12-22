// Package proto is the contract between the runner and its own harness: the
// configuration the runner renders for a run, and the events the harness
// writes back, one JSON object a line.
//
// Both sides compile this package, so a field one side writes is a field
// the other reads. Version moves when a field changes meaning or goes away.
package proto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

// Version is the contract's version. A harness refuses a configuration of
// another version, and stamps its own on every event.
const Version = 2

// Config is everything the harness is told about a run. It names where
// secrets are found and never holds one.
type Config struct {
	Version int   `json:"version"`
	Model   Model `json:"model"`
	// System is the system prompt.
	System  string  `json:"system"`
	Gateway Gateway `json:"gateway"`
	// SessionDir is the folder that holds one log file a conversation.
	SessionDir string `json:"sessionDir"`
	// MaxSteps ends a turn after this many model requests. Zero is no
	// limit of the harness's own; the runner's budgets still apply.
	MaxSteps int `json:"maxSteps,omitempty"`

	// CallTimeoutSeconds is how long the harness waits for one tool call's
	// result. A call past it is cancelled at the gateway and answered to
	// the model as timed out, and the turn goes on. Zero sets no limit.
	CallTimeoutSeconds int `json:"callTimeoutSeconds,omitempty"`

	// Each block below switches on one thing the harness does on a long
	// run. A block left out is a thing it does not do.

	// Results bounds what one tool result may hold.
	Results *Results `json:"results,omitempty"`
	// Scrub removes secret-shaped values from tool arguments and results.
	Scrub *Scrub `json:"scrub,omitempty"`
	// Loop answers a repeated call with a message to the model.
	Loop *Loop `json:"loop,omitempty"`
	// LengthRecoveries is how many replies cut off at the output limit one
	// turn goes on from. Zero ends the turn at the first.
	LengthRecoveries int `json:"lengthRecoveries,omitempty"`
	// ColdClear replaces old tool results once the server's cache of the
	// conversation has expired.
	ColdClear *ColdClear `json:"coldClear,omitempty"`
	// Compaction replaces a conversation that nears the model's window, or
	// that the server refused as too long, with a summary of it.
	Compaction *Compaction `json:"compaction,omitempty"`
	// Retry sends a model request again after a failure that may pass.
	Retry *Retry `json:"retry,omitempty"`
	// Calls sends the calls of a reply that only read together. With it
	// left out, a reply's calls run one at a time, in the model's order.
	Calls *Calls `json:"calls,omitempty"`
	// AnswerSchema is the JSON Schema the run's answer must meet, sent by
	// the API's structured output on a request that asks for the answer in
	// words only. A schema the API cannot take is not sent, with a warning
	// (WarnAnswerFormat). The answer is still checked by the runner. Left
	// out, no request asks for a shape.
	AnswerSchema json.RawMessage `json:"answerSchema,omitempty"`
	// Overseer is a second model that reads the whole conversation beside
	// the run's own and writes what the run's model would lose. Left out,
	// there is none.
	Overseer *Overseer `json:"overseer,omitempty"`
}

// Overseer is the second model of a run and what it is asked.
//
// It is sent no tool, and its reply is text. Its view is the conversation's
// whole record, which the run's own summaries do not cut: it is summarised
// only when that view nears its own window.
type Overseer struct {
	// Model is how the overseer's model is reached. Its window may not be
	// smaller than the run's model's.
	Model Model `json:"model"`
	// Threshold is the share of its window at which its own view is
	// summarised, above 0 and below 1; zero is OverseerThreshold.
	Threshold float64 `json:"threshold,omitempty"`
	// CompactAt is a size in tokens at which its view is summarised
	// whatever the window, when that comes first. Zero sets none.
	CompactAt int `json:"compactAt,omitempty"`
	// WorkingTokens is the size in tokens at which the run's own model is
	// summarised while the overseer is on, which holds the thread the
	// summaries drop. Zero is a quarter of the run's model's window.
	WorkingTokens int `json:"workingTokens,omitempty"`
	// CheckEvery asks the overseer for a periodic check after this many of
	// the run's calls, beside the run's next request. Zero asks for none.
	CheckEvery int `json:"checkEvery,omitempty"`
	// GuidanceTokens is the most the answer of a periodic check, a loop
	// message or a reading of a turn's end may use, not counting the
	// overseer model's own reasoning, which has OverseerReasoningTokens
	// more. Zero is OverseerGuidanceTokens.
	GuidanceTokens int `json:"guidanceTokens,omitempty"`
	// NoSummary leaves the summaries to the run's own model.
	NoSummary bool `json:"noSummary,omitempty"`
	// NoRungs leaves the words of the loop ladder's messages to the
	// harness's own.
	NoRungs bool `json:"noRungs,omitempty"`
	// NoEnding leaves a turn's end unread: the overseer is not asked
	// whether the task is met.
	NoEnding bool `json:"noEnding,omitempty"`
}

// OverseerGuidanceTokens is the most an overseer's answer to a periodic
// check, a loop message or a reading of a turn's end uses when the
// configuration gives none.
const OverseerGuidanceTokens = 1024

// OverseerReasoningTokens is what such a request's output limit holds beyond
// the answer's, for a model that reasons before it answers: a server counts
// the reasoning against the limit, so a limit of the answer's size ends the
// reply before the answer. The limit is also never past the overseer's model's
// own output limit or a quarter of its window.
const OverseerReasoningTokens = 3072

// OverseerThreshold is the share of the overseer's window at which its own
// view is summarised when the configuration gives none.
const OverseerThreshold = 0.7

// Calls says which of a reply's calls may be sent together.
//
// A call either may overlap others or runs alone. Calls that may overlap
// and follow one another in a reply are sent together, at most MaxInFlight
// of them unanswered at once. A call that runs alone starts after every call
// before it in the reply has returned, and no later call starts until it
// has. Whatever order the results come back in, the model is sent them in
// the order it made the calls.
type Calls struct {
	// MaxInFlight is the most calls sent and not yet answered at once.
	MaxInFlight int `json:"maxInFlight"`
	// Overlap names the tools whose calls may overlap others: tools that
	// only read.
	Overlap []string `json:"overlap,omitempty"`
	// Alone names tools whose calls run alone whatever the gateway's list
	// marks them: tools whose handlers are known to change something or to
	// hold one thing at a time.
	Alone []string `json:"alone,omitempty"`
	// Hinted says what becomes of a tool named in neither list: with it, a
	// tool the gateway lists as read-only (annotations.readOnlyHint) may
	// overlap others; without it, or unmarked, it runs alone.
	Hinted bool `json:"hinted,omitempty"`
}

// MaxInFlight is the most calls a configuration may let be unanswered at
// once.
const MaxInFlight = 64

// Results is the result policy.
type Results struct {
	// MaxBytes is the most text one result may hold. A longer one keeps its
	// start, cut at a line where it can be, and ends with a notice that says
	// how much was left out.
	MaxBytes int `json:"maxBytes"`
}

// Scrub is the secret scrub. Every call's arguments are scrubbed before the
// tool is given them, and every tool's result before the model is.
type Scrub struct {
	// Unchanged names the tools whose results are passed on as they are:
	// the ones that return the person's own inputs.
	Unchanged []string `json:"unchanged,omitempty"`
}

// Loop is when a repeated call is answered with a message.
type Loop struct {
	// Repeats is how many times in a row the same call, with the same
	// arguments, is made before the message.
	Repeats int `json:"repeats"`
	// CycleRepeats is how many times in a row the same sequence of two to
	// MaxPeriod calls is made before the message. Zero looks for no
	// sequence.
	CycleRepeats int `json:"cycleRepeats,omitempty"`
	MaxPeriod    int `json:"maxPeriod,omitempty"`
	// Stale of the newest Window calls each repeating a call made earlier
	// in the turn, with the same arguments and the same result, is
	// answered too, whatever order the calls come in. Zero looks for none.
	Window int `json:"window,omitempty"`
	Stale  int `json:"stale,omitempty"`
	// Quiet is how many calls in a row, made in replies that hold no word
	// of reasoning or text, are answered with a message that asks the
	// model to take stock, once it has written some in the turn: a model
	// that never does is left alone. Zero looks for none. Such a streak
	// is answered like any other, but never ends a turn.
	Quiet int `json:"quiet,omitempty"`
	// Unreasoned is how many replies in a row that make calls and hold no
	// reasoning are a streak, once the model has reasoned in the turn: a
	// model that reasons and then stops has often lost its thread, before
	// any repeated call shows it. Zero looks for none. Such a streak is
	// answered like any other, but never ends a turn.
	Unreasoned int `json:"unreasoned,omitempty"`
	// EscalateAfter is how many answers in a row are a message. The next
	// streak is answered with a summary that replaces the conversation, so
	// the model starts again from its notes, and the count begins again.
	// Zero answers every streak with a message.
	EscalateAfter int `json:"escalateAfter,omitempty"`
	// Summaries is how many such summaries one turn has. The streak that
	// would be answered with one more ends the turn as EndLoop.
	Summaries int `json:"summaries,omitempty"`
}

// ColdClear is the clearing of old tool results. It is done on a turn's
// first request, and only when the last reply is older than AfterSeconds:
// the server then reads the whole conversation afresh whatever it holds.
type ColdClear struct {
	// AfterSeconds is how long the server's cache of a conversation lives.
	AfterSeconds int `json:"afterSeconds"`
	// KeepTurns is how many turns before the current one keep their
	// results, and KeepBrowser how many of the newest results of
	// BrowserTools stay wherever they fall.
	KeepTurns    int      `json:"keepTurns"`
	KeepBrowser  int      `json:"keepBrowser"`
	BrowserTools []string `json:"browserTools,omitempty"`
	// MinBytes is the smallest result worth clearing: a shorter one stays
	// where it is, since its placeholder would save next to nothing and the
	// replies written with it would be left with no sign of what they rest
	// on. A result of BrowserTools goes whatever its size, because it is
	// out of date; so does one that carries an image.
	MinBytes int `json:"minBytes,omitempty"`
}

// Compaction is when and how a conversation is replaced by a summary.
type Compaction struct {
	// Threshold is the share of the model's window at which the
	// conversation is summarised, above 0 and below 1. With no window in
	// the configuration, the one a server's refusal states, or the size it
	// refused, is used once there has been a refusal.
	Threshold float64 `json:"threshold"`
	// MaxTokens is a size in tokens at which the conversation is
	// summarised whatever the window, when that comes first. Zero sets
	// none.
	MaxTokens int `json:"maxTokens,omitempty"`
	// Checkpoint is what the summary must keep, in the runner's words.
	Checkpoint string `json:"checkpoint,omitempty"`
	// Notes names where the agent keeps its notes, as the summary's last
	// sentence says it to the agent. One line.
	Notes string `json:"notes,omitempty"`
}

// Retry is the retry policy of a model request.
type Retry struct {
	// Attempts is how many times a failed request is sent again.
	Attempts int `json:"attempts"`
	// BaseSeconds is the wait before the first of them; each later wait is
	// twice the one before, and none is longer than MaxSeconds. Each is
	// then shortened by chance to no less than half of itself, so that
	// requests which failed together are not sent again together. A wait
	// the server asks for is kept whole instead when it is no longer than
	// MaxSeconds; a longer one ends the retries.
	BaseSeconds int `json:"baseSeconds"`
	MaxSeconds  int `json:"maxSeconds"`
	// IdleSeconds ends a request whose reply has sent nothing for this
	// long, as a failure of the connection. Zero sets no limit.
	IdleSeconds int `json:"idleSeconds,omitempty"`
	// Capacity is the schedule for a server that answered that it is
	// overloaded or unavailable, which passes in minutes where a rate
	// limit or a broken connection passes in seconds: it stands in for
	// Attempts, BaseSeconds and MaxSeconds for those failures, whose
	// attempts are counted apart from the others. Absent, an overloaded
	// server is retried on the schedule above.
	Capacity *Schedule `json:"capacity,omitempty"`
}

// Schedule is a retry schedule of its own, read as Retry's figures of the
// same names are.
type Schedule struct {
	Attempts    int `json:"attempts"`
	BaseSeconds int `json:"baseSeconds"`
	MaxSeconds  int `json:"maxSeconds"`
}

// Wire APIs a model is reached by.
const (
	// APIAnthropic is the Anthropic Messages API.
	APIAnthropic = "anthropic"
	// APIChat is OpenAI-style Chat Completions, as OpenAI-compatible
	// servers speak it.
	APIChat = "chat-completions"
	// APIResponses is the OpenAI Responses API.
	APIResponses = "openai-responses"
	// APIGemini is the Gemini API's generateContent.
	APIGemini = "gemini"
)

// Model says how the model is reached.
type Model struct {
	// API is the wire API, one of the API constants.
	API string `json:"api"`
	// Name is the model's id as its server knows it.
	Name string `json:"name"`
	// BaseURL is the server's address with no trailing slash. Empty is
	// the API's own.
	BaseURL string `json:"baseUrl,omitempty"`
	// KeyEnv names the environment variable that holds the key. Empty is
	// a server that takes none, which only Chat Completions allows.
	KeyEnv string `json:"keyEnv,omitempty"`
	// MaxOutputTokens is the most output asked of one request. Zero leaves
	// the limit to the server, which the Anthropic API does not allow.
	MaxOutputTokens int `json:"maxOutputTokens,omitempty"`
	// ContextWindow is the model's window in tokens, zero when unknown.
	ContextWindow int `json:"contextWindow,omitempty"`
	// Sampling is sent with every request; a field left out is the
	// server's own default. Chat Completions only.
	Sampling *Sampling `json:"sampling,omitempty"`
	// ExtraBody is a JSON object whose members are added to every
	// request's body as they are (a server's own switches, such as its
	// chat template's arguments). Chat Completions only.
	ExtraBody json.RawMessage `json:"extraBody,omitempty"`
	// ReplayReasoning sends the model's earlier reasoning back with each
	// assistant message, for a model whose template expects it. Chat
	// Completions only; the Anthropic API always takes its own back.
	ReplayReasoning bool `json:"replayReasoning,omitempty"`
	// ReasoningField is the member reasoning is sent back in, for a
	// server that reads it from another than reasoning_content: one of
	// ReasoningFields. Empty is reasoning_content. Chat Completions only.
	ReasoningField string `json:"reasoningField,omitempty"`
	// CacheControl marks each request for Anthropic's prompt caching, for
	// a router that passes the markers through to a Claude model: the
	// system prompt's end, and the conversation's latest block by the
	// router's automatic caching. Chat Completions only.
	CacheControl bool `json:"cacheControl,omitempty"`
	// Effort asks the model to reason before it answers, at this level in
	// its API's own word: the Messages API's adaptive thinking at an
	// output_config effort, the Responses API's reasoning effort, Gemini's
	// thinking level. Empty asks for nothing. Not Chat Completions.
	Effort string `json:"effort,omitempty"`
	// EffortAsked is the level the run's policy named, when the model is
	// sent another or none; the harness says so at the start of the run.
	EffortAsked string `json:"effortAsked,omitempty"`
	// ShowReasoning asks for the model's reasoning in words, where the
	// server returns none unless asked: a summary on the Messages API, the
	// thoughts on Gemini. It is recorded with the reply. Neither Chat
	// Completions nor Responses.
	ShowReasoning bool `json:"showReasoning,omitempty"`
	// Prices is what the model's provider charges, when the runner knows.
	// With it the harness reports what the conversation has cost.
	Prices *Prices `json:"prices,omitempty"`
	// Fallback asks the model's provider to send a request the model
	// declines on to the model the provider recommends for what it was
	// declined for, where it has one: the Messages API's own fallback.
	// Each such answer is reported as a fallback warning. Only the
	// Messages API.
	Fallback bool `json:"fallback,omitempty"`
	// OtherPrices is what the provider charges for the models it may
	// answer with in this one's place, by the model's id as the provider
	// names it. A request one of them answered is costed at its prices;
	// one answered by a model named nowhere, at Prices.
	OtherPrices map[string]Prices `json:"otherPrices,omitempty"`
	// SystemNotes sends the runtime's own messages to the model as system
	// messages inside the conversation, the channel the model reads as its
	// operator's, where the request allows one there: after a user message
	// that holds something else, and before the model's reply. Elsewhere
	// they go in the user message, opened with the runtime's mark, as on
	// every other model. Only the Messages API, and only for a model that
	// takes such messages.
	SystemNotes bool `json:"systemNotes,omitempty"`
	// StrictTools sends a tool's schema strict, so the model's arguments
	// keep to it, where the schema meets the API's rules for one: a tool
	// whose schema does not is sent as it is. The Messages API and the
	// Responses API only.
	StrictTools bool `json:"strictTools,omitempty"`
}

// ReasoningFields are the members a Chat Completions server may read earlier
// reasoning from.
var ReasoningFields = []string{"reasoning_content", "reasoning", "thinking", "reasoning_details"}

// Prices is a model's prices in US dollars a million tokens.
type Prices struct {
	// Input is input the server reads fresh, CacheRead input it reads
	// from its cache, CacheWrite input it writes to it.
	Input      float64 `json:"input"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	// Output is output, reasoning included.
	Output float64 `json:"output"`
}

// Sampling is the sampling a model is asked to use.
type Sampling struct {
	Temperature       *float64 `json:"temperature,omitempty"`
	TopP              *float64 `json:"topP,omitempty"`
	TopK              *int64   `json:"topK,omitempty"`
	MinP              *float64 `json:"minP,omitempty"`
	PresencePenalty   *float64 `json:"presencePenalty,omitempty"`
	RepetitionPenalty *float64 `json:"repetitionPenalty,omitempty"`
}

// Gateway is the one source of tools: an MCP server over streamable HTTP.
type Gateway struct {
	URL string `json:"url"`
	// TokenEnv names the environment variable that holds the bearer.
	TokenEnv string `json:"tokenEnv"`
}

// DecodeConfig reads a configuration strictly: an unknown field, a second
// document or another version is an error.
func DecodeConfig(r io.Reader) (Config, error) {
	var c Config
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("harness configuration: %w", err)
	}
	if dec.More() {
		return Config{}, fmt.Errorf("harness configuration: more than one document")
	}
	if c.Version != Version {
		return Config{}, fmt.Errorf("harness configuration: version %d, this harness reads version %d", c.Version, Version)
	}
	if err := validateModel("model", c.Model); err != nil {
		return Config{}, err
	}
	if o := c.Overseer; o != nil {
		if err := validateModel("overseer.model", o.Model); err != nil {
			return Config{}, err
		}
		if o.Model.Fallback || o.Model.SystemNotes || o.Model.StrictTools {
			return Config{}, fmt.Errorf("harness configuration: overseer.model.fallback, overseer.model.systemNotes and overseer.model.strictTools are for a model that is sent tools, which the overseer is not")
		}
	}
	if len(c.AnswerSchema) > 0 {
		var schema map[string]json.RawMessage
		if json.Unmarshal(c.AnswerSchema, &schema) != nil {
			return Config{}, fmt.Errorf("harness configuration: answerSchema is not a JSON object")
		}
	}
	switch {
	case c.Overseer != nil && (c.Overseer.Threshold < 0 || c.Overseer.Threshold >= 1 || c.Overseer.CompactAt < 0):
		return Config{}, fmt.Errorf("harness configuration: overseer.threshold must be below 1, and overseer.threshold and overseer.compactAt not negative")
	case c.Overseer != nil && (c.Overseer.WorkingTokens < 0 || c.Overseer.CheckEvery < 0 || c.Overseer.GuidanceTokens < 0):
		return Config{}, fmt.Errorf("harness configuration: overseer.workingTokens, overseer.checkEvery and overseer.guidanceTokens must not be negative")
	case c.Gateway.URL == "":
		return Config{}, fmt.Errorf("harness configuration: gateway.url is empty")
	case c.Gateway.TokenEnv == "":
		return Config{}, fmt.Errorf("harness configuration: gateway.tokenEnv is empty")
	case c.SessionDir == "":
		return Config{}, fmt.Errorf("harness configuration: sessionDir is empty")
	case c.MaxSteps < 0 || c.LengthRecoveries < 0 || c.CallTimeoutSeconds < 0:
		return Config{}, fmt.Errorf("harness configuration: maxSteps, lengthRecoveries and callTimeoutSeconds must not be negative")
	case c.Results != nil && c.Results.MaxBytes < MinResultBytes:
		return Config{}, fmt.Errorf("harness configuration: results.maxBytes must be at least %d", MinResultBytes)
	case c.Loop != nil && (c.Loop.Repeats < 2 || c.Loop.CycleRepeats < 0 || c.Loop.CycleRepeats == 1 || c.Loop.MaxPeriod < 0 || c.Loop.CycleRepeats > 0 && c.Loop.MaxPeriod < 2):
		return Config{}, fmt.Errorf("harness configuration: loop.repeats and loop.cycleRepeats count at least 2 repeats, and loop.maxPeriod at least 2 calls")
	case c.Loop != nil && (c.Loop.Window < 0 || c.Loop.Stale < 0 || c.Loop.Stale > c.Loop.Window || (c.Loop.Stale == 0) != (c.Loop.Window == 0) || c.Loop.Window > 0 && c.Loop.Stale < 2):
		return Config{}, fmt.Errorf("harness configuration: loop.stale counts at least 2 and at most loop.window calls, and the two are set together")
	case c.Loop != nil && (c.Loop.EscalateAfter < 0 || c.Loop.Summaries < 0 || c.Loop.Quiet < 0 || c.Loop.Unreasoned < 0):
		return Config{}, fmt.Errorf("harness configuration: loop.escalateAfter, loop.summaries, loop.quiet and loop.unreasoned must not be negative")
	case c.ColdClear != nil && (c.ColdClear.AfterSeconds <= 0 || c.ColdClear.KeepTurns < 0 || c.ColdClear.KeepBrowser < 0 || c.ColdClear.MinBytes < 0):
		return Config{}, fmt.Errorf("harness configuration: coldClear.afterSeconds must be positive, and keepTurns, keepBrowser and minBytes not negative")
	case c.Compaction != nil && (c.Compaction.Threshold <= 0 || c.Compaction.Threshold >= 1):
		return Config{}, fmt.Errorf("harness configuration: compaction.threshold must be above 0 and below 1")
	case c.Compaction != nil && c.Compaction.MaxTokens < 0:
		return Config{}, fmt.Errorf("harness configuration: compaction.maxTokens must not be negative")
	case c.Compaction != nil && strings.ContainsAny(c.Compaction.Notes, "\r\n"):
		return Config{}, fmt.Errorf("harness configuration: compaction.notes must be one line")
	case c.Calls != nil && (c.Calls.MaxInFlight < 1 || c.Calls.MaxInFlight > MaxInFlight):
		return Config{}, fmt.Errorf("harness configuration: calls.maxInFlight must be from 1 to %d", MaxInFlight)
	case c.Calls != nil && slices.ContainsFunc(c.Calls.Alone, func(t string) bool { return slices.Contains(c.Calls.Overlap, t) }):
		return Config{}, errors.New("harness configuration: a tool is named in both calls.overlap and calls.alone")
	case c.Retry != nil && (c.Retry.Attempts < 0 || c.Retry.BaseSeconds < 0 || c.Retry.MaxSeconds < c.Retry.BaseSeconds || c.Retry.IdleSeconds < 0):
		return Config{}, fmt.Errorf("harness configuration: retry holds a negative figure, or maxSeconds below baseSeconds")
	case c.Retry != nil && c.Retry.Capacity != nil && (c.Retry.Capacity.Attempts < 0 || c.Retry.Capacity.BaseSeconds < 0 || c.Retry.Capacity.MaxSeconds < c.Retry.Capacity.BaseSeconds):
		return Config{}, fmt.Errorf("harness configuration: retry.capacity holds a negative figure, or maxSeconds below baseSeconds")
	}
	return c, nil
}

// validateModel is nil when m is a model this harness can reach. label names
// it in the error: "model" for the run's, "overseer.model" for the
// overseer's.
func validateModel(label string, m Model) error {
	err := validateModelFields(m)
	if err != nil && label != "model" {
		return errors.New(strings.ReplaceAll(err.Error(), "model.", label+"."))
	}
	return err
}

func validateModelFields(m Model) error {
	if m.Fallback && m.API != APIAnthropic {
		return fmt.Errorf("harness configuration: model.fallback is for model.api %q", APIAnthropic)
	}
	if m.SystemNotes && m.API != APIAnthropic {
		return fmt.Errorf("harness configuration: model.systemNotes is for model.api %q", APIAnthropic)
	}
	if m.StrictTools && m.API != APIAnthropic && m.API != APIResponses {
		return fmt.Errorf("harness configuration: model.strictTools is for model.api %q and %q", APIAnthropic, APIResponses)
	}
	switch m.API {
	case APIAnthropic, APIResponses, APIGemini:
		switch {
		case !validEffort(m.Effort) || !validEffort(m.EffortAsked):
			return fmt.Errorf("harness configuration: model.effort and model.effortAsked are each one of %s, or empty", strings.Join(Efforts, ", "))
		case m.ShowReasoning && m.API == APIResponses:
			return fmt.Errorf("harness configuration: model.showReasoning is for model.api %q and %q", APIAnthropic, APIGemini)
		case m.KeyEnv == "":
			return fmt.Errorf("harness configuration: model.keyEnv is empty")
		case m.Sampling != nil || len(m.ExtraBody) > 0 || m.ReplayReasoning || m.ReasoningField != "" || m.CacheControl:
			return fmt.Errorf("harness configuration: model.sampling, model.extraBody, model.replayReasoning, model.reasoningField and model.cacheControl are for model.api %q", APIChat)
		}
	case APIChat:
		if m.Effort != "" || m.ShowReasoning {
			return fmt.Errorf("harness configuration: model.effort and model.showReasoning are not for model.api %q", APIChat)
		}
		if m.BaseURL == "" {
			return fmt.Errorf("harness configuration: model.baseUrl is empty, and model.api %q has no address of its own", APIChat)
		}
		if f := m.ReasoningField; f != "" && !slices.Contains(ReasoningFields, f) {
			return fmt.Errorf("harness configuration: model.reasoningField %q is not one of %s", f, strings.Join(ReasoningFields, ", "))
		}
		if len(m.ExtraBody) > 0 {
			var obj map[string]json.RawMessage
			if json.Unmarshal(m.ExtraBody, &obj) != nil || obj == nil {
				return fmt.Errorf("harness configuration: model.extraBody is not a JSON object")
			}
		}
	default:
		return fmt.Errorf("harness configuration: model.api %q is not one this harness speaks", m.API)
	}
	switch {
	case m.Prices != nil && (m.Prices.Input < 0 || m.Prices.CacheRead < 0 || m.Prices.CacheWrite < 0 || m.Prices.Output < 0):
		return fmt.Errorf("harness configuration: model.prices holds a negative price")
	case slices.ContainsFunc(slices.Collect(maps.Values(m.OtherPrices)), func(p Prices) bool {
		return p.Input < 0 || p.CacheRead < 0 || p.CacheWrite < 0 || p.Output < 0
	}):
		return fmt.Errorf("harness configuration: model.otherPrices holds a negative price")
	case m.Name == "":
		return fmt.Errorf("harness configuration: model.name is empty")
	case m.MaxOutputTokens < 0 || m.MaxOutputTokens == 0 && m.API == APIAnthropic:
		return fmt.Errorf("harness configuration: model.maxOutputTokens must be positive")
	}
	return nil
}

// MinResultBytes is the least results.maxBytes may be: room for the notice
// and a useful start of the result.
const MinResultBytes = 1024

// Encode renders a configuration as the bytes the harness reads. The same
// configuration always renders to the same bytes.
func (c Config) Encode() ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(c); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Event types.
const (
	// TypeReady is the first event: the harness has read its
	// configuration and the gateway's tools.
	TypeReady = "ready"
	// TypeText is a piece of the model's answer.
	TypeText = "text"
	// TypeReasoning is a piece of the model's reasoning.
	TypeReasoning = "reasoning"
	// TypeToolCall says the harness is about to run a call.
	TypeToolCall = "tool_call"
	// TypeToolResult is a call's result.
	TypeToolResult = "tool_result"
	// TypeUsage is one model request's token count.
	TypeUsage = "usage"
	// TypeWarning is something the harness did that the runner counts.
	TypeWarning = "warning"
	// TypeError is a failure, with its class.
	TypeError = "error"
	// TypeTurnEnding says the model answered with no call left to run, and
	// asks the runner whether the turn ends there. The harness waits for
	// the runner's accept or continue command.
	TypeTurnEnding = "turn_ending"
	// TypeTurnEnd closes a prompt. Every prompt gets exactly one.
	TypeTurnEnd = "turn_end"
	// TypePermission asks the runner whether a call may run, in a session.
	// CallID and Tool name the call. The harness waits for the runner's
	// permit or deny command.
	TypePermission = "permission"
	// TypeSteered says messages the runner sent while a turn was under way,
	// or between turns, are now part of the conversation. Count is how many.
	TypeSteered = "steered"
)

// Codes of warning.
const (
	// WarnLoopNudge: the model repeated a call and was told to reach its
	// goal another way. Tool names the call, Count how often it repeated.
	// With the reason NudgeQuiet it made Count calls in a row without a
	// word of reasoning or text, and was told to take stock; with
	// NudgeUnreasoned it gave Count replies in a row with calls and no
	// reasoning, after it had reasoned, and was told to think again.
	WarnLoopNudge = "loop_nudge"
	// WarnLengthRecovery: a reply cut off at the output limit was taken out
	// of what the model is sent, and the model was told. Reason is what was
	// cut, one of the Cut constants.
	WarnLengthRecovery = "length_recovery"
	// WarnColdClear: old tool results were replaced by placeholders. Count
	// is how many.
	WarnColdClear = "cold_clear"
	// WarnCompaction: the conversation was replaced by a summary. Reason is
	// why, one of the Compaction constants. Streak, with CompactionLoop, is
	// the kind of streak that set it off: StreakRepeats, NudgeQuiet or
	// NudgeUnreasoned.
	WarnCompaction = "compaction"
	// WarnCompactionFailed: a summary could not be made, and the
	// conversation was left as it was. Reason is why one was wanted.
	WarnCompactionFailed = "compaction_failed"
	// WarnOverseerFailed: the overseer could not be had for what it was
	// asked, and the run's own model did it instead. Reason is what it was
	// asked for, one of the Occasion constants; Text says why not.
	WarnOverseerFailed = "overseer_failed"
	// WarnOverseer: the overseer checked the run. Reason is what it was
	// asked for (an Occasion constant), Count the run's stall count after
	// its ledger, and Text what it said to the run's model, or that it found
	// the run on track.
	WarnOverseer = "overseer"
	// WarnRetry: a model request failed and is sent again. Class is the
	// failure's, Count the attempt, WaitMs the wait before it is sent, and
	// RetryAfterSeconds what the server asked for when it asked. What the
	// failed request streamed is part of no reply: the text and reasoning
	// events written since the last usage or turn_end event, or since the
	// first event when there is neither, are taken back. The request sent
	// again writes its own.
	WarnRetry = "retry"
	// WarnEmptyReply: a reply of the model held no text and no call. Count
	// is how many such replies have now followed one another. After the
	// first the model is asked again; the second ends the turn.
	WarnEmptyReply = "empty_reply"
	// WarnStopReason: the model's server ended a reply for a reason the
	// harness does not know. StopReason is the server's word for it. The
	// turn ends there, with the same word.
	WarnStopReason = "stop_reason"
	// WarnCommandRefused: a command of the runner's could not be taken as
	// things stood (a prompt while a turn is under way, an answer to nothing
	// asked). Reason is the command's type. The session goes on.
	WarnCommandRefused = "command_refused"
	// WarnEffort: the model is not sent the effort the run's policy named,
	// because it takes no such level. Reason is the policy's level; Text
	// says what the model is sent instead, if anything.
	WarnEffort = "effort"
	// WarnFallback: the model declined a request, and its provider sent
	// the request on to another model in its place. From and To name the
	// two, Category what the provider named for the decline. The declined
	// attempt's token count is a usage event of the request declined.
	WarnFallback = "fallback"
	// WarnAnswerFormat: the answer's schema is not sent by the API's
	// structured output, because the API cannot take it, or the server
	// refused a request that carried it or strict tools; the request was
	// then sent again without either, as were those after it. Reason is
	// AnswerUnsupported or AnswerRefused; Text says why.
	WarnAnswerFormat = "answer_format"
	// WarnFirstByteSlow: a request of the conversation waited far longer for
	// the first byte of its reply than the requests before it, though it
	// began with every message the request before it held, so the server
	// had that much of it read already. WaitMs is this request's wait,
	// Count the usual wait in milliseconds. The server is likely reading
	// the whole conversation again instead of using its cache. Nothing in
	// the turn changes for it.
	WarnFirstByteSlow = "first_byte_slow"
	// WarnToolsChanged: the gateway said its tool list changed, and the
	// harness read it again between two requests. Tools names the tools
	// the requests carry from then on, Count how many; Text says which were
	// added and removed. A request already made kept the tools it had, and
	// the replies before the change go back without their reasoning.
	WarnToolsChanged = "tools_changed"
)

// What the output limit cut off (a length_recovery warning's reason).
const (
	CutAnswer    = "answer"
	CutReasoning = "reasoning"
	CutToolCall  = "tool call"
)

// Why the answer's schema is not sent (an answer_format warning's reason).
const (
	// AnswerUnsupported: the API's structured output cannot take the
	// schema.
	AnswerUnsupported = "unsupported"
	// AnswerRefused: the server refused a request that carried the schema
	// or strict tools.
	AnswerRefused = "refused"
)

// NudgeQuiet is the reason of a loop_nudge warning for calls made in
// silence, with nothing repeated.
const NudgeQuiet = "quiet"

// NudgeUnreasoned is the reason of a loop_nudge warning for replies with
// calls and no reasoning, from a model that had reasoned.
const NudgeUnreasoned = "unreasoned"

// StreakRepeats is the streak of a loop compaction set off by repeated calls.
const StreakRepeats = "repeats"

// Why a conversation was summarised (a compaction warning's reason).
const (
	// CompactionThreshold: it reached the configured share of the window.
	CompactionThreshold = "threshold"
	// CompactionOverflow: the server refused it as too long.
	CompactionOverflow = "overflow"
	// CompactionRequest: the runner asked for it with a compact command.
	CompactionRequest = "request"
	// CompactionLoop: the model kept repeating calls, making call after
	// call without a word, or calling without reasoning, after it was told.
	CompactionLoop = "loop"
)

// What the overseer is asked for (an overseer_failed warning's reason, and
// a note's occasion).
const (
	// OccasionSummary: to write the summary the run's conversation is
	// replaced by.
	OccasionSummary = "summary"
	// ReasonGuidance is the reason of an overseer warning that carries
	// guidance for the run's model.
	ReasonGuidance = "guidance"
	// OccasionRung: the loop ladder's message, in the overseer's words.
	OccasionRung = "rung"
	// OccasionEnding: the reading of the run against the task when a turn
	// would end. Its verdicts are the Reasons below.
	OccasionEnding = "ending"
	// The overseer's verdicts at the end of a turn.
	VerdictMet    = "met"
	VerdictNotYet = "not_yet"
	VerdictCannot = "cannot_be_met"
	// OccasionCheck: to keep its ledger and, where the run is stalled, to
	// say what to do about it, every few calls.
	OccasionCheck = "check"
	// OccasionOwn: to write the summary its own view is replaced by.
	OccasionOwn = "own"
)

// Commands the runner writes to the harness, one JSON object a line.
const (
	// CmdPrompt starts a turn with Text as the runner's message.
	CmdPrompt = "prompt"
	// CmdAccept answers turn_ending: the turn ends.
	CmdAccept = "accept"
	// CmdContinue answers turn_ending: the turn goes on, with Text as a
	// message to the model.
	CmdContinue = "continue"

	// The commands below are a session's: the serve mode reads them. The
	// one-shot mode takes steer and interrupt too, and after a turn it
	// stopped, one more prompt.

	// CmdOpen opens the conversation named Conversation, creating it when
	// there is none, and is answered with a ready event or an error. It is
	// taken between turns only. A session's first command is an open.
	CmdOpen = "open"
	// CmdSteer adds Text to the conversation as the person's message, or
	// with Runtime as the runtime's own, while a turn is under way: after
	// the results of the calls being run, or when the model next answers
	// with no call. Between turns it is kept and goes ahead of the next
	// prompt.
	CmdSteer = "steer"
	// CmdInterrupt stops the turn under way. Every call left open is given
	// a result that says so, and the turn ends as interrupted. With no turn
	// under way it does nothing.
	CmdInterrupt = "interrupt"
	// CmdPermit and CmdDeny answer a permission event for the call CallID
	// names. A denied call is not run: the denial is its result, and the
	// turn goes on.
	CmdPermit = "permit"
	CmdDeny   = "deny"
	// CmdCompact replaces the open conversation with a summary of it,
	// between turns. It is answered with a compaction warning whose reason
	// is request, or, when no summary was made and the conversation is as
	// it was, with a compaction_failed warning of that reason. An interrupt
	// gives it up.
	CmdCompact = "compact"
)

// Command is one line the runner writes.
type Command struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// Conversation is the id of the conversation to open (open).
	Conversation string `json:"conversation,omitempty"`
	// CallID names the call a permit or a deny answers.
	CallID string `json:"callId,omitempty"`
	// NoCalls asks for an answer in words only. On a prompt it makes the
	// prompt the runner's last ask: Text is the runtime's and not the
	// person's, and the turn ends on that answer (the one-shot mode takes
	// it after a turn it stopped). On a continue, the model answers Text
	// with no tool call, and the turn ends on that answer.
	NoCalls bool `json:"noCalls,omitempty"`
	// Runtime, on a steer, says Text is the runtime's own message to the
	// model, not the person's: it reaches the model as the runtime's.
	Runtime bool `json:"runtime,omitempty"`
	// Reading, on an accept, says the runner's counts allow one more ask
	// for the overseer's reading of the run against the task: where the
	// overseer finds the task not yet met, the turn goes on once more.
	Reading bool `json:"reading,omitempty"`
}

// Why a turn ended.
const (
	// EndAnswered: the model answered with no call left to run.
	EndAnswered = "answered"
	// EndAnswerCut: the model's answer stopped at the output limit.
	EndAnswerCut = "answer_cut"
	// EndError: a failure ended the turn; an error event precedes it.
	EndError = "error"
	// EndMaxSteps: the configuration's step limit was reached.
	EndMaxSteps = "max_steps"
	// EndLoop: the model kept repeating calls after it was told and after
	// the conversation was summarised.
	EndLoop = "loop"
	// EndInterrupted: the runner stopped the turn. Text is what the model
	// had written of the reply it was stopped in.
	EndInterrupted = "interrupted"
	// EndRefused: the model declined to answer, or its server's content
	// filter stopped the reply; an error event of the class refusal
	// precedes it.
	EndRefused = "refused"
	// EndEmpty: the model's reply held no text and no call, and so did its
	// reply when it was asked again.
	EndEmpty = "empty"
	// EndStopReason: the model's server ended the reply for a reason the
	// harness does not know. StopReason is the server's word for it, and
	// Text what the model had written.
	EndStopReason = "stop_reason"
)

// Classes of error.
const (
	// ClassOverflow: the server refused the conversation as too long.
	ClassOverflow = "overflow"
	// ClassCapacity: the server is overloaded or unavailable.
	ClassCapacity = "capacity"
	// ClassRateLimit: the server asked the client to slow down.
	ClassRateLimit = "rate_limit"
	// ClassCredits: the account that pays has nothing left.
	ClassCredits = "credits"
	// ClassAuth: the server refused the key.
	ClassAuth = "auth"
	// ClassRequest: the server refused the request as malformed.
	ClassRequest = "request"
	// ClassTransport: the connection failed or the stream broke.
	ClassTransport = "transport"
	// ClassServer: any other failure of the model's server.
	ClassServer = "server"
	// ClassGateway: the tool gateway could not be reached or refused.
	ClassGateway = "gateway"
	// ClassLoop: the model kept repeating calls after it was told and
	// after the conversation was summarised.
	ClassLoop = "loop"
	// ClassRefusal: the model declined to answer, or its server's content
	// filter stopped the reply. Text holds the server's words where it
	// gave any.
	ClassRefusal = "refusal"
	// ClassHarness: a fault of the harness's own.
	ClassHarness = "harness"
)

// Event is one line the harness writes. Type says which fields are set.
type Event struct {
	// V is the contract's version.
	V int `json:"v"`
	// Seq numbers the events of one process from 1, with no gap.
	Seq int64 `json:"seq"`
	// Type is one of the Type constants.
	Type string `json:"type"`

	// Text is a piece of the answer (text) or of the reasoning
	// (reasoning), a tool's output (tool_result), the words of a warning
	// or an error, or the whole final answer (turn_end).
	Text string `json:"text,omitempty"`

	// CallID, Tool and Arguments describe a call (tool_call); CallID and
	// Tool name the call a result answers (tool_result) or the call the
	// runner is asked about (permission).
	CallID    string          `json:"callId,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	// Failed marks a result whose tool reported an error, or that the
	// harness wrote because the call was not run.
	Failed bool `json:"failed,omitempty"`
	// Unchanged marks a result that held content passed to the model as
	// the tool sent it and left out of Text.
	Unchanged bool `json:"unchanged,omitempty"`
	// DurationMS is how long the tool took to answer, in milliseconds
	// (tool_result). It is absent from the result of a call the harness
	// did not send, or whose answer it did not wait for.
	DurationMS *int64 `json:"durationMs,omitempty"`

	// Usage is set on a usage event. On the ready event of a conversation
	// that already held a message it says where the conversation stands:
	// its size, the model's window and what it has cost.
	Usage *Usage `json:"usage,omitempty"`

	// Code names a warning, one of the Warn constants. Count is the figure
	// the code's comment gives it, or how many messages a steered event
	// counts.
	Code  string `json:"code,omitempty"`
	Count int    `json:"count,omitempty"`
	// Class is an error's class, one of the Class constants. Status is
	// the HTTP status the server answered with, zero when there was none.
	// RetryAfterSeconds is the wait the server asked for, a part of a
	// second counted as a whole one, and zero when it asked for none.
	// WaitMs, on a retry warning, is the wait before the request is sent
	// again: the server's, or the harness's own; on a first_byte_slow
	// warning, how long the request waited for its first byte.
	Class             string `json:"class,omitempty"`
	Status            int    `json:"status,omitempty"`
	RetryAfterSeconds int    `json:"retryAfterSeconds,omitempty"`
	WaitMs            int    `json:"waitMs,omitempty"`

	// Reason says why a turn ended, one of the End constants, or what a
	// warning's code says it is.
	Reason string `json:"reason,omitempty"`
	// StopReason is the model's server's own word for why a reply ended,
	// where the harness does not know the word (a stop_reason warning,
	// and the turn_end of a turn that ended for it).
	StopReason string `json:"stopReason,omitempty"`
	// Category is the area of its policy the model's provider named for a
	// reply it refused, in its own word in lower case: on the error of
	// class refusal and the turn_end of a turn that ended refused, and on
	// a fallback warning, for what the model that declined declined.
	// Absent when the provider named none.
	Category string `json:"category,omitempty"`
	// From and To are the model that declined a request and the model its
	// provider sent it on to, which answered it (a fallback warning).
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// Conversation is the id of the conversation (ready, turn_end).
	Conversation string `json:"conversation,omitempty"`
	// Continued says the conversation already held a message when it was
	// opened (ready).
	Continued bool `json:"continued,omitempty"`
	// Tools is the names of the tools the model is offered (ready, and a
	// tools_changed warning).
	Tools []string `json:"tools,omitempty"`
	// Summary is the text the conversation was replaced by (a compaction
	// warning).
	Summary string `json:"summary,omitempty"`
	// Streak is the kind of streak a loop compaction answered (a
	// compaction warning whose reason is CompactionLoop).
	Streak string `json:"streak,omitempty"`
}

// RoleOverseer is the role of the requests made to the overseer's model.
const RoleOverseer = "overseer"

// RequestSummary marks the token count of a request that asked the model
// for a summary of the conversation (a usage event's request).
const RequestSummary = "summary"

// RequestDeclined marks the token count of an attempt at a request that its
// model declined, before another model answered the request in its place
// (a usage event's request).
const RequestDeclined = "declined"

// Usage is the token count of one model request.
type Usage struct {
	// Input is the input the server read fresh, CacheRead what it read
	// from its cache, CacheWrite what it wrote to it. The three do not
	// overlap; their sum is the size of the request.
	Input      int64 `json:"input"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
	// CacheReported says the server stated how much of the input it read
	// from its cache, so a CacheRead of zero is its count. Without it the
	// server said nothing of its cache: CacheRead is zero because it is not
	// known, and Input holds the whole input.
	CacheReported bool `json:"cacheReported,omitempty"`
	// Output is the output, reasoning included.
	Output int64 `json:"output"`
	// Model is the model that answered, as its server named it; absent
	// when the server named none.
	Model string `json:"model,omitempty"`
	// Request says what the request was when it was not one of the
	// conversation's own, one of the Request constants; absent otherwise.
	Request string `json:"request,omitempty"`
	// Started, FirstByte and Ended are when the request was sent, when the
	// first byte of its reply was read and when the reply was whole, in UTC
	// as RFC 3339 with fractions of a second. A request that was sent again
	// after a failure has the times of the attempt that was answered.
	// FirstByte is absent when it was not seen, and all three from a usage
	// event that is no request's own.
	Started   string `json:"started,omitempty"`
	FirstByte string `json:"firstByte,omitempty"`
	Ended     string `json:"ended,omitempty"`
	// ContextTokens is the size of the conversation as of this request:
	// its input, cached or not. ContextLimit is the model's window, zero
	// when the configuration gave none.
	ContextTokens int64 `json:"contextTokens"`
	ContextLimit  int64 `json:"contextLimit,omitempty"`
	// Compacted marks the request that wrote a summary the conversation was
	// then replaced by. ContextTokens is then an estimate of the
	// conversation's size after it.
	Compacted bool `json:"compacted,omitempty"`
	// Role says whose request this was when it was not the run's model's:
	// RoleOverseer. RoleCostUSD is then what that role's requests have cost
	// so far, this one included, in CostUSD's terms.
	Role        string  `json:"role,omitempty"`
	RoleCostUSD float64 `json:"roleCostUsd,omitempty"`
	// CostUSD is what the whole conversation has cost so far, this request
	// included, at the configuration's prices; absent when it gave none.
	// It is a running total of the conversation, not of the process: a
	// harness started again on a conversation goes on from what the
	// earlier requests cost.
	CostUSD float64 `json:"costUsd,omitempty"`
}

// Efforts are the levels model.effort takes, from least reasoning to most.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// validEffort says whether e is empty or one of Efforts.
func validEffort(e string) bool {
	return e == "" || slices.Contains(Efforts, e)
}
