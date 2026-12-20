package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/blaktron/agentry-cli/pkg/runner/adapter"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/runner/policy"
)

func newHarnessCmd() *cobra.Command {
	var policyPath string
	cmd := &cobra.Command{
		Use:   "harness",
		Short: "Show or choose the container harness runs use: docker-agent or agentry-harness",
		Long: "The harness is the program that drives the model through a run: it sends the conversation,\n" +
			"makes the tool calls the model asks for and reports what happened. Agentry has two that run in\n" +
			"a container beside the run's tools: docker-agent (Docker Agent, the default) and agentry-harness\n" +
			"(the harness built into the runner). Both run the same QuickAgents under the same policy, and\n" +
			"the receipt names the one that ran.\n\n" +
			"This setting is the policy's containerHarness. A run, a session and a persistent agent follow\n" +
			"it when the model is paid by a key, a connected account or your Agentry credits. A model paid\n" +
			"by a model sign-in (a ChatGPT, Claude or Copilot plan) runs on its vendor's harness whatever\n" +
			"this says, and --adapter still names the harness for one run. A persistent agent moved from\n" +
			"one harness to the other starts its next segment from its memory and the last exchange.\n\n" +
			"The policy file holds the choice only while it is not the default. An Agentry CLI or Agentry\n" +
			"Desktop released before this setting existed refuses a policy that holds it, so update those\n" +
			"on this computer before choosing agentry-harness; use docker-agent takes the key out again.\n\n" +
			"With no subcommand, shows the harness chosen.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pol, path, err := modelsPolicy(policyPath)
			if err != nil {
				return err
			}
			return sayHarness(cmd, pol, path, "")
		},
	}
	cmd.Flags().StringVar(&policyPath, "policy", "", "operator policy file (default ~/.agentry/runner/policy.yaml)")
	cmd.AddCommand(newHarnessUseCmd())
	cmd.AddCommand(newHarnessOverseerCmd())
	return cmd
}

func newHarnessUseCmd() *cobra.Command {
	var policyPath string
	cmd := &cobra.Command{
		Use:   "use <" + strings.Join(policy.ContainerHarnesses(), "|") + ">",
		Short: "Choose the container harness runs use from now on",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.ToLower(strings.TrimSpace(args[0]))
			if err := policy.CheckContainerHarness(name); err != nil || name == "" {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("%q is not a container harness: choose %s", args[0], strings.Join(policy.ContainerHarnesses(), " or ")))
			}
			pol, path, err := modelsPolicy(policyPath)
			if err != nil {
				return err
			}
			was := pol.RunContainerHarness()
			// The default is written as no key at all, so a policy that
			// never chose stays as it was.
			pol.ContainerHarness = name
			if name == policy.DockerAgentAdapter {
				pol.ContainerHarness = ""
			}
			if err := policy.Save(path, pol); err != nil {
				return engine.Classify(engine.ExitPolicy, err)
			}
			return sayHarness(cmd, pol, path, was)
		},
	}
	cmd.Flags().StringVar(&policyPath, "policy", "", "operator policy file (default ~/.agentry/runner/policy.yaml)")
	return cmd
}

// harnessOut is `agentry harness --json`: the container harness chosen, the
// two it is chosen from, and the harness a run on the default model takes.
type harnessOut struct {
	// Harness is the container harness the policy chooses.
	Harness string `json:"harness"`
	// Default is whether that is the one a policy that never chose has.
	Default bool `json:"default"`
	// Choices are the harnesses `agentry harness use` takes.
	Choices []string `json:"choices"`
	// RunsOn is the harness a run on the default model uses when it names
	// none: Harness, or the vendor's for a model paid by a model sign-in.
	RunsOn     string `json:"runsOn"`
	PolicyPath string `json:"policyPath"`
	// Previous is the harness chosen before a use that changed it.
	Previous string `json:"previous,omitempty"`
	// Overseer is the overseer of the Agentry harness, omitted when there
	// is none.
	Overseer *overseerOut `json:"overseer,omitempty"`
}

