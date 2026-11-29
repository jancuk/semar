package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/doctor"
	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/keychain"
	"github.com/jancuk/semar/internal/redact"
	"github.com/jancuk/semar/internal/scenario"
	"github.com/jancuk/semar/internal/workflowmcp"
)

const mcpWorkflowMaxOutputBytes = 128 * 1024

func init() { registerMCPSurface("workflow", buildMCPWorkflow) }

func buildMCPWorkflow(w *mcpWiring) (mcpSurfaceResult, error) {
	m := workflowmcp.New(workflowmcp.Options{
		Backend: &mcpWorkflowBackend{w: w, maxOutputBytes: mcpWorkflowMaxOutputBytes},
		Guard:   w.Guard,
		Scrub:   w.Scrubber,
	})
	return mcpSurfaceResult{Tools: m.Tools()}, nil
}

type mcpWorkflowBackend struct {
	w              *mcpWiring
	mu             sync.Mutex
	maxOutputBytes int
}

func (b *mcpWorkflowBackend) outputLimit() int {
	if b.maxOutputBytes > 0 {
		return b.maxOutputBytes
	}
	return mcpWorkflowMaxOutputBytes
}

func (b *mcpWorkflowBackend) resolveEnv(inEnv string) (string, error) {
	req := strings.TrimSpace(inEnv)
	if b.w.EnvName != "" {
		if req != "" && req != b.w.EnvName {
			return "", fmt.Errorf("this MCP server is bound to environment %q and cannot target %q", b.w.EnvName, req)
		}
		return b.w.EnvName, nil
	}
	return req, nil
}

// refuseProtectedEnv loads .semar/semar.yaml (when present) and refuses mutating workflow calls
// targeting a production or read_only environment.
func refuseProtectedEnv(dir, envName string) error {
	if !fileExists(filepath.Join(semarDir(dir), "semar.yaml")) {
		return nil
	}
	cfg, err := config.Load(dir)
	if err != nil {
		return err
	}
	name, env, err := cfg.Environment(envName)
	if err != nil {
		// Let the downstream command report unknown/ambiguous environment errors unless
		// envName explicitly names a protected environment.
		if envName != "" {
			if e, ok := cfg.Environments[envName]; ok {
				name, env = envName, e
			} else {
				return nil
			}
		} else {
			return nil
		}
	}
	if env.Kind == config.KindProduction {
		return fmt.Errorf("refused: environment %q is a production environment", name)
	}
	if env.Effects.Mode == "read_only" {
		return fmt.Errorf("refused: environment %q is read_only", name)
	}
	return nil
}

