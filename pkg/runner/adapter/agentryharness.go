package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/browser"
	"github.com/blaktron/agentry-cli/pkg/runner/modelfacts"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/receipt"
	"github.com/blaktron/agentry-cli/pkg/runner/spec"
	"github.com/blaktron/agentry-cli/runnerimage/applink"
	"github.com/blaktron/agentry-cli/runnerimage/desktoplink"
	"github.com/blaktron/agentry-cli/runnerimage/harness/proto"
	"github.com/blaktron/agentry-cli/runnerimage/hostlink"
	"github.com/blaktron/agentry-cli/runnerimage/toolsrv"
	"github.com/blaktron/agentry/pkg/manifest"
)

// The agentry-harness adapter runs the runner's own harness: the `harness`
// role of the runner image the CLI builds on the machine from its own
// source. The adapter and the harness compile one contract (package proto),
// so the configuration written here is the one read there and each event
// read here is one written there.
//
// The harness has no tool of its own. Its configuration names one tool
// source, the run's gateway, and decoding refuses any field beyond the
// contract's, so there is nothing a plan could add.

// AgentryHarnessAdapterName is the registry key and --adapter value.
const AgentryHarnessAdapterName = policy.AgentryHarnessAdapter

// CallsTogether is whether the harness an adapter names runs the calls of
// one reply at the same time, so its model may be told to make independent
// calls in one reply. Only the Agentry harness is configured to.
func CallsTogether(name string) bool { return name == AgentryHarnessAdapterName }

const (
	// agentryHarnessConfig is the harness's configuration in the plan.
	agentryHarnessConfig = "harness.json"
	// agentryHarnessUser is the user the harness runs as: the runner
	// image's other roles run as root, the harness as nobody.
	agentryHarnessUser = "65534:65534"
	// agentryHarnessKeyEnv is the variable the harness reads the model's
	// key from in its container. The policy's variable is where the value
	// comes from on the host.
	agentryHarnessKeyEnv = "AGENTRY_MODEL_KEY"
	// agentryHarnessMaxOutput is the output asked of one Anthropic request
	// when neither the policy nor the catalogue names a limit.
	agentryHarnessMaxOutput = 32000
	// agentryHarnessOverseerKeyEnv is the variable the harness reads the
	// overseer model's key from in its container.
	agentryHarnessOverseerKeyEnv = "AGENTRY_OVERSEER_KEY"
)

// What the harness does on a long run, as its configuration is given it.
const (
	// agentryHarnessRepeats is how many times in a row the same call is
	// made, with the same result, before the model is told, and
	// agentryHarnessCycleRepeats how many times the same sequence of two to
	// agentryHarnessMaxPeriod calls.
	agentryHarnessRepeats      = 3
	agentryHarnessCycleRepeats = 3
	agentryHarnessMaxPeriod    = 4
	// The model is told, too, when agentryHarnessStale of its newest
	// agentryHarnessWindow calls each repeated an earlier call of the turn
	// with an unchanged result, whatever order they came in: a model that
	// goes round a sequence longer than agentryHarnessMaxPeriod, or makes
	// each call two or three times before the next, never makes a streak
	// the first two rules see.
	agentryHarnessWindow = 20
	agentryHarnessStale  = 12
	// After agentryHarnessEscalateAfter messages the next streak is
	// answered with a summary in place of the conversation, which takes
	// the repeated calls out of what the model reads; a turn has
	// agentryHarnessLoopSummaries of those, and the streak that would be
	// answered with one more ends the turn.
	agentryHarnessEscalateAfter = 2
	agentryHarnessLoopSummaries = 1
	// On a server of the person's own, agentryHarnessOwnQuiet calls in a
	// row with no word of reasoning or text are a streak too: a local
	// model that stops reasoning mid-run goes on calling tools to no end,
	// and one that is still working rarely makes so many in silence.
	agentryHarnessOwnQuiet = 60
	// On a server of the person's own, with a model whose family reasons,
	// agentryHarnessOwnUnreasoned replies in a row that make calls with no
	// reasoning, after the model has reasoned in the turn, are a streak
	// too: a local model that stops reasoning on a long run has lost its
	// thread, and goes on to repeat itself before a repeat is seen.
	agentryHarnessOwnUnreasoned = 8
	// agentryHarnessLengthRecoveries is how many replies cut off at the
	// output limit one turn goes on from.
	agentryHarnessLengthRecoveries = 2
	// agentryHarnessCallTimeout is how many seconds the harness waits for
	// one tool call. It is longer than the longest limit a tool of the
	// runner's own sets for itself, half an hour (a command on a target
	// host, a file transfer to one, a call the person answers in the
	// application), with room for the layers such a call passes through:
	// no tool with a limit of its own is cut short by this one. It ends
	// the wait for a tool that has none, or that hangs.
	agentryHarnessCallTimeout = 35 * 60
	// A failed model request is sent again agentryHarnessRetries times,
	// after at most 2, 4 and 8 seconds and at least half of each, or after
	// the wait the server asks for when that is no longer than
	// agentryHarnessRetryMax seconds.
	agentryHarnessRetries   = 3
	agentryHarnessRetryBase = 2
	agentryHarnessRetryMax  = 60
	// A request a server refused as overloaded or unavailable is sent
	// again on a schedule of its own, counted apart: an overload passes in
	// minutes, not seconds. agentryHarnessOverloadRetries times, after at
	// most 5, 10, 20 and 40 seconds and then a minute each, at least half
	// of each: from two and a half to five and a quarter minutes in all.
	agentryHarnessOverloadRetries   = 8
	agentryHarnessOverloadRetryBase = 5
	agentryHarnessOverloadRetryMax  = 60
	// A reply that sends nothing for this long is taken as a broken
	// connection: five minutes on a hosted model, and half an hour on a
	// server of the person's own, which may read a long conversation for
	// minutes before its first token.
	agentryHarnessIdleHosted = 5 * 60
	agentryHarnessIdleOwn    = 30 * 60
	// agentryHarnessInFlight is the most calls of one reply the harness
	// sends and waits on at once. Only calls that read are sent together.
	agentryHarnessInFlight = 8
)

