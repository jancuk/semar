package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/spf13/cobra"

	"github.com/jancuk/semar/internal/ciinit"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/scenario"
)

type ciInitFlags struct {
	provider  string
	suite     string
	env       string
	retries   int
	branch    string
	prComment bool
	force     bool
	dir       string
}

func newCICommand(o options) *cobra.Command {
	ciCmd := &cobra.Command{
		Use:   "ci",
		Short: "Generate CI workflows for running Semar in GitHub Actions or GitLab CI",
	}
	ciCmd.AddCommand(newCIInitCommand(o))
	return ciCmd
}

func newCIInitCommand(_ options) *cobra.Command {
	var f ciInitFlags
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Generate a GitHub Actions or GitLab CI workflow with PR/MR summary comments",
		Long:  "Detect the Git hosting provider (GitHub or GitLab), default branch, Go version, configured secret variable names, and @suite:smoke scenarios, then write a ready-to-run CI workflow with report artifacts and optional idempotent PR/MR summary comments.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var secretNames []string
			if cfg, err := config.Load(f.dir); err == nil {
				secretNames = secretEnvNamesIn(cfg, f.dir)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}

			hasSmoke := hasSmokeSuite(f.dir)
			res, err := ciinit.Generate(cmd.Context(), ciinit.Options{
				RepoDir:        f.dir,
				Provider:       f.provider,
				Suite:          f.suite,
				Env:            f.env,
				Retries:        f.retries,
				Branch:         f.branch,
				PRComment:      f.prComment,
				Force:          f.force,
				SecretEnvNames: secretNames,
				HasSmokeSuite:  hasSmoke,
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s (%s)\n  branch: %s\n", res.Config.RelPath, res.Config.Provider, res.Config.Branch)
			if res.Config.Suite != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "  suite: %s\n", res.Config.Suite)
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "  suite: all scenarios")
			}
			if len(res.Config.SecretEnvNames) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "  secrets: %v\n", res.Config.SecretEnvNames)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&f.provider, "provider", "", "CI provider: github or gitlab (auto-detected from git origin when omitted)")
	cmd.Flags().StringVar(&f.suite, "suite", "", "suite name for semar run --suite (defaults to smoke if @suite:smoke exists, otherwise --all)")
	cmd.Flags().StringVar(&f.env, "env", "", "environment name for semar run --env")
	cmd.Flags().IntVar(&f.retries, "retries", 1, "number of retries for flaky scenarios (0 to 5)")
	cmd.Flags().StringVar(&f.branch, "branch", "", "default branch for push/PR triggers (auto-detected from git or main)")
	cmd.Flags().BoolVar(&f.prComment, "pr-comment", true, "include an idempotent PR/MR summary comment step")
	cmd.Flags().BoolVar(&f.force, "force", false, "overwrite an existing workflow file")
	addDirFlag(cmd, &f.dir)
	return cmd
}

func hasSmokeSuite(repo string) bool {
	files, err := scenarioFiles(repo)
	if err != nil {
		return false
	}
	for _, paths := range files {
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			sc, err := scenario.Parse(data, p)
			if err != nil {
				continue
			}
			if slices.Contains(sc.Suites, "smoke") {
				return true
			}
		}
	}
	return false
}
