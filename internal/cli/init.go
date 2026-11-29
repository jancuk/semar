package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/theory/jsonpath"
	yaml "go.yaml.in/yaml/v4"

	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/detect"
	"github.com/jancuk/semar/internal/hostrule"
	"github.com/jancuk/semar/internal/idcheck"
	"github.com/jancuk/semar/internal/knowledge"
)

const (
	defaultEnvName    = "uat"
	defaultAuthHeader = "Authorization"
	tokenPlaceholder  = "{{secret.TOKEN}}"
	defaultAuthValue  = "Bearer " + tokenPlaceholder
	defaultTokenEnv   = "SEMAR_TOKEN"
	defaultBuildPath  = "$.commit"
)

// initFlags are the flags of semar init. plan takes the shared subset via addInitFlags.
type initFlags struct {
	baseURL, env, service, authHeader, authValue, tokenEnv string
	buildURL, buildCommit, kind                            string
	accounts                                               []string // name=ENV, one for each extra account
	describe                                               []string // name=text, one for each account that has a description
	webUsers                                               []string // name=user, one for each account that signs in on the web
	webPasswordEnvs                                        []string // name=ENV, the variable of that password
	noToken                                                bool     // the default account has no session and no secrets

	// Init-only flags (not registered on semar plan).
	androidPackage, androidAPK, androidReset, webStart string
	auto                                               bool
}

var initFlagNames = []string{"base-url", "service", "auth-header", "auth-value", "token-env", "build-url", "build-commit", "kind", "account", "describe", "web-user", "web-password-env"}
var initOnlyFlagNames = []string{"android-package", "android-apk", "android-reset", "web-start", "auto"}

func addInitFlags(cmd *cobra.Command, f *initFlags) {
	cmd.Flags().StringVar(&f.baseURL, "base-url", "", "the address of the service in the environment, such as https://orders.uat.example.com")
	cmd.Flags().StringVar(&f.service, "service", "", "the name of the service (default: the name of the repository directory)")
	cmd.Flags().StringVar(&f.authHeader, "auth-header", defaultAuthHeader, "the header that carries the session")
	cmd.Flags().StringVar(&f.authValue, "auth-value", defaultAuthValue, "the value of that header; it must hold "+tokenPlaceholder)
	cmd.Flags().StringVar(&f.tokenEnv, "token-env", defaultTokenEnv, "the environment variable that holds the token")
	cmd.Flags().StringVar(&f.kind, "kind", config.KindTest, "the kind of the environment, test or production; production is read only and allows GET and HEAD")
	cmd.Flags().StringArrayVar(&f.accounts, "account", nil, "another account as <name>=<ENV>: an auth profile with the same session header and the token in the environment variable ENV; repeatable")
	cmd.Flags().StringArrayVar(&f.describe, "describe", nil, "who an account is, as <account>=<text>, one line; the planner chooses the account of a step from it; default names the default account; repeatable")
	cmd.Flags().StringArrayVar(&f.webUsers, "web-user", nil, "the user that an account signs in with on the web, as <account>=<user>; default names the default account; needs --web-password-env; repeatable")
	cmd.Flags().StringArrayVar(&f.webPasswordEnvs, "web-password-env", nil, "the environment variable that holds the web password of an account, as <account>=<ENV>; needs --web-user; repeatable")
	cmd.Flags().StringVar(&f.buildURL, "build-url", "", "an address on the host of --base-url that answers with the commit the service runs, such as https://orders.uat.example.com/version")
	cmd.Flags().StringVar(&f.buildCommit, "build-commit", "", "the JSONPath of the commit in the answer of --build-url (default "+defaultBuildPath+")")
}

// initFlagGiven reports whether any flag that only init needs was set.
func initFlagGiven(cmd *cobra.Command) bool {
	for _, name := range initFlagNames {
		if cmd.Flags().Changed(name) {
			return true
		}
	}
	for _, name := range initOnlyFlagNames {
		if cmd.Flags().Changed(name) {
			return true
		}
	}
	return false
}

