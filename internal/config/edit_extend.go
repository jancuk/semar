package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/theory/jsonpath"
	yaml "go.yaml.in/yaml/v4"

	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/hostrule"
	"github.com/jancuk/semar/internal/idcheck"
	"github.com/jancuk/semar/internal/yamlfile"
)

var (
	envNamePattern    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	headerNamePattern = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")
)

// ServiceSpec describes a backend, web, or Android service to add to an environment in semar.yaml.
type ServiceSpec struct {
	Name        string
	BaseURL     string
	WebStart    string
	AuthProfile string
	Build       *BuildProbe
	Android     *ServiceAndroid
}

func (s ServiceSpec) check() error {
	if err := idcheck.Check("service name", s.Name); err != nil {
		return err
	}
	if s.BaseURL == "" {
		if s.Android == nil || s.WebStart != "" {
			return errors.New("baseUrl is required unless the service is a standalone Android app")
		}
	} else {
		u, err := url.Parse(s.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
			return fmt.Errorf("the base URL %q must be an absolute http or https URL with no user name", s.BaseURL)
		}
		if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(s.BaseURL, "#") {
			return fmt.Errorf("the base URL %q must not hold a query or a fragment", s.BaseURL)
		}
	}
	if s.WebStart != "" {
		if !strings.HasPrefix(s.WebStart, "/") || strings.HasPrefix(s.WebStart, "//") || strings.ContainsAny(s.WebStart, " \t\r\n\\") {
			return fmt.Errorf("web.start must be a path starting with one /, got %q", s.WebStart)
		}
	}
	if s.Build != nil {
		probe := s.Build.Probe
		if probe == "" {
			probe = "http"
		}
		if probe != "http" {
			return fmt.Errorf("build probe must be http, got %q", probe)
		}
		u, err := url.Parse(s.Build.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
			return fmt.Errorf("build.url %q must be an absolute http or https URL with no user name", s.Build.URL)
		}
		commit := s.Build.Commit
		if commit == "" {
			commit = "$.commit"
		}
		if _, err := jsonpath.Parse(commit); err != nil {
			return fmt.Errorf("build.commit %q is not a JSONPath: %w", commit, err)
		}
	}
	if s.Android != nil {
		if !ValidAndroidPackage(s.Android.AppPackage) {
			return fmt.Errorf("%q is not a package name such as com.example.shop", s.Android.AppPackage)
		}
		switch s.Android.Reset {
		case "", ResetClear, ResetRestart, ResetNone:
		default:
			return fmt.Errorf("the reset must be %s, %s, or %s, got %q", ResetRestart, ResetClear, ResetNone, s.Android.Reset)
		}
		if strings.ContainsFunc(s.Android.APK, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return errors.New("the apk path holds a control character")
		}
	}
	if s.AuthProfile != "" {
		if err := idcheck.Check("auth profile name", s.AuthProfile); err != nil {
			return err
		}
	}
	return nil
}

func (s ServiceSpec) block(indent string) string {
	var b strings.Builder
	b.WriteString(indent + "- name: " + scalar(s.Name) + "\n")
	in := indent + "  "
	if s.BaseURL != "" {
		b.WriteString(in + "baseUrl: " + scalar(s.BaseURL) + "\n")
	}
	if s.AuthProfile != "" {
		b.WriteString(in + "authProfile: " + scalar(s.AuthProfile) + "\n")
	}
	if s.Build != nil {
		probe := s.Build.Probe
		if probe == "" {
			probe = "http"
		}
		commit := s.Build.Commit
		if commit == "" {
			commit = "$.commit"
		}
		b.WriteString(fmt.Sprintf("%sbuild: {probe: %s, url: %q, commit: %q}\n", in, probe, s.Build.URL, commit))
	}
	if s.WebStart != "" {
		b.WriteString(in + "web:\n")
		b.WriteString(in + "  start: " + scalar(s.WebStart) + "\n")
	}
	if s.Android != nil {
		b.WriteString(in + "android:\n")
		b.WriteString(in + "  appPackage: " + scalar(s.Android.AppPackage) + "\n")
		if s.Android.AppActivity != "" {
			b.WriteString(in + "  appActivity: " + scalar(s.Android.AppActivity) + "\n")
		}
		if s.Android.APK != "" {
			b.WriteString(in + "  apk: " + scalar(s.Android.APK) + "\n")
		}
		if s.Android.Reset != "" {
			b.WriteString(in + "  reset: " + s.Android.Reset + "\n")
		}
	}
	return b.String()
}

