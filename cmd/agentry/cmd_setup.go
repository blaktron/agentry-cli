// `agentry setup`: prepare a machine for QuickAgent runs before any agent
// is involved — configure the operator's preferred LLM provider into the
// policy, then stand up the docker-mcp-gateway plane (pull pinned images,
// build the runner image) right away instead of lazily at first agent use.
// Idempotent; `agentry run` still self-heals, so setup is a convenience,
// not a gate.
package main

import (
	"bufio"
	"fmt"
	"io"
	"strings"

	"github.com/blaktron/agentry-cli/runnerimage"

	"github.com/spf13/cobra"

	"github.com/blaktron/agentry-cli/pkg/managed"
	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/gateway"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
	"github.com/blaktron/agentry-cli/pkg/runner/setup"
)

// setupOpts carries the setup command's flags.
type setupOpts struct {
	provider     string
	model        string
	apiKeyEnv    string
	apiKeySource string
	apiKeyKind   string
	baseURL      string
	window       int64
	copilotPlan  string
	oauthApp     bool
	connect      bool
	policyPath   string
	yes          bool
	skipImages   bool
}

// probeContextWindow asks a custom endpoint for its model's window; a seam,
// so tests do not reach the endpoints they name.
var probeContextWindow = setup.ProbeContextWindow

// newSetupCmd builds the setup command.
func newSetupCmd() *cobra.Command {
	var opts setupOpts
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Prepare this machine for QuickAgent runs (LLM provider + docker MCP gateway)",
		Long: "One-time (and re-runnable) machine setup for the QuickAgent runner:\n\n" +
			"  1. Configure your preferred LLM provider for agent runs into the operator\n" +
			"     policy — interactively on a terminal, or from --provider/--model/\n" +
			"     --api-key-env/--base-url with --yes. The key itself is never stored;\n" +
			"     only the env var NAME that will hold it. For a model server of your\n" +
			"     own (custom, or openai with --base-url) setup asks the server for the\n" +
			"     model's context window, or takes --context-window.\n" +
			"  2. Configure the docker-mcp-gateway plane right away: verify the docker\n" +
			"     engine, pull the pinned gateway and harness images, and build the local\n" +
			"     runner image from the embedded context.\n\n" +
			"Re-running updates the model block and re-verifies images; everything else\n" +
			"in the policy is preserved. Note: setup rewrites the policy file as\n" +
			"generated YAML, so hand-written comments in it are not kept.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSetup(cmd, opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.provider, "provider", "", "LLM provider: anthropic | openai | google | vultr (Vultr Serverless Inference, a key) | agentry (your Agentry credits, through the registry you are signed in to; no key) | openrouter | poe | huggingface (a key, or --connect your account) | copilot (your Copilot plan, Sign in with GitHub) | custom (or any docker-agent provider name)")
	f.StringVar(&opts.model, "model", "", "model id (default: the provider's table default)")
	f.StringVar(&opts.apiKeyEnv, "api-key-env", "", "env var NAME holding your api key (never the value)")
	f.StringVar(&opts.apiKeySource, "api-key-source", "", "where the key comes from when the variable is unset: env (the default) | keyring (the OS keychain entry provider:<provider>; an interactive setup offers to store it)")
	f.StringVar(&opts.apiKeyKind, "api-key-kind", "", "what pays for the model: api (an API key, the default) | subscription (a token from Anthropic's claude setup-token — Claude Code only; derived from the key when this setup stores it) | chatgpt-plan (provider openai: your ChatGPT plan, signed in with ChatGPT; interactive setup asks) | claude-signin (provider anthropic: Use your Claude subscription (runs Claude Code): Claude Code signs you in itself; interactive setup asks) | copilot-signin (provider copilot, its only one: Sign in with GitHub)")
	f.StringVar(&opts.baseURL, "base-url", "", "custom endpoint base URL (derives the egress-proxy allowlist)")
	f.Int64Var(&opts.window, "context-window", 0, "the model's context window in tokens, for a model the harness cannot look up (custom endpoints): a run compacts its conversation before it outgrows the window; for custom, setup asks the endpoint when this is unset")
	f.BoolVar(&opts.oauthApp, "oauth-app", false, "provider copilot: sign in through Agentry's OAuth App rather than its GitHub App (the fallback)")
	f.BoolVar(&opts.connect, "connect", false, "provider openrouter, poe or huggingface: "+setup.ConnectLabel+" (the vendor makes a key for Agentry in your browser, kept in the OS keychain) rather than a key you paste; interactive setup asks")
	f.StringVar(&opts.copilotPlan, "copilot-plan", "", "provider copilot: your Copilot plan, which names the Copilot API host runs reach: individual (Free, Pro, Pro+, Max; the default) | business | enterprise")
	f.StringVar(&opts.policyPath, "policy", "", "operator policy file (default ~/.agentry/runner/policy.yaml)")
	f.BoolVar(&opts.yes, "yes", false, "non-interactive: fill gaps from the provider table instead of asking")
	f.BoolVar(&opts.skipImages, "skip-images", false, "configure the policy only; skip the docker image pulls/build")
	return cmd
}