func newInitCommand(o options) *cobra.Command {
	var f initFlags
	var dir string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Write .semar/semar.yaml for one environment, or check this machine against it",
		Long: "On a terminal, init asks for what it cannot find and no flag gave: the address of the service, the variable that holds the token, and who each account is.\n" +
			"Every question has a flag. With no terminal, init asks nothing and names the flags that are missing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			given := givenInitFlags(cmd)
			asked := false
			canSkipToken := tokenMayBeSkipped(given, o.LookupEnv)
			if _, err := os.Lstat(configPath(dir)); err == nil && f.baseURL == "" && f.androidPackage == "" && !f.auto && !initFlagGiven(cmd) {
				return checkMachine(cmd.Context(), o, cmd.OutOrStdout(), dir)
			}
			if f.auto {
				return runAutoInit(cmd.Context(), o, cmd.OutOrStdout(), dir, f, given)
			}
			var a *asker
			if f.baseURL == "" && f.androidPackage == "" {
				if !o.Terminal() {
					return errors.New("--base-url is required: the address of the service in the environment. " +
						"On a terminal, semar init asks for it; here standard input is not a terminal, so it asks nothing")
				}
				a = newAsker(cmd.Context(), o.Stdin, cmd.OutOrStdout())
				answersWebPage := func(addr string) bool { return canSkipToken && isWebPage(cmd.Context(), o.HTTP, addr) }
				if err := askInit(a, dir, &f, given, answersWebPage); err != nil {
					return err
				}
				asked = true
			}
			if f.baseURL == "" && f.androidPackage != "" && canSkipToken {
				f.noToken = true
			}
			if _, err := buildInitConfig(dir, f); err != nil {
				return err
			}
			if cfg, err := config.Load(dir); err == nil {
				diffs, err := diffInitFlags(cfg, f.env, "", f, given)
				if err != nil {
					return fmt.Errorf("%s exists: %w; to change the environment, edit it", configFileName, err)
				}
				if len(diffs) > 0 {
					return initFlagsDiffer(diffs, "To change the environment, edit "+configFileName+".")
				}
				if err := ensureGitignore(dir); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s already has these settings; nothing was written\n", configFileName)
				return nil
			}
			if !asked && f.baseURL != "" && canSkipToken && isWebPage(cmd.Context(), o.HTTP, f.baseURL) {
				f.noToken = true
			}
			if f.baseURL != "" && f.buildURL == "" && f.buildCommit == "" {
				if probe, ok := findBuildProbe(cmd.Context(), o.HTTP, f.baseURL); ok {
					f.buildURL = probe
					fmt.Fprintf(cmd.OutOrStdout(), "Found   the build probe at %s\n", probe)
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "No build probe was found at %s. %s\n",
						strings.TrimRight(f.baseURL, "/")+versionPath, noProbeConsequence(f.baseURL))
				}
			}
			data, err := buildInitConfig(dir, f)
			if err != nil {
				return err
			}
			path, err := writeInitConfig(dir, data)
			if err != nil {
				return err
			}
			if asked {
				if f.noToken && f.baseURL != "" && a != nil {
					if ans, ok := a.ask("Sign in now with semar login? [y/N]"); ok && (strings.EqualFold(ans, "y") || strings.EqualFold(ans, "yes")) {
						fmt.Fprintf(cmd.OutOrStdout(), "Wrote %s.\n", configFileName)
						loginCmd := newLoginCommand(o)
						loginCmd.SetOut(cmd.OutOrStdout())
						loginCmd.SetErr(cmd.ErrOrStderr())
						loginCmd.SetArgs([]string{"--dir", dir})
						return loginCmd.ExecuteContext(cmd.Context())
					}
				}
				printAskedDone(cmd.OutOrStdout(), f, o.LookupEnv)
				return nil
			}
			printInitDone(cmd.OutOrStdout(), path, f)
			return nil
		},
	}
	addInitFlags(cmd, &f)
	cmd.Flags().StringVar(&f.env, "env", "", "the name of the environment (default uat, or production with --kind production)")
	cmd.Flags().StringVar(&f.androidPackage, "android-package", "", "Android application ID (e.g. com.example.shop); allows init without --base-url")
	cmd.Flags().StringVar(&f.androidAPK, "android-apk", "", "path to the Android APK in the repository to install before runs")
	cmd.Flags().StringVar(&f.androidReset, "android-reset", "", "reset mode before each Android scenario: restart, clear, or none")
	cmd.Flags().StringVar(&f.webStart, "web-start", "", "starting path for a web service below --base-url, such as /app")
	cmd.Flags().BoolVar(&f.auto, "auto", false, "auto-detect backend, web, and Android surfaces in the repository and write .semar/semar.yaml without prompts")
	addDirFlag(cmd, &dir)
	return cmd
}

