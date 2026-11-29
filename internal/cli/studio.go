package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jancuk/semar/internal/apirec"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/detect"
	"github.com/jancuk/semar/internal/doctor"
	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/fixture"
	"github.com/jancuk/semar/internal/flow"
	"github.com/jancuk/semar/internal/idcheck"
	"github.com/jancuk/semar/internal/journey"
	"github.com/jancuk/semar/internal/keychain"
	"github.com/jancuk/semar/internal/mcpinstall"
	"github.com/jancuk/semar/internal/mcpkit"
	"github.com/jancuk/semar/internal/repro"
	"github.com/jancuk/semar/internal/secret"
	"github.com/jancuk/semar/internal/smoke"
	"github.com/jancuk/semar/internal/studio"
	"github.com/jancuk/semar/internal/workflowmcp"
)

// studioTabs are the tabs that --tab takes.
var studioTabs = []string{"setup", "record", "run", "reports"}

type studioFlags struct {
	dir    string
	port   int
	noOpen bool
	tab    string
}

func newStudioCommand(o options) *cobra.Command {
	var f studioFlags
	cmd := &cobra.Command{
		Use:   "studio [environment]",
		Short: "Open the local control center: set up, record, run, and read reports for the backend, the web, and mobile",
		Long: "Serve the control center on this machine and print its address. It has four tabs: Setup & Doctor (the audit of the machine, the one-click download of the UiAutomator2 server files, services, environments, accounts, secrets in the keychain, and the MCP config of your IDE), Record (a device, an API proxy, and a Chrome window), Run & Smoke (scenarios, the OpenAPI contract check, and locator repair), and Reports (the runs, each report, and a redacted bug bundle).\n" +
			"It serves on the loopback address only, behind a token that the printed address carries, until you press Ctrl+C. Anyone who has the address can act on your device and your repository. semar record --ui and semar mcp --studio are unchanged.\n" +
			"A run and a recording that a click starts follow the same rules as the terminal: a production or read-only environment is refused, secrets are never shown, and nothing is downloaded unless you click for it.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			envArg := ""
			if len(args) == 1 {
				envArg = args[0]
			}
			return runStudio(cmd.Context(), cmd, o, f, envArg)
		},
	}
	cmd.Flags().IntVar(&f.port, "port", 0, "the port on this machine; the default is one that is free")
	cmd.Flags().BoolVar(&f.noOpen, "no-open", false, "print the address and do not open a browser")
	cmd.Flags().StringVar(&f.tab, "tab", "setup", "the tab to open on: "+strings.Join(studioTabs, ", "))
	addDirFlag(cmd, &f.dir)
	return cmd
}

func runStudio(ctx context.Context, cmd *cobra.Command, o options, f studioFlags, envArg string) error {
	if !slices.Contains(studioTabs, f.tab) {
		return fmt.Errorf("--tab %q is not a tab: choose %s", f.tab, strings.Join(studioTabs, ", "))
	}
	if f.port < 0 || f.port > 65535 {
		return fmt.Errorf("--port %d is not a port", f.port)
	}
	repo, err := filepath.Abs(f.dir)
	if err != nil {
		return err
	}
	b := &studioBackend{o: o, f: recordTestFlags{dir: repo, ui: true, port: f.port, noOpen: f.noOpen}, envArg: envArg}
	ctrl := newStudioControl(o, repo, envArg)
	deps := ctrl.deps()
	deps.Tab = f.tab
	srv, err := studio.New(studio.Deps{
		Repo: repo, Status: b.status, NewSession: b.newSession, Verify: b.verify,
		Inspector: &lazyInspector{o: o, repo: repo}, TicketOf: groupOf, Recordable: b.recordable,
		Control: deps,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, StopSignals()...)
	defer stop()
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(f.port)))
	if err != nil {
		return fmt.Errorf("listen on 127.0.0.1 port %d: %w", f.port, err)
	}
	out, errw := cmd.OutOrStdout(), cmd.ErrOrStderr()
	address := fmt.Sprintf("http://%s/#token=%s&tab=%s", ln.Addr(), srv.Token(), f.tab)
	fmt.Fprintln(out, address)
	fmt.Fprintln(errw, "semar: the control center runs until you press Ctrl+C. Anyone who has the address above can act on your device and your repository.")
	if !f.noOpen {
		if err := o.OpenBrowser(address); err != nil {
			fmt.Fprintf(errw, "semar: no browser was opened (%v); open the address above yourself\n", err)
		}
	}
	return srv.Serve(ctx, ln)
}

