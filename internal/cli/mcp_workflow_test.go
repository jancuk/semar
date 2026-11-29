package cli_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancuk/semar/internal/cli"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/keychain"
)

func TestMCPWorkflowSurfaceStandaloneDoctorAndInitService(t *testing.T) {
	home := t.TempDir()
	bare := t.TempDir()
	opts := cli.Options{
		Home:     home,
		Keychain: keychain.Memory(),
		LookupEnv: func(string) (string, bool) {
			return "", false
		},
	}

	// Explicit --surfaces workflow works even before .semar/semar.yaml exists.
	p := startMCP(t, opts, "--dir", bare, "--surfaces", "workflow")
	p.initialize()

	names := p.toolNames()
	for _, want := range []string{"semar_doctor", "semar_status", "semar_run", "semar_repair_locator", "semar_init_service"} {
		if !hasTool(names, want) {
			t.Fatalf("missing workflow tool %q in %v", want, names)
		}
	}

	// semar_doctor runs read-only and reports missing semar.yaml.
	text, isErr := p.call("semar_doctor", map[string]any{})
	if isErr {
		t.Fatalf("semar_doctor error: %s", text)
	}
	var doc struct {
		Ready   bool `json:"ready"`
		Missing int  `json:"missing"`
	}
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("semar_doctor not JSON: %v\n%s", err, text)
	}
	if doc.Ready || doc.Missing == 0 {
		t.Errorf("expected doctor to report missing config in bare dir: %+v", doc)
	}

	// semar_init_service creates .semar/semar.yaml cleanly.
	text, isErr = p.call("semar_init_service", map[string]any{
		"name":    "api",
		"env":     "uat",
		"baseUrl": "http://127.0.0.1:8080",
	})
	if isErr {
		t.Fatalf("semar_init_service error: %s", text)
	}
	if _, err := os.Stat(filepath.Join(bare, ".semar", "semar.yaml")); err != nil {
		t.Fatalf(".semar/semar.yaml not created: %v", err)
	}

	if code := p.finish(); code != cli.ExitOK {
		t.Fatalf("exit %d\nstderr:\n%s", code, p.stderr)
	}
}

func writeMultiEnvRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".semar"), 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := `version: 1
environments:
  uat:
    kind: test
    hosts: ["127.0.0.1:8080"]
    methods: [GET, POST]
    effects:
      mode: test_data
    services:
      - name: api
        baseUrl: http://127.0.0.1:8080
  prod:
    kind: production
    hosts: ["prod.example.com"]
    methods: [GET, HEAD]
    effects:
      mode: read_only
    services:
      - name: api
        baseUrl: https://prod.example.com
  readonly:
    kind: test
    hosts: ["127.0.0.1:8081"]
    methods: [GET, HEAD]
    effects:
      mode: read_only
    services:
      - name: api
        baseUrl: http://127.0.0.1:8081
authProfiles:
  default: {}
`
	if err := os.WriteFile(filepath.Join(dir, ".semar", "semar.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMCPWorkflowMultiEnvBoundAndProtectedEnvRefusals(t *testing.T) {
	home := t.TempDir()
	repo := writeMultiEnvRepo(t)
	opts := cli.Options{
		Home:      home,
		Keychain:  keychain.Memory(),
		LookupEnv: func(string) (string, bool) { return "", false },
	}

	// 1. Bound to --env uat: targeting another env ("prod" or "readonly") is refused on all env-taking tools.
	p := startMCP(t, opts, "--dir", repo, "--env", "uat", "--surfaces", "workflow")
	p.initialize()

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"semar_doctor", map[string]any{"env": "prod"}},
		{"semar_status", map[string]any{"env": "prod", "all": true}},
		{"semar_run", map[string]any{"env": "prod", "all": true}},
		{"semar_init_service", map[string]any{"name": "billing", "env": "readonly", "baseUrl": "http://127.0.0.1:9000"}},
	} {
		text, isErr := p.call(tc.tool, tc.args)
		if !isErr || !strings.Contains(text, "bound to environment") {
			t.Errorf("%s targeting other env: isErr=%v text=%q", tc.tool, isErr, text)
		}
	}
	if code := p.finish(); code != cli.ExitOK {
		t.Fatalf("bound finish exit %d\nstderr:\n%s", code, p.stderr)
	}

	// 2. Unbound multi-env repo (no --env): targeting prod or readonly in semar_run and semar_init_service is refused.
	p2 := startMCP(t, opts, "--dir", repo, "--surfaces", "workflow")
	p2.initialize()

	for _, env := range []string{"prod", "readonly"} {
		if text, isErr := p2.call("semar_run", map[string]any{"env": env, "all": true}); !isErr || !strings.Contains(text, "refused") {
			t.Errorf("unbound semar_run env=%s: isErr=%v text=%q", env, isErr, text)
		}
		if text, isErr := p2.call("semar_init_service", map[string]any{
			"name":    "billing",
			"env":     env,
			"baseUrl": "http://127.0.0.1:9000",
		}); !isErr || !strings.Contains(text, "refused") {
			t.Errorf("unbound semar_init_service env=%s: isErr=%v text=%q", env, isErr, text)
		}
	}
	if code := p2.finish(); code != cli.ExitOK {
		t.Fatalf("unbound finish exit %d\nstderr:\n%s", code, p2.stderr)
	}
}

