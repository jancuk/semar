package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/jancuk/semar/internal/apirec"
	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/fixture"
	"github.com/jancuk/semar/internal/idcheck"
)

type apiRecHooks struct {
	drive func(proxyURL string)
}

type apiRecHooksKey struct{}

func withAPIRecording(ctx context.Context, h apiRecHooks) context.Context {
	return context.WithValue(ctx, apiRecHooksKey{}, h)
}

func apiRecordingOf(ctx context.Context) apiRecHooks {
	h, _ := ctx.Value(apiRecHooksKey{}).(apiRecHooks)
	return h
}

func validateRecordAPIFlags(f recordTestFlags) error {
	if f.surface != "" && f.surface != "api" {
		return fmt.Errorf("--api cannot be combined with --surface %s", f.surface)
	}
	if f.flow != "" {
		return errors.New("--api cannot be combined with --flow")
	}
	if f.ui {
		return errors.New("--api cannot be combined with --ui")
	}
	if f.resume {
		return errors.New("--api cannot be combined with --resume")
	}
	for _, c := range []struct {
		name string
		set  bool
	}{
		{"--use", f.use != ""},
		{"--given", len(f.given) > 0},
		{"--open", f.open != ""},
		{"--app", f.app != ""},
		{"--secret-env", f.secretEnv != ""},
	} {
		if c.set {
			return fmt.Errorf("--api cannot be combined with %s: it has no effect when recording API traffic", c.name)
		}
	}
	return nil
}