// studioControl is what the control center asks of the command. It reuses what the terminal commands and
// the workflow MCP tools do, so the studio has no logic of its own for them.
type studioControl struct {
	o      options
	repo   string
	envArg string
	w      *mcpWiring
	wf     *mcpWorkflowBackend
}

func newStudioControl(o options, repo, envArg string) *studioControl {
	w := &mcpWiring{
		Ctx: context.Background(), Opts: o, Dir: repo, EnvName: envArg, LookupEnv: o.LookupEnv,
		Scrubber: mcpkit.NewScrubber(nil), Secrets: o.secrets(),
	}
	return &studioControl{o: o, repo: repo, envArg: envArg, w: w, wf: &mcpWorkflowBackend{w: w, maxOutputBytes: mcpWorkflowMaxOutputBytes}}
}

func (c *studioControl) scrub(s string) string { return c.w.Scrubber.Text(s) }

func (c *studioControl) scrubErr(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(c.scrub(err.Error()))
}

func (c *studioControl) deps() *studio.ControlDeps {
	return &studio.ControlDeps{
		Detect: c.detect, Doctor: c.doctor, FixAPKs: c.fixAPKs,
		AddService: c.addService, AddEnv: c.addEnv, AddAccount: c.addAccount,
		AuthKeys: c.authKeys, AuthSet: c.authSet, AuthRemove: c.authRemove,
		MCPInstall: c.mcpInstall,
		NewProxy:   c.newProxy, SaveProxy: c.saveProxy, WebRecord: c.webRecord,
		Catalog: c.catalog, Run: c.run, Smoke: c.smoke,
		RepairList: c.repairList, RepairApply: c.repairApply, ReproExport: c.reproExport,
	}
}

// --- setup ---

func (c *studioControl) detect(ctx context.Context) (studio.DetectView, error) {
	v := studio.DetectView{Surfaces: []string{}, Clients: []studio.ClientView{}}
	res, err := detect.Detect(ctx, c.repo, detect.Options{LookupEnv: c.o.LookupEnv})
	if err != nil {
		return v, err
	}
	for _, l := range res.SummaryLines() {
		v.Surfaces = append(v.Surfaces, oneLine(terminalSafe(l)))
	}
	detectOpts := mcpinstall.DetectOptions{LookupEnv: c.o.LookupEnv}
	if home, ok := c.o.LookupEnv("HOME"); ok && home != "" {
		detectOpts.HomeDir = home
	}
	if found, err := mcpinstall.DetectClients(detectOpts); err == nil {
		for _, cl := range found {
			v.Clients = append(v.Clients, studio.ClientView{ID: cl.ID, Name: cl.Name})
		}
	}
	return v, nil
}

func (c *studioControl) doctor(ctx context.Context) (studio.DoctorView, error) {
	out, err := c.wf.Doctor(ctx, workflowmcp.DoctorInput{})
	if err != nil {
		return studio.DoctorView{}, c.scrubErr(err)
	}
	v := studio.DoctorView{Dir: filepath.Base(out.Dir), Env: out.Env, Ready: out.Ready, Missing: out.Missing, Checks: make([]studio.DoctorCheck, len(out.Checks))}
	for i, ch := range out.Checks {
		v.Checks[i] = studio.DoctorCheck{Category: ch.Category, State: ch.State, Message: c.scrub(ch.Message), Fix: c.scrub(ch.Fix)}
	}
	return v, nil
}

// fixAPKs is the one download of the control center, and a person clicked for it.
func (c *studioControl) fixAPKs(ctx context.Context) ([]string, error) {
	home, err := c.o.home()
	if err != nil {
		return nil, err
	}
	return doctor.DownloadServerAPKs(ctx, home, c.o.HTTP, c.o.APKBaseURL)
}

