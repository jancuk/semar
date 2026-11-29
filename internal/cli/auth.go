package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/flow"
	"github.com/jancuk/semar/internal/keychain"
	"github.com/jancuk/semar/internal/secret"
)

const (
	authIndexFile  = "auth-index.json"
	maxSecretBytes = 64 << 10
)

type authIndex struct {
	Entries map[string]authIndexEntry `json:"entries"`
}

type authIndexEntry struct {
	UpdatedAt string `json:"updatedAt"`
}

func newAuthCommand(o options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Store, list, and remove secret values in the operating system keychain",
	}
	cmd.AddCommand(
		newAuthSetCommand(o),
		newAuthListCommand(o),
		newAuthRmCommand(o),
	)
	return cmd
}

func validateSecretEnvName(name string) error {
	if !envVarPattern.MatchString(name) {
		return errors.New("invalid environment variable name (use letters, digits, and underscores, starting with a letter or underscore; pass the variable name, not the secret value)")
	}
	if len(name) > secret.MaxEnvNameLen {
		return fmt.Errorf("environment variable name is too long: at most %d characters", secret.MaxEnvNameLen)
	}
	if err := keychain.CheckName(secret.KeychainKey(name)); err != nil {
		return errors.New("invalid environment variable name for OS keychain storage")
	}
	return nil
}

func readBoundedLine(ctx context.Context, in io.Reader) (string, error) {
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		r := bufio.NewReader(io.LimitReader(in, maxSecretBytes+1))
		line, err := r.ReadString('\n')
		ch <- result{line: line, err: err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.err != nil && !errors.Is(res.err, io.EOF) {
			return "", res.err
		}
		val := strings.TrimRight(res.line, "\r\n")
		if len(val) > maxSecretBytes {
			return "", fmt.Errorf("secret exceeds maximum size of %d bytes", maxSecretBytes)
		}
		return val, nil
	}
}

func newAuthSetCommand(o options) *cobra.Command {
	var fromStdin bool
	cmd := &cobra.Command{
		Use:   "set <ENV_NAME>",
		Short: "Store a secret value in the OS keychain for an environment variable name",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := validateSecretEnvName(name); err != nil {
				return err
			}
			var val string
			var err error
			if fromStdin {
				raw, rerr := io.ReadAll(io.LimitReader(o.Stdin, maxSecretBytes+1))
				if rerr != nil {
					return fmt.Errorf("read secret from stdin: %w", rerr)
				}
				if len(raw) > maxSecretBytes {
					return fmt.Errorf("secret exceeds maximum size of %d bytes", maxSecretBytes)
				}
				val = strings.TrimRight(string(raw), "\r\n")
			} else {
				if !o.Terminal() {
					return errors.New("standard input is not a terminal; pass --from-stdin to read the secret from a pipe")
				}
				val, err = readSecretLine(cmd.Context(), o.Stdin, cmd.ErrOrStderr(), fmt.Sprintf("Enter value for %s: ", name))
				if err != nil {
					return fmt.Errorf("read secret: %w", err)
				}
			}
			if val == "" {
				return errors.New("secret value must not be empty")
			}
			if err := o.Keychain.Set(secret.KeychainKey(name), val); err != nil {
				return err
			}
			home, err := o.home()
			if err != nil {
				return err
			}
			if err := updateAuthIndex(home, func(idx *authIndex) {
				idx.Entries[name] = authIndexEntry{UpdatedAt: o.Clock().UTC().Format(time.RFC3339)}
			}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Stored %s in the OS keychain.\n", name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&fromStdin, "from-stdin", false, "read the secret value from standard input instead of prompting")
	return cmd
}

func newAuthListCommand(o options) *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List stored keychain secrets and repository-referenced secret variables",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := o.home()
			if err != nil {
				return err
			}
			idx, err := readAuthIndex(home)
			if err != nil {
				return fmt.Errorf("read %s: %w", authIndexFile, err)
			}
			repoRefs := map[string]bool{}
			if cfg, err := config.Load(dir); err == nil {
				for _, prof := range cfg.AuthProfiles {
					for _, ref := range prof.Secrets {
						if name, ok := strings.CutPrefix(ref, "env:"); ok && name != "" {
							repoRefs[name] = true
						}
					}
					if prof.Web != nil && prof.Web.PasswordEnv() != "" {
						repoRefs[prof.Web.PasswordEnv()] = true
					}
				}
				for _, env := range cfg.Environments {
					for _, name := range env.Android.SecretEnvNames() {
						repoRefs[name] = true
					}
				}
			}
			for _, name := range flow.SecretEnvNames(dir) {
				repoRefs[name] = true
			}
			for _, name := range scriptSecretEnvNames(dir) {
				repoRefs[name] = true
			}

			all := map[string]bool{}
			for name := range idx.Entries {
				all[name] = true
			}
			for name := range repoRefs {
				all[name] = true
			}
			if len(all) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No secrets stored in keychain or referenced in this repository.")
				return nil
			}
			kcDisabled := secret.KeychainDisabled(o.LookupEnv)
			names := slices.Sorted(maps.Keys(all))
			for _, name := range names {
				_, src, ok := secret.LookupWithKeychain(o.LookupEnv, o.Keychain, name)
				status := "missing"
				if ok {
					status = src
				} else if kcDisabled {
					if _, indexed := idx.Entries[name]; indexed {
						status = "keychain (disabled by SEMAR_NO_KEYCHAIN)"
					}
				}
				note := ""
				if repoRefs[name] {
					note = " (referenced by repo)"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "  %-28s  %s%s\n", name, status, note)
			}
			return nil
		},
	}
	addDirFlag(cmd, &dir)
	return cmd
}

func newAuthRmCommand(o options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rm <ENV_NAME>",
		Short: "Remove a stored secret from the OS keychain",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := validateSecretEnvName(name); err != nil {
				return err
			}
			err := o.Keychain.Delete(secret.KeychainKey(name))
			notFound := errors.Is(err, keychain.ErrNotFound)
			if err != nil && !notFound {
				return err
			}
			home, herr := o.home()
			if herr != nil {
				return herr
			}
			if err := updateAuthIndex(home, func(idx *authIndex) {
				delete(idx.Entries, name)
			}); err != nil {
				return err
			}
			if notFound {
				fmt.Fprintf(cmd.OutOrStdout(), "%s was not in the OS keychain.\n", name)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed %s from the OS keychain.\n", name)
			return nil
		},
	}
	return cmd
}

func readAuthIndex(home string) (authIndex, error) {
	idx := authIndex{Entries: map[string]authIndexEntry{}}
	if home == "" {
		return idx, nil
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return idx, nil
		}
		return idx, err
	}
	defer root.Close()
	data, err := root.ReadFile(authIndexFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return idx, nil
		}
		return idx, err
	}
	if err := json.Unmarshal(data, &idx); err != nil {
		return authIndex{Entries: map[string]authIndexEntry{}}, err
	}
	if idx.Entries == nil {
		idx.Entries = map[string]authIndexEntry{}
	}
	return idx, nil
}

func updateAuthIndex(home string, mutate func(*authIndex)) error {
	if home == "" {
		return errors.New("semar home directory is empty")
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	idx, err := readAuthIndex(home)
	if err != nil {
		return fmt.Errorf("read %s: %w", authIndexFile, err)
	}
	mutate(&idx)
	data, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	root, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	return atomicfile.WriteIn(root, filepath.Base(authIndexFile), data, 0o600)
}
