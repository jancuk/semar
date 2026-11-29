package cli

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jancuk/semar/internal/mcpinstall"
)

type mcpInstallFlags struct {
	dir       string
	client    string
	scope     string
	surfaces  string
	env       string
	bin       string
	rules     bool
	dryRun    bool
	uninstall bool
}

func newMCPInstallCommand(o options) *cobra.Command {
	var f mcpInstallFlags
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install or remove Semar's MCP server config for supported IDEs and AI CLIs",
		Long: "Detect installed IDEs and AI CLIs (cursor, vscode, claude, codex, windsurf, gemini, zed, jetbrains) and safely merge or remove Semar's MCP server entry without clobbering existing settings or leaking secrets.\n" +
			"With --dry-run, print the planned file paths and merged configs without writing anything. With --rules, also write standalone Semar agent rule files.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMCPInstall(cmd, o, f)
		},
	}
	addDirFlag(cmd, &f.dir)
	cmd.Flags().StringVar(&f.client, "client", "auto", "target client: auto, all, or comma-separated IDs from "+strings.Join(mcpinstall.ClientIDs(), ", "))
	cmd.Flags().StringVar(&f.scope, "scope", string(mcpinstall.ScopeUser), "config scope: user or project")
	cmd.Flags().StringVar(&f.surfaces, "surfaces", "", "tool groups to expose (mobile, web, api, journey, workflow); default auto-selects from the repo")
	cmd.Flags().StringVar(&f.env, "env", "", "environment name to pass to semar mcp --env")
	cmd.Flags().StringVar(&f.bin, "bin", "", "path to the semar binary to record in client configs (default: current executable)")
	cmd.Flags().BoolVar(&f.rules, "rules", false, "write standalone Semar agent rule files for the targeted clients")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "print planned config paths and snippets without writing any files")
	cmd.Flags().BoolVar(&f.uninstall, "uninstall", false, "remove Semar's MCP server entry from targeted client configs")
	return cmd
}

func runMCPInstall(cmd *cobra.Command, o options, f mcpInstallFlags) error {
	scope := mcpinstall.Scope(strings.ToLower(strings.TrimSpace(f.scope)))
	if scope != mcpinstall.ScopeUser && scope != mcpinstall.ScopeProject {
		return fmt.Errorf("--scope %q is not valid: choose user or project", f.scope)
	}

	detectOpts := mcpinstall.DetectOptions{
		LookupEnv: o.LookupEnv,
	}
	if home, ok := o.LookupEnv("HOME"); ok && home != "" {
		detectOpts.HomeDir = home
	}

	clients, err := resolveInstallClients(f.client, scope, detectOpts)
	if err != nil {
		return err
	}

	var surfaces []string
	if strings.TrimSpace(f.surfaces) != "" {
		surfaces, err = mcpinstall.ParseSurfaces(f.surfaces)
		if err != nil {
			return fmt.Errorf("--surfaces: %w", err)
		}
	}

	plan, err := mcpinstall.Install(cmd.Context(), mcpinstall.InstallOptions{
		Dir:       f.dir,
		Scope:     scope,
		Clients:   clients,
		Surfaces:  surfaces,
		Env:       f.env,
		BinPath:   f.bin,
		Rules:     f.rules,
		DryRun:    f.dryRun,
		Uninstall: f.uninstall,
		Detect:    detectOpts,
		LookupEnv: o.LookupEnv,
	})
	if err != nil {
		return err
	}

	printMCPInstallPlan(cmd.OutOrStdout(), plan, f.dryRun, f.uninstall)
	return nil
}

func resolveInstallClients(raw string, scope mcpinstall.Scope, detectOpts mcpinstall.DetectOptions) ([]mcpinstall.Client, error) {
	val := strings.ToLower(strings.TrimSpace(raw))
	if val == "" || val == "auto" {
		found, err := mcpinstall.DetectClients(detectOpts)
		if err != nil {
			return nil, err
		}
		if scope == mcpinstall.ScopeProject {
			found = slices.DeleteFunc(found, func(c mcpinstall.Client) bool { return c.UserOnly })
		}
		if len(found) == 0 {
			return nil, fmt.Errorf("no supported IDE or AI CLI was detected; pass --client <id> from %s", strings.Join(mcpinstall.ClientIDs(), ", "))
		}
		return found, nil
	}
	if val == "all" {
		all := mcpinstall.AllClients()
		if scope == mcpinstall.ScopeProject {
			all = slices.DeleteFunc(all, func(c mcpinstall.Client) bool { return c.UserOnly })
		}
		return all, nil
	}
	var out []mcpinstall.Client
	seen := map[string]bool{}
	for _, part := range strings.Split(val, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		c, ok := mcpinstall.ClientByID(id)
		if !ok {
			return nil, fmt.Errorf("unknown client %q; choose auto, all, or from %s", id, strings.Join(mcpinstall.ClientIDs(), ", "))
		}
		if !seen[c.ID] {
			seen[c.ID] = true
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("--client is empty")
	}
	return out, nil
}

func printMCPInstallPlan(w io.Writer, plan mcpinstall.PlanResult, dryRun, uninstall bool) {
	for _, r := range plan.Results {
		if len(r.Surfaces) > 0 {
			fmt.Fprintf(w, "%-14s %-24s %s (%s, %d tools)\n", r.Action, r.Client.Name, r.Path, strings.Join(r.Surfaces, ","), r.Tools)
		} else {
			fmt.Fprintf(w, "%-14s %-24s %s\n", r.Action, r.Client.Name, r.Path)
		}
		for _, warn := range r.Warnings {
			fmt.Fprintf(w, "  warning: %s\n", warn)
		}
		if r.RuleFile != "" {
			verb := "wrote rules"
			switch {
			case uninstall && dryRun:
				verb = "would remove rules"
			case uninstall:
				verb = "removed rules"
			case dryRun:
				verb = "would write rules"
			}
			fmt.Fprintf(w, "  %s: %s\n", verb, r.RuleFile)
			if r.RuleNote != "" {
				fmt.Fprintf(w, "  note: %s\n", r.RuleNote)
			}
		}
		if dryRun && r.Rendered != "" {
			fmt.Fprintf(w, "--- %s ---\n%s", r.Path, r.Rendered)
			if !strings.HasSuffix(r.Rendered, "\n") {
				fmt.Fprintln(w)
			}
		}
	}
}
