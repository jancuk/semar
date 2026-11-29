package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/config"
)

func newAddCommand(o options) *cobra.Command {
	_ = o
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Add a service, environment, account, or host to .semar/semar.yaml",
	}
	cmd.AddCommand(
		newAddServiceCommand(),
		newAddEnvCommand(),
		newAddAccountCommand(),
		newAddHostCommand(),
	)
	return cmd
}

func newAddServiceCommand() *cobra.Command {
	var (
		dir, env, baseURL, webStart, authProfile string
		buildURL, buildCommit                    string
		androidPkg, androidAPK, androidReset     string
	)
	cmd := &cobra.Command{
		Use:   "service <name>",
		Short: "Add a backend, web, or Android service to an environment in .semar/semar.yaml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			spec := config.ServiceSpec{
				Name:        args[0],
				BaseURL:     baseURL,
				WebStart:    webStart,
				AuthProfile: authProfile,
			}
			if buildURL != "" || buildCommit != "" {
				if buildURL == "" {
					return errors.New("--build-commit requires --build-url")
				}
				spec.Build = &config.BuildProbe{Probe: "http", URL: buildURL, Commit: buildCommit}
			}
			if androidPkg != "" || androidAPK != "" || androidReset != "" {
				if androidPkg == "" {
					return errors.New("--android-package is required when --android-apk or --android-reset is set")
				}
				spec.Android = &config.ServiceAndroid{
					AppPackage: androidPkg,
					APK:        androidAPK,
					Reset:      androidReset,
				}
			}
			path, created, err := config.WriteService(dir, env, spec)
			if err != nil {
				return err
			}
			if created {
				fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s with service %s.\n", path, spec.Name)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "Added service %s to %s.\n", spec.Name, path)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&env, "env", "", "environment to add the service to (default: the only environment, or uat in a new file)")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "base URL of the service, such as https://api.uat.example.com")
	cmd.Flags().StringVar(&webStart, "web-start", "", "starting path for a web service, such as /dashboard")
	cmd.Flags().StringVar(&authProfile, "auth-profile", "", "auth profile name for fixture requests to this service")
	cmd.Flags().StringVar(&buildURL, "build-url", "", "HTTP build probe URL answering with the running commit")
	cmd.Flags().StringVar(&buildCommit, "build-commit", "", "JSONPath of the commit in the build probe response (default $.commit)")
	cmd.Flags().StringVar(&androidPkg, "android-package", "", "Android application ID, such as com.example.shop")
	cmd.Flags().StringVar(&androidAPK, "android-apk", "", "path to the Android APK to install before runs")
	cmd.Flags().StringVar(&androidReset, "android-reset", "", "reset mode before each scenario: restart, clear, or none")
	addDirFlag(cmd, &dir)
	return cmd
}

func newAddEnvCommand() *cobra.Command {
	var (
		dir, kind, effectsMode string
		hosts, methods         []string
	)
	cmd := &cobra.Command{
		Use:   "env <name>",
		Short: "Add an environment to .semar/semar.yaml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			spec := config.EnvSpec{
				Kind:        kind,
				Hosts:       hosts,
				Methods:     methods,
				EffectsMode: effectsMode,
			}
			path, created, err := config.WriteEnvironment(dir, args[0], spec)
			if err != nil {
				return err
			}
			if created {
				fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s with environment %s.\n", path, args[0])
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "Added environment %s to %s.\n", args[0], path)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&kind, "kind", config.KindTest, "kind of environment: test or production")
	cmd.Flags().StringArrayVar(&hosts, "host", nil, "allowed host for the environment; repeatable")
	cmd.Flags().StringArrayVar(&methods, "method", nil, "allowed HTTP method; repeatable")
	cmd.Flags().StringVar(&effectsMode, "effects", "", "effects mode: test_data or read_only (production requires read_only)")
	addDirFlag(cmd, &dir)
	return cmd
}

func newAddAccountCommand() *cobra.Command {
	var (
		dir, tokenEnv, authHeader, authValue string
		describe, webUser, webPasswordEnv    string
		noToken                              bool
	)
	cmd := &cobra.Command{
		Use:   "account <name>",
		Short: "Add an auth profile to .semar/semar.yaml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			spec := config.AccountSpec{
				Description: describe,
				Header:      authHeader,
				Value:       authValue,
				TokenEnv:    tokenEnv,
				NoToken:     noToken,
			}
			if webUser != "" || webPasswordEnv != "" {
				if webUser == "" || webPasswordEnv == "" {
					return errors.New("--web-user and --web-password-env must be given together")
				}
				spec.Web = &config.WebSignIn{User: webUser, Password: "env:" + webPasswordEnv}
			}
			path, _, err := config.WriteAccount(dir, args[0], spec)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Added account %s to %s.\n", args[0], path)
			return nil
		},
	}
	cmd.Flags().StringVar(&tokenEnv, "token-env", "", "environment variable holding the account token")
	cmd.Flags().StringVar(&authHeader, "auth-header", defaultAuthHeader, "HTTP header carrying the session token")
	cmd.Flags().StringVar(&authValue, "auth-value", defaultAuthValue, "header value template holding "+tokenPlaceholder)
	cmd.Flags().StringVar(&describe, "describe", "", "one-line description of what this account can do")
	cmd.Flags().StringVar(&webUser, "web-user", "", "username for web sign-in; requires --web-password-env")
	cmd.Flags().StringVar(&webPasswordEnv, "web-password-env", "", "environment variable holding the web password; requires --web-user")
	cmd.Flags().BoolVar(&noToken, "no-token", false, "create an account with no API token (e.g. browser-only login)")
	addDirFlag(cmd, &dir)
	return cmd
}

func newAddHostCommand() *cobra.Command {
	var dir, env string
	cmd := &cobra.Command{
		Use:   "host <host>...",
		Short: "Add one or more allowed hosts to an environment in .semar/semar.yaml",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(dir)
			if err != nil {
				return err
			}
			envName, _, err := cfg.Environment(env)
			if err != nil {
				return err
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				return err
			}
			defer root.Close()
			if err := atomicfile.CheckDirIn(root, ".semar"); err != nil {
				return err
			}
			rel := filepath.ToSlash(filepath.Join(".semar", "semar.yaml"))
			old, err := root.ReadFile(rel)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("%s does not exist", configFileName)
				}
				return err
			}
			updated, err := config.AddHosts(old, envName, args)
			if err != nil {
				return err
			}
			if bytes.Equal(updated, old) {
				fmt.Fprintf(cmd.OutOrStdout(), "All given hosts are already listed for %s in %s; nothing was written.\n", envName, configFileName)
				return nil
			}
			if err := atomicfile.WriteIn(root, rel, updated, atomicfile.FileMode); err != nil {
				return err
			}
			if _, err := config.Load(dir); err != nil {
				_ = atomicfile.WriteIn(root, rel, old, atomicfile.FileMode)
				return fmt.Errorf("the configuration is not valid, so it was put back: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Added %s to hosts of %s in %s.\n", strings.Join(args, ", "), envName, configFileName)
			return nil
		},
	}
	cmd.Flags().StringVar(&env, "env", "", "environment whose hosts list is updated")
	addDirFlag(cmd, &dir)
	return cmd
}