func (c *studioControl) addService(ctx context.Context, r studio.ServiceRequest) (studio.ConfigResult, error) {
	out, err := c.wf.InitService(ctx, workflowmcp.InitServiceInput{
		Name: r.Name, Env: r.Env, BaseURL: r.BaseURL, WebStart: r.WebStart, AndroidPackage: r.AndroidPackage,
		AndroidAPK: r.AndroidAPK, AndroidReset: r.AndroidReset, AuthProfile: r.AuthProfile, TokenEnv: r.TokenEnv, NoToken: r.NoToken,
	})
	if err != nil {
		return studio.ConfigResult{}, err
	}
	return studio.ConfigResult{Path: relTo(c.repo, out.Path), Created: out.Created, Message: strings.Replace(out.Message, out.Path, relTo(c.repo, out.Path), 1)}, nil
}

func relTo(repo, p string) string {
	if rel, err := filepath.Rel(repo, p); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.Base(p)
}

// The edits of the configuration and of the secrets take the lock of the workflow backend, which addService
// (InitService), a run, and a repair already hold, so that no two of them write the same file at once.
func (c *studioControl) addEnv(_ context.Context, r studio.EnvRequest) (studio.ConfigResult, error) {
	c.wf.mu.Lock()
	defer c.wf.mu.Unlock()
	if r.Kind == "" {
		r.Kind = config.KindTest
	}
	path, created, err := config.WriteEnvironment(c.repo, r.Name, config.EnvSpec{Kind: r.Kind, Hosts: r.Hosts, Methods: r.Methods, EffectsMode: r.Effects})
	if err != nil {
		return studio.ConfigResult{}, err
	}
	msg := "Added environment " + r.Name + "."
	if created {
		msg = "Wrote .semar/semar.yaml with environment " + r.Name + "."
	}
	return studio.ConfigResult{Path: relTo(c.repo, path), Created: created, Message: msg}, nil
}

func (c *studioControl) addAccount(_ context.Context, r studio.AccountRequest) (studio.ConfigResult, error) {
	c.wf.mu.Lock()
	defer c.wf.mu.Unlock()
	spec := config.AccountSpec{Description: r.Description, Header: r.AuthHeader, Value: r.AuthValue, TokenEnv: r.TokenEnv, NoToken: r.NoToken}
	if spec.Header == "" {
		spec.Header = defaultAuthHeader
	}
	if spec.Value == "" {
		spec.Value = defaultAuthValue
	}
	if r.WebUser != "" || r.WebPasswordEnv != "" {
		if r.WebUser == "" || r.WebPasswordEnv == "" {
			return studio.ConfigResult{}, errors.New("the web user and the web password variable go together")
		}
		spec.Web = &config.WebSignIn{User: r.WebUser, Password: "env:" + r.WebPasswordEnv}
	}
	path, created, err := config.WriteAccount(c.repo, r.Name, spec)
	if err != nil {
		return studio.ConfigResult{}, err
	}
	return studio.ConfigResult{Path: relTo(c.repo, path), Created: created, Message: "Added account " + r.Name + "."}, nil
}

func (c *studioControl) authKeys() ([]studio.AuthKey, error) {
	home, err := c.o.home()
	if err != nil {
		return nil, err
	}
	idx, err := readAuthIndex(home)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", authIndexFile, err)
	}
	refs := map[string]bool{}
	if cfg, err := config.Load(c.repo); err == nil {
		for _, name := range secretEnvNamesIn(cfg, c.repo) {
			refs[name] = true
		}
	}
	for _, name := range flow.SecretEnvNames(c.repo) {
		refs[name] = true
	}
	for _, name := range scriptSecretEnvNames(c.repo) {
		refs[name] = true
	}
	all := map[string]bool{}
	for n := range idx.Entries {
		all[n] = true
	}
	for n := range refs {
		all[n] = true
	}
	out := []studio.AuthKey{}
	for _, name := range slices.Sorted(maps.Keys(all)) {
		status := "missing"
		// Only the source is asked for: the value is dropped here and goes nowhere.
		if _, src, ok := secret.LookupWithKeychain(c.o.LookupEnv, c.o.Keychain, name); ok {
			status = src
		}
		out = append(out, studio.AuthKey{Name: name, Status: status, Referenced: refs[name]})
	}
	return out, nil
}