// AddService adds a service to an environment in semar.yaml while preserving comments and formatting.
// If data is empty, it creates a new valid semar.yaml with environment env (default "uat").
func AddService(data []byte, env string, s ServiceSpec) ([]byte, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		if env == "" {
			env = "uat"
		}
		return newServiceConfig(env, s)
	}
	var doc yaml.Node
	if err := yamlfile.Decode(data, fileName, &doc); err != nil {
		return nil, err
	}
	cfg, err := parse(data, fileName)
	if err != nil {
		return nil, err
	}
	var envName string
	if s.Android != nil {
		envName, err = chooseEnvironment(cfg, env)
	} else {
		envName, _, err = cfg.Environment(env)
	}
	if err != nil {
		return nil, err
	}
	envCfg := cfg.Environments[envName]
	if slices.ContainsFunc(envCfg.Services, func(x Service) bool { return x.Name == s.Name }) {
		return nil, fmt.Errorf("the environment %s has a service %s already", envName, s.Name)
	}
	if s.AuthProfile != "" {
		if _, ok := cfg.AuthProfiles[s.AuthProfile]; !ok {
			return nil, fmt.Errorf("auth profile %s is not defined under authProfiles", s.AuthProfile)
		}
	}
	node := valueOf(valueOf(doc.Content[0], "environments"), envName)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s has no environment %s", fileName, envName)
	}
	list := valueOf(node, "services")
	lines := strings.SplitAfter(string(data), "\n")
	switch {
	case list != nil && list.Kind == yaml.SequenceNode && list.Style&yaml.FlowStyle == 0 && len(list.Content) > 0:
		first := list.Content[0]
		indent := strings.Repeat(" ", max(first.Column-3, 0))
		last := min(lastLine(list), len(lines))
		if last > 0 && !strings.HasSuffix(lines[last-1], "\n") {
			lines[last-1] += "\n"
		}
		lines = slices.Concat(lines[:last], []string{s.block(indent)}, lines[last:])
	case list == nil && node.Style&yaml.FlowStyle == 0 && len(node.Content) > 0:
		indent := strings.Repeat(" ", node.Content[0].Column-1)
		last := min(lastLine(node), len(lines))
		if last > 0 && !strings.HasSuffix(lines[last-1], "\n") {
			lines[last-1] += "\n"
		}
		lines = slices.Concat(lines[:last], []string{indent + "services:\n", s.block(indent + "  ")}, lines[last:])
	default:
		return nil, fmt.Errorf("the services of the environment %s are written in a way that Semar cannot add to; add the service to %s by hand", envName, fileName)
	}
	out := []byte(strings.Join(lines, ""))
	var addHosts []string
	if s.BaseURL != "" {
		if u, _ := url.Parse(s.BaseURL); u != nil && !hostrule.Allowed(u, envCfg.Hosts) {
			addHosts = append(addHosts, strings.ToLower(u.Host))
		}
	}
	if s.Build != nil {
		if u, _ := url.Parse(s.Build.URL); u != nil && !hostrule.Allowed(u, envCfg.Hosts) {
			h := strings.ToLower(u.Host)
			if !slices.Contains(addHosts, h) {
				addHosts = append(addHosts, h)
			}
		}
	}
	if len(addHosts) > 0 {
		if out, err = AddHosts(out, envName, addHosts); err != nil {
			return nil, err
		}
	}
	got, err := parse(out, fileName)
	if err != nil {
		return nil, errors.New("the service is not valid: " + strings.TrimPrefix(err.Error(), fileName+": "))
	}
	if !slices.ContainsFunc(got.Environments[envName].Services, func(x Service) bool { return x.Name == s.Name }) {
		return nil, fmt.Errorf("the service did not land in %s; add it by hand", fileName)
	}
	return out, nil
}

func newServiceConfig(env string, s ServiceSpec) ([]byte, error) {
	return newServiceConfigWithAccount(env, s, nil)
}