// agentryHarnessCheckpointText is the headings the Agentry harness's summary
// keeps. The task, the checklist and the calls made follow the summary from
// the harness's own record, so it does not ask the model to copy them, as
// Docker Agent's checkpointText does.
const agentryHarnessCheckpointText = "Keep, under these headings: done, in progress, and blocked with why; " +
	"the files, paths and identifiers in play; the next step."

// persistentCheckpointText is what a persistent agent's summary keeps beside
// checkpointText: what the conversation brought of lasting use that the
// agent's memory does not hold yet. A compaction is one summary request,
// and the save to memory that follows it reads this list in the small
// conversation the summary leaves.
const persistentCheckpointText = " Then, under the heading to save, what the person told you or you found out in this conversation " +
	"that will still matter later and is not saved in your memory yet, if you keep one: facts about them and the people around them, " +
	"plans, dates, amounts, preferences, decisions with their reasons, and what you promised to do. Write none if there is nothing."

// agentryHarnessColdAfter is how long after a model response the runner's
// own harness takes its prompt cache on model as expired: five minutes for
// a Claude model behind a router that passes Anthropic's cache marks
// through, as on Anthropic's own API; thirty on OpenAI's own API for a
// model that takes explicit breakpoints, OpenAI's default lifetime for
// those; otherwise the adapter's row for provider.
func agentryHarnessColdAfter(m proto.Model, provider string) time.Duration {
	switch {
	case m.CacheControl:
		return 5 * time.Minute
	case m.API == proto.APIResponses:
		if v := gptVersion.FindStringSubmatch(m.Name); v != nil && version(v[1], v[2]) >= 506 {
			return 30 * time.Minute
		}
	}
	return ColdAfter(AgentryHarnessAdapterName, provider)
}

// agentryHarnessLongRun fills the parts of the configuration that carry a
// long run: the result policy, the scrub, the answer to a repeated call,
// the recovery from a cut-off reply, the clearing of old results, the
// summary and the retries.
func agentryHarnessLongRun(cfg *proto.Config, in Input) {
	// One figure with the tools server: its pages fit the same budget, so
	// only a result that server did not page is ever cut.
	cfg.Results = &proto.Results{MaxBytes: int(PageBudget(AgentryHarnessAdapterName, in.Model, in.HarnessImage).Bytes)}
	// The person's own inputs reach the model unchanged.
	cfg.Scrub = &proto.Scrub{Unchanged: append(slices.Clone(InputTools), in.UnchangedTools...)}
	cfg.Loop = &proto.Loop{
		Repeats: agentryHarnessRepeats, CycleRepeats: agentryHarnessCycleRepeats, MaxPeriod: agentryHarnessMaxPeriod,
		Window: agentryHarnessWindow, Stale: agentryHarnessStale,
		EscalateAfter: agentryHarnessEscalateAfter, Summaries: agentryHarnessLoopSummaries,
	}
	cfg.LengthRecoveries = agentryHarnessLengthRecoveries
	cfg.CallTimeoutSeconds = agentryHarnessCallTimeout
	cfg.ColdClear = &proto.ColdClear{
		AfterSeconds: int(agentryHarnessColdAfter(cfg.Model, in.Model.Provider).Seconds()),
		KeepTurns:    coldKeepTurns,
		KeepBrowser:  coldKeepBrowser,
		BrowserTools: in.BrowserTools,
		MinBytes:     coldMinBytes,
	}
	// The conversation is summarised at the threshold share of the window,
	// or at the model's own compactAt when that is set and comes first.
	threshold, idle := hostedCompaction, agentryHarnessIdleHosted
	if in.Model.OwnEndpoint() {
		threshold, idle = ownEndpointCompaction, agentryHarnessIdleOwn
		cfg.Loop.Quiet = agentryHarnessOwnQuiet
		if Reasons(in.Model) {
			cfg.Loop.Unreasoned = agentryHarnessOwnUnreasoned
		}
	}
	notes, checkpoint := spec.ChecklistForHarness, agentryHarnessCheckpointText
	if in.Persistent {
		notes, checkpoint = spec.AgentChecklistForHarness, agentryHarnessCheckpointText+persistentCheckpointText
	}
	cfg.Compaction = &proto.Compaction{Threshold: threshold, MaxTokens: int(in.Model.CompactAt), Checkpoint: checkpoint, Notes: notes}
	cfg.Retry = &proto.Retry{Attempts: agentryHarnessRetries, BaseSeconds: agentryHarnessRetryBase, MaxSeconds: agentryHarnessRetryMax, IdleSeconds: idle,
		Capacity: &proto.Schedule{Attempts: agentryHarnessOverloadRetries, BaseSeconds: agentryHarnessOverloadRetryBase, MaxSeconds: agentryHarnessOverloadRetryMax}}
	// The calls of a reply that only read are sent together. Which of the
	// tools server's tools those are is its own to say, beside their
	// definitions. Every other tool of the runner's own servers runs alone:
	// the tools server's others, the browser's (one page) and the host
	// link's (one shell). A tool of a declared server may overlap when the
	// gateway lists it as read-only, and runs alone when it is not marked.
	cfg.Calls = &proto.Calls{MaxInFlight: agentryHarnessInFlight, Overlap: toolsrv.Overlapping(), Alone: runnersAlone(), Hinted: true}
}

