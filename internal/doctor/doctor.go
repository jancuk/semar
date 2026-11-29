// Package doctor audits machine and repository readiness for Semar across backend, web, and Android,
// and optionally fixes missing local prerequisites such as .semar/.gitignore and UiAutomator2 server APKs.
package doctor

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jancuk/semar/internal/build"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/engine/mobile/android"
	"github.com/jancuk/semar/internal/engine/mobile/webdriver"
	"github.com/jancuk/semar/internal/engine/web"
	"github.com/jancuk/semar/internal/flow"
	"github.com/jancuk/semar/internal/journey"
	"github.com/jancuk/semar/internal/keychain"
	"github.com/jancuk/semar/internal/script"
	"github.com/jancuk/semar/internal/secret"
)

const (
	StateOK      = "ok"
	StateMissing = "missing"
	StateWarn    = "warn"
	StateInfo    = "info"
	StateFixed   = "fixed"

	probeTimeout = 5 * time.Second
)

// Check is one line of a doctor audit.
type Check struct {
	Category string `json:"category"`
	State    string `json:"state"`
	Message  string `json:"message"`
	Fix      string `json:"fix,omitempty"`
}

// Report is the structured result of a doctor audit.
type Report struct {
	Dir     string  `json:"dir"`
	Env     string  `json:"env,omitempty"`
	Checks  []Check `json:"checks"`
	Missing int     `json:"missing"`
	Fixed   int     `json:"fixed,omitempty"`
}

func (r *Report) add(category, state, message, fix string) {
	r.Checks = append(r.Checks, Check{
		Category: category,
		State:    state,
		Message:  message,
		Fix:      fix,
	})
	switch state {
	case StateMissing:
		r.Missing++
	case StateFixed:
		r.Fixed++
	}
}

// Options configures a doctor audit. Nil lookups default to real OS/network operations.
type Options struct {
	Dir           string
	Env           string
	Fix           bool
	Home          string
	LookupEnv     func(string) (string, bool)
	Keychain      keychain.Store
	HTTP          *http.Client
	APKBaseURL    string
	APKSpecs      []APKSpec // nil uses ServerAPKs
	FindChrome    func(string) (string, error)
	FindADB       func(func(string) (string, bool), string) (string, error)
	ADBRunner     android.Runner
	CheckProvider func(ctx context.Context, cfg config.Config) *Check
	HasWebSteps   func(dir string) bool
	HasMobSteps   func(dir string) bool
}

// Run audits repository config, secrets, services, Chrome, Android, and planning provider.
func Run(ctx context.Context, opts Options) Report {
	if opts.Dir == "" {
		opts.Dir = "."
	}
	if opts.LookupEnv == nil {
		opts.LookupEnv = os.LookupEnv
	}
	if opts.FindChrome == nil {
		opts.FindChrome = web.FindChrome
	}
	if opts.FindADB == nil {
		opts.FindADB = android.FindADB
	}
	if opts.ADBRunner == nil {
		opts.ADBRunner = android.ExecRunner{}
	}
	specs := opts.APKSpecs
	if len(specs) == 0 {
		specs = ServerAPKs
	}

	rep := Report{Dir: opts.Dir, Env: opts.Env}

	cfg, err := config.Load(opts.Dir)
	if err != nil {
		rep.add("repo", StateMissing, fmt.Sprintf(".semar/semar.yaml could not be loaded: %v", err), "Run semar init (or semar init --auto)")
		checkChromeGeneral(&rep, opts)
		return rep
	}
	rep.add("repo", StateOK, ".semar/semar.yaml is valid", "")

	checkGitignore(&rep, opts)

	envNames, ok := selectEnvironments(&rep, cfg, opts.Env)
	if !ok {
		return rep
	}

	checkSecrets(&rep, opts, cfg)
	checkServices(ctx, &rep, opts, cfg, envNames)
	if opts.CheckProvider != nil {
		if ch := opts.CheckProvider(ctx, cfg); ch != nil {
			rep.add(ch.Category, ch.State, ch.Message, ch.Fix)
		}
	}
	checkWeb(&rep, opts, cfg, envNames)
	checkAndroid(ctx, &rep, opts, cfg, envNames, specs)
	return rep
}