func newServiceConfigWithAccount(env string, s ServiceSpec, account *AccountSpec) ([]byte, error) {
	if err := idcheck.Check("environment name", env); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("version: 1\nenvironments:\n  " + env + ":\n    kind: test\n")
	var hosts []string
	addHost := func(raw string) {
		if raw == "" {
			return
		}
		if u, _ := url.Parse(raw); u != nil && u.Host != "" {
			h := strings.ToLower(u.Host)
			if !slices.Contains(hosts, h) {
				hosts = append(hosts, h)
			}
		}
	}
	addHost(s.BaseURL)
	if s.Build != nil {
		addHost(s.Build.URL)
	}
	if len(hosts) > 0 {
		parts := make([]string, len(hosts))
		for i, h := range hosts {
			parts[i] = hostText(h, true)
		}
		b.WriteString("    hosts: [" + strings.Join(parts, ", ") + "]\n")
	}
	b.WriteString("    methods: [GET, POST, PUT, PATCH, DELETE]\n    effects:\n      mode: test_data\n    services:\n")
	b.WriteString(s.block("      "))
	if account != nil {
		profile := s.AuthProfile
		if profile == "" {
			profile = "default"
		}
		b.WriteString("authProfiles:\n")
		b.WriteString(account.block("  ", profile))
	} else {
		b.WriteString("authProfiles:\n  default: {}\n")
	}
	out := []byte(b.String())
	if _, err := parse(out, fileName); err != nil {
		return nil, errors.New("the new configuration is not valid: " + strings.TrimPrefix(err.Error(), fileName+": "))
	}
	return out, nil
}

// AddServiceWithAccount adds s (and optionally creates auth profile s.AuthProfile with account
// when it does not already exist) in a single atomic edit.
func AddServiceWithAccount(data []byte, env string, s ServiceSpec, account *AccountSpec) ([]byte, error) {
	if account == nil {
		return AddService(data, env, s)
	}
	if s.AuthProfile == "" {
		s.AuthProfile = "default"
	}
	if err := s.check(); err != nil {
		return nil, err
	}
	acc := *account
	if err := acc.normalizeAndCheck(s.AuthProfile); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		if env == "" {
			env = "uat"
		}
		return newServiceConfigWithAccount(env, s, &acc)
	}
	cfg, err := parse(data, fileName)
	if err != nil {
		return nil, err
	}
	cur := data
	if existing, exists := cfg.AuthProfiles[s.AuthProfile]; !exists {
		cur, err = AddAccount(cur, s.AuthProfile, acc)
		if err != nil {
			return nil, err
		}
	} else if !accountMatchesProfile(existing, acc) {
		return nil, fmt.Errorf("auth profile %s already exists in %s with a different configuration; omit tokenEnv/noToken to reuse it, or choose a new authProfile name", s.AuthProfile, fileName)
	}
	return AddService(cur, env, s)
}

func accountMatchesProfile(existing AuthProfile, acc AccountSpec) bool {
	if acc.NoToken {
		return (existing.Session == nil || (existing.Session.Header == "" && existing.Session.Value == "")) && len(existing.Secrets) == 0
	}
	if existing.Secrets["TOKEN"] != "env:"+acc.TokenEnv {
		return false
	}
	if existing.Session == nil {
		return false
	}
	if acc.Header != "" && existing.Session.Header != acc.Header {
		return false
	}
	if acc.Value != "" && existing.Session.Value != acc.Value {
		return false
	}
	return true
}

// WriteService adds s to .semar/semar.yaml in dir (creating the file if needed) and validates the result.
func WriteService(dir, env string, s ServiceSpec) (path string, created bool, err error) {
	return writeConfigEdit(dir, func(old []byte) ([]byte, error) {
		return AddService(old, env, s)
	})
}

// WriteServiceWithAccount adds s (and optionally creates auth profile s.AuthProfile with account
// when it does not already exist) to .semar/semar.yaml in a single atomic edit.
func WriteServiceWithAccount(dir, env string, s ServiceSpec, account *AccountSpec) (path string, created bool, err error) {
	return writeConfigEdit(dir, func(old []byte) ([]byte, error) {
		return AddServiceWithAccount(old, env, s, account)
	})
}

// EnvSpec describes an environment to add to semar.yaml.
type EnvSpec struct {
	Kind        string
	Hosts       []string
	Methods     []string
	EffectsMode string
	Services    []ServiceSpec
}

