package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/blaktron/agentry-cli/internal/pastruns"
	"github.com/blaktron/agentry-cli/internal/runreport"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
	"github.com/blaktron/agentry-cli/pkg/termtext"
)

// `agentry runs` lists the runs made from here, from their output folders;
// `agentry runs show` says what one of them did; `agentry runs export`
// writes one out in an open trajectory format; `agentry open` opens one's
// folder in the system's file manager. All of them read the folders as they
// are. Only `runs show --transcript` and `runs export` write into one: the
// transcript or the export they are asked for.

// runsOutput is the `runs --json` shape.
type runsOutput struct {
	// Dir is the output directory the runs were read from.
	Dir  string         `json:"dir"`
	Runs []pastruns.Run `json:"runs"`
}

func newRunsCmd() *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "runs",
		Short: "List the runs made from here, newest first",
		Long: "List the runs whose output folders are under the output directory (./agentry-out,\n" +
			"where agentry run writes unless --out names another folder; --dir reads another).\n" +
			"Each line is when the run started, its outcome (ok, or the exit class of a\n" +
			"failure), how long it took, the QuickAgent and its folder. --json prints the\n" +
			"runs as data, each with its class's meaning and retry hint. Nothing is changed.\n" +
			"agentry runs show RUN says what one run did; agentry runs export RUN writes it\n" +
			"out for a trace viewer or an evaluation tool; agentry open RUN opens its folder;\n" +
			"agentry deliver RUN-FOLDER copies its files.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			runs, err := pastruns.List(dir)
			if err != nil {
				return engine.Classify(engine.ExitCLI, err)
			}
			if flags.jsonOut {
				if runs == nil {
					runs = []pastruns.Run{}
				}
				return emitJSON(cmd.OutOrStdout(), runsOutput{Dir: dir, Runs: runs})
			}
			if len(runs) == 0 {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "no runs under %s\n", dir)
				return nil
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "STARTED\tOUTCOME\tTOOK\tQUICKAGENT\tFOLDER")
			for _, r := range runs {
				// The ref and the folder name are read from a folder on disk, so
				// each is made safe for the terminal, and for the table's columns.
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Started.Local().Format("2006-01-02 15:04"), r.Outcome(), took(r), cell(r.Ref), cell(r.Dir))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&dir, "dir", pastruns.DefaultDir, "the output directory to read the runs from")
	cmd.AddCommand(newRunsShowCmd(), newRunsExportCmd())
	return cmd
}

func newRunsShowCmd() *cobra.Command {
	var (
		dir        string
		transcript bool
	)
	cmd := &cobra.Command{
		Use:   "show RUN",
		Short: "Say what a finished run did: its requests, tools, repeats, summaries and ending",
		Long: "Read a finished run from its output folder and print what it did: each model\n" +
			"request in order with its times and tokens; the tools called, how often, for how\n" +
			"long and how many calls failed; the calls made again with the same arguments, and\n" +
			"whether their results differed; the replies that carried no reasoning; how large\n" +
			"the conversation grew, what was added to it and the share of the input read from\n" +
			"the provider's cache; each summary that replaced the conversation and what set it\n" +
			"off; each notice of the runtime; and how the run ended. --json prints the same\n" +
			"as one document.\n\n" +
			"RUN is the folder's path, the folder's name under the output directory\n" +
			"(./agentry-out, or --dir), or the run's id, whole or its first characters when\n" +
			"they name one run; agentry runs lists them. The run is read from the events its\n" +
			"harness wrote, which the run kept with every secret already masked. A run made\n" +
			"with --adapter agentry-harness is shown in full. A run of another harness is\n" +
			"shown as far as its events go, and the report ends with what it could not read.\n" +
			"A run that is still working has no result yet and is not shown.\n\n" +
			"--transcript also writes the run's conversation for reading to\n" +
			"receipts/transcript.md in the run's folder, in the form a session's transcript\n" +
			"has, and prints where. A session already has one, which is left as it is.\n" +
			"Without --transcript nothing is changed.",
		Example: "  agentry runs show 3f9a1c2e\n  agentry runs show ./agentry-out/acme-weekly-3f9a1c2e --json\n  agentry runs show 3f9a1c2e --transcript",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			run, err := runreport.Find(dir, args[0])
			if err != nil {
				return engine.Classify(engine.ExitUsage, shownError(err))
			}
			report, err := runreport.Load(run.Dir)
			if err != nil {
				return engine.Classify(engine.ExitCLI, shownError(err))
			}
			var wrote string
			if transcript {
				if wrote, err = writeTranscript(report); err != nil {
					return engine.Classify(engine.ExitCLI, shownError(err))
				}
			}
			if flags.jsonOut {
				return emitJSON(cmd.OutOrStdout(), runsShowOutput{Report: report, Transcript: wrote})
			}
			if err := report.Text(cmd.OutOrStdout()); err != nil {
				return err
			}
			if wrote != "" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nTranscript: %s\n", cell(wrote))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", pastruns.DefaultDir, "the output directory to look the run up in")
	cmd.Flags().BoolVar(&transcript, "transcript", false, "also write the run's conversation to receipts/transcript.md in its folder")
	return cmd
}