// overseerOut is the overseer the policy names: the saved model, and which
// occasions are on.
type overseerOut struct {
	// Model is the saved model's name and ID its id.
	Model string `json:"model"`
	ID    string `json:"id"`
	// Summaries, LoopMessages and Endings say whether the overseer writes
	// the run's summaries, words the loop ladder's messages and reads a
	// turn's end against the task; CheckEvery is the run's calls between
	// its checks, 0 for none.
	Summaries    bool `json:"summaries"`
	LoopMessages bool `json:"loopMessages"`
	Endings      bool `json:"endings"`
	CheckEvery   int  `json:"checkEvery"`
	// Active says whether the harness the policy chooses uses it: only
	// agentry-harness does.
	Active bool `json:"active"`
	// Previous is the overseer before a change, empty for none.
	Previous string `json:"previous,omitempty"`
}

// overseerOf is the overseer pol names, nil for none.
func overseerOf(pol *policy.Policy) *overseerOut {
	sm, ok := pol.OverseerSaved()
	if !ok {
		return nil
	}
	o := pol.OverseerBlock
	return &overseerOut{Model: sm.Name, ID: sm.ID, Summaries: o.SummaryOn(), LoopMessages: o.RungsOn(), Endings: o.EndingOn(),
		CheckEvery: o.Every(), Active: pol.RunContainerHarness() == policy.AgentryHarnessAdapter}
}

func newHarnessOverseerCmd() *cobra.Command {
	var policyPath string
	cmd := &cobra.Command{
		Use:   "overseer [<saved-model>|off]",
		Short: "Show, choose or turn off the overseer of the Agentry harness",
		Long: "The overseer is a second model, one of your saved models, that reads the whole run as a view of\n" +
			"its own and helps the run's model: it writes the summary that replaces a long conversation, words\n" +
			"the message for a run going round in circles, reads a turn's end against the task, and checks the\n" +
			"run every few calls, advising the run's model when it is stalled. It never ends a run, answers a\n" +
			"permission or writes to you. Its requests and cost are part of the run's, and the receipt counts\n" +
			"each. It is part of the Agentry harness (agentry harness use agentry-harness) and is off until\n" +
			"you choose a model.\n\n" +
			"The overseer's model needs a context window as large as your default model's and a provider the\n" +
			"Agentry harness reaches. It is a setting of the policy's overseer block, which a client released\n" +
			"before this setting existed refuses: update the CLI and Desktop on this computer first, or turn\n" +
			"it off again with agentry harness overseer off. --overseer on agentry run uses one model for\n" +
			"one run. With no argument, shows the overseer chosen.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pol, path, err := modelsPolicy(policyPath)
			if err != nil {
				return err
			}
			was := overseerOf(pol)
			if len(args) == 1 {
				next, err := pol.WithOverseer(args[0])
				if err != nil {
					return engine.Classify(engine.ExitUsage, err)
				}
				if next.OverseerBlock != nil {
					if next.RunContainerHarness() != policy.AgentryHarnessAdapter {
						return engine.Classify(engine.ExitUsage, fmt.Errorf("the overseer is part of the Agentry harness, and %s is the harness chosen: choose it first with agentry harness use %s", next.RunContainerHarness(), policy.AgentryHarnessAdapter))
					}
					if err := adapter.CheckOverseer(next); err != nil {
						return engine.Classify(engine.ExitPolicy, err)
					}
				}
				if err := policy.Save(path, next); err != nil {
					return engine.Classify(engine.ExitPolicy, err)
				}
				pol = next
			}
			return sayOverseer(cmd, pol, path, was, len(args) == 1)
		},
	}
	cmd.Flags().StringVar(&policyPath, "policy", "", "operator policy file (default ~/.agentry/runner/policy.yaml)")
	return cmd
}