func checkGitignore(rep *Report, opts Options) {
	if root, err := os.OpenRoot(opts.Dir); err == nil {
		info, lerr := root.Lstat(".semar/.gitignore")
		_ = root.Close()
		if lerr == nil && info.Mode().IsRegular() {
			rep.add("repo", StateOK, ".semar/.gitignore is present", "")
			return
		}
	}
	if opts.Fix {
		if err := config.EnsureGitignore(opts.Dir); err != nil {
			rep.add("repo", StateMissing, fmt.Sprintf("could not create .semar/.gitignore: %v", err), "")
			return
		}
		rep.add("repo", StateFixed, "created .semar/.gitignore", "")
		return
	}
	rep.add("repo", StateWarn, ".semar/.gitignore is missing", "Run semar doctor --fix")
}

func selectEnvironments(rep *Report, cfg config.Config, filter string) ([]string, bool) {
	if filter != "" {
		if _, ok := cfg.Environments[filter]; !ok {
			known := slices.Sorted(maps.Keys(cfg.Environments))
			rep.add("repo", StateMissing, fmt.Sprintf("unknown environment %q (known: %s)", filter, strings.Join(known, ", ")), "")
			return nil, false
		}
		return []string{filter}, true
	}
	return slices.Sorted(maps.Keys(cfg.Environments)), true
}

func checkSecrets(rep *Report, opts Options, cfg config.Config) {
	seen := map[string]bool{}
	names := slices.Sorted(maps.Keys(cfg.AuthProfiles))
	if i := slices.Index(names, "default"); i > 0 {
		names = slices.Concat([]string{"default"}, slices.Delete(names, i, i+1))
	}
	checkOne := func(envName, role string) {
		if envName == "" || seen[envName] {
			return
		}
		seen[envName] = true
		_, src, ok := secret.LookupWithKeychain(opts.LookupEnv, opts.Keychain, envName)
		if ok {
			rep.add("secrets", StateOK, fmt.Sprintf("%s is set (%s)", envName, src), "")
			return
		}
		rep.add("secrets", StateMissing, fmt.Sprintf("%s is not set (%s)", envName, role), fmt.Sprintf("export %s=<value> or run semar auth set %s", envName, envName))
	}
	for _, name := range names {
		prof := cfg.AuthProfiles[name]
		for _, key := range slices.Sorted(maps.Keys(prof.Secrets)) {
			if envName, ok := strings.CutPrefix(prof.Secrets[key], "env:"); ok {
				checkOne(envName, fmt.Sprintf("token of account %q", name))
			}
		}
		if prof.Web != nil {
			checkOne(prof.Web.PasswordEnv(), fmt.Sprintf("web password of account %q", name))
		}
	}
	for _, envName := range flow.SecretEnvNames(opts.Dir) {
		checkOne(envName, "flow secret")
	}
	for _, envName := range scriptSecretEnvNames(opts.Dir) {
		checkOne(envName, "script secret")
	}
}

func scriptSecretEnvNames(repo string) []string {
	if repo == "" {
		return nil
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil
	}
	defer root.Close()
	const maxScriptBytes = 1 << 20
	var names []string
	_ = fs.WalkDir(root.FS(), ".semar/store/scripts", func(rel string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() || !strings.HasSuffix(rel, ".yaml") {
			return nil
		}
		f, err := root.Open(rel)
		if err != nil {
			return nil
		}
		data, rerr := io.ReadAll(io.LimitReader(f, maxScriptBytes+1))
		_ = f.Close()
		if rerr != nil || len(data) > maxScriptBytes {
			return nil
		}
		sc, err := script.Parse(data, rel)
		if err != nil {
			return nil
		}
		for _, st := range sc.Steps {
			var refs []string
			if st.Web != nil && st.Web.Secret != "" {
				refs = append(refs, st.Web.Secret)
			}
			if st.Mobile != nil && st.Mobile.Secret != "" {
				refs = append(refs, st.Mobile.Secret)
			}
			for _, ref := range refs {
				if name, ok := strings.CutPrefix(ref, "env:"); ok && name != "" && !slices.Contains(names, name) {
					names = append(names, name)
				}
			}
		}
		return nil
	})
	return names
}

