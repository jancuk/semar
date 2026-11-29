package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jancuk/semar/internal/config"
)

const configFileName = ".semar/semar.yaml"

// givenInitFlags returns the names of the setup flags that the person set, so that a default
// is never compared with the file.
func givenInitFlags(cmd *cobra.Command) map[string]bool {
	given := map[string]bool{}
	for _, name := range initFlagNames {
		if cmd.Flags().Lookup(name) != nil {
			given[name] = cmd.Flags().Changed(name)
		}
	}
	for _, name := range initOnlyFlagNames {
		if name == "auto" {
			continue
		}
		if cmd.Flags().Lookup(name) != nil {
			given[name] = cmd.Flags().Changed(name)
		}
	}
	return given
}

// diffInitFlags compares the setup flags that were given with the environment that the command
// would use, and returns one line for each flag that differs.
func diffInitFlags(cfg config.Config, envFlag, profileFlag string, f initFlags, given map[string]bool) ([]string, error) {
	envName, env, err := cfg.Environment(envFlag)
	if err != nil {
		return nil, err
	}
	where := "for the environment " + terminalSafe(envName)
	var diffs []string
	differ := func(flag, got, have string) {
		diffs = append(diffs, fmt.Sprintf("  --%s is %s, and the file has %s", flag, terminalSafe(got), have))
	}
	list := func(vals []string) string {
		if len(vals) == 0 {
			return "none"
		}
		safe := make([]string, len(vals))
		for i, v := range vals {
			safe[i] = terminalSafe(v)
		}
		return strings.Join(safe, ", ")
	}

	byName := env.Services
	if given["service"] {
		byName = nil
		for _, s := range env.Services {
			if s.Name == f.service {
				byName = append(byName, s)
			}
		}
		if len(byName) == 0 {
			var names []string
			for _, s := range env.Services {
				names = append(names, s.Name)
			}
			differ("service", f.service, list(names)+" "+where)
		}
	}
	cands := byName
	if given["base-url"] {
		trim := func(s string) string { return strings.TrimSuffix(s, "/") }
		var match []config.Service
		var have []string
		for _, s := range byName {
			have = append(have, s.BaseURL)
			if trim(s.BaseURL) == trim(f.baseURL) {
				match = append(match, s)
			}
		}
		if len(match) == 0 {
			if len(byName) > 0 || !given["service"] {
				differ("base-url", f.baseURL, list(have)+" "+where)
			}
		} else {
			cands = match
		}
	}
	if given["kind"] {
		kind := env.Kind
		if kind == "" {
			kind = config.KindTest
		}
		if kind != f.kind {
			differ("kind", f.kind, kind+" "+where)
		}
	}

	probe := func(flag, want string, field func(*config.BuildProbe) string) {
		var have []string
		for _, s := range cands {
			if s.Build == nil {
				continue
			}
			if v := field(s.Build); v == want {
				return
			} else {
				have = append(have, v)
			}
		}
		if len(have) == 0 {
			diffs = append(diffs, fmt.Sprintf("  --%s is %s, and the file has no build probe %s", flag, terminalSafe(want), where))
			return
		}
		differ(flag, want, list(have)+" "+where)
	}
	if given["build-url"] {
		probe("build-url", f.buildURL, func(b *config.BuildProbe) string { return b.URL })
	}
	if given["build-commit"] {
		probe("build-commit", f.buildCommit, func(b *config.BuildProbe) string { return b.Commit })
	}
	if given["web-start"] {
		var have []string
		matched := false
		for _, s := range cands {
			if s.Web == nil {
				continue
			}
			if s.Web.Start == f.webStart {
				matched = true
				break
			}
			have = append(have, s.Web.Start)
		}
		if !matched {
			if len(have) == 0 {
				diffs = append(diffs, fmt.Sprintf("  --web-start is %s, and the file has no web start %s", terminalSafe(f.webStart), where))
			} else {
				differ("web-start", f.webStart, list(have)+" "+where)
			}
		}
	}
	if given["android-package"] {
		var match []config.Service
		var have []string
		for _, s := range cands {
			if s.Android == nil {
				continue
			}
			have = append(have, s.Android.AppPackage)
			if s.Android.AppPackage == f.androidPackage {
				match = append(match, s)
			}
		}
		if len(match) == 0 {
			if len(have) == 0 {
				diffs = append(diffs, fmt.Sprintf("  --android-package is %s, and the file has no Android service %s", terminalSafe(f.androidPackage), where))
			} else {
				differ("android-package", f.androidPackage, list(have)+" "+where)
			}
		} else {
			cands = match
		}
	}
	if given["android-apk"] {
		var have []string
		matched := false
		for _, s := range cands {
			if s.Android == nil || s.Android.APK == "" {
				continue
			}
			if s.Android.APK == f.androidAPK {
				matched = true
				break
			}
			have = append(have, s.Android.APK)
		}
		if !matched {
			if len(have) == 0 {
				diffs = append(diffs, fmt.Sprintf("  --android-apk is %s, and the file has no Android APK %s", terminalSafe(f.androidAPK), where))
			} else {
				differ("android-apk", f.androidAPK, list(have)+" "+where)
			}
		}
	}
	if given["android-reset"] {
		var have []string
		matched := false
		for _, s := range cands {
			if s.Android == nil || s.Android.Reset == "" {
				continue
			}
			if s.Android.Reset == f.androidReset {
				matched = true
				break
			}
			have = append(have, s.Android.Reset)
		}
		if !matched {
			if len(have) == 0 {
				diffs = append(diffs, fmt.Sprintf("  --android-reset is %s, and the file has no Android reset %s", terminalSafe(f.androidReset), where))
			} else {
				differ("android-reset", f.androidReset, list(have)+" "+where)
			}
		}
	}

	if given["auth-header"] || given["auth-value"] || given["token-env"] {
		name, err := pickAuthProfile(cfg, profileFlag)
		if err != nil {
			return nil, err
		}
		prof := cfg.AuthProfiles[name]
		at := "for the auth profile " + terminalSafe(name)
		if given["auth-header"] {
			switch {
			case prof.Session == nil:
				differ("auth-header", f.authHeader, "no session "+at)
			case !strings.EqualFold(prof.Session.Header, f.authHeader):
				differ("auth-header", f.authHeader, terminalSafe(prof.Session.Header)+" "+at)
			}
		}
		if given["auth-value"] && (prof.Session == nil || prof.Session.Value != f.authValue) {
			diffs = append(diffs, "  --auth-value differs from the file "+at)
		}
		if given["token-env"] {
			ref := prof.Secrets["TOKEN"]
			if ref != "env:"+f.tokenEnv {
				have := "a secret that is not an environment variable"
				if n, ok := strings.CutPrefix(ref, "env:"); ok {
					have = n
				} else if ref == "" {
					have = "no TOKEN secret"
				}
				differ("token-env", f.tokenEnv, have+" "+at)
			}
		}
	}
	if given["account"] {
		accounts, err := parseAccounts(f.accounts)
		if err != nil {
			return nil, err
		}
		for _, a := range accounts {
			prof, ok := cfg.AuthProfiles[a.name]
			switch ref := prof.Secrets["TOKEN"]; {
			case !ok:
				diffs = append(diffs, fmt.Sprintf("  --account %s is not an auth profile in the file", terminalSafe(a.name)))
			case ref != "env:"+a.env:
				diffs = append(diffs, fmt.Sprintf("  --account %s uses %s, and the file has %s", terminalSafe(a.name), terminalSafe(a.env), terminalSafe(ref)))
			}
		}
	}
	if given["describe"] {
		var known []account
		for name := range cfg.AuthProfiles {
			known = append(known, account{name: name})
		}
		described, err := parseDescribe(f.describe, known)
		if err != nil {
			return nil, err
		}
		for name, text := range described {
			if have := cfg.AuthProfiles[name].Description; have != text {
				diffs = append(diffs, fmt.Sprintf("  --describe %s is %s, and the file has %s", terminalSafe(name), terminalSafe(text), valueOr(terminalSafe(have), "no description")))
			}
		}
	}
	if given["web-user"] || given["web-password-env"] {
		var known []account
		for name := range cfg.AuthProfiles {
			known = append(known, account{name: name})
		}
		signIns, err := parseWebSignIns(f.webUsers, f.webPasswordEnvs, known)
		if err != nil {
			return nil, err
		}
		for name, want := range signIns {
			have := cfg.AuthProfiles[name].Web
			switch {
			case have == nil:
				diffs = append(diffs, fmt.Sprintf("  --web-user %s is %s, and the file has no web sign-in for it", terminalSafe(name), terminalSafe(want.User)))
			case have.User != want.User:
				diffs = append(diffs, fmt.Sprintf("  --web-user %s is %s, and the file has %s", terminalSafe(name), terminalSafe(want.User), terminalSafe(have.User)))
			case have.Password != want.Password:
				diffs = append(diffs, fmt.Sprintf("  --web-password-env %s uses %s, and the file has %s", terminalSafe(name), terminalSafe(want.PasswordEnv()), terminalSafe(have.PasswordEnv())))
			}
		}
	}
	slices.Sort(diffs)
	return diffs, nil
}

func initFlagsDiffer(diffs []string, advice string) error {
	return fmt.Errorf("%s exists and differs from the flags:\n%s\n%s", configFileName, strings.Join(diffs, "\n"), advice)
}