func init() { Register(&agentryHarnessAdapter{}) }

type agentryHarnessAdapter struct{}

func (a *agentryHarnessAdapter) Name() string { return AgentryHarnessAdapterName }

func (a *agentryHarnessAdapter) Compile(in Input) (Result, error) {
	switch in.Mode {
	case manifest.ModeAutonomous:
	case manifest.ModeInteractive:
	default:
		return Result{}, fmt.Errorf("%s adapter: unknown run mode %q", AgentryHarnessAdapterName, in.Mode)
	}
	model, key, err := agentryHarnessModel(in, agentryHarnessKeyEnv)
	if err != nil {
		return Result{}, err
	}
	if policy.KeyKind(in.Harness, in.Model) == policy.KeyKindSubscription {
		return Result{}, &Refusal{Reason: "apiKeyKind subscription: " + policy.SubscriptionTokenSentence}
	}
	instruction, resultKind := schemaInstruction(in.Instruction, in.SchemaJSON)
	hostedFallback(&model, in.Model.Provider)
	hostedSystemNotes(&model, in.Model.Provider)
	cfg := proto.Config{
		Version:    proto.Version,
		Model:      model,
		System:     instruction,
		Gateway:    proto.Gateway{URL: in.GatewayURL, TokenEnv: spec.GatewayTokenEnv},
		SessionDir: spec.SessionMount,
	}
	agentryHarnessLongRun(&cfg, in)
	hostedStructured(&cfg, in.Model, in.Endpoint, in.SchemaJSON)
	var overseerKey *spec.EnvVar
	if in.Overseer != nil {
		cfg.Overseer, overseerKey, err = agentryHarnessOverseer(in, cfg.Model)
		if err != nil {
			return Result{}, err
		}
	}
	file, err := cfg.Encode()
	if err != nil {
		return Result{}, fmt.Errorf("%s adapter: %w", AgentryHarnessAdapterName, err)
	}

	env := []spec.EnvVar{{Name: spec.GatewayTokenEnv, FromRunToken: true}}
	if key != nil {
		env = append(env, *key)
	}
	if overseerKey != nil {
		env = append(env, *overseerKey)
	}
	env = append(env,
		// The proxy is the agent container's only route out; NO_PROXY
		// keeps the gateway's traffic direct on the run network.
		spec.EnvVar{Name: "HTTPS_PROXY", Value: spec.ProxyURL()},
		spec.EnvVar{Name: "HTTP_PROXY", Value: spec.ProxyURL()},
		spec.EnvVar{Name: "NO_PROXY", Value: spec.GatewayAlias + ",localhost,127.0.0.1"},
	)
	// The conversation's record is the container's one writable mount: a
	// volume of the run's own, removed with it.
	store := spec.Mount{Source: spec.PHSession, Target: spec.SessionMount}
	agent := spec.ContainerSpec{
		Image:  in.HarnessImage,
		User:   agentryHarnessUser,
		Env:    env,
		Mounts: []spec.Mount{{Source: spec.PHCfg + "/harness", Target: spec.PlanMount, ReadOnly: true}},
		// The harness writes its record and nothing else.
		ReadOnlyRoot: true,
		Tmpfs:        []string{"/tmp:mode=1777"},
	}
	res := Result{
		Files:      map[string][]byte{agentryHarnessConfig: file},
		Model:      in.Model.Provider + "/" + in.Model.Name,
		ResultKind: resultKind,
	}
	config := spec.PlanMount + "/" + agentryHarnessConfig
	if in.Mode == manifest.ModeInteractive {
		// The same harness, the same configuration and the same events:
		// a session names its conversation and sends its turns as commands
		// on the container's stdin. A persistent agent's segment is such a
		// session on a store that outlives it.
		agent.Argv = []string{"harness", "serve", "--config", config}
		res.Session = &spec.SessionSpec{
			Transport:       agentryHarnessTransport,
			ProtocolVersion: proto.Version,
			SessionDB:       spec.SessionMount,
			Mounts:          []spec.Mount{store},
			StoreOwner:      agentryHarnessUser,
		}
	} else {
		agent.Argv = []string{"harness", "run", "--config", config, "--conversation", spec.PHConversation}
		agent.Mounts = append(agent.Mounts, store)
		agent.StdinTask = true
		agent.Overseer = in.Overseer != nil
		// A harness that ends on a passing model failure is started again
		// on the conversation it recorded.
		res.Resume = &spec.ResumeSpec{SessionDB: spec.SessionMount, StoreOwner: agentryHarnessUser}
	}
	res.Agent = agent
	return res, nil
}