// runsShowOutput is the `runs show --json` shape: the report, and where the
// transcript is when --transcript asked for it.
type runsShowOutput struct {
	*runreport.Report
	Transcript string `json:"transcript,omitempty"`
}

// writeTranscript writes a run's transcript into its folder and returns the
// file's path. A session wrote its own as it ended, which is the fuller of
// the two and is left as it is. The folder may have come from someone else,
// so the file is opened inside it: a link that leads out of the folder is
// refused, never followed.
func writeTranscript(r *runreport.Report) (string, error) {
	path := filepath.Join(r.Run.Dir, filepath.FromSlash(runreport.TranscriptFile))
	root, err := os.OpenRoot(r.Run.Dir)
	if err != nil {
		return "", fmt.Errorf("write the transcript: %w", err)
	}
	defer func() { _ = root.Close() }()
	switch st, err := root.Lstat(runreport.TranscriptFile); {
	case err == nil && !st.Mode().IsRegular():
		return "", fmt.Errorf("write the transcript: %s is not a file of its own, so it is left as it is", path)
	case err == nil && r.HasOwnTranscript():
		return path, nil
	}
	f, err := root.OpenFile(runreport.TranscriptFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644) // beside the run's other receipts, which are world-readable
	if err != nil {
		return "", fmt.Errorf("write the transcript: %w", err)
	}
	if _, err := f.WriteString(r.Transcript()); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("write the transcript: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("write the transcript: %w", err)
	}
	return path, nil
}

// shownError is an error that names a run folder, worded for the terminal:
// a folder's name is read from disk, and may carry anything.
func shownError(err error) error {
	return errors.New(cell(err.Error()))
}

// cell is a value read from disk as one table cell: safe for the terminal,
// with no tab or line break of its own.
func cell(s string) string {
	return strings.NewReplacer("\t", " ", "\n", " ").Replace(termtext.Safe(s))
}

// took is a run's duration for the listing: the measured one, else the span
// of its timestamps, else nothing.
func took(r pastruns.Run) string {
	if r.WallMS > 0 {
		return humanDuration(time.Duration(r.WallMS) * time.Millisecond)
	}
	if d := r.Ended.Sub(r.Started); d > 0 {
		return humanDuration(d)
	}
	return "-"
}

// openFolder hands a folder to the system's file manager; tests replace it.
var openFolder = func(path string) error { return systemOpen(path, "explorer") }

func newOpenCmd() *cobra.Command {
	var (
		dir       string
		printOnly bool
	)
	cmd := &cobra.Command{
		Use:   "open RUN",
		Short: "Open a run's output folder",
		Long: "Open a run's output folder in the system's file manager. RUN is the folder's\n" +
			"path, the folder's name under the output directory (./agentry-out, or --dir),\n" +
			"or the run's id, whole or its first characters when they name one run. The\n" +
			"folder's path is printed; --print prints it and opens nothing, for a script\n" +
			"or a terminal with no desktop. agentry runs lists the runs.",
		Example: "  agentry open 3f9a1c2e\n  agentry open ./agentry-out/acme-weekly-3f9a1c2e\n  cd \"$(agentry open --print 3f9a1c2e)\"",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := pastruns.Find(dir, args[0])
			if err != nil {
				return engine.Classify(engine.ExitUsage, err)
			}
			// The path is printed absolute, so a shell can cd to it from
			// anywhere.
			path, err := filepath.Abs(r.Dir)
			if err != nil {
				path = r.Dir
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), path)
			if printOnly {
				return nil
			}
			if err := openFolder(path); err != nil {
				if errors.Is(err, exec.ErrNotFound) {
					return engine.Classify(engine.ExitCLI, fmt.Errorf("this system has no program to open a folder with; the path is printed above, and --print prints it alone"))
				}
				return engine.Classify(engine.ExitCLI, fmt.Errorf("open %s: %w", path, err))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", pastruns.DefaultDir, "the output directory to look the run up in")
	cmd.Flags().BoolVar(&printOnly, "print", false, "print the folder's path and open nothing")
	return cmd
}
