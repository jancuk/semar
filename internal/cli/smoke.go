package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/detect"
	"github.com/jancuk/semar/internal/knowledge"
	"github.com/jancuk/semar/internal/secret"
	"github.com/jancuk/semar/internal/smoke"
)

type smokeFlags struct {
	spec        string
	env         string
	service     string
	allowWrites bool
	maxTime     time.Duration
	headers     []string
	tokenEnv    string
	reportDir   string
	jsonOut     bool
	dir         string
}

func newSmokeCommand(o options) *cobra.Command {
	var f smokeFlags
	cmd := &cobra.Command{
		Use:   "smoke [<base-url>]",
		Short: "Run a zero-config OpenAPI contract and latency smoke check",
		Long: "Probe an HTTP API against its OpenAPI specification with no LLM and no prior test scripts.\n" +
			"By default, smoke runs read-only GET/HEAD operations and safe 404 probes. Pass --allow-writes on non-production, non-read-only environments to synthesize minimal write payloads and negative edge checks.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			baseArg := ""
			if len(args) == 1 {
				baseArg = args[0]
			}
			return runSmoke(cmd.Context(), cmd, o, f, baseArg)
		},
	}
	cmd.Flags().StringVar(&f.spec, "spec", "", "path or HTTP(S) URL to an OpenAPI 3 / Swagger 2 specification")
	cmd.Flags().StringVar(&f.env, "env", "", "environment name from .semar/semar.yaml")
	cmd.Flags().StringVar(&f.service, "service", "", "service name from .semar/semar.yaml")
	cmd.Flags().BoolVar(&f.allowWrites, "allow-writes", false, "also synthesize and run POST/PUT/PATCH smoke probes (refused on production and read_only environments)")
	cmd.Flags().DurationVar(&f.maxTime, "max-time", 0, "maximum allowed response time per request (e.g. 500ms, 2s)")
	cmd.Flags().StringArrayVar(&f.headers, "header", nil, "extra request header as Name: Value (repeatable)")
	cmd.Flags().StringVar(&f.tokenEnv, "token-env", "", "name of the environment variable that holds a Bearer token, sent as the Authorization header")
	cmd.Flags().StringVar(&f.reportDir, "report-dir", "", "write smoke.json and smoke.md reports to this directory")
	cmd.Flags().BoolVar(&f.jsonOut, "json", false, "print the smoke report as JSON")
	addDirFlag(cmd, &f.dir)
	return cmd
}