// agentryHarnessModel is how the harness reaches in.Model, and the key it
// reads it with from keyEnv in its container, nil for a server that takes
// none.
func agentryHarnessModel(in Input, keyEnv string) (proto.Model, *spec.EnvVar, error) {
	api, baseURL, err := agentryHarnessEndpoint(in.Model)
	if err != nil {
		return proto.Model{}, nil, err
	}
	model := proto.Model{
		API:             api,
		Name:            in.Model.Name,
		BaseURL:         baseURL,
		KeyEnv:          keyEnv,
		MaxOutputTokens: int(in.Model.MaxOutputTokens),
		ContextWindow:   int(in.Model.ContextWindow),
	}
	// The key: the run's credits session for the registry's own endpoint,
	// none for a server that takes none, else the variable the policy
	// names (or the keychain account beside it).
	var key *spec.EnvVar
	switch {
	case in.Model.Provider == policy.ProviderAgentry:
		key = &spec.EnvVar{Name: keyEnv, FromInference: true}
	case policy.TakesNoKey(in.Harness, in.Model):
		model.KeyEnv = ""
	default:
		key = &spec.EnvVar{Name: keyEnv, FromHostEnv: policy.KeyEnv(in.Harness, in.Model), FromKeyring: keyringAccount(in)}
		if in.Model.Provider == policy.ProviderAnthropic {
			key.ExpectedKind = anthropicKeyExpectation(in)
		}
	}
	// What the catalogue knows about a hosted model fills what the policy
	// left out: the window, the output limit, the prices. A server of the
	// person's own and the registry's endpoint are not in it under the
	// policy's name, whatever the model is called.
	if !in.Model.OwnEndpoint() && in.Model.Provider != policy.ProviderAgentry {
		if facts, ok := modelfacts.Lookup(in.Model.Provider, in.Model.Name); ok {
			if model.ContextWindow <= 0 {
				model.ContextWindow = int(facts.ContextWindow)
			}
			// A router's own limit may be lower, and one that holds
			// credit against the limit asked for would hold the most.
			if model.MaxOutputTokens <= 0 && api != proto.APIChat {
				model.MaxOutputTokens = int(facts.MaxOutput)
			}
			if facts.Priced {
				model.Prices = &proto.Prices{Input: facts.Input, CacheRead: facts.CacheRead, CacheWrite: facts.CacheWrite, Output: facts.Output}
			}
		}
	}
	if api == proto.APIAnthropic {
		// The API requires a limit on every request.
		if model.MaxOutputTokens <= 0 {
			model.MaxOutputTokens = agentryHarnessMaxOutput
		}
	} else {
		agentryHarnessModelSettings(&model, in.Model, in.Endpoint)
	}
	hostedEffort(&model, in.Model.Effort)
	return model, key, nil
}

// agentryHarnessOverseer is the configuration of the overseer: how the
// harness reaches its model, and the key it reads it with. The overseer's
// model may not have a smaller window than the run's model: the view it
// reads is the run's whole conversation.
func agentryHarnessOverseer(in Input, executor proto.Model) (*proto.Overseer, *spec.EnvVar, error) {
	oin := in
	// The overseer's credentials and settings are its own model's, never
	// the run's harness block's, and what the endpoint check found is about
	// the run's server.
	oin.Model, oin.Harness, oin.Endpoint = *in.Overseer, policy.HarnessPolicy{}, nil
	if policy.KeyKind(oin.Harness, oin.Model) == policy.KeyKindSubscription {
		return nil, nil, &Refusal{Reason: "the overseer's model: apiKeyKind subscription: " + policy.SubscriptionTokenSentence}
	}
	model, key, err := agentryHarnessModel(oin, agentryHarnessOverseerKeyEnv)
	if err != nil {
		var r *Refusal
		if errors.As(err, &r) {
			return nil, nil, &Refusal{Reason: "the overseer's model: " + r.Reason}
		}
		return nil, nil, err
	}
	// Its reasoning is dropped, so none is asked for in words.
	model.ShowReasoning = false
	if w, ew := model.ContextWindow, executor.ContextWindow; w > 0 && ew > 0 && w < ew {
		return nil, nil, &Refusal{Reason: fmt.Sprintf("the overseer's model %s has a context window of %d tokens, smaller than the run's model's %d: it could not hold the whole conversation it reads", in.Overseer.Name, w, ew)}
	}
	set := in.OverseerPolicy
	if set == nil {
		set = &policy.OverseerPolicy{}
	}
	return &proto.Overseer{
		Model: model, CompactAt: int(in.Overseer.CompactAt),
		CheckEvery: set.Every(), NoSummary: !set.SummaryOn(), NoRungs: !set.RungsOn(), NoEnding: !set.EndingOn(),
	}, key, nil
}