func (e *EnvSpec) normalizeAndCheck(name string) error {
	if err := idcheck.Check("environment name", name); err != nil {
		return err
	}
	if e.Kind == "" {
		e.Kind = KindTest
	}
	if e.Kind != KindTest && e.Kind != KindProduction {
		return fmt.Errorf("kind must be %s or %s, got %q", KindTest, KindProduction, e.Kind)
	}
	if e.Kind == KindProduction {
		if len(e.Methods) == 0 {
			e.Methods = []string{"GET", "HEAD"}
		} else {
			for _, m := range e.Methods {
				if m != "GET" && m != "HEAD" {
					return fmt.Errorf("production environment only allows GET and HEAD methods, got %q", m)
				}
			}
		}
		if e.EffectsMode == "" {
			e.EffectsMode = "read_only"
		} else if e.EffectsMode != "read_only" {
			return fmt.Errorf("production environment must use effects.mode read_only, got %q", e.EffectsMode)
		}
	} else {
		if len(e.Methods) == 0 {
			e.Methods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}
		} else {
			for _, m := range e.Methods {
				switch m {
				case "GET", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE":
				default:
					return fmt.Errorf("method must be an uppercase HTTP method (GET, HEAD, OPTIONS, POST, PUT, PATCH, DELETE), got %q", m)
				}
			}
		}
		if e.EffectsMode == "" {
			e.EffectsMode = "test_data"
		}
		if e.EffectsMode != "test_data" && e.EffectsMode != "read_only" {
			return fmt.Errorf("effects.mode must be test_data or read_only, got %q", e.EffectsMode)
		}
	}
	for _, h := range e.Hosts {
		if err := hostrule.CheckEntry(h); err != nil {
			return err
		}
	}
	for _, s := range e.Services {
		if err := s.check(); err != nil {
			return err
		}
		if e.Kind == KindProduction && s.Android != nil {
			return fmt.Errorf("the environment %s is a production environment, and Android apps are not allowed on production", name)
		}
	}
	if len(e.Hosts) == 0 {
		standalone := len(e.Services) > 0
		for _, s := range e.Services {
			if s.BaseURL != "" || s.Android == nil {
				standalone = false
			}
		}
		if !standalone {
			return errors.New("hosts needs at least one entry")
		}
	}
	return nil
}

func (e EnvSpec) block(indent, name string) string {
	var b strings.Builder
	b.WriteString(indent + name + ":\n")
	in := indent + "  "
	b.WriteString(in + "kind: " + e.Kind + "\n")
	if len(e.Hosts) > 0 {
		parts := make([]string, len(e.Hosts))
		for i, h := range e.Hosts {
			parts[i] = hostText(h, true)
		}
		b.WriteString(in + "hosts: [" + strings.Join(parts, ", ") + "]\n")
	}
	b.WriteString(in + "methods: [" + strings.Join(e.Methods, ", ") + "]\n")
	b.WriteString(in + "effects:\n")
	b.WriteString(in + "  mode: " + e.EffectsMode + "\n")
	if len(e.Services) > 0 {
		b.WriteString(in + "services:\n")
		for _, s := range e.Services {
			b.WriteString(s.block(in + "  "))
		}
	}
	return b.String()
}