func configPath(dir string) string { return filepath.Join(semarDir(dir), "semar.yaml") }

func printInitDone(w io.Writer, path string, f initFlags) {
	fmt.Fprintf(w, "wrote %s\n", path)
	// The line says what the file holds, so it is read back from the file: plan prints
	// this after it has written the file, and it does not pass the entries on.
	if cfg, err := config.Load(filepath.Dir(filepath.Dir(path))); err == nil && len(cfg.Knowledge) > 0 {
		parts := make([]string, len(cfg.Knowledge))
		for i, k := range cfg.Knowledge {
			parts[i] = k.ID + " (" + k.Path + ")"
		}
		fmt.Fprintf(w, "added knowledge: %s\n", strings.Join(parts, ", "))
	}
	if f.kind == config.KindProduction {
		fmt.Fprintln(w, "the production environment is read only; edit the file to allow more")
		fmt.Fprintf(w, "export %s=<the token of a read only account> before semar run --env <the environment name>\n", f.tokenEnv)
		printAccounts(w, f)
		return
	}
	if !f.noToken {
		fmt.Fprintf(w, "export %s=<the token of the test account> before semar run\n", f.tokenEnv)
		printAccounts(w, f)
		return
	}
	if f.baseURL == "" && f.androidPackage != "" {
		printAccounts(w, f)
		fmt.Fprintln(w, "Next: semar doctor --fix, then semar record")
		return
	}
	fmt.Fprintln(w, noTokenLine)
	printAccounts(w, f)
	fmt.Fprintln(w, initNext(f))
}

// printAccounts tells the person which variable each extra account needs.
func printAccounts(w io.Writer, f initFlags) {
	for _, a := range f.accounts {
		if name, env, ok := strings.Cut(a, "="); ok {
			fmt.Fprintf(w, "export %s=<the token of the account %s>\n", env, name)
		}
	}
	for _, a := range f.webPasswordEnvs {
		if name, env, ok := strings.Cut(a, "="); ok {
			fmt.Fprintf(w, "export %s=<the web password of the account %s>\n", env, name)
		}
	}
}

var (
	envVarPattern     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	headerNamePattern = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")
)