// The OpenAI-compatible endpoints of the hosted routers, each the provider's
// own unless the policy names another.
var agentryHarnessBaseURLs = map[string]string{
	policy.ProviderOpenRouter:  "https://openrouter.ai/api/v1",
	policy.ProviderHuggingFace: "https://router.huggingface.co/v1",
	policy.ProviderPoe:         poeBaseURL,
	policy.ProviderVultr:       vultrBaseURL,
}

// agentryHarnessEndpoint is the wire API and address a policy's model is
// reached by, or the refusal of a provider the harness does not reach yet.
func agentryHarnessEndpoint(m policy.Model) (api, baseURL string, err error) {
	base := strings.TrimRight(strings.TrimSpace(m.BaseURL), "/")
	switch {
	case m.Provider == policy.ProviderAnthropic:
		return proto.APIAnthropic, base, nil
	case m.Provider == "google":
		return proto.APIGemini, base, nil
	case m.Provider == policy.ProviderOpenAI && base == "":
		// OpenAI's own API. The same provider with an address is a server
		// of the person's own, below.
		return proto.APIResponses, "", nil
	case m.OwnEndpoint(), m.Provider == policy.ProviderAgentry:
		// A server of the person's own, or the registry's model
		// endpoint: the address is the policy's.
		if base == "" {
			return "", "", &Refusal{Reason: fmt.Sprintf("the %s adapter needs model.baseUrl for the model provider %q", AgentryHarnessAdapterName, m.Provider)}
		}
		return proto.APIChat, base, nil
	}
	if known, ok := agentryHarnessBaseURLs[m.Provider]; ok {
		if base == "" {
			base = known
		}
		return proto.APIChat, base, nil
	}
	return "", "", &Refusal{Reason: fmt.Sprintf("the %s adapter does not reach the model provider %q yet: run on %s (--adapter %s for one run, agentry harness use %s from now on)",
		AgentryHarnessAdapterName, m.Provider, DefaultName, DefaultName, DefaultName)}
}

// AgentryHarnessReaches is nil when the runner's own harness reaches the
// policy's model, else the refusal a run on it would get.
func AgentryHarnessReaches(m policy.Model) error {
	_, _, err := agentryHarnessEndpoint(m)
	return err
}

// agentryHarnessModelSettings fills a Chat Completions model's sampling,
// answer limit and reasoning settings from the model family's profile and
// the policy's own keys, the same ones every container harness is given,
// and then from what the endpoint check found a server of the person's own
// does: reasoning sent back in the member it reads, calls asked for one at
// a time where it sends one a reply, and an explicit answer limit where its
// own would cut an answer short.
func agentryHarnessModelSettings(out *proto.Model, m policy.Model, found *spec.EndpointSpec) {
	sampling, opts := modelSettings(m)
	if !m.OwnEndpoint() {
		found = nil
	}
	if sampling.MaxTokens > 0 {
		out.MaxOutputTokens = int(sampling.MaxTokens)
	}
	s := proto.Sampling{
		Temperature: sampling.Temperature, TopP: sampling.TopP, PresencePenalty: sampling.PresencePenalty,
		TopK: opts.TopK, MinP: opts.MinP, RepetitionPenalty: opts.RepetitionPenalty,
	}
	if s != (proto.Sampling{}) {
		out.Sampling = &s
	}
	if opts.ReplayReasoning != nil {
		out.ReplayReasoning = *opts.ReplayReasoning
	}
	extra := map[string]any{}
	if opts.ExtraBody != nil && opts.ExtraBody.ChatTemplateKwargs != nil {
		k := opts.ExtraBody.ChatTemplateKwargs
		kwargs := map[string]bool{}
		if k.EnableThinking != nil {
			kwargs["enable_thinking"] = *k.EnableThinking
		}
		if k.PreserveThinking != nil {
			kwargs["preserve_thinking"] = *k.PreserveThinking
		}
		if len(kwargs) > 0 {
			extra["chat_template_kwargs"] = kwargs
		}
	}
	if found != nil {
		if out.ReplayReasoning && found.ReplayField != "" && found.ReplayField != "reasoning_content" {
			out.ReasoningField = found.ReplayField
		}
		if found.OneCallAReply {
			extra["parallel_tool_calls"] = false
		}
		// The answer limit a run would have without the server's own: the
		// usual cap, held to a quarter of the window.
		if limit := (&profile{answerCap: defaultAnswerCap}).answerLimit(m.ContextWindow); out.MaxOutputTokens == 0 && found.DefaultOutputLimit > 0 && limit > found.DefaultOutputLimit {
			out.MaxOutputTokens = int(limit)
		}
	}
	// OpenRouter passes Anthropic's cache markers through to a Claude
	// model, whichever provider the policy names it under; without them it
	// caches nothing for one. Another address may not pass them.
	if out.BaseURL == agentryHarnessBaseURLs[policy.ProviderOpenRouter] &&
		(strings.HasPrefix(m.Name, "anthropic/") || strings.HasPrefix(m.Name, "~anthropic/")) {
		out.CacheControl = true
	}
	if len(extra) > 0 {
		// Map keys are written in order, so the bytes are the same for the
		// same settings.
		out.ExtraBody, _ = json.Marshal(extra)
	}
}