func runSmoke(ctx context.Context, cmd *cobra.Command, o options, f smokeFlags, baseArg string) error {
	headers, err := parseHeaderFlags(f.headers)
	if err != nil {
		return err
	}
	var secretVals []string
	resolver := o.secrets()

	opts := smoke.Options{
		BaseURL:     baseArg,
		SpecSource:  f.spec,
		Service:     f.service,
		AllowWrites: f.allowWrites,
		MaxTime:     f.maxTime,
		Headers:     headers,
		Client:      o.HTTP,
	}

	// Load .semar/semar.yaml if present for zero-config defaults and host/effect guards.
	cfg, cfgErr := config.Load(f.dir)
	if cfgErr != nil {
		if !errors.Is(cfgErr, fs.ErrNotExist) {
			return cfgErr
		}
		if f.env != "" {
			return fmt.Errorf("--env %q requested, but .semar/semar.yaml was not found", f.env)
		}
		if f.service != "" {
			return fmt.Errorf("--service %q requested, but .semar/semar.yaml was not found", f.service)
		}
	} else {
		envName, env, err := cfg.Environment(f.env)
		if err != nil {
			return err
		}
		opts.EnvName = envName
		opts.EnvKind = env.Kind
		opts.EffectsMode = env.Effects.Mode
		opts.AllowedHosts = env.Hosts
		opts.RedactConfig = cfg.Redact
		if opts.AllowWrites {
			if opts.EnvKind == config.KindProduction {
				return fmt.Errorf("--allow-writes is refused on production environment %q", opts.EnvName)
			}
			if opts.EffectsMode == "read_only" {
				return fmt.Errorf("--allow-writes is refused on read_only environment %q", opts.EnvName)
			}
		}
		if opts.MaxTime <= 0 && env.Checks.ResponseTime.Limit > 0 {
			opts.MaxTime = env.Checks.ResponseTime.Limit
		}
		svc, svcOK := pickSmokeService(env, f.service)
		if f.service != "" && !svcOK {
			return fmt.Errorf("environment %q has no service %q", envName, f.service)
		}
		if svcOK {
			opts.Service = svc.Name
			if opts.BaseURL == "" {
				opts.BaseURL = svc.BaseURL
			}
		}
		if opts.SpecSource == "" {
			for _, k := range cfg.Knowledge {
				if k.Kind == config.KnowledgeOpenAPI && k.Path != "" {
					opts.SpecSource = filepath.Join(f.dir, filepath.FromSlash(k.Path))
					break
				}
			}
		}
		// Resolve auth profile session if no explicit --token-env was given,
		// without overwriting any explicit --header for the same header name.
		if f.tokenEnv == "" {
			profileName := svc.AuthProfile
			if profileName == "" {
				profileName = "default"
			}
			if prof, ok := cfg.AuthProfiles[profileName]; ok && prof.Session != nil {
				hName, hVal, loaded, err := resolveSessionHeader(ctx, resolver, prof)
				if err != nil {
					return fmt.Errorf("resolve auth profile %q session: %w", profileName, err)
				}
				if hName != "" {
					canon := http.CanonicalHeaderKey(hName)
					if _, explicit := headers[canon]; !explicit {
						opts.Headers[canon] = hVal
						secretVals = append(secretVals, loaded...)
						secretVals = append(secretVals, hVal)
					}
				}
			}
		}
	}

	// Explicit --token-env takes precedence.
	if f.tokenEnv != "" {
		val, err := resolver.Resolve(ctx, "env:"+f.tokenEnv)
		if err != nil {
			return fmt.Errorf("resolve --token-env %s: %w", f.tokenEnv, err)
		}
		opts.Headers["Authorization"] = "Bearer " + val
		secretVals = append(secretVals, val)
	}
	opts.SecretValues = secretVals

	// Auto-discover OpenAPI spec if still empty.
	if opts.SpecSource == "" {
		opts.SpecSource = discoverOpenAPISpec(ctx, f.dir, o)
	}
	if opts.SpecSource == "" {
		return errors.New("no OpenAPI specification found; pass --spec <path-or-url> or configure knowledge in .semar/semar.yaml")
	}

	// Load spec bytes early so we can also extract a loopback server URL when <base-url> is omitted.
	specData, specLabel, err := smoke.LoadSpec(ctx, opts.SpecSource, o.HTTP)
	if err != nil {
		return err
	}
	opts.SpecData = specData
	opts.SpecSource = specLabel

	if opts.BaseURL == "" {
		opts.BaseURL = smoke.ExtractLoopbackServer(specData)
	}
	if opts.BaseURL == "" {
		return errors.New("no base URL provided; pass <base-url> or configure a service in .semar/semar.yaml")
	}

	sum, err := smoke.Run(ctx, opts)
	if err != nil {
		return err
	}

	if f.reportDir != "" {
		if err := smoke.WriteReports(f.reportDir, sum); err != nil {
			return fmt.Errorf("write smoke reports: %w", err)
		}
	}

	if f.jsonOut {
		data, err := atomicfile.EncodeJSON(sum)
		if err != nil {
			return err
		}
		_, _ = cmd.OutOrStdout().Write(data)
	} else {
		smoke.FormatText(cmd.OutOrStdout(), sum)
	}

	switch {
	case sum.Ran == 0:
		return exitError{code: ExitUndecided}
	case sum.Failed > 0:
		return exitError{code: ExitFailed}
	default:
		return nil
	}
}

func parseHeaderFlags(raw []string) (map[string]string, error) {
	out := map[string]string{}
	for _, h := range raw {
		if strings.ContainsAny(h, "\r\n") {
			return nil, errors.New("invalid --header: must not contain newlines")
		}
		k, v, ok := strings.Cut(h, ":")
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !ok || k == "" {
			return nil, errors.New("invalid --header: expected Name: Value")
		}
		out[http.CanonicalHeaderKey(k)] = v
	}
	return out, nil
}

func pickSmokeService(env config.Environment, name string) (config.Service, bool) {
	if name != "" {
		for _, s := range env.Services {
			if s.Name == name {
				return s, true
			}
		}
		return config.Service{}, false
	}
	for _, s := range env.Services {
		if s.BaseURL != "" {
			return s, true
		}
	}
	return config.Service{}, false
}

func resolveSessionHeader(ctx context.Context, resolver *secret.Env, prof config.AuthProfile) (string, string, []string, error) {
	if prof.Session == nil || prof.Session.Header == "" {
		return "", "", nil, nil
	}
	vals := map[string]string{}
	var loaded []string
	for k, ref := range prof.Secrets {
		v, err := resolver.Resolve(ctx, ref)
		if err != nil {
			return "", "", nil, err
		}
		vals["secret."+k] = v
		loaded = append(loaded, v)
	}
	expanded, err := secret.Expand(prof.Session.Value, vals)
	if err != nil {
		return "", "", nil, err
	}
	return prof.Session.Header, expanded, loaded, nil
}

func discoverOpenAPISpec(ctx context.Context, dir string, o options) string {
	for _, k := range knowledge.Conventional(dir) {
		if k.Kind == config.KnowledgeOpenAPI && k.Path != "" {
			return filepath.Join(dir, filepath.FromSlash(k.Path))
		}
	}
	if res, err := detect.Detect(ctx, dir, detect.Options{LookupEnv: o.LookupEnv}); err == nil && res.Backend != nil && len(res.Backend.OpenAPIPaths) > 0 {
		return filepath.Join(dir, filepath.FromSlash(res.Backend.OpenAPIPaths[0]))
	}
	return ""
}