// AddEnvironment appends an environment to environments in semar.yaml while preserving comments.
func AddEnvironment(data []byte, name string, e EnvSpec) ([]byte, error) {
	if err := e.normalizeAndCheck(name); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		var b strings.Builder
		b.WriteString("version: 1\nenvironments:\n")
		b.WriteString(e.block("  ", name))
		b.WriteString("authProfiles:\n  default: {}\n")
		out := []byte(b.String())
		if _, err := parse(out, fileName); err != nil {
			return nil, errors.New("the new configuration is not valid: " + strings.TrimPrefix(err.Error(), fileName+": "))
		}
		return out, nil
	}
	var doc yaml.Node
	if err := yamlfile.Decode(data, fileName, &doc); err != nil {
		return nil, err
	}
	cfg, err := parse(data, fileName)
	if err != nil {
		return nil, err
	}
	if _, exists := cfg.Environments[name]; exists {
		return nil, fmt.Errorf("%s already has an environment %s", fileName, name)
	}
	envs := valueOf(doc.Content[0], "environments")
	if envs == nil || envs.Kind != yaml.MappingNode || envs.Style&yaml.FlowStyle != 0 {
		return nil, fmt.Errorf("environments in %s is written in a way that Semar cannot add to; add %s by hand", fileName, name)
	}
	lines := strings.SplitAfter(string(data), "\n")
	indent := "  "
	if len(envs.Content) > 0 {
		indent = strings.Repeat(" ", envs.Content[0].Column-1)
	}
	last := min(lastLine(envs), len(lines))
	if last > 0 && !strings.HasSuffix(lines[last-1], "\n") {
		lines[last-1] += "\n"
	}
	lines = slices.Concat(lines[:last], []string{e.block(indent, name)}, lines[last:])
	out := []byte(strings.Join(lines, ""))
	got, err := parse(out, fileName)
	if err != nil {
		return nil, errors.New("the environment is not valid: " + strings.TrimPrefix(err.Error(), fileName+": "))
	}
	if _, ok := got.Environments[name]; !ok {
		return nil, fmt.Errorf("the environment %s did not land in %s; add it by hand", name, fileName)
	}
	return out, nil
}

// WriteEnvironment adds an environment to .semar/semar.yaml in dir and validates the result.
func WriteEnvironment(dir, name string, e EnvSpec) (path string, created bool, err error) {
	return writeConfigEdit(dir, func(old []byte) ([]byte, error) {
		return AddEnvironment(old, name, e)
	})
}

// AccountSpec describes an auth profile to add to authProfiles in semar.yaml.
type AccountSpec struct {
	Description string
	Header      string
	Value       string
	TokenEnv    string
	NoToken     bool
	Web         *WebSignIn
}

func (a *AccountSpec) normalizeAndCheck(name string) error {
	if err := idcheck.Check("auth profile name", name); err != nil {
		return err
	}
	if a.Description != "" {
		if problem := DescriptionProblem(a.Description); problem != "" {
			return fmt.Errorf("description %s", problem)
		}
	}
	if !a.NoToken {
		if a.TokenEnv == "" {
			return errors.New("token-env is required unless --no-token is set")
		}
		if strings.Contains(a.TokenEnv, ":") {
			return errors.New("token-env must be an environment variable name (not a secret value or scheme)")
		}
		if !envNamePattern.MatchString(a.TokenEnv) {
			return errors.New("token-env is not a valid environment variable name (pass the variable name, not the secret value)")
		}
		if a.Header == "" {
			a.Header = "Authorization"
		}
		if !headerNamePattern.MatchString(a.Header) {
			return fmt.Errorf("auth-header %q is not a valid HTTP header name", a.Header)
		}
		if a.Value == "" {
			a.Value = "Bearer {{secret.TOKEN}}"
		}
		if !strings.Contains(a.Value, "{{secret.TOKEN}}") || strings.Count(a.Value, "{{") != 1 {
			return errors.New("auth-value must hold {{secret.TOKEN}} once and no raw secret")
		}
		if strings.ContainsFunc(a.Value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return errors.New("auth-value must not hold a control character")
		}
	}
	if a.Web != nil {
		if a.Web.User == "" || a.Web.Password == "" {
			return errors.New("web sign-in needs both user and password-env")
		}
		if problem := DescriptionProblem(a.Web.User); problem != "" {
			return fmt.Errorf("web user %s", problem)
		}
		if !webPasswordPattern.MatchString(a.Web.Password) {
			return errors.New("web password must be env:NAME, never the password itself")
		}
	}
	return nil
}

func (a AccountSpec) block(indent, name string) string {
	var b strings.Builder
	empty := a.NoToken && a.Description == "" && a.Web == nil
	if empty {
		b.WriteString(indent + name + ": {}\n")
		return b.String()
	}
	b.WriteString(indent + name + ":\n")
	in := indent + "  "
	if a.Description != "" {
		b.WriteString(fmt.Sprintf("%sdescription: %q\n", in, a.Description))
	}
	if !a.NoToken {
		b.WriteString(fmt.Sprintf("%ssession: {header: %s, value: %q}\n", in, scalar(a.Header), a.Value))
		b.WriteString(fmt.Sprintf("%ssecrets: {TOKEN: %q}\n", in, "env:"+a.TokenEnv))
	}
	if a.Web != nil {
		webBlock, err := yaml.Marshal(&yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle, Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "user"}, {Kind: yaml.ScalarNode, Tag: "!!str", Value: a.Web.User},
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "password"}, {Kind: yaml.ScalarNode, Tag: "!!str", Style: yaml.DoubleQuotedStyle, Value: a.Web.Password},
		}})
		if err == nil {
			b.WriteString(in + "web: " + strings.TrimSpace(string(webBlock)) + "\n")
		} else {
			b.WriteString(fmt.Sprintf("%sweb: {user: %q, password: %q}\n", in, a.Web.User, a.Web.Password))
		}
	}
	return b.String()
}