// Events maps one line of the harness's output. The line is a proto.Event;
// anything else is kept as other, never an error.
func (a *agentryHarnessAdapter) Events(line []byte) []Event {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return nil
	}
	raw := rawCopy([]byte(trimmed))
	var ev proto.Event
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil || ev.Type == "" {
		return []Event{{Kind: EventOther, Raw: raw}}
	}
	switch ev.Type {
	case proto.TypeText:
		return []Event{{Kind: EventAssistantText, Text: ev.Text, Delta: true, Raw: raw}}
	case proto.TypeReasoning:
		return []Event{{Kind: EventReasoning, Raw: raw}}
	case proto.TypeToolCall:
		return []Event{{Kind: EventToolCall, Text: ev.Tool, Tool: ev.Tool, CallID: ev.CallID, Raw: raw}}
	case proto.TypeToolResult:
		out := Event{Kind: EventToolResult, Text: ev.Text, Tool: ev.Tool, CallID: ev.CallID, Failed: ev.Failed, Redacted: ev.Unchanged, Raw: raw}
		// A duration no call can have had is no measurement.
		if ms := ev.DurationMS; ms != nil && *ms >= 0 && *ms <= int64(maxCallDuration/time.Millisecond) {
			out.Duration, out.Timed = time.Duration(*ms)*time.Millisecond, true
		}
		return []Event{out}
	case proto.TypeUsage:
		if ev.Usage == nil {
			return []Event{{Kind: EventOther, Raw: raw}}
		}
		u := ev.Usage
		if u.Role != "" {
			// The overseer's request: its tokens and cost are the run's,
			// and its size says nothing of the run's conversation.
			out := Event{Kind: EventUsage, Role: u.Role, RoleCostUSD: u.RoleCostUSD, Text: u.Request,
				InputTokens: u.Input + u.CacheRead + u.CacheWrite, OutputTokens: u.Output, CostUSD: u.CostUSD, Model: u.Model,
				Started: agentryHarnessTime(u.Started), FirstByte: agentryHarnessTime(u.FirstByte), Ended: agentryHarnessTime(u.Ended), Raw: raw}
			if u.CacheReported {
				// Counted with the input it is part of, and, as for the
				// run's own requests, only when its server said it.
				out.CachedInputTokens, out.CacheWriteInputTokens, out.CacheReported = u.CacheRead, u.CacheWrite, true
			}
			return []Event{out}
		}
		if u.Compacted {
			// No request of its own: the conversation's size after a
			// summary replaced it.
			return []Event{{Kind: EventUsage, ContextTokens: u.ContextTokens, ContextLimit: u.ContextLimit, ContextCompacted: true, CostUSD: u.CostUSD, Raw: raw}}
		}
		out := Event{
			Kind: EventUsage,
			// The request's whole input, cached or not, as every other
			// container harness reports it.
			InputTokens:   u.Input + u.CacheRead + u.CacheWrite,
			OutputTokens:  u.Output,
			ContextTokens: u.ContextTokens,
			ContextLimit:  u.ContextLimit,
			// The conversation's running cost, which the engine keeps the
			// highest of and holds a cost budget to.
			CostUSD:   u.CostUSD,
			Model:     u.Model,
			Started:   agentryHarnessTime(u.Started),
			FirstByte: agentryHarnessTime(u.FirstByte),
			Ended:     agentryHarnessTime(u.Ended),
			Raw:       raw,
		}
		if u.CacheReported {
			// A server that says nothing of its cache has no count of
			// what it read from one, and none is made up for it.
			out.CachedInputTokens, out.CacheWriteInputTokens, out.CacheReported = u.CacheRead, u.CacheWrite, true
		}
		return []Event{out}
	case proto.TypeError:
		text := agentryHarnessErrorText(ev)
		if ev.Class == proto.ClassCredits {
			return []Event{{Kind: EventOutOfCredits, Text: text, Raw: raw}}
		}
		return []Event{{Kind: EventError, Text: text, Raw: raw}}
	case proto.TypeWarning:
		switch ev.Code {
		case proto.WarnLoopNudge:
			return []Event{{Kind: EventLoopNudge, Text: ev.Text, Raw: raw}}
		case proto.WarnLengthRecovery:
			return []Event{{Kind: EventLengthRecovery, Text: ev.Reason, Raw: raw}}
		case proto.WarnColdClear:
			return []Event{{Kind: EventResultsCleared, Text: ev.Reason, Raw: raw}}
		case proto.WarnCompaction:
			return []Event{{Kind: EventCompaction, Text: ev.Reason, Raw: raw}}
		case proto.WarnRetry:
			return []Event{{Kind: EventModelRetry, Text: ev.Text, Raw: raw}}
		case proto.WarnOverseerFailed:
			return []Event{{Kind: EventOverseerFailed, Text: ev.Text, Raw: raw}}
		case proto.WarnOverseer:
			return []Event{{Kind: EventOverseerNote, Text: ev.Text, Guided: ev.Reason == "guidance", Verdict: verdictOf(ev.Reason), Raw: raw}}
		case proto.WarnCompactionFailed:
			// Why a summary was wanted, as for one made; the harness's
			// words when it gave no reason.
			text := ev.Reason
			if text == "" {
				text = ev.Text
			}
			return []Event{{Kind: EventCompactionFailed, Text: text, Raw: raw}}
		case proto.WarnCommandRefused:
			return []Event{{Kind: EventCommandRefused, Text: ev.Text, Raw: raw}}
		case proto.WarnEmptyReply:
			return []Event{{Kind: EventEmptyReply, Text: ev.Text, Raw: raw}}
		case proto.WarnStopReason:
			return []Event{{Kind: EventStopReason, Text: ev.Text, Raw: raw}}
		case proto.WarnFirstByteSlow:
			return []Event{{Kind: EventFirstByteSlow, Text: ev.Text, Raw: raw}}
		case proto.WarnEffort:
			return []Event{{Kind: EventEffortNotSent, Text: ev.Text, Raw: raw}}
		case proto.WarnFallback:
			return []Event{{Kind: EventModelFallback, Text: ev.Text, Raw: raw}}
		case proto.WarnAnswerFormat:
			return []Event{{Kind: EventAnswerShapeNotSent, Text: ev.Text, Raw: raw}}
		case proto.WarnToolsChanged:
			return []Event{{Kind: EventToolsChanged, Text: ev.Text, Raw: raw}}
		}
	case proto.TypeSteered:
		return []Event{{Kind: EventSteered, Raw: raw}}
	case proto.TypeTurnEnding:
		return []Event{{Kind: EventTurnEnding, Raw: raw}}
	case proto.TypeTurnEnd:
		switch ev.Reason {
		case proto.EndInterrupted:
			return []Event{{Kind: EventTurnStopped, Raw: raw}}
		case proto.EndAnswerCut:
			return []Event{{Kind: EventAnswerCut, Raw: raw}}
		case proto.EndRefused:
			return []Event{{Kind: EventModelRefused, Text: receipt.RefusalCategory(ev.Category), Raw: raw}}
		case proto.EndMaxSteps:
			return []Event{{Kind: EventError, Text: "the harness reached its limit of model requests for one turn", Raw: raw}}
		case proto.EndStopReason:
			return []Event{{Kind: EventError, Text: agentryHarnessStopReasonText(ev), Raw: raw}}
		case proto.EndEmpty:
			return []Event{{Kind: EventError, Text: agentryHarnessEmptyText, Raw: raw}}
		}
	}
	return []Event{{Kind: EventOther, Raw: raw}}
}