func (c *studioControl) authSet(name, value string) error {
	c.wf.mu.Lock()
	defer c.wf.mu.Unlock()
	if err := validateSecretEnvName(name); err != nil {
		return err
	}
	if len(value) > maxSecretBytes {
		return fmt.Errorf("secret exceeds maximum size of %d bytes", maxSecretBytes)
	}
	c.w.AddSecrets(value)
	if err := c.o.Keychain.Set(secret.KeychainKey(name), value); err != nil {
		return err
	}
	home, err := c.o.home()
	if err != nil {
		return err
	}
	return updateAuthIndex(home, func(idx *authIndex) {
		idx.Entries[name] = authIndexEntry{UpdatedAt: c.o.Clock().UTC().Format(time.RFC3339)}
	})
}

func (c *studioControl) authRemove(name string) error {
	c.wf.mu.Lock()
	defer c.wf.mu.Unlock()
	if err := validateSecretEnvName(name); err != nil {
		return err
	}
	if err := c.o.Keychain.Delete(secret.KeychainKey(name)); err != nil && !errors.Is(err, keychain.ErrNotFound) {
		return err
	}
	home, err := c.o.home()
	if err != nil {
		return err
	}
	return updateAuthIndex(home, func(idx *authIndex) { delete(idx.Entries, name) })
}

func (c *studioControl) mcpInstall(ctx context.Context, r studio.MCPInstallRequest) (string, error) {
	scope := r.Scope
	if scope == "" {
		scope = string(mcpinstall.ScopeUser)
	}
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.SetOut(&buf)
	err := runMCPInstall(cmd, c.o, mcpInstallFlags{
		dir: c.repo, client: r.Client, scope: scope, surfaces: strings.Join(r.Surfaces, ","), env: c.envArg,
		rules: r.Rules, dryRun: r.DryRun,
	})
	if err != nil {
		return "", c.scrubErr(err)
	}
	return c.scrub(terminalSafe(buf.String())), nil
}

// --- record ---

func (c *studioControl) newProxy(r studio.ProxyStartRequest) (*studio.ProxyHandle, error) {
	target, service, authProfile := r.Target, r.Service, ""
	var allowed []string
	var red config.Redact
	cfg, err := config.Load(c.repo)
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return nil, err
	case err != nil && c.envArg != "":
		return nil, fmt.Errorf("environment %q requested, but .semar/semar.yaml was not found", c.envArg)
	case err == nil:
		envName, env, err := cfg.Environment(c.envArg)
		if err != nil {
			return nil, err
		}
		switch {
		case env.Kind == config.KindProduction:
			return nil, fmt.Errorf("the environment %q is a production environment, so the API recorder does not run there", envName)
		case env.Effects.Mode == "read_only":
			return nil, fmt.Errorf("the environment %q is read only, so the API recorder does not run there", envName)
		}
		env = withServiceAuth(cfg, env)
		allowed, red = env.Hosts, cfg.Redact
		var svc config.Service
		if s, err := recordService(env, r.Service); err == nil {
			svc = s
			if service == "" {
				service = s.Name
			}
			if target == "" {
				target = s.BaseURL
			}
		} else if r.Service != "" {
			return nil, err
		}
		if _, authProfile, err = recordAccount(cfg, svc, ""); err != nil {
			return nil, err
		}
	}
	if target == "" {
		return nil, errors.New("no upstream target URL: enter one or configure a service")
	}
	if service == "" {
		service = "api"
	}
	listen := r.Listen
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	sess, err := apirec.New(apirec.Options{Target: target, Listen: listen, AllowedHosts: allowed, RedactConfig: red})
	if err != nil {
		return nil, err
	}
	return &studio.ProxyHandle{Session: sess, Service: service, AuthProfile: authProfile, Target: target}, nil
}