// AddAccount adds an auth profile to authProfiles in semar.yaml while preserving comments.
func AddAccount(data []byte, name string, a AccountSpec) ([]byte, error) {
	if err := a.normalizeAndCheck(name); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("%s does not exist yet; run semar init first", fileName)
	}
	var doc yaml.Node
	if err := yamlfile.Decode(data, fileName, &doc); err != nil {
		return nil, err
	}
	cfg, err := parse(data, fileName)
	if err != nil {
		return nil, err
	}
	if _, exists := cfg.AuthProfiles[name]; exists {
		return nil, fmt.Errorf("%s already has an account %s under authProfiles", fileName, name)
	}
	lines := strings.SplitAfter(string(data), "\n")
	profs := valueOf(doc.Content[0], "authProfiles")
	switch {
	case profs == nil:
		if len(lines) > 0 && !strings.HasSuffix(lines[len(lines)-1], "\n") {
			lines[len(lines)-1] += "\n"
		}
		lines = append(lines, "authProfiles:\n", a.block("  ", name))
	case profs.Kind == yaml.MappingNode && profs.Style&yaml.FlowStyle == 0 && len(profs.Content) > 0:
		indent := strings.Repeat(" ", profs.Content[0].Column-1)
		last := min(lastLine(profs), len(lines))
		if last > 0 && !strings.HasSuffix(lines[last-1], "\n") {
			lines[last-1] += "\n"
		}
		lines = slices.Concat(lines[:last], []string{a.block(indent, name)}, lines[last:])
	default:
		return nil, fmt.Errorf("authProfiles in %s is written in a way that Semar cannot add to; add %s by hand", fileName, name)
	}
	out := []byte(strings.Join(lines, ""))
	got, err := parse(out, fileName)
	if err != nil {
		return nil, errors.New("the account is not valid: " + strings.TrimPrefix(err.Error(), fileName+": "))
	}
	if _, ok := got.AuthProfiles[name]; !ok {
		return nil, fmt.Errorf("the account %s did not land in %s; add it by hand", name, fileName)
	}
	return out, nil
}

// WriteAccount adds an auth profile to .semar/semar.yaml in dir and validates the result.
func WriteAccount(dir, name string, a AccountSpec) (path string, created bool, err error) {
	return writeConfigEdit(dir, func(old []byte) ([]byte, error) {
		return AddAccount(old, name, a)
	})
}

func writeConfigEdit(dir string, edit func(old []byte) ([]byte, error)) (path string, created bool, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", false, err
	}
	defer root.Close()
	rel := filepath.ToSlash(filepath.Join(".semar", fileName))
	path = filepath.Join(dir, ".semar", fileName)
	if err := atomicfile.CheckDirIn(root, ".semar"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	old, err := root.ReadFile(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		created = true
	case err != nil:
		return "", false, err
	}
	out, err := edit(old)
	if err != nil {
		return "", false, err
	}
	if _, err := atomicfile.MkdirIn(root, ".semar"); err != nil {
		return "", false, err
	}
	if created {
		err = atomicfile.WriteNewIn(root, rel, out, atomicfile.FileMode)
	} else {
		err = atomicfile.WriteIn(root, rel, out, atomicfile.FileMode)
	}
	if err != nil {
		return "", false, err
	}
	if _, err := Load(dir); err != nil {
		if created {
			_ = root.Remove(rel)
		} else {
			_ = atomicfile.WriteIn(root, rel, old, atomicfile.FileMode)
		}
		return "", false, fmt.Errorf("the configuration is not valid, so it was put back: %w", err)
	}
	if err := EnsureGitignore(dir); err != nil {
		return "", false, err
	}
	return path, created, nil
}