// maxCallDuration is the longest a tool call is taken to have run.
const maxCallDuration = 30 * 24 * time.Hour

// agentryHarnessTime reads a time as the harness writes it: the zero time
// for none, and for one that cannot be read.
func agentryHarnessTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// agentryHarnessErrorText is an error event as one line: the server's own
// words, with its HTTP status when it answered with one. The engine reads
// these words to tell a server at capacity or a passing failure from one
// that ends the run.
func agentryHarnessErrorText(ev proto.Event) string {
	text := strings.TrimSpace(ev.Text)
	if ev.Status != 0 {
		text = fmt.Sprintf("HTTP %d: %s", ev.Status, text)
	}
	switch ev.Class {
	case proto.ClassOverflow:
		// The harness has already tried a summary of the conversation, so
		// this refusal ends the run. The server's own wording is left to
		// the recorded event: the engine reads it as a failure to carry on
		// from, and carrying on would only be refused again.
		return "the model's server refused the conversation as too long for the model, and the harness could not shorten it; the server's own words are in the run's recorded events"
	case proto.ClassCapacity:
		return "the model's server is overloaded (" + text + ")"
	case proto.ClassTransport:
		return "the connection to the model was closed unexpectedly (" + text + ")"
	case proto.ClassGateway:
		return "the tool gateway failed (" + text + ")"
	case proto.ClassRefusal:
		// A refusal ends the run, whatever its words are: they are the
		// provider's or the model's, and the engine must not read a
		// failure to wait out into them. They are left to the recorded
		// event. The category it named is said in the closed list's word.
		said := "the model's provider refused to answer"
		if c := receipt.RefusalCategory(ev.Category); c != "" {
			said += " (category " + c + ")"
		}
		return said + "; what it said, where it said anything, is in the run's recorded events"
	}
	return text
}