func probeHTTPClient(c *http.Client) *http.Client {
	if c == nil {
		return &http.Client{Timeout: probeTimeout}
	}
	return c
}

func checkServices(ctx context.Context, rep *Report, opts Options, cfg config.Config, envNames []string) {
	probeHTTP := probeHTTPClient(opts.HTTP)
	noRedirectHTTP := *probeHTTP
	noRedirectHTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for _, envName := range envNames {
		env := cfg.Environments[envName]
		if env.Kind == config.KindProduction && opts.Env == "" {
			continue
		}
		prober := build.NewHTTP(env.Services, probeHTTP)
		for _, s := range env.Services {
			if s.Build != nil {
				b, err := prober.Probe(ctx, s.Name)
				if err != nil {
					rep.add("services", StateMissing, fmt.Sprintf("%s: %s did not answer build probe at %s: %v", envName, s.Name, s.Build.URL, err), "Start the service or correct build.url")
					continue
				}
				rep.add("services", StateOK, fmt.Sprintf("%s: %s answers, build %s", envName, s.Name, b.Commit[:min(7, len(b.Commit))]), "")
				continue
			}
			if s.BaseURL == "" {
				if s.Android != nil && s.Android.APK != "" {
					rep.add("services", StateOK, fmt.Sprintf("%s: %s is an Android app (apk %s)", envName, s.Name, s.Android.APK), "")
				} else {
					rep.add("services", StateOK, fmt.Sprintf("%s: %s is a standalone Android app", envName, s.Name), "")
				}
				continue
			}
			cctx, cancel := context.WithTimeout(ctx, probeTimeout)
			req, err := http.NewRequestWithContext(cctx, http.MethodGet, s.BaseURL, nil)
			if err == nil {
				var resp *http.Response
				if resp, err = noRedirectHTTP.Do(req); err == nil {
					resp.Body.Close()
				}
			}
			cancel()
			if err != nil {
				rep.add("services", StateMissing, fmt.Sprintf("%s: %s did not answer at %s", envName, s.Name, s.BaseURL), "Start the service or correct baseUrl")
				continue
			}
			rep.add("services", StateOK, fmt.Sprintf("%s: %s answers at %s", envName, s.Name, s.BaseURL), "")
		}
	}
}

func checkChromeGeneral(rep *Report, opts Options) {
	if path, err := opts.FindChrome(""); err == nil {
		rep.add("web", StateOK, fmt.Sprintf("Chrome is at %s", path), "")
	} else {
		rep.add("web", StateInfo, "Chrome was not found", "Install Chrome/Chromium if you plan to test web surfaces")
	}
}

func checkWeb(rep *Report, opts Options, cfg config.Config, envNames []string) {
	needWeb := false
	configured := ""
	for _, envName := range envNames {
		env := cfg.Environments[envName]
		if configured == "" && env.Web.Chrome != "" {
			configured = env.Web.Chrome
		}
		for _, s := range env.Services {
			if s.Web != nil {
				needWeb = true
			}
		}
	}
	if !needWeb && opts.HasWebSteps != nil && opts.HasWebSteps(opts.Dir) {
		needWeb = true
	}
	if !needWeb {
		js, _, _ := journey.Load(opts.Dir)
		for _, j := range js {
			if slices.ContainsFunc(j.Legs, func(l domain.Leg) bool { return l.Surface == domain.SurfaceWeb }) {
				needWeb = true
				break
			}
		}
	}
	if !needWeb {
		return
	}
	if path, err := opts.FindChrome(configured); err != nil {
		rep.add("web", StateMissing, "Chrome was not found", "Install Chrome or set environments.<env>.web.chrome")
	} else {
		rep.add("web", StateOK, fmt.Sprintf("Chrome is at %s", path), "")
	}
}