// saveProxy writes what the proxy captured, as semar record --api does: the scenario, its script, and
// when asked a fixture. A scenario that exists is never replaced.
func (c *studioControl) saveProxy(_ context.Context, h *studio.ProxyHandle, r studio.ProxySaveRequest) (studio.ProxySaved, error) {
	ticket := r.Ticket
	if ticket == "" {
		ticket = groupOf(r.ID)
	}
	if err := idcheck.Check("ticket", ticket); err != nil {
		return studio.ProxySaved{}, err
	}
	if r.SaveFixture != "" {
		if err := fixture.CheckID(r.SaveFixture); err != nil {
			return studio.ProxySaved{}, err
		}
		if _, err := os.Lstat(filepath.Join(c.repo, ".semar", "fixtures", r.SaveFixture+".yaml")); err == nil {
			return studio.ProxySaved{}, fmt.Errorf("fixture %s exists already", r.SaveFixture)
		}
	}
	if _, err := existingScenario(c.repo, r.ID, false); err != nil {
		return studio.ProxySaved{}, err
	}
	built, err := h.Session.BuildScenario(apirec.ScenarioOptions{
		ID: domain.ScenarioID(r.ID), Ticket: ticket, Title: r.Title, Service: h.Service, AuthProfile: h.AuthProfile,
	})
	if err != nil {
		return studio.ProxySaved{}, fmt.Errorf("nothing was written: %w", err)
	}
	var fxYAML []byte
	if r.SaveFixture != "" {
		owner, _ := c.o.User()
		if owner == "" {
			owner = "team"
		}
		if _, fxYAML, err = h.Session.BuildFixture(apirec.FixtureOptions{
			ID: domain.FixtureID(r.SaveFixture), Service: h.Service, Owner: owner, AuthProfile: h.AuthProfile,
		}); err != nil {
			return studio.ProxySaved{}, fmt.Errorf("nothing was written: save fixture %s: %w", r.SaveFixture, err)
		}
	}
	rel, err := writeAPIScenario(c.repo, ticket, r.ID, built.FeatureBytes, nil)
	if err != nil {
		return studio.ProxySaved{}, err
	}
	if _, _, problems, err := storeScript(c.repo, built.Script); err != nil || len(problems) > 0 {
		_ = removeIn(c.repo, rel)
		if err != nil {
			return studio.ProxySaved{}, fmt.Errorf("store script for %s: %w", r.ID, err)
		}
		return studio.ProxySaved{}, fmt.Errorf("script validation failed: %s", strings.Join(problems, "; "))
	}
	saved := studio.ProxySaved{Steps: len(built.Scenario.Steps), Files: []string{rel}}
	if r.SaveFixture != "" {
		fxRel, err := writeRecordedFixture(c.repo, r.SaveFixture, fxYAML, false)
		if err != nil {
			_ = removeIn(c.repo, rel)
			return studio.ProxySaved{}, err
		}
		saved.Files = append(saved.Files, fxRel)
	}
	return saved, nil
}

// webRecord runs semar record for the web in this process: it opens Chrome and ends when the window is
// closed. It is as untested as a person at a keyboard is: the window needs one.
func (c *studioControl) webRecord(ctx context.Context, r studio.WebRecordRequest) (string, error) {
	args := []string{"record", r.ID}
	if c.envArg != "" {
		args = append(args, c.envArg)
	}
	args = append(args, "--surface", "web", "--dir", c.repo)
	for _, kv := range [][2]string{{"--service", r.Service}, {"--open", r.Open}, {"--as", r.As}} {
		if kv[1] != "" {
			args = append(args, kv[0], kv[1])
		}
	}
	opts := c.o
	opts.Stdin = strings.NewReader("")
	opts.Terminal = func() bool { return false }
	opts.StderrTerminal = func() bool { return false }
	out := newCappedBuffer(mcpWorkflowMaxOutputBytes)
	code := run(ctx, args, out, out, opts)
	text := c.scrub(terminalSafe(out.StringWithMarker("")))
	if code != ExitOK {
		return text, fmt.Errorf("the recording ended with exit code %d", code)
	}
	return text, nil
}

// --- run and smoke ---

func (c *studioControl) catalog() (studio.Catalog, error) {
	cat := studio.Catalog{}
	scs, err := loadAllScenarios(c.repo)
	suites := map[string]bool{}
	for _, sc := range scs {
		cat.Scenarios = append(cat.Scenarios, studio.CatalogScenario{
			ID: string(sc.ID), Title: sc.Title, Surface: string(sc.Surface), Ticket: sc.Ticket, Suites: sc.Suites,
		})
		for _, s := range sc.Suites {
			suites[s] = true
		}
	}
	cat.Suites = slices.Sorted(maps.Keys(suites))
	if js, _, jerr := journey.Load(c.repo); jerr == nil {
		for _, j := range js {
			cat.Journeys = append(cat.Journeys, string(j.ID))
		}
	}
	if cfg, cerr := config.Load(c.repo); cerr == nil {
		cat.Envs = slices.Sorted(maps.Keys(cfg.Environments))
		for _, k := range cfg.Knowledge {
			if k.Kind == config.KnowledgeOpenAPI && k.Path != "" {
				cat.Specs = append(cat.Specs, k.Path)
			}
		}
	}
	return cat, err
}

