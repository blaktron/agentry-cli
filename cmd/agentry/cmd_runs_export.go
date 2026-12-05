package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/blaktron/agentry-cli/internal/pastruns"
	"github.com/blaktron/agentry-cli/internal/runreport"
	"github.com/blaktron/agentry-cli/pkg/runner/engine"
)

// The formats a run can be written out in.
const formatATIF = "atif"

// exportFile is where an export is written in the run's folder when no
// other place is named.
const exportFile = "receipts/trajectory.atif.json"

// runsExportOutput is the `runs export --json` shape.
type runsExportOutput struct {
	// Path is where the export was written.
	Path string `json:"path"`
	// Format is the format's name, SchemaVersion its version, and Steps how
	// many steps the trajectory has.
	Format        string `json:"format"`
	SchemaVersion string `json:"schemaVersion"`
	Steps         int    `json:"steps"`
	// NotInRecord is what the run's record does not hold, and so neither
	// does the export.
	NotInRecord []runreport.Unavailable `json:"notInRecord"`
}

func newRunsExportCmd() *cobra.Command {
	var dir, format, out string
	cmd := &cobra.Command{
		Use:   "export RUN",
		Short: "Write a finished run to a file in an open trajectory format",
		Long: "Write a finished run to a file in an open trajectory format, for a viewer or an\n" +
			"evaluation tool of your choosing. The format is ATIF, the Agent Trajectory\n" +
			"Interchange Format (version 1.8): the task, each model reply with its reasoning,\n" +
			"its tool calls and their results, what the runtime did between them, and each\n" +
			"request's tokens and cost with the run's totals.\n\n" +
			"RUN is the folder's path, the folder's name under the output directory\n" +
			"(./agentry-out, or --dir), or the run's id, whole or its first characters when\n" +
			"they name one run; agentry runs lists them. The export is written to\n" +
			exportFile + " in the run's folder unless --out names another file\n" +
			"(--out - writes it to standard output). It holds only what the run's folder\n" +
			"holds, which the run kept with every secret already masked. A run made with\n" +
			"--adapter agentry-harness is written out in full; a run of another harness as\n" +
			"far as its events go, and the command says what its record does not hold.\n" +
			"Nothing is sent anywhere: the command reads the run's folder and writes one\n" +
			"file. --json prints where it wrote, the format and what was not in the record.",
		Example: "  agentry runs export 3f9a1c2e\n  agentry runs export 3f9a1c2e --out ./trajectory.json\n  agentry runs export 3f9a1c2e --out - | jq '.final_metrics'",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if format != formatATIF {
				return engine.Classify(engine.ExitUsage, fmt.Errorf("%q is not a format runs export writes; the formats are: %s", cell(format), formatATIF))
			}
			if out == "-" && flags.jsonOut {
				return engine.Classify(engine.ExitUsage, errors.New("--json prints where the export was written, so it needs a file: leave out --out -, or name a file"))
			}
			run, err := runreport.Find(dir, args[0])
			if err != nil {
				return engine.Classify(engine.ExitUsage, shownError(err))
			}
			tr, gaps, err := runreport.LoadTrajectory(run.Dir)
			if err != nil {
				return engine.Classify(engine.ExitCLI, shownError(err))
			}
			doc, err := json.MarshalIndent(tr, "", "  ")
			if err != nil {
				return engine.Classify(engine.ExitCLI, err)
			}
			doc = append(doc, '\n')
			if gaps == nil {
				gaps = []runreport.Unavailable{}
			}

			if out == "-" {
				if _, err := cmd.OutOrStdout().Write(doc); err != nil {
					return err
				}
				writeGaps(narration(cmd), gaps)
				return nil
			}
			path, err := writeExport(run, out, doc)
			if err != nil {
				return engine.Classify(engine.ExitCLI, shownError(err))
			}
			// The path is said absolute, so it can be used from anywhere.
			if abs, err := filepath.Abs(path); err == nil {
				path = abs
			}
			if flags.jsonOut {
				return emitJSON(cmd.OutOrStdout(), runsExportOutput{Path: path, Format: formatATIF, SchemaVersion: tr.SchemaVersion, Steps: len(tr.Steps), NotInRecord: gaps})
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s (%s, %d steps)\n", cell(path), tr.SchemaVersion, len(tr.Steps))
			writeGaps(cmd.OutOrStdout(), gaps)
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", pastruns.DefaultDir, "the output directory to look the run up in")
	cmd.Flags().StringVar(&format, "format", formatATIF, "the format to write: atif")
	cmd.Flags().StringVar(&out, "out", "", "the file to write (default "+exportFile+" in the run's folder; - for standard output)")
	return cmd
}

// writeGaps says what the run's record did not hold.
func writeGaps(w io.Writer, gaps []runreport.Unavailable) {
	if len(gaps) == 0 {
		return
	}
	_, _ = fmt.Fprintln(w, "Not in the run's record, so not in the export:")
	for _, g := range gaps {
		_, _ = fmt.Fprintf(w, "  %s: %s\n", cell(g.What), cell(g.Why))
	}
}

// writeExport writes an export and returns the file's path: to out, or into
// the run's folder when out is empty. The folder may have come from someone
// else, so a file in it is opened inside it: a link that leads out of the
// folder is refused, never followed.
func writeExport(run pastruns.Run, out string, doc []byte) (string, error) {
	if out != "" {
		// A file the person named: its folder must be there already.
		if err := os.WriteFile(out, doc, 0o600); err != nil {
			return "", fmt.Errorf("write the export: %w", err)
		}
		return out, nil
	}
	path := filepath.Join(run.Dir, filepath.FromSlash(exportFile))
	root, err := os.OpenRoot(run.Dir)
	if err != nil {
		return "", fmt.Errorf("write the export: %w", err)
	}
	defer func() { _ = root.Close() }()
	if st, err := root.Lstat(exportFile); err == nil && !st.Mode().IsRegular() {
		return "", fmt.Errorf("write the export: %s is not a file of its own, so it is left as it is; name another file with --out", path)
	}
	if err := root.MkdirAll(filepath.Dir(filepath.FromSlash(exportFile)), 0o755); err != nil { // the run's receipts folder, world-readable like the receipts in it
		return "", fmt.Errorf("write the export: %w", err)
	}
	f, err := root.OpenFile(exportFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644) // beside the run's other receipts, which are world-readable
	if err != nil {
		return "", fmt.Errorf("write the export: %w", err)
	}
	if _, err := f.Write(doc); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("write the export: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("write the export: %w", err)
	}
	return path, nil
}