func checkAndroid(ctx context.Context, rep *Report, opts Options, cfg config.Config, envNames []string, specs []APKSpec) {
	hasAndroidService := false
	for _, envName := range envNames {
		env := cfg.Environments[envName]
		if env.Kind == config.KindProduction {
			continue
		}
		for _, s := range env.Services {
			if s.Android != nil {
				hasAndroidService = true
				break
			}
		}
	}
	hasAndroidTests := opts.HasMobSteps != nil && opts.HasMobSteps(opts.Dir)
	if !hasAndroidTests {
		js, _, _ := journey.Load(opts.Dir)
		for _, j := range js {
			if slices.ContainsFunc(j.Legs, func(l domain.Leg) bool { return l.Surface == domain.SurfaceAndroid }) {
				hasAndroidTests = true
				break
			}
		}
	}
	if !hasAndroidService && !hasAndroidTests {
		return
	}
	if !hasAndroidService && hasAndroidTests {
		rep.add("android", StateMissing, "Android scenarios or journeys exist, but no test environment configures an Android service", "Add android.appPackage to a service in .semar/semar.yaml")
		return
	}

	adbChecked := false
	var adbBin string
	for _, envName := range envNames {
		env := cfg.Environments[envName]
		if env.Kind == config.KindProduction {
			continue
		}
		var apps []config.Service
		for _, s := range env.Services {
			if s.Android != nil {
				apps = append(apps, s)
			}
		}
		if len(apps) == 0 {
			continue
		}
		if env.Android.Remote() {
			checkAndroidRemote(ctx, rep, opts, envName, env)
			continue
		}
		if !adbChecked {
			adbChecked = true
			bin, err := opts.FindADB(opts.LookupEnv, opts.Dir)
			if err != nil {
				rep.add("android", StateMissing, fmt.Sprintf("adb was not found: %v", err), "Install Android Platform-Tools and add adb to PATH")
				continue
			}
			adbBin = bin
			rep.add("android", StateOK, fmt.Sprintf("adb is at %s", bin), "")
		}
		if adbBin == "" {
			continue
		}
		serial := checkAndroidDevice(ctx, rep, opts, envName, env, adbBin)
		checkAndroidAPKs(ctx, rep, opts, envName, env, adbBin, serial, specs)
		checkAndroidActivities(ctx, rep, opts, envName, apps, adbBin, serial)
	}
}

func checkAndroidRemote(ctx context.Context, rep *Report, opts Options, envName string, env config.Environment) {
	c := webdriver.New(env.Android.ServerURL)
	c.HTTP = probeHTTPClient(opts.HTTP)
	for _, f := range []struct {
		ref string
		to  *string
	}{{env.Android.ServerUser, &c.User}, {env.Android.ServerKey, &c.Key}} {
		if name, ok := strings.CutPrefix(f.ref, "env:"); ok {
			v, _, found := secret.LookupWithKeychain(opts.LookupEnv, opts.Keychain, name)
			if !found || v == "" {
				rep.add("android", StateMissing, fmt.Sprintf("%s: %s is not set", envName, name), fmt.Sprintf("export %s=<value> or run semar auth set %s", name, name))
				return
			}
			*f.to = v
		}
	}
	cctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	st, err := c.Status(cctx)
	switch {
	case err != nil:
		rep.add("android", StateMissing, fmt.Sprintf("%s: device server at %s did not answer: %v", envName, env.Android.ServerURL, err), "")
	case !st.Ready:
		rep.add("android", StateMissing, fmt.Sprintf("%s: device server at %s is not ready", envName, env.Android.ServerURL), "")
	default:
		rep.add("android", StateOK, fmt.Sprintf("%s: device server at %s answers", envName, env.Android.ServerURL), "")
	}
}

func checkAndroidDevice(ctx context.Context, rep *Report, opts Options, envName string, env config.Environment, bin string) string {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := opts.ADBRunner.Quiet(cctx, bin, "start-server"); err != nil {
		rep.add("android", StateMissing, fmt.Sprintf("%s: adb server could not be started: %v", envName, err), "")
		return ""
	}
	out, err := opts.ADBRunner.Output(cctx, bin, "devices", "-l")
	if err != nil {
		rep.add("android", StateMissing, fmt.Sprintf("%s: adb could not list devices: %v", envName, err), "")
		return ""
	}
	want := env.Android.Device
	if v, ok := opts.LookupEnv("ANDROID_SERIAL"); ok && v != "" {
		want = v
	}
	dev, un := android.ChooseDevice(android.ParseDevices(string(out)), want)
	if un != nil {
		rep.add("android", StateMissing, fmt.Sprintf("%s: %s", envName, un.Reason), "Start an Android emulator or connect a device")
		return ""
	}
	rep.add("android", StateOK, fmt.Sprintf("%s: device %s is ready", envName, dev.Serial), "")
	return dev.Serial
}