// setupOutput is the `setup --json` shape: the policy as configured — the
// model provider and the NAME of its key variable, never a value — and
// whether the images were prepared.
type setupOutput struct {
	PolicyPath string `json:"policyPath"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	// APIKeyEnv is the environment variable NAME the runner reads the key
	// from; the value is never printed.
	APIKeyEnv string `json:"apiKeyEnv"`
	// APIKeySource is "keyring" when the OS keychain is the fallback for
	// an unset variable; "" when the environment is the only source.
	APIKeySource string `json:"apiKeySource,omitempty"`
	// APIKeyKind is "subscription" for an Anthropic subscription
	// token; absent for an API key.
	APIKeyKind string `json:"apiKeyKind,omitempty"`
	BaseURL    string `json:"baseUrl,omitempty"`
	// ContextWindow is the model's context window in tokens where the
	// policy names one; absent for the harness's own lookup.
	ContextWindow int64 `json:"contextWindow,omitempty"`
	// Harness is the harness a run on this model uses when it names none:
	// the container harness the policy chooses, or the vendor's for a model
	// paid by a model sign-in.
	Harness string `json:"harness"`
	// Overseer is the saved model that is the Agentry harness's overseer,
	// absent for none: agentry harness overseer sets it.
	Overseer string `json:"overseer,omitempty"`
	// Images is "ready" when the gateway, harness and runner images were
	// pulled or built, "skipped" under --skip-images.
	Images string `json:"images"`
}

// runSetup executes both halves of setup.
func runSetup(cmd *cobra.Command, opts setupOpts) error {
	home, err := runnerHome()
	if err != nil {
		return err
	}
	policyPath := opts.policyPath
	if policyPath == "" {
		if policyPath, err = policy.DefaultPath(); err != nil {
			return err
		}
	}
	pol, _, err := policy.EnsureDefault(policyPath)
	if err != nil {
		return engine.Classify(engine.ExitPolicy, err)
	}

	// An organization's managed settings pre-fill the model step, or lock
	// it: a locked step is not asked, and a choice it forbids is refused.
	if pick := managed.Current().SetupModel(); pick.Provider != "" {
		switch {
		case opts.provider == "":
			opts.provider = pick.Provider
			if opts.model == "" {
				opts.model = pick.Model
			}
			_, _ = fmt.Fprintln(narration(cmd), pick.Line)
		case pick.Locked && (opts.provider != pick.Provider || (pick.Model != "" && opts.model != "" && opts.model != pick.Model)):
			return engine.Classify(engine.ExitPolicy, fmt.Errorf("the model step is locked: %s", pick.Line))
		}
	}

	interactive := !opts.yes && stdinIsTTY(cmd.InOrStdin())
	// One buffered reader for the questions and a ChatGPT sign-in's pasted
	// redirect: two would each keep what they read ahead of the other.
	in := bufio.NewReader(cmd.InOrStdin())
	prompter := setup.Prompter(&setup.TTYPrompter{In: in, Err: cmd.ErrOrStderr()})
	if err := setup.ConfigureModel(prompter, pol, setup.ModelOpts{
		Provider:      opts.provider,
		Model:         opts.model,
		APIKeyEnv:     opts.apiKeyEnv,
		APIKeySource:  opts.apiKeySource,
		APIKeyKind:    opts.apiKeyKind,
		BaseURL:       opts.baseURL,
		ContextWindow: opts.window,
		// Asked of a custom endpoint only.
		ProbeContextWindow: probeContextWindow,
		ChatGPT:            chatgptOffer(cmd, in, home),
		Claude:             claudeOffer(cmd, in, home),
		Copilot:            copilotOffer(cmd, home, opts.oauthApp, pol, !opts.skipImages),
		Connect:            connectOffer(cmd, in, home),
		ConnectAccount:     opts.connect,
		CopilotPlan:        opts.copilotPlan,
		// Read only when provider agentry may be chosen: the registry
		// signed in to, which that provider pays through.
		AgentryRegistry: agentryRegistryFor(opts.provider),
		Yes:             !interactive,
	}); err != nil {
		return engine.Classify(engine.ExitPolicy, err)
	}
	if r := managed.ModelRefusal(managed.RunModel{Provider: pol.Model.Provider, Model: pol.Model.Name, KeyKind: pol.Model.APIKeyKind,
		BaseURL: pol.Model.BaseURL, Adapter: adapter.DefaultFor(pol)}); r != "" {
		return engine.Classify(engine.ExitPolicy, fmt.Errorf("not saved: %s", r))
	}
	if err := policy.Save(policyPath, pol); err != nil {
		return engine.Classify(engine.ExitPolicy, err)
	}
	_, _ = fmt.Fprintf(narration(cmd), "policy written: %s\n", policyPath)
	// A schedule that runs signed out holds its own sealed copy of the
	// keys: a changed key or provider is sealed again now.
	resealSignedOut(cmd.ErrOrStderr())
	result := setupOutput{PolicyPath: policyPath, Provider: pol.Model.Provider, Model: pol.Model.Name,
		APIKeyEnv: pol.Model.APIKeyEnv, APIKeySource: pol.Model.APIKeySource, APIKeyKind: pol.Model.APIKeyKind, BaseURL: pol.Model.BaseURL, ContextWindow: pol.Model.ContextWindow, Harness: adapter.DefaultFor(pol), Images: "skipped"}
	if o := overseerOf(pol); o != nil {
		result.Overseer = o.Model
	}

	if opts.skipImages {
		if flags.jsonOut {
			return emitJSON(cmd.OutOrStdout(), result)
		}
		saySetupHarness(cmd.OutOrStdout(), pol)
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "setup complete (policy only; images skipped)")
		printNextSteps(cmd.ErrOrStderr(), setupNextSteps()...)
		return nil
	}
	docker := newDockerClient()
	imageCtx := homeImageDir(home)
	// The harness image prepared is the default adapter's for this model
	// setup, and no other: the container harness the policy chooses for a
	// key (docker-agent's image, or none for the runner's own harness,
	// which is a role of the runner image), the Codex image for a ChatGPT
	// plan, the Claude Code image (built here) for a Claude subscription,
	// the Copilot CLI image (built here) for a Copilot plan.
	runsOn := adapter.DefaultFor(pol)
	stages := newStageLog(cmd)
	if err := gateway.EnsureInstalled(cmd.Context(), docker, pol,
		pol.RunnerImageTag(runnerimage.ContentVersion()), imageCtx, stages, runsOn == adapter.DefaultName); err != nil {
		stages.Fail()
		return engine.Classify(engine.ExitGateway, err)
	}
	if runsOn != adapter.DefaultName {
		// Claude Code's and Codex's images are built from the vendor's
		// newest release first, the tested release the fallback.
		if _, ok := pol.Images.HarnessImageFor(runsOn); ok {
			if _, err := gateway.EnsureNewestHarnessImage(cmd.Context(), docker, pol, policy.NewestPathFor(policyPath), runsOn, stages, nil); err != nil {
				stages.Fail()
				return engine.Classify(engine.ExitGateway, err)
			}
		}
	}
	stages.Close()
	result.Images = "ready"
	if flags.jsonOut {
		return emitJSON(cmd.OutOrStdout(), result)
	}
	saySetupHarness(cmd.OutOrStdout(), pol)
	_, _ = fmt.Fprintln(cmd.OutOrStdout(),
		"setup complete — gateway, harness, and runner images ready; QuickAgents can run")
	printNextSteps(cmd.ErrOrStderr(), setupNextSteps()...)
	return nil
}

// saySetupHarness is the summary's harness line: the one runs on the model
// just configured use, and how the container harness is chosen.
func saySetupHarness(w io.Writer, pol *policy.Policy) {
	runsOn := adapter.DefaultFor(pol)
	if runsOn != pol.RunContainerHarness() {
		_, _ = fmt.Fprintf(w, "harness: %s (the model is paid by %s)\n", runsOn,
			policy.SignInSentence(policy.KeyKind(pol.Harness[adapter.DefaultName], pol.Model)))
		return
	}
	_, _ = fmt.Fprintf(w, "harness: %s (agentry harness use <%s> changes it)\n", runsOn, strings.Join(policy.ContainerHarnesses(), "|"))
	if o := overseerOf(pol); o != nil {
		_, _ = fmt.Fprintf(w, "overseer: %s (agentry harness overseer <saved-model>|off changes it)\n", o.Model)
	}
}

// agentryRegistryFor is the registry this computer is signed in to, for
// provider agentry (setup.ModelOpts.AgentryRegistry): "" when the provider
// named is another, or when there is no sign-in.
func agentryRegistryFor(provider string) string {
	if p := strings.ToLower(strings.TrimSpace(provider)); p != "" && p != policy.ProviderAgentry {
		return ""
	}
	reg := registryURL()
	if tok, err := credentialFor(reg); err != nil || tok == "" {
		return ""
	}
	return reg
}