func (c *studioControl) run(ctx context.Context, r studio.RunRequest) (studio.RunResult, error) {
	out, err := c.wf.Run(ctx, workflowmcp.RunInput{
		Scenarios: r.Scenarios, Suites: r.Suites, All: r.All, Env: r.Env, Retries: r.Retries,
	})
	if err != nil {
		return studio.RunResult{}, c.scrubErr(err)
	}
	res := studio.RunResult{Passed: out.Passed, Code: out.Code, Summary: out.Summary}
	if out.ReportPath != "" {
		if id := filepath.Base(filepath.Dir(out.ReportPath)); idcheck.Check("run ID", id) == nil {
			res.RunID = id
		}
	}
	return res, nil
}

func (c *studioControl) smoke(ctx context.Context, r studio.SmokeRequest) (smoke.Summary, error) {
	f := smokeFlags{spec: c.specPath(r.Spec), env: r.Env, allowWrites: r.AllowWrites, jsonOut: true, dir: c.repo}
	if f.env == "" {
		f.env = c.envArg
	}
	if r.MaxTime != "" {
		d, err := time.ParseDuration(r.MaxTime)
		if err != nil {
			return smoke.Summary{}, err
		}
		f.maxTime = d
	}
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	err := runSmoke(ctx, cmd, c.o, f, r.BaseURL)
	var exit exitError
	if err != nil && !errors.As(err, &exit) {
		return smoke.Summary{}, c.scrubErr(err)
	}
	var sum smoke.Summary
	if buf.Len() == 0 {
		return sum, errors.New("the smoke run produced no result")
	}
	if err := json.Unmarshal(buf.Bytes(), &sum); err != nil {
		return sum, errors.New("the smoke result was not understood")
	}
	return sum, nil
}

// specPath makes the spec of a request, which is a path below the repository as the catalog lists it, a
// path that is right wherever the command was started (semar studio --dir other). An address is kept.
func (c *studioControl) specPath(spec string) string {
	if spec == "" || filepath.IsAbs(spec) || strings.HasPrefix(spec, "http://") || strings.HasPrefix(spec, "https://") {
		return spec
	}
	return filepath.Join(c.repo, filepath.FromSlash(spec))
}

func (c *studioControl) repairList(ctx context.Context, runID string) (string, error) {
	out, err := c.wf.RepairLocator(ctx, workflowmcp.RepairInput{RunID: runID})
	if err != nil {
		return "", c.scrubErr(err)
	}
	return c.scrub(terminalSafe(out.Output)), nil
}

func (c *studioControl) repairApply(ctx context.Context, runID string, apply []string) (string, error) {
	out, err := c.wf.RepairLocator(ctx, workflowmcp.RepairInput{RunID: runID, Apply: apply})
	if err != nil {
		return "", c.scrubErr(err)
	}
	return c.scrub(terminalSafe(out.Output)), nil
}

// reproExport builds the same redacted bundle as semar repro, in memory.
func (c *studioControl) reproExport(ctx context.Context, runID, scenarioID string) (studio.ReproBundle, error) {
	var redCfg config.Redact
	var secretVals []string
	if cfg, err := config.Load(c.repo); err == nil {
		redCfg = cfg.Redact
		resolver := c.o.secrets()
		for _, name := range secretEnvNamesIn(cfg, c.repo) {
			if v, err := resolver.Resolve(ctx, "env:"+name); err == nil && v != "" {
				secretVals = append(secretVals, v)
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return studio.ReproBundle{}, err
	}
	secretVals = append(secretVals, c.w.known()...)
	data, res, err := repro.BuildBytes(ctx, repro.Options{
		RepoDir: c.repo, RunID: runID, ScenarioID: scenarioID, Format: repro.FormatZip, Now: c.o.Clock,
		RedactConfig: redCfg, Secrets: func() []string { return secretVals },
	})
	if err != nil {
		return studio.ReproBundle{}, c.scrubErr(err)
	}
	return studio.ReproBundle{Name: "semar-repro-" + string(res.RunID) + ".zip", Data: data}, nil
}

// removeIn removes a file below the repository that this command wrote, and nothing outside it.
func removeIn(repo, rel string) error {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Remove(filepath.FromSlash(rel))
}