// buildInitConfig checks the flags and returns the configuration that init writes.
func buildInitConfig(dir string, f initFlags) ([]byte, error) {
	var u *url.URL
	if f.baseURL != "" {
		var err error
		u, err = url.Parse(f.baseURL)
		switch {
		case err != nil:
			return nil, fmt.Errorf("--base-url %q is not a URL: %w", f.baseURL, err)
		case u.Scheme != "http" && u.Scheme != "https":
			return nil, fmt.Errorf("--base-url %q must start with http:// or https://", f.baseURL)
		case u.Hostname() == "":
			return nil, fmt.Errorf("--base-url %q names no host", f.baseURL)
		case u.User != nil:
			return nil, errors.New("--base-url must not hold a user name or a password; the token goes in the environment variable of --token-env")
		case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(f.baseURL, "#"):
			return nil, fmt.Errorf("--base-url %q must not hold a query or a fragment", f.baseURL)
		}
	} else if f.androidPackage == "" {
		return nil, errors.New("--base-url is required unless --android-package is set")
	}
	if f.webStart != "" {
		if f.baseURL == "" {
			return nil, errors.New("--web-start requires --base-url")
		}
		if !strings.HasPrefix(f.webStart, "/") || strings.HasPrefix(f.webStart, "//") || strings.ContainsAny(f.webStart, " \t\r\n\\") {
			return nil, fmt.Errorf("--web-start must be a path starting with one /, got %q", f.webStart)
		}
	}
	if f.androidPackage != "" {
		if !config.ValidAndroidPackage(f.androidPackage) {
			return nil, fmt.Errorf("--android-package %q is not a package name such as com.example.shop", f.androidPackage)
		}
		switch f.androidReset {
		case "", config.ResetRestart, config.ResetClear, config.ResetNone:
		default:
			return nil, fmt.Errorf("--android-reset must be %s, %s, or %s, got %q", config.ResetRestart, config.ResetClear, config.ResetNone, f.androidReset)
		}
		if strings.ContainsFunc(f.androidAPK, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return nil, errors.New("--android-apk must not hold a control character")
		}
	} else if f.androidAPK != "" || f.androidReset != "" {
		return nil, errors.New("--android-apk and --android-reset require --android-package")
	}
	kind := f.kind
	if kind == "" {
		kind = config.KindTest
	}
	if kind != config.KindTest && kind != config.KindProduction {
		return nil, fmt.Errorf("--kind %q must be %s or %s", f.kind, config.KindTest, config.KindProduction)
	}
	if kind == config.KindProduction && f.androidPackage != "" {
		return nil, errors.New("--android-package cannot be used with --kind production")
	}
	env := f.env
	if env == "" {
		env = defaultEnvName
		if kind == config.KindProduction {
			env = config.KindProduction
		}
	}
	methods := []*yaml.Node{text("GET"), text("POST"), text("PUT"), text("PATCH"), text("DELETE")}
	mode := "test_data"
	if kind == config.KindProduction {
		methods = []*yaml.Node{text("GET"), text("HEAD")}
		mode = "read_only"
	} else if f.baseURL == "" && f.androidPackage != "" {
		methods = []*yaml.Node{text("GET")}
	}
	if err := idcheck.Check("environment name", env); err != nil {
		return nil, fmt.Errorf("--env: %w", err)
	}
	service := f.service
	if service == "" {
		service = defaultServiceName(dir)
	} else if err := idcheck.Check("service name", service); err != nil {
		return nil, fmt.Errorf("--service: %w", err)
	}
	if !headerNamePattern.MatchString(f.authHeader) {
		return nil, fmt.Errorf("--auth-header %q is not a header name", f.authHeader)
	}
	if !strings.Contains(f.authValue, tokenPlaceholder) || strings.Count(f.authValue, "{{") != 1 {
		return nil, fmt.Errorf("--auth-value must hold %s once and no other {{", tokenPlaceholder)
	}
	if strings.ContainsFunc(f.authValue, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return nil, errors.New("--auth-value must not hold a control character")
	}
	if !envVarPattern.MatchString(f.tokenEnv) {
		return nil, fmt.Errorf("--token-env %q is not the name of an environment variable", f.tokenEnv)
	}
	var probe *config.BuildProbe
	if u != nil {
		var err error
		probe, err = buildProbe(u, f)
		if err != nil {
			return nil, err
		}
	} else if f.buildURL != "" || f.buildCommit != "" {
		return nil, errors.New("--build-url requires --base-url")
	}
	accounts, err := parseAccounts(f.accounts)
	if err != nil {
		return nil, err
	}
	descriptions, err := parseDescribe(f.describe, accounts)
	if err != nil {
		return nil, err
	}
	signIns, err := parseWebSignIns(f.webUsers, f.webPasswordEnvs, accounts)
	if err != nil {
		return nil, err
	}

	flow := func(n *yaml.Node) *yaml.Node { n.Style = yaml.FlowStyle; return n }
	profile := func(name, env string) *yaml.Node {
		n := mapping(
			"session", flow(mapping("header", text(f.authHeader), "value", quoted(f.authValue))),
			"secrets", flow(mapping("TOKEN", quoted("env:"+env))),
		)
		if name == "default" && f.noToken {
			n = &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle}
		}
		if d := descriptions[name]; d != "" {
			n.Content = append([]*yaml.Node{text("description"), quoted(d)}, n.Content...)
		}
		if w, ok := signIns[name]; ok {
			n.Content = append(n.Content, text("web"), flow(mapping("user", text(w.User), "password", quoted(w.Password))))
		}
		if len(n.Content) > 0 {
			n.Style = 0
		}
		return n
	}
	profiles := mapping("default", profile("default", f.tokenEnv))
	for _, a := range accounts {
		profiles.Content = append(profiles.Content, text(a.name), profile(a.name, a.env))
	}
	envMap := mapping("kind", text(kind))
	if u != nil {
		envMap.Content = append(envMap.Content, text("hosts"), flow(sequence(quoted(strings.ToLower(u.Host)))))
	}
	envMap.Content = append(envMap.Content,
		text("methods"), flow(sequence(methods...)),
		text("effects"), mapping("mode", text(mode)),
		text("services"), sequence(serviceNodeFull(service, f, probe)),
	)
	doc := mapping(
		"version", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "1"},
		"environments", mapping(env, envMap),
		"authProfiles", profiles,
	)
	if found := knowledge.WithFolder(knowledge.Conventional(dir), folderInWorkTree(dir)); len(found) > 0 {
		list := make([]*yaml.Node, len(found))
		for i, k := range found {
			list[i] = mapping("id", text(k.ID), "kind", text(k.Kind), "path", quoted(k.Path))
		}
		doc.Content = append(doc.Content, text("knowledge"), sequence(list...))
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{doc}}); err != nil {
		return nil, fmt.Errorf("write the configuration: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("write the configuration: %w", err)
	}
	return buf.Bytes(), nil
}