// sayOverseer prints the overseer pol names; changed says the command set it,
// and was is what it was.
func sayOverseer(cmd *cobra.Command, pol *policy.Policy, path string, was *overseerOut, changed bool) error {
	now := overseerOf(pol)
	if flags.jsonOut {
		out := struct {
			Overseer   *overseerOut `json:"overseer"`
			PolicyPath string       `json:"policyPath"`
			Previous   *overseerOut `json:"previous,omitempty"`
		}{now, path, nil}
		if changed && (was != nil) && (now == nil || was.ID != now.ID) {
			out.Previous = was
		}
		return emitJSON(cmd.OutOrStdout(), out)
	}
	w := cmd.OutOrStdout()
	if now == nil {
		_, _ = fmt.Fprintln(w, "overseer: off")
		if changed && was != nil {
			_, _ = fmt.Fprintf(w, "(was %s)\n", was.Model)
		}
		return nil
	}
	_, _ = fmt.Fprintf(w, "overseer: %s, for %s\n", now.Model, pol.OverseerBlock.Occasions())
	if !now.Active {
		_, _ = fmt.Fprintf(w, "it is used only by the Agentry harness; %s is the harness chosen\n", pol.RunContainerHarness())
	}
	if changed {
		_, _ = fmt.Fprintln(narration(cmd), "runs and sessions use it from their next start; a run or session under way finishes without it")
		_, _ = fmt.Fprintln(narration(cmd), "note: an Agentry CLI or Agentry Desktop released before this setting existed refuses a policy that holds it; update them on this computer, or turn it off with agentry harness overseer off")
	}
	return nil
}

// harnessLabel is a container harness as a sentence names it.
func harnessLabel(name string) string {
	switch name {
	case policy.DockerAgentAdapter:
		return "docker-agent (Docker Agent)"
	case policy.AgentryHarnessAdapter:
		return "agentry-harness (the harness built into the runner)"
	}
	return name
}

// sayHarness prints the harness pol chooses; was is the one chosen before
// a change, empty for a plain show.
func sayHarness(cmd *cobra.Command, pol *policy.Policy, path, was string) error {
	name := pol.RunContainerHarness()
	runsOn := adapter.DefaultFor(pol)
	out := harnessOut{Harness: name, Default: name == policy.DockerAgentAdapter, Choices: policy.ContainerHarnesses(), RunsOn: runsOn, PolicyPath: path, Overseer: overseerOf(pol)}
	if was != "" && was != name {
		out.Previous = was
	}
	if flags.jsonOut {
		return emitJSON(cmd.OutOrStdout(), out)
	}
	w := cmd.OutOrStdout()
	suffix := ""
	if out.Default {
		suffix = ", the default"
	}
	switch was {
	case "":
		_, _ = fmt.Fprintf(w, "harness: %s%s\n", harnessLabel(name), suffix)
	case name:
		_, _ = fmt.Fprintf(w, "harness: %s%s (unchanged)\n", harnessLabel(name), suffix)
	default:
		_, _ = fmt.Fprintf(w, "harness: %s%s (was %s)\n", harnessLabel(name), suffix, was)
	}
	if o := out.Overseer; o != nil {
		_, _ = fmt.Fprintf(w, "overseer: %s, for %s\n", o.Model, pol.OverseerBlock.Occasions())
	}
	if runsOn != name {
		_, _ = fmt.Fprintf(w, "the default model is paid by %s: runs on it use %s whatever this says\n",
			policy.SignInSentence(policy.KeyKind(pol.Harness[adapter.DefaultName], pol.Model)), runsOn)
	}
	if was != "" && was != name {
		_, _ = fmt.Fprintln(narration(cmd), "runs and sessions use it from their next start, and a persistent agent from its next turn; a run or session under way finishes on the harness it started on")
		if !out.Default {
			// The policy's keys are a closed set: a reader that predates
			// this one refuses the file while it holds the choice.
			_, _ = fmt.Fprintln(narration(cmd), "note: an Agentry CLI or Agentry Desktop released before this setting existed refuses a policy that holds this choice; update them on this computer, or go back with agentry harness use "+policy.DockerAgentAdapter)
		}
	}
	return nil
}