type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newCappedBuffer(limit int) *cappedBuffer {
	if limit <= 0 {
		limit = mcpWorkflowMaxOutputBytes
	}
	return &cappedBuffer{limit: limit}
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.buf.Len() >= c.limit {
		c.truncated = true
		return len(p), nil
	}
	rem := c.limit - c.buf.Len()
	if len(p) > rem {
		c.buf.Write(p[:rem])
		c.truncated = true
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

func (c *cappedBuffer) StringWithMarker(reportPath string) string {
	s := strings.TrimSpace(c.buf.String())
	if !c.truncated {
		return s
	}
	marker := "... (truncated; see reportPath)"
	if reportPath != "" {
		marker = fmt.Sprintf("... (truncated; see reportPath: %s)", reportPath)
	}
	if s == "" {
		return marker
	}
	return s + "\n" + marker
}

func combineOutput(stdout, stderr string) string {
	switch {
	case stdout != "" && stderr != "":
		return stdout + "\n" + stderr
	case stdout != "":
		return stdout
	default:
		return stderr
	}
}

type recordingKeychain struct {
	inner    keychain.Store
	onSecret func(string)
}

func (r *recordingKeychain) Get(name string) (string, error) {
	v, err := r.inner.Get(name)
	if err == nil && v != "" && r.onSecret != nil {
		r.onSecret(v)
	}
	return v, err
}

func (r *recordingKeychain) Set(name, value string) error { return r.inner.Set(name, value) }
func (r *recordingKeychain) Delete(name string) error     { return r.inner.Delete(name) }

func collectConfigSecretEnvNames(cfg config.Config, dir string) map[string]bool {
	names := map[string]bool{}
	for _, name := range secretEnvNamesIn(cfg, dir) {
		if name != "" {
			names[name] = true
		}
	}
	return names
}

func (b *mcpWorkflowBackend) scrubWithCurrentConfig(cfg *config.Config, s string) string {
	if b.w.Scrubber != nil {
		s = b.w.Scrubber.Text(s)
	}
	if cfg != nil {
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		if red, err := redact.New(cfg.Redact, b.w.known, key); err == nil {
			s = red.Text(s)
		}
	}
	return s
}

func (b *mcpWorkflowBackend) Doctor(ctx context.Context, in workflowmcp.DoctorInput) (workflowmcp.DoctorOutput, error) {
	env, err := b.resolveEnv(in.Env)
	if err != nil {
		return workflowmcp.DoctorOutput{}, err
	}
	home, _ := b.w.Opts.home()
	dir := b.w.Dir
	o := b.w.Opts
	// Strictly read-only: Fix is always false.
	rep := doctor.Run(ctx, doctor.Options{
		Dir:        dir,
		Env:        env,
		Fix:        false,
		Home:       home,
		LookupEnv:  b.w.LookupEnv,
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
	checks := make([]workflowmcp.DoctorCheck, len(rep.Checks))
	for i, ch := range rep.Checks {
		checks[i] = workflowmcp.DoctorCheck{
			Category: ch.Category,
			State:    ch.State,
			Message:  ch.Message,
			Fix:      ch.Fix,
		}
	}
	return workflowmcp.DoctorOutput{
		Dir:     rep.Dir,
		Env:     rep.Env,
		Ready:   rep.Missing == 0,
		Missing: rep.Missing,
		Checks:  checks,
	}, nil
}

func (b *mcpWorkflowBackend) Status(ctx context.Context, in workflowmcp.StatusInput) (workflowmcp.StatusOutput, error) {
	env, err := b.resolveEnv(in.Env)
	if err != nil {
		return workflowmcp.StatusOutput{}, err
	}
	stdout := newCappedBuffer(b.outputLimit())
	stderr := newCappedBuffer(b.outputLimit())
	rep, err := computeAndPrintStatus(ctx, stdout, stderr, b.w.Opts, statusFlags{
		dir:     b.w.Dir,
		env:     env,
		tickets: in.Tickets,
		all:     in.All,
		run:     in.Run,
	})
	code := ExitOK
	if err != nil {
		var exit exitError
		if errors.As(err, &exit) {
			code = exit.code
		} else {
			return workflowmcp.StatusOutput{}, err
		}
	}
	summary := combineOutput(stdout.StringWithMarker(""), stderr.StringWithMarker(""))
	return workflowmcp.StatusOutput{
		Ship:       code == ExitOK,
		Code:       code,
		Failing:    rep.Failing,
		Open:       rep.Open,
		Deferred:   rep.Deferred,
		ShipReason: rep.ShipReason,
		Summary:    summary,
	}, nil
}

func (b *mcpWorkflowBackend) Run(ctx context.Context, in workflowmcp.RunInput) (workflowmcp.RunOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	env, err := b.resolveEnv(in.Env)
	if err != nil {
		return workflowmcp.RunOutput{}, err
	}
	if err := refuseProtectedEnv(b.w.Dir, env); err != nil {
		return workflowmcp.RunOutput{}, err
	}
	for _, name := range in.Suites {
		if !scenario.SuiteName.MatchString(name) {
			return workflowmcp.RunOutput{}, fmt.Errorf("the suite name %q must have lower-case letters, digits, and - only", name)
		}
	}
	f := runFlags{
		dir:       b.w.Dir,
		env:       env,
		scenarios: in.Scenarios,
		suites:    in.Suites,
		all:       in.All,
		builds:    in.Builds,
		ci:        true,
		noPlan:    true,
	}
	if in.Retries != nil {
		if *in.Retries < 0 || *in.Retries > config.MaxRetries {
			return workflowmcp.RunOutput{}, fmt.Errorf("retries must be between 0 and %d", config.MaxRetries)
		}
		f.retries = *in.Retries
		f.retriesSet = true
	}
	var reportPath string
	f.done = func(fin finishedRun) {
		if fin.reportPath != "" {
			reportPath = fin.reportPath
		}
	}

	var curCfg *config.Config
	var secretEnvNames map[string]bool
	if fileExists(filepath.Join(semarDir(b.w.Dir), "semar.yaml")) {
		if loaded, loadErr := config.Load(b.w.Dir); loadErr == nil {
			curCfg = &loaded
			secretEnvNames = collectConfigSecretEnvNames(loaded, b.w.Dir)
		}
	}

	runOpts := b.w.Opts
	runOpts.Stdin = strings.NewReader("")
	runOpts.Terminal = func() bool { return false }
	runOpts.StderrTerminal = func() bool { return false }
	if origLookup := runOpts.LookupEnv; origLookup != nil && len(secretEnvNames) > 0 {
		runOpts.LookupEnv = func(name string) (string, bool) {
			v, ok := origLookup(name)
			if ok && secretEnvNames[name] && v != "" {
				b.w.AddSecrets(v)
			}
			return v, ok
		}
	}
	if runOpts.Keychain != nil {
		runOpts.Keychain = &recordingKeychain{
			inner:    runOpts.Keychain,
			onSecret: func(v string) { b.w.AddSecrets(v) },
		}
	}

	stdout := newCappedBuffer(b.outputLimit())
	stderr := newCappedBuffer(b.outputLimit())
	err = runDaily(ctx, stdout, stderr, runOpts, f)
	code := ExitOK
	if err != nil {
		var exit exitError
		if errors.As(err, &exit) {
			code = exit.code
		} else {
			return workflowmcp.RunOutput{}, errors.New(b.scrubWithCurrentConfig(curCfg, err.Error()))
		}
	}
	summary := combineOutput(stdout.StringWithMarker(reportPath), stderr.StringWithMarker(reportPath))
	summary = b.scrubWithCurrentConfig(curCfg, summary)
	return workflowmcp.RunOutput{
		Passed:     code == ExitOK,
		Code:       code,
		ReportPath: reportPath,
		Summary:    summary,
	}, nil
}

func (b *mcpWorkflowBackend) RepairLocator(ctx context.Context, in workflowmcp.RepairInput) (workflowmcp.RepairOutput, error) {
	if len(in.Apply) > 0 {
		b.mu.Lock()
		defer b.mu.Unlock()
	}
	runID := strings.TrimSpace(in.RunID)
	if runID == "" {
		runID = latestRun
	}
	stdout := newCappedBuffer(b.outputLimit())
	err := repairScreens(ctx, stdout, repairFlags{
		dir:   b.w.Dir,
		apply: in.Apply,
	}, runID)
	if err != nil {
		return workflowmcp.RepairOutput{}, err
	}
	return workflowmcp.RepairOutput{
		RunID:   runID,
		Applied: len(in.Apply) > 0,
		Output:  stdout.StringWithMarker(""),
	}, nil
}

func (b *mcpWorkflowBackend) InitService(_ context.Context, in workflowmcp.InitServiceInput) (workflowmcp.InitServiceOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	env, err := b.resolveEnv(in.Env)
	if err != nil {
		return workflowmcp.InitServiceOutput{}, err
	}
	if err := refuseProtectedEnv(b.w.Dir, env); err != nil {
		return workflowmcp.InitServiceOutput{}, err
	}

	authProfile := strings.TrimSpace(in.AuthProfile)
	var account *config.AccountSpec
	if in.TokenEnv != "" || in.NoToken {
		if authProfile == "" {
			authProfile = "default"
		}
		account = &config.AccountSpec{
			TokenEnv: in.TokenEnv,
			NoToken:  in.NoToken,
		}
	}

	spec := config.ServiceSpec{
		Name:        in.Name,
		BaseURL:     in.BaseURL,
		WebStart:    in.WebStart,
		AuthProfile: authProfile,
	}
	if in.AndroidPackage != "" || in.AndroidAPK != "" || in.AndroidReset != "" {
		if in.AndroidPackage == "" {
			return workflowmcp.InitServiceOutput{}, errors.New("androidPackage is required when androidApk or androidReset is set")
		}
		spec.Android = &config.ServiceAndroid{
			AppPackage: in.AndroidPackage,
			APK:        in.AndroidAPK,
			Reset:      in.AndroidReset,
		}
	}

	path, created, err := config.WriteServiceWithAccount(b.w.Dir, env, spec, account)
	if err != nil {
		return workflowmcp.InitServiceOutput{}, err
	}
	msg := fmt.Sprintf("Added service %s to %s.", in.Name, path)
	if created {
		msg = fmt.Sprintf("Wrote %s with service %s.", path, in.Name)
	}
	return workflowmcp.InitServiceOutput{
		Path:    path,
		Created: created,
		Service: in.Name,
		Message: msg,
	}, nil
}