func recordAPI(ctx context.Context, cmd *cobra.Command, o options, f recordTestFlags, id, envArg string) error {
	out := cmd.OutOrStdout()
	var outMu sync.Mutex
	outPrintf := func(format string, args ...any) {
		outMu.Lock()
		defer outMu.Unlock()
		fmt.Fprintf(out, format, args...)
	}

	if err := idcheck.Scenario(id); err != nil {
		return err
	}
	ticket := f.ticket
	if ticket == "" {
		ticket = groupOf(id)
	}
	if err := idcheck.Check("ticket", ticket); err != nil {
		return err
	}
	if f.saveFixture != "" {
		if err := idcheck.Check("fixture ID", f.saveFixture); err != nil {
			return err
		}
		if err := fixture.CheckID(f.saveFixture); err != nil {
			return err
		}
	}
	replace, err := existingScenario(f.dir, id, f.replace)
	if err != nil {
		return err
	}
	if f.saveFixture != "" && !f.replace {
		fxPath := filepath.Join(f.dir, ".semar", "fixtures", f.saveFixture+".yaml")
		if _, err := os.Lstat(fxPath); err == nil {
			return fmt.Errorf("fixture %s exists already: .semar/fixtures/%s.yaml; use --replace to overwrite", f.saveFixture, f.saveFixture)
		}
	}

	target := f.target
	serviceName := f.service
	authProfile := f.as
	var allowedHosts []string
	var redCfg config.Redact

	cfg, cfgErr := config.Load(f.dir)
	if cfgErr != nil {
		if !errors.Is(cfgErr, fs.ErrNotExist) {
			return cfgErr
		}
		if envArg != "" {
			return fmt.Errorf("environment %q requested, but .semar/semar.yaml was not found", envArg)
		}
	} else {
		envName, env, err := cfg.Environment(envArg)
		if err != nil {
			return err
		}
		switch {
		case env.Kind == config.KindProduction:
			return fmt.Errorf("the environment %q is a production environment, so semar record --api does not run there", envName)
		case env.Effects.Mode == "read_only":
			return fmt.Errorf("the environment %q is read only, so semar record --api does not run there", envName)
		}
		env = withServiceAuth(cfg, env)
		allowedHosts = env.Hosts
		redCfg = cfg.Redact
		var svc config.Service
		if s, err := recordService(env, f.service); err == nil {
			svc = s
			if serviceName == "" {
				serviceName = svc.Name
			}
			if target == "" {
				target = svc.BaseURL
			}
		} else if f.service != "" {
			return err
		}
		_, resolvedAuth, err := recordAccount(cfg, svc, f.as)
		if err != nil {
			return err
		}
		authProfile = resolvedAuth
	}

	if target == "" {
		return errors.New("no upstream target URL: pass --target <url> or configure a service in .semar/semar.yaml")
	}
	if serviceName == "" {
		serviceName = "api"
	}

	sess, err := apirec.New(apirec.Options{
		Target:       target,
		Listen:       f.listen,
		AllowedHosts: allowedHosts,
		RedactConfig: redCfg,
		OnEntry: func(e apirec.Entry) {
			outPrintf("  #%d  %-6s %s -> %d (%dms)\n", e.ID, e.Method, terminalSafe(e.Path), e.Status, e.DurationMS)
		},
	})
	if err != nil {
		return err
	}

	recCtx, stop := signal.NotifyContext(ctx, StopSignals()...)
	defer stop()

	if err := sess.Start(recCtx); err != nil {
		return err
	}
	outPrintf("API proxy listening at %s -> %s\n  Send requests to %s and press Ctrl+C to save.\n",
		sess.Addr(), terminalSafe(target), sess.Addr())

	hooks := apiRecordingOf(ctx)
	if hooks.drive != nil {
		go func() {
			hooks.drive(sess.Addr())
			stop()
		}()
	}

	<-recCtx.Done()
	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = sess.Close(shutCtx)

	built, err := sess.BuildScenario(apirec.ScenarioOptions{
		ID:          domain.ScenarioID(id),
		Ticket:      ticket,
		Service:     serviceName,
		AuthProfile: authProfile,
	})
	if err != nil {
		return fmt.Errorf("nothing was written: %w", err)
	}

	var fxYAML []byte
	if f.saveFixture != "" {
		owner, _ := o.User()
		if owner == "" {
			owner = "team"
		}
		_, fxYAML, err = sess.BuildFixture(apirec.FixtureOptions{
			ID:          domain.FixtureID(f.saveFixture),
			Service:     serviceName,
			Owner:       owner,
			AuthProfile: authProfile,
		})
		if err != nil {
			return fmt.Errorf("nothing was written: save fixture %s: %w", f.saveFixture, err)
		}
	}

	scenarioRel, err := writeAPIScenario(f.dir, ticket, id, built.FeatureBytes, replace)
	if err != nil {
		return err
	}
	cleanupScenario := func() {
		if len(replace) == 0 {
			_ = os.Remove(filepath.Join(f.dir, filepath.FromSlash(scenarioRel)))
		}
	}

	if _, _, problems, err := storeScript(f.dir, built.Script); err != nil {
		cleanupScenario()
		return fmt.Errorf("store script for %s: %w", id, err)
	} else if len(problems) > 0 {
		cleanupScenario()
		return fmt.Errorf("script validation failed: %s", strings.Join(problems, "; "))
	}

	var fxRel string
	if f.saveFixture != "" {
		fxRel, err = writeRecordedFixture(f.dir, f.saveFixture, fxYAML, f.replace)
		if err != nil {
			cleanupScenario()
			_ = os.Remove(filepath.Join(f.dir, ".semar", "store", "scripts", id, string(built.Script.ExpectHash)+".yaml"))
			return err
		}
	}

	outPrintf("\nRecorded %d API step(s).\nWrote %s\n      the script of %s\n", len(built.Scenario.Steps), scenarioRel, id)
	if fxRel != "" {
		outPrintf("      %s\n", fxRel)
	}
	outPrintf("\nNext: semar run\n")
	if f.covers != "" {
		outPrintf("      semar check %s --by %s\n", f.covers, id)
	}
	return nil
}

func writeAPIScenario(repo, ticket, id string, data []byte, replace []string) (string, error) {
	if err := os.MkdirAll(repo, 0o755); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return "", err
	}
	defer root.Close()

	rel := filepath.Join(".semar", "scenarios", ticket, id+".feature")
	if _, err := atomicfile.MkdirIn(root, filepath.Dir(rel)); err != nil {
		return "", err
	}
	if err := atomicfile.WriteIn(root, rel, data, 0o644); err != nil {
		return "", err
	}
	// Remove any older replaced files at different paths.
	cleanRel := filepath.ToSlash(rel)
	for _, old := range replace {
		if old != cleanRel {
			_ = root.Remove(filepath.FromSlash(old))
		}
	}
	return cleanRel, nil
}

func writeRecordedFixture(repo, fixtureID string, data []byte, replace bool) (string, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return "", err
	}
	defer root.Close()

	rel := filepath.Join(".semar", "fixtures", fixtureID+".yaml")
	if _, err := atomicfile.MkdirIn(root, filepath.Dir(rel)); err != nil {
		return "", err
	}
	if replace {
		if err := atomicfile.WriteIn(root, rel, data, 0o644); err != nil {
			return "", err
		}
	} else {
		if err := atomicfile.WriteNewIn(root, rel, data, 0o644); err != nil {
			return "", err
		}
	}
	return filepath.ToSlash(rel), nil
}