func TestMCPWorkflowInitServiceAuthProfileAndTokenEnvAtomicity(t *testing.T) {
	home := t.TempDir()
	bare := t.TempDir()
	opts := cli.Options{
		Home:      home,
		Keychain:  keychain.Memory(),
		LookupEnv: func(string) (string, bool) { return "", false },
	}

	p := startMCP(t, opts, "--dir", bare, "--surfaces", "workflow")
	p.initialize()

	// 1. Brand-new file with default authProfile (omitted) + tokenEnv creates default profile with API_TOKEN.
	text, isErr := p.call("semar_init_service", map[string]any{
		"name":     "api",
		"env":      "uat",
		"baseUrl":  "http://127.0.0.1:8080",
		"tokenEnv": "API_TOKEN",
	})
	if isErr {
		t.Fatalf("init_service new file with tokenEnv failed: %s", text)
	}
	cfg, err := config.Load(bare)
	if err != nil {
		t.Fatalf("load created semar.yaml: %v", err)
	}
	prof, ok := cfg.AuthProfiles["default"]
	if !ok || prof.Secrets["TOKEN"] != "env:API_TOKEN" {
		t.Fatalf("default profile missing API_TOKEN: %+v", cfg.AuthProfiles)
	}

	// 2. Existing file with new authProfile + tokenEnv adds both atomically.
	text, isErr = p.call("semar_init_service", map[string]any{
		"name":        "admin",
		"env":         "uat",
		"baseUrl":     "http://127.0.0.1:8081",
		"authProfile": "admin",
		"tokenEnv":    "ADMIN_TOKEN",
	})
	if isErr {
		t.Fatalf("init_service existing file with new authProfile failed: %s", text)
	}
	cfg, err = config.Load(bare)
	if err != nil {
		t.Fatalf("load updated semar.yaml: %v", err)
	}
	adminProf, ok := cfg.AuthProfiles["admin"]
	if !ok || adminProf.Secrets["TOKEN"] != "env:ADMIN_TOKEN" {
		t.Fatalf("admin profile missing ADMIN_TOKEN: %+v", cfg.AuthProfiles)
	}

	// 3. Failing AddService (duplicate service name "api") with a new authProfile MUST NOT leave an orphan account.
	text, isErr = p.call("semar_init_service", map[string]any{
		"name":        "api",
		"env":         "uat",
		"baseUrl":     "http://127.0.0.1:8082",
		"authProfile": "orphan",
		"tokenEnv":    "ORPHAN_TOKEN",
	})
	if !isErr {
		t.Fatalf("expected duplicate service failure, got success: %s", text)
	}
	cfg, err = config.Load(bare)
	if err != nil {
		t.Fatalf("load semar.yaml after failed add: %v", err)
	}
	if _, exists := cfg.AuthProfiles["orphan"]; exists {
		t.Errorf("orphan authProfile was left behind after failed AddService")
	}

	if code := p.finish(); code != cli.ExitOK {
		t.Fatalf("exit %d\nstderr:\n%s", code, p.stderr)
	}
}

