package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/doctor"
	"github.com/jancuk/semar/internal/domain"
)

func newDoctorCommand(o options) *cobra.Command {
	var (
		dir, env     string
		fix, jsonOut bool
	)
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Audit this machine and repository for Semar readiness, and optionally fix missing prerequisites",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, _ := o.home()
			rep := doctor.Run(cmd.Context(), doctor.Options{
				Dir:        dir,
				Env:        env,
				Fix:        fix,
				Home:       home,
				LookupEnv:  o.LookupEnv,
				Keychain:   o.Keychain,
				HTTP:       o.HTTP,
				APKBaseURL: o.APKBaseURL,
				CheckProvider: func(ctx context.Context, cfg config.Config) *doctor.Check {
					return doctorCheckProvider(ctx, o, dir, cfg)
				},
				HasWebSteps: func(d string) bool {
					scs, _ := loadAllScenarios(d)
					for _, sc := range scs {
						if sc.Surface == domain.SurfaceWeb {
							return true
						}
					}
					return false
				},
				HasMobSteps: func(d string) bool {
					scs, _ := loadAllScenarios(d)
					for _, sc := range scs {
						if sc.Surface == domain.SurfaceAndroid {
							return true
						}
					}
					return false
				},
			})
			out := cmd.OutOrStdout()
			if jsonOut {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(rep); err != nil {
					return err
				}
			} else {
				for _, ch := range rep.Checks {
					fmt.Fprintf(out, "  %-7s  [%s] %s\n", ch.State, ch.Category, oneLine(terminalSafe(ch.Message)))
					if ch.Fix != "" && ch.State != doctor.StateOK && ch.State != doctor.StateFixed {
						fmt.Fprintf(out, "           fix: %s\n", oneLine(terminalSafe(ch.Fix)))
					}
				}
				fmt.Fprintln(out)
				if rep.Missing > 0 {
					fmt.Fprintf(out, "%d missing.\n", rep.Missing)
				} else {
					fmt.Fprintln(out, "All checks passed.")
				}
			}
			if rep.Missing > 0 {
				return exitError{ExitUndecided}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&fix, "fix", false, "download missing UiAutomator2 server APKs (SHA-256 verified) and ensure .semar/.gitignore")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "print the audit report as JSON")
	cmd.Flags().StringVar(&env, "env", "", "audit only the named environment")
	addDirFlag(cmd, &dir)
	return cmd
}

func doctorCheckProvider(ctx context.Context, o options, dir string, cfg config.Config) *doctor.Check {
	src, err := loadSources(o, dir, cfg)
	if err != nil {
		return &doctor.Check{Category: "provider", State: doctor.StateMissing, Message: fmt.Sprintf("providers file cannot be read: %v", err)}
	}
	pc, _, err := src.choose("")
	if err != nil {
		return &doctor.Check{Category: "provider", State: doctor.StateMissing, Message: fmt.Sprintf("no model provider can plan: %v", err), Fix: "Configure a provider with semar providers"}
	}
	o.drop.set(append(secretEnvNamesIn(cfg, dir), keyEnvNames(src.file)...))
	inst, err := o.Providers(dir).New(pc)
	if err != nil {
		return &doctor.Check{Category: "provider", State: doctor.StateMissing, Message: fmt.Sprintf("provider %s cannot plan: %v", pc.ID, err)}
	}
	if h := inst.Health(ctx); !h.Installed {
		return &doctor.Check{Category: "provider", State: doctor.StateMissing, Message: fmt.Sprintf("provider %s cannot plan: %s", inst.ID(), h.Detail)}
	}
	return &doctor.Check{Category: "provider", State: doctor.StateOK, Message: fmt.Sprintf("provider %s is ready", inst.ID())}
}
