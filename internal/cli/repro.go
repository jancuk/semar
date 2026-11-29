package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/repro"
)

type reproFlags struct {
	scenario string
	out      string
	format   string
	force    bool
	dir      string
}

func newReproCommand(o options) *cobra.Command {
	var f reproFlags
	cmd := &cobra.Command{
		Use:   "repro [<run id|latest>]",
		Short: "Export a self-contained, redacted bug reproduction bundle for a run",
		Long: "Package a failing (or selected) scenario, its script, referenced screens and flows, run reports, and filtered redacted evidence into a self-contained zip archive or directory with a manifest and reproducible commands.\n" +
			"Secrets, .semar/store/redact.key, semar.local.yaml, browser profiles, and symbolic links are strictly excluded.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runArg := latestRun
			if len(args) == 1 {
				runArg = args[0]
			}
			var redCfg config.Redact
			var secretVals []string
			if cfg, err := config.Load(f.dir); err == nil {
				redCfg = cfg.Redact
				resolver := o.secrets()
				for _, name := range secretEnvNamesIn(cfg, f.dir) {
					if v, err := resolver.Resolve(cmd.Context(), "env:"+name); err == nil && v != "" {
						secretVals = append(secretVals, v)
					}
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			res, err := repro.Build(cmd.Context(), repro.Options{
				RepoDir:      f.dir,
				RunID:        runArg,
				ScenarioID:   f.scenario,
				OutPath:      f.out,
				Format:       f.format,
				Force:        f.force,
				Now:          o.Clock,
				RedactConfig: redCfg,
				Secrets:      func() []string { return secretVals },
			})
			if err != nil {
				return err
			}
			ids := make([]string, len(res.Scenarios))
			for i, s := range res.Scenarios {
				ids[i] = string(s)
			}
			note := "text redacted"
			if !res.Manifest.Redacted {
				note = "NOT redacted"
			} else if n := len(res.Manifest.Unscrubbed); n > 0 {
				note = fmt.Sprintf("text redacted, %d binary file(s) copied as is, see manifest.json", n)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Wrote repro bundle (%s): %s\n  run: %s\n  scenarios: %s\n  files: %d (%d bytes, %s)\n",
				res.Format, res.OutPath, res.RunID, strings.Join(ids, ", "), res.FileCount, res.TotalBytes, note)
			return nil
		},
	}
	cmd.Flags().StringVar(&f.scenario, "scenario", "", "export only this scenario ID from the run")
	cmd.Flags().StringVar(&f.out, "out", "", "output file or directory path; defaults to semar-repro-<run>.zip (or directory with --format dir)")
	cmd.Flags().StringVar(&f.format, "format", repro.FormatZip, "bundle format: zip or dir")
	cmd.Flags().BoolVar(&f.force, "force", false, "overwrite the output path if it already exists")
	addDirFlag(cmd, &f.dir)
	return cmd
}