type account struct{ name, env string }

// parseAccounts reads the --account values, <name>=<ENV>. A name is an auth profile name that is
// not default, and a name may be given once.
func parseAccounts(values []string) ([]account, error) {
	var out []account
	for _, v := range values {
		name, env, ok := strings.Cut(v, "=")
		switch {
		case !ok:
			return nil, fmt.Errorf("--account %q must be <name>=<ENV>, such as bob=ORDERS_TOKEN_BOB", v)
		case name == "default":
			return nil, fmt.Errorf("--account %q: the name default is the account of --token-env", v)
		case !envVarPattern.MatchString(env):
			return nil, fmt.Errorf("--account %q: %q is not the name of an environment variable", v, env)
		}
		if err := idcheck.Check("account name", name); err != nil {
			return nil, fmt.Errorf("--account %q: %w", v, err)
		}
		if slices.ContainsFunc(out, func(a account) bool { return a.name == name }) {
			return nil, fmt.Errorf("--account: the name %s is given more than once", name)
		}
		out = append(out, account{name, env})
	}
	return out, nil
}

// parseDescribe reads the --describe values, <account>=<text>. The account is default or one of
// the --account names, and the text is one plain line that semar.yaml accepts.
func parseDescribe(values []string, accounts []account) (map[string]string, error) {
	out := map[string]string{}
	for _, v := range values {
		name, text, ok := strings.Cut(v, "=")
		text = strings.TrimSpace(text)
		switch {
		case !ok:
			return nil, fmt.Errorf("--describe %q must be <account>=<text>, such as default=a customer with paid orders", v)
		case text == "":
			return nil, fmt.Errorf("--describe %q has no text: say in one line who the account is", v)
		case name != "default" && !slices.ContainsFunc(accounts, func(a account) bool { return a.name == name }):
			return nil, fmt.Errorf("--describe %q: %q is not default or an account of --account", v, name)
		case out[name] != "":
			return nil, fmt.Errorf("--describe: the account %s is described more than once", name)
		}
		if problem := config.DescriptionProblem(text); problem != "" {
			return nil, fmt.Errorf("--describe %q: the text %s", v, problem)
		}
		out[name] = text
	}
	return out, nil
}