// agentryHarnessEmptyText is the failure of a turn in which the model's
// reply held nothing, and held nothing again when the model was asked again.
const agentryHarnessEmptyText = "the model returned nothing: its reply held no text and no tool call, and neither did its reply when it was asked again"

// agentryHarnessStopReasonText is the failure of a turn that ended because
// the model's server ended a reply for a reason the harness does not know.
func agentryHarnessStopReasonText(ev proto.Event) string {
	if ev.StopReason == "" {
		return "the model's server ended its reply early and gave no reason, so the reply was not taken for an answer"
	}
	return fmt.Sprintf("the model's server ended its reply for a reason the harness does not know (%q), so the reply was not taken for an answer", ev.StopReason)
}

// PromptCommand frames a turn's first message as the harness reads it.
func (a *agentryHarnessAdapter) PromptCommand(text []byte) []byte {
	return agentryHarnessCommand(proto.Command{Type: proto.CmdPrompt, Text: string(text)})
}

// EndingAnswer frames the runner's answer to a turn that is about to end.
func (a *agentryHarnessAdapter) EndingAnswer(message string) []byte {
	if message == "" {
		return agentryHarnessCommand(proto.Command{Type: proto.CmdAccept})
	}
	return agentryHarnessCommand(proto.Command{Type: proto.CmdContinue, Text: message})
}

// ReadingAnswer frames the answer that ends the turn unless the overseer
// reads the run against the task and finds it not yet met.
func (a *agentryHarnessAdapter) ReadingAnswer() []byte {
	return agentryHarnessCommand(proto.Command{Type: proto.CmdAccept, Reading: true})
}

// verdictOf is reason when it is one of the overseer's verdicts.
func verdictOf(reason string) string {
	switch reason {
	case proto.VerdictMet, proto.VerdictNotYet, proto.VerdictCannot:
		return reason
	}
	return ""
}

// WordsAnswer frames an answer to a turn about to end that the model
// answers in words only, the turn ending on that answer.
func (a *agentryHarnessAdapter) WordsAnswer(message string) []byte {
	return agentryHarnessCommand(proto.Command{Type: proto.CmdContinue, Text: message, NoCalls: true})
}

// SteerCommand frames a message the harness adds while its turn goes on.
// It is the runner's own, never the person's, and reaches the model as the
// runtime's.
func (a *agentryHarnessAdapter) SteerCommand(message string) []byte {
	return agentryHarnessCommand(proto.Command{Type: proto.CmdSteer, Text: message, Runtime: true})
}

// LastAskCommands frame the stop of the turn under way and the run's last
// ask, answered in words only.
func (a *agentryHarnessAdapter) LastAskCommands(message string) []byte {
	return append(agentryHarnessCommand(proto.Command{Type: proto.CmdInterrupt}),
		agentryHarnessCommand(proto.Command{Type: proto.CmdPrompt, Text: message, NoCalls: true})...)
}

func agentryHarnessCommand(c proto.Command) []byte {
	line, _ := json.Marshal(c) // a struct of strings and a bool always encodes
	return append(line, '\n')
}

// runnersAlone is every tool of the runner's own servers whose calls run
// alone, in name order: the tools server's that change something or hold
// one thing at a time, the browser server's (they share one page), the host
// link's (they share one shell), and the app link's and the desktop
// computer's, which act for the person. Their marks are not read. A name
// the tools server classes to overlap keeps that class: the app link's
// registry_search shares the tools server's name and, like it, only reads.
func runnersAlone() []string {
	names := slices.Concat(toolsrv.Alone(), browser.Tools(false), hostlink.Tools,
		applink.Tools(applink.Compose(applink.Parts()...)), desktoplink.ComputerToolNames())
	overlap := toolsrv.Overlapping()
	names = slices.DeleteFunc(names, func(n string) bool { return slices.Contains(overlap, n) })
	slices.Sort(names)
	return slices.Compact(names)
}

// CheckOverseer refuses the policy's overseer when the Agentry harness
// cannot use it, naming why: a provider it does not reach, a model paid by a
// model sign-in, or a context window smaller than the default model's, which
// is the conversation the overseer reads. A policy with no overseer passes.
func CheckOverseer(pol *policy.Policy) error {
	m, _, ok, err := pol.Overseer()
	if err != nil || !ok {
		return err
	}
	if policy.KeyKind(policy.HarnessPolicy{}, m) == policy.KeyKindSubscription {
		return fmt.Errorf("the overseer's model: apiKeyKind subscription: %s", policy.SubscriptionTokenSentence)
	}
	if _, _, err := agentryHarnessEndpoint(m); err != nil {
		return fmt.Errorf("the overseer's model: %w", err)
	}
	if run := pol.DefaultModel(); run.ID != "" {
		if rv, err := pol.ModelView(run); err == nil && m.ContextWindow > 0 && rv.ContextWindow > 0 && m.ContextWindow < rv.ContextWindow {
			return fmt.Errorf("the overseer's model %s has a context window of %d tokens, smaller than the default model's %d: it could not hold the whole conversation it reads", m.Name, m.ContextWindow, rv.ContextWindow)
		}
	}
	return nil
}