func checkAndroidAPKs(ctx context.Context, rep *Report, opts Options, envName string, env config.Environment, bin, serial string, specs []APKSpec) {
	if env.Android.UIAutomator2ServerAPK != "" {
		files := []string{
			build.APKPath(opts.Dir, env.Android.UIAutomator2ServerAPK),
			build.APKPath(opts.Dir, env.Android.UIAutomator2ServerTestAPK),
		}
		ok := true
		for _, f := range files {
			if info, err := os.Stat(f); err != nil || !info.Mode().IsRegular() {
				ok = false
			}
		}
		if ok {
			rep.add("android", StateOK, fmt.Sprintf("%s: UiAutomator2 server APKs are at %s", envName, filepath.Dir(files[0])), "")
			return
		}
		rep.add("android", StateMissing, fmt.Sprintf("%s: configured UiAutomator2 server APKs were not found", envName), "Check uiautomator2ServerApk and uiautomator2ServerTestApk paths")
		return
	}

	if ok, _ := verifyServerAPKs(opts.Home, specs); ok {
		rep.add("android", StateOK, fmt.Sprintf("%s: UiAutomator2 server APKs verified (SHA-256) at %s", envName, filepath.Join(opts.Home, "android")), "")
		return
	}

	if serial != "" {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		present := true
		for _, pkg := range []string{"io.appium.uiautomator2.server", "io.appium.uiautomator2.server.test"} {
			out, err := opts.ADBRunner.Output(cctx, bin, "-s", serial, "shell", "'pm' 'path' '"+pkg+"'")
			if err != nil || !strings.Contains(string(out), "package:") {
				present = false
			}
		}
		cancel()
		if present {
			rep.add("android", StateOK, fmt.Sprintf("%s: UiAutomator2 server is already installed on %s", envName, serial), "")
			return
		}
	}

	if opts.Fix {
		downloaded, err := downloadServerAPKs(ctx, opts.Home, opts.HTTP, opts.APKBaseURL, specs)
		if err != nil {
			rep.add("android", StateMissing, fmt.Sprintf("%s: failed to download UiAutomator2 server APKs: %v", envName, err), "")
			return
		}
		rep.add("android", StateFixed, fmt.Sprintf("%s: downloaded and verified UiAutomator2 server APKs (%s)", envName, strings.Join(downloaded, ", ")), "")
		return
	}

	_, detail := verifyServerAPKs(opts.Home, specs)
	rep.add("android", StateMissing, fmt.Sprintf("%s: UiAutomator2 server APKs not ready (%s)", envName, detail), "Run semar doctor --fix to download pinned v10.6.6 APKs")
}

func checkAndroidActivities(ctx context.Context, rep *Report, opts Options, envName string, apps []config.Service, bin, serial string) {
	if serial == "" {
		return
	}
	for _, s := range apps {
		a := s.Android
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		res, err := android.CheckActivity(cctx, opts.ADBRunner, bin, serial, a.AppPackage, a.AppActivity)
		cancel()
		switch {
		case err != nil:
			rep.add("android", StateMissing, fmt.Sprintf("%s: could not check activity of %s: %v", envName, s.Name, err), "")
		case !res.Installed && a.APK != "":
			rep.add("android", StateInfo, fmt.Sprintf("%s: %s (%s) is not installed yet; Semar installs %s on first run", envName, s.Name, a.AppPackage, a.APK), "")
		case !res.Installed:
			rep.add("android", StateInfo, fmt.Sprintf("%s: %s (%s) is not installed on %s", envName, s.Name, a.AppPackage, serial), "Install the app or set android.apk")
		case res.Component != "":
			rep.add("android", StateOK, fmt.Sprintf("%s: %s starts %s", envName, s.Name, res.Component), "")
		default:
			rep.add("android", StateMissing, fmt.Sprintf("%s: activity %s not found in %s", envName, a.AppActivity, a.AppPackage), "Set android.appActivity or leave it empty")
		}
	}
}