func TestMCPWorkflowStatusStructuredCounts(t *testing.T) {
	r := newRepo(t, repoOptions{})
	r.putRun(t, "r-fail-1", "", nil, true, scenarioResult(scenarioID, domain.OutcomeFailed, "status was 500"))
	r.ledgerFile(t, obligations("SHOP-482",
		entry("SHOP-482/fail", "Failing case", "covers: ["+scenarioID+"]"),
		entry("SHOP-482/open", "Open case", `gap: "not drafted"`),
		entry("SHOP-482/def", "Deferred case", `gap: "waiting"`),
	))
	r.must(t, cli.ExitOK, "defer", "SHOP-482/def", "--reason", "waiting", "--until", inDays(7))

	p := startMCP(t, r.opts, "--dir", r.dir, "--surfaces", "workflow")
	p.initialize()

	text, isErr := p.call("semar_status", map[string]any{"all": true})
	if isErr {
		t.Fatalf("semar_status error: %s", text)
	}
	var out struct {
		Ship       bool   `json:"ship"`
		Code       int    `json:"code"`
		Failing    int    `json:"failing"`
		Open       int    `json:"open"`
		Deferred   int    `json:"deferred"`
		ShipReason string `json:"shipReason"`
		Summary    string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("unmarshal semar_status: %v\n%s", err, text)
	}
	if out.Ship || out.Code != cli.ExitFailed {
		t.Errorf("ship=%v code=%d, want false / %d", out.Ship, out.Code, cli.ExitFailed)
	}
	if out.Failing != 1 || out.Open != 1 || out.Deferred != 1 {
		t.Errorf("counts = failing:%d open:%d deferred:%d, want 1/1/1", out.Failing, out.Open, out.Deferred)
	}
	if !strings.Contains(out.ShipReason, "1 failing") || !strings.Contains(out.ShipReason, "1 open") {
		t.Errorf("shipReason = %q", out.ShipReason)
	}
	if code := p.finish(); code != cli.ExitOK {
		t.Fatalf("exit %d\nstderr:\n%s", code, p.stderr)
	}
}

func TestMCPWorkflowRunScrubsSecretsAndIsolatesStdin(t *testing.T) {
	// Wrap the sampleapp so the refund request fails and echoes the auth token in the body,
	// verifying that semar_run feeds resolved secrets into the MCP scrubber before returning.
	r := newRepo(t, repoOptions{
		wrap: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if strings.HasSuffix(req.URL.Path, "/refunds") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":"BAD","detail":"leaked ` + token + `"}}`))
					return
				}
				next.ServeHTTP(w, req)
			})
		},
	})
	r.addScript(t)
	r.opts.LookupEnv = func(k string) (string, bool) {
		if k == tokenVar {
			return token, true
		}
		if k == paymentsTokenVar {
			return "tok-pay", true
		}
		return "", false
	}

	p := startMCP(t, r.opts, "--dir", r.dir, "--env", "local", "--surfaces", "workflow")
	p.initialize()

	text, isErr := p.call("semar_run", map[string]any{
		"scenarios": []string{scenarioID},
	})
	if isErr {
		t.Fatalf("semar_run returned tool error: %s", text)
	}
	if strings.Contains(text, token) {
		t.Fatalf("semar_run leaked secret token in output:\n%s", text)
	}
	var out struct {
		Passed     bool   `json:"passed"`
		Code       int    `json:"code"`
		ReportPath string `json:"reportPath"`
		Summary    string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("unmarshal semar_run: %v\n%s", err, text)
	}
	if out.Passed || out.Code != cli.ExitFailed {
		t.Errorf("passed=%v code=%d, want false/%d\nsummary:\n%s", out.Passed, out.Code, cli.ExitFailed, out.Summary)
	}
	if out.ReportPath == "" {
		t.Errorf("expected reportPath to be populated")
	}

	// Verify MCP stdio stream is still responsive after semar_run (stdin was isolated).
	if docText, docErr := p.call("semar_doctor", map[string]any{}); docErr || docText == "" {
		t.Errorf("follow-up semar_doctor failed after semar_run: err=%v text=%q", docErr, docText)
	}
	if code := p.finish(); code != cli.ExitOK {
		t.Fatalf("exit %d\nstderr:\n%s", code, p.stderr)
	}
}

func TestMCPWorkflowReadOnlyRefusesWriteTools(t *testing.T) {
	home := t.TempDir()
	bare := t.TempDir()
	opts := cli.Options{
		Home:     home,
		Keychain: keychain.Memory(),
		LookupEnv: func(string) (string, bool) {
			return "", false
		},
	}

	p := startMCP(t, opts, "--dir", bare, "--surfaces", "workflow", "--read-only")
	p.initialize()

	if text, isErr := p.call("semar_init_service", map[string]any{"name": "api", "baseUrl": "http://127.0.0.1:8080"}); !isErr || !strings.Contains(text, "--read-only") {
		t.Errorf("semar_init_service in read-only: isErr=%v text=%q", isErr, text)
	}
	if text, isErr := p.call("semar_run", map[string]any{"all": true}); !isErr || !strings.Contains(text, "--read-only") {
		t.Errorf("semar_run in read-only: isErr=%v text=%q", isErr, text)
	}
	if text, isErr := p.call("semar_repair_locator", map[string]any{"runId": "latest", "apply": []string{"Home.btn=1"}}); !isErr || !strings.Contains(text, "--read-only") {
		t.Errorf("semar_repair_locator apply in read-only: isErr=%v text=%q", isErr, text)
	}

	if code := p.finish(); code != cli.ExitOK {
		t.Fatalf("exit %d\nstderr:\n%s", code, p.stderr)
	}
}