// parseWebSignIns reads --web-user and --web-password-env, both <account>=<value>. The account is
// default or one of the --account names, and an account has both flags or neither.
func parseWebSignIns(users, envs []string, accounts []account) (map[string]config.WebSignIn, error) {
	known := func(name string) bool {
		return name == "default" || slices.ContainsFunc(accounts, func(a account) bool { return a.name == name })
	}
	read := func(flag string, values []string, check func(name, value string) error) (map[string]string, error) {
		out := map[string]string{}
		for _, v := range values {
			name, value, ok := strings.Cut(v, "=")
			switch {
			case !ok || name == "" || value == "":
				return nil, fmt.Errorf("--%s %q must be <account>=<value>", flag, v)
			case !known(name):
				return nil, fmt.Errorf("--%s %q: %q is not default or an account of --account", flag, v, name)
			case out[name] != "":
				return nil, fmt.Errorf("--%s: the account %s is given more than once", flag, name)
			}
			if err := check(name, value); err != nil {
				return nil, fmt.Errorf("--%s %q: %w", flag, v, err)
			}
			out[name] = value
		}
		return out, nil
	}
	byUser, err := read("web-user", users, func(_, user string) error {
		if problem := config.DescriptionProblem(user); problem != "" {
			return fmt.Errorf("the user %s", problem)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	byEnv, err := read("web-password-env", envs, func(_, env string) error {
		if !envVarPattern.MatchString(env) {
			return fmt.Errorf("%q is not the name of an environment variable", env)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]config.WebSignIn{}
	for _, name := range slices.Sorted(maps.Keys(byUser)) {
		env, ok := byEnv[name]
		if !ok {
			return nil, fmt.Errorf("--web-user gives the account %s a user, and it needs --web-password-env %s=<ENV> for the password", name, name)
		}
		out[name] = config.WebSignIn{User: byUser[name], Password: "env:" + env}
	}
	for _, name := range slices.Sorted(maps.Keys(byEnv)) {
		if _, ok := byUser[name]; !ok {
			return nil, fmt.Errorf("--web-password-env gives the account %s a password, and it needs --web-user %s=<user>", name, name)
		}
	}
	return out, nil
}

// buildProbe checks --build-url and --build-commit, and returns nil when no probe was asked for.
// The probe must be on the host of --base-url, the only host that init lists for the environment.
func buildProbe(base *url.URL, f initFlags) (*config.BuildProbe, error) {
	if f.buildURL == "" {
		if f.buildCommit != "" {
			return nil, errors.New("--build-commit needs --build-url: the address that answers with the commit the service runs")
		}
		return nil, nil
	}
	u, err := url.Parse(f.buildURL)
	switch {
	case err != nil:
		return nil, fmt.Errorf("--build-url %q is not a URL: %w", f.buildURL, err)
	case u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "":
		return nil, fmt.Errorf("--build-url %q must be an absolute http:// or https:// URL", f.buildURL)
	case u.User != nil:
		return nil, errors.New("--build-url must not hold a user name or a password")
	case !hostrule.Allowed(u, []string{strings.ToLower(base.Host)}):
		return nil, fmt.Errorf("--build-url %q must be on the host of --base-url, %s, because Semar reaches only the hosts of the environment", f.buildURL, strings.ToLower(base.Host))
	}
	commit := f.buildCommit
	if commit == "" {
		commit = defaultBuildPath
	}
	if _, err := jsonpath.Parse(commit); err != nil {
		return nil, fmt.Errorf("--build-commit %q is not a JSONPath: %w", commit, err)
	}
	return &config.BuildProbe{Probe: "http", URL: f.buildURL, Commit: commit}, nil
}

func serviceNodeFull(name string, f initFlags, probe *config.BuildProbe) *yaml.Node {
	n := mapping("name", text(name))
	if f.baseURL != "" {
		n.Content = append(n.Content, text("baseUrl"), text(f.baseURL))
	}
	if probe != nil {
		build := mapping("probe", text(probe.Probe), "url", quoted(probe.URL), "commit", quoted(probe.Commit))
		build.Style = yaml.FlowStyle
		n.Content = append(n.Content, text("build"), build)
	}
	if f.webStart != "" {
		n.Content = append(n.Content, text("web"), mapping("start", text(f.webStart)))
	}
	if f.androidPackage != "" {
		an := mapping("appPackage", text(f.androidPackage))
		if f.androidAPK != "" {
			an.Content = append(an.Content, text("apk"), text(f.androidAPK))
		}
		if f.androidReset != "" {
			an.Content = append(an.Content, text("reset"), text(f.androidReset))
		}
		n.Content = append(n.Content, text("android"), an)
	}
	return n
}

func runAutoInit(ctx context.Context, o options, w io.Writer, dir string, f initFlags, given map[string]bool) error {
	for _, name := range []string{"base-url", "android-package", "android-apk", "build-url", "build-commit", "kind", "account", "describe", "web-user", "web-password-env"} {
		if given[name] {
			return fmt.Errorf("--%s cannot be used with --auto", name)
		}
	}
	if f.kind != "" && f.kind != config.KindTest {
		return fmt.Errorf("--kind %q cannot be used with --auto", f.kind)
	}
	if f.webStart != "" {
		if !strings.HasPrefix(f.webStart, "/") || strings.HasPrefix(f.webStart, "//") || strings.ContainsAny(f.webStart, " \t\r\n\\") {
			return fmt.Errorf("--web-start must be a path starting with one /, got %q", f.webStart)
		}
	}
	switch f.androidReset {
	case "", config.ResetRestart, config.ResetClear, config.ResetNone:
	default:
		return fmt.Errorf("--android-reset must be %s, %s, or %s, got %q", config.ResetRestart, config.ResetClear, config.ResetNone, f.androidReset)
	}
	if f.service != "" {
		if err := idcheck.Check("service name", f.service); err != nil {
			return fmt.Errorf("--service: %w", err)
		}
	}
	if !headerNamePattern.MatchString(f.authHeader) {
		return fmt.Errorf("--auth-header %q is not a header name", f.authHeader)
	}
	if !strings.Contains(f.authValue, tokenPlaceholder) || strings.Count(f.authValue, "{{") != 1 {
		return fmt.Errorf("--auth-value must hold %s once and no other {{", tokenPlaceholder)
	}
	if strings.ContainsFunc(f.authValue, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return errors.New("--auth-value must not hold a control character")
	}
	if !envVarPattern.MatchString(f.tokenEnv) {
		return errors.New("--token-env is not the name of an environment variable (pass the variable name, not the secret value)")
	}
	if _, err := os.Lstat(configPath(dir)); err == nil {
		return fmt.Errorf("%s already exists; use semar add or edit it directly", configFileName)
	}
	res, err := detect.Detect(ctx, dir, detect.Options{
		LookupEnv:  o.LookupEnv,
		FindChrome: func(string) (string, error) { return "", nil },
		FindADB:    func(func(string) (string, bool), string) (string, error) { return "", nil },
	})
	if err != nil {
		return err
	}
	if res.Empty() {
		return errors.New("semar init --auto found no backend, web, or Android surface in this repository; pass --base-url or --android-package instead")
	}
	for _, line := range res.SummaryLines() {
		fmt.Fprintf(w, "Detected %s\n", line)
	}

	envName := f.env
	if envName == "" {
		envName = defaultEnvName
	}
	if err := idcheck.Check("environment name", envName); err != nil {
		return fmt.Errorf("--env: %w", err)
	}

	var (
		services []*yaml.Node
		hosts    []string
		addHost  = func(rawURL string) {
			if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
				h := strings.ToLower(u.Host)
				if !slices.Contains(hosts, h) {
					hosts = append(hosts, h)
				}
			}
		}
	)
	baseName := f.service
	if baseName == "" {
		baseName = defaultServiceName(dir)
	}
	multi := 0
	if res.Backend != nil && res.Backend.SuggestedURL != "" {
		multi++
	}
	if res.Web != nil && res.Web.SuggestedURL != "" {
		multi++
	}
	if res.Mobile != nil && res.Mobile.AppPackage != "" {
		multi++
	}
	if multi == 0 {
		return errors.New("semar init --auto detected a project, but could not determine a base URL or Android package; pass --base-url or --android-package")
	}

	hasBackend := false
	if res.Backend != nil && res.Backend.SuggestedURL != "" {
		hasBackend = true
		name := baseName
		if multi > 1 {
			name = "api"
		}
		addHost(res.Backend.SuggestedURL)
		services = append(services, mapping("name", text(name), "baseUrl", text(res.Backend.SuggestedURL)))
	}
	if res.Web != nil && res.Web.SuggestedURL != "" {
		name := baseName
		if multi > 1 {
			name = "web"
		}
		addHost(res.Web.SuggestedURL)
		sn := mapping("name", text(name), "baseUrl", text(res.Web.SuggestedURL))
		if f.webStart != "" {
			sn.Content = append(sn.Content, text("web"), mapping("start", text(f.webStart)))
		}
		services = append(services, sn)
	}
	if res.Mobile != nil && res.Mobile.AppPackage != "" {
		name := baseName
		if multi > 1 {
			name = "mobile"
		}
		an := mapping("appPackage", text(res.Mobile.AppPackage))
		if len(res.Mobile.DebugAPKs) > 0 {
			an.Content = append(an.Content, text("apk"), text(res.Mobile.DebugAPKs[0]))
		}
		if f.androidReset != "" {
			an.Content = append(an.Content, text("reset"), text(f.androidReset))
		}
		services = append(services, mapping("name", text(name), "android", an))
	}

	flow := func(n *yaml.Node) *yaml.Node { n.Style = yaml.FlowStyle; return n }
	envMap := mapping("kind", text(config.KindTest))
	if len(hosts) > 0 {
		hostNodes := make([]*yaml.Node, len(hosts))
		for i, h := range hosts {
			hostNodes[i] = quoted(h)
		}
		envMap.Content = append(envMap.Content, text("hosts"), flow(sequence(hostNodes...)))
	}
	methods := []*yaml.Node{text("GET"), text("POST"), text("PUT"), text("PATCH"), text("DELETE")}
	if len(hosts) == 0 {
		methods = []*yaml.Node{text("GET")}
	}
	envMap.Content = append(envMap.Content,
		text("methods"), flow(sequence(methods...)),
		text("effects"), mapping("mode", text("test_data")),
		text("services"), sequence(services...),
	)

	var defaultProf *yaml.Node
	if hasBackend {
		defaultProf = mapping(
			"session", flow(mapping("header", text(f.authHeader), "value", quoted(f.authValue))),
			"secrets", flow(mapping("TOKEN", quoted("env:"+f.tokenEnv))),
		)
	} else {
		defaultProf = &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle}
	}
	doc := mapping(
		"version", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "1"},
		"environments", mapping(envName, envMap),
		"authProfiles", mapping("default", defaultProf),
	)
	if found := knowledge.WithFolder(knowledge.Conventional(dir), folderInWorkTree(dir)); len(found) > 0 {
		list := make([]*yaml.Node, len(found))
		for i, k := range found {
			list[i] = mapping("id", text(k.ID), "kind", text(k.Kind), "path", quoted(k.Path))
		}
		doc.Content = append(doc.Content, text("knowledge"), sequence(list...))
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{doc}}); err != nil {
		return fmt.Errorf("write the configuration: %w", err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("write the configuration: %w", err)
	}
	path, err := writeInitConfig(dir, buf.Bytes())
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "wrote %s\n", path)
	if hasBackend {
		fmt.Fprintf(w, "Next: semar auth set %s (or export %s=...), then semar doctor\n", f.tokenEnv, f.tokenEnv)
	} else if res.Mobile != nil && res.Mobile.AppPackage != "" {
		fmt.Fprintln(w, "Next: semar doctor --fix, then semar record")
	} else {
		fmt.Fprintln(w, "Next: semar login")
	}
	return nil
}

// writeInitConfig writes the configuration only when none exists, and keeps it only when it loads.
// It writes through a root at the repository, so a .semar that the repository commits as a link
// cannot carry the file elsewhere.
func writeInitConfig(dir string, data []byte) (path string, err error) {
	path = configPath(dir)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	rel := filepath.Join(".semar", "semar.yaml")
	created, err := atomicfile.MkdirIn(root, filepath.Dir(rel))
	defer func() {
		if err != nil {
			for _, d := range slices.Backward(created) {
				_ = root.Remove(d)
			}
		}
	}()
	if err != nil {
		return "", err
	}
	if err := atomicfile.WriteNewIn(root, rel, data, atomicfile.FileMode); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("%s exists; edit it instead", path)
		}
		return "", err
	}
	if _, err := config.Load(dir); err != nil {
		if rerr := root.Remove(rel); rerr != nil {
			return "", errors.Join(fmt.Errorf("the configuration that init wrote is not valid: %w", err), rerr)
		}
		return "", fmt.Errorf("the configuration that init wrote is not valid, so it was removed: %w", err)
	}
	if err := ensureGitignore(dir); err != nil {
		return "", err
	}
	return path, nil
}

// ensureGitignore writes .semar/.gitignore when there is none, and never changes one that exists.
func ensureGitignore(dir string) error { return config.EnsureGitignore(dir) }

// defaultServiceName is the repository directory's name, lowered, with every run of other
// characters than [a-z0-9] made one hyphen.
func defaultServiceName(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	var b strings.Builder
	gap := false
	for _, r := range strings.ToLower(filepath.Base(abs)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if gap && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			gap = false
			continue
		}
		gap = true
	}
	if b.Len() == 0 {
		return "service"
	}
	return b.String()
}

func text(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s} }

func quoted(s string) *yaml.Node {
	n := text(s)
	n.Style = yaml.DoubleQuotedStyle
	return n
}

func sequence(items ...*yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.SequenceNode, Content: items}
}

// mapping takes keys and values in turn: a key is a string, and a value is a node.
func mapping(kv ...any) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode}
	for i := 0; i+1 < len(kv); i += 2 {
		n.Content = append(n.Content, text(kv[i].(string)), kv[i+1].(*yaml.Node))
	}
	return n
}
