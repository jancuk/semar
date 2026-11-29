package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancuk/semar/internal/config"
)

const sampleYAMLWithComments = `# Top-level comment
version: 1
environments:
  # UAT environment comment
  uat:
    kind: test
    hosts: ["api.uat.example.com"]
    methods: [GET, POST]
    effects:
      mode: test_data
    services:
      # Orders service comment
      - name: orders
        baseUrl: https://api.uat.example.com
authProfiles:
  # Default account comment
  default:
    session: {header: Authorization, value: "Bearer {{secret.TOKEN}}"}
    secrets: {TOKEN: "env:SEMAR_TOKEN"}
`

func TestAddServicePreservesCommentsAndAddsHost(t *testing.T) {
	out, err := config.AddService([]byte(sampleYAMLWithComments), "uat", config.ServiceSpec{
		Name:     "web",
		BaseURL:  "https://app.uat.example.com",
		WebStart: "/dashboard",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	for _, want := range []string{"# Top-level comment", "# UAT environment comment", "# Orders service comment", "# Default account comment", "app.uat.example.com", "start: /dashboard"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	// Duplicate service name is refused.
	if _, err := config.AddService(out, "uat", config.ServiceSpec{Name: "web", BaseURL: "https://app.uat.example.com"}); err == nil {
		t.Fatal("expected duplicate service error")
	}
}

func TestAddServiceCreatesNewConfigAndRefusesAndroidOnProd(t *testing.T) {
	out, err := config.AddService(nil, "", config.ServiceSpec{
		Name:    "shop",
		Android: &config.ServiceAndroid{AppPackage: "com.example.shop", Reset: config.ResetClear},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "appPackage: com.example.shop") {
		t.Fatalf("unexpected yaml:\n%s", out)
	}

	prodYAML := strings.Replace(sampleYAMLWithComments, "kind: test", "kind: production", 1)
	prodYAML = strings.Replace(prodYAML, "methods: [GET, POST]", "methods: [GET, HEAD]", 1)
	prodYAML = strings.Replace(prodYAML, "mode: test_data", "mode: read_only", 1)
	if _, err := config.AddService([]byte(prodYAML), "uat", config.ServiceSpec{
		Name:    "mobile",
		Android: &config.ServiceAndroid{AppPackage: "com.example.shop"},
	}); err == nil {
		t.Fatal("expected error adding Android service to production environment")
	}
}

func TestAddEnvironmentEnforcesProductionSafetyAndPreservesComments(t *testing.T) {
	// Production refuses write methods.
	if _, err := config.AddEnvironment([]byte(sampleYAMLWithComments), "prod", config.EnvSpec{
		Kind:    config.KindProduction,
		Hosts:   []string{"api.example.com"},
		Methods: []string{"GET", "POST"},
	}); err == nil {
		t.Fatal("expected error for POST on production")
	}

	out, err := config.AddEnvironment([]byte(sampleYAMLWithComments), "prod", config.EnvSpec{
		Kind:  config.KindProduction,
		Hosts: []string{"api.example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	for _, want := range []string{"# Top-level comment", "prod:", "kind: production", "methods: [GET, HEAD]", "mode: read_only"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	// Duplicate env refused.
	if _, err := config.AddEnvironment(out, "prod", config.EnvSpec{Kind: config.KindProduction, Hosts: []string{"api.example.com"}}); err == nil {
		t.Fatal("expected duplicate environment error")
	}
}

func TestAddAccountPreservesCommentsAndRefusesRawSecret(t *testing.T) {
	// Raw secret / scheme refused.
	if _, err := config.AddAccount([]byte(sampleYAMLWithComments), "admin", config.AccountSpec{
		TokenEnv: "sk-live-secret-123",
	}); err == nil {
		t.Fatal("expected error for invalid env var name")
	}
	out, err := config.AddAccount([]byte(sampleYAMLWithComments), "admin", config.AccountSpec{
		Description: "An administrator",
		TokenEnv:    "ADMIN_TOKEN",
		Web:         &config.WebSignIn{User: "admin@example.com", Password: "env:ADMIN_PASS"},
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	for _, want := range []string{"# Default account comment", "admin:", "ADMIN_TOKEN", "admin@example.com", "env:ADMIN_PASS"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	// Duplicate account refused.
	if _, err := config.AddAccount(out, "admin", config.AccountSpec{NoToken: true}); err == nil {
		t.Fatal("expected duplicate account error")
	}
}

func TestWriteServiceEnvironmentAccountEndToEnd(t *testing.T) {
	dir := t.TempDir()
	path, created, err := config.WriteService(dir, "uat", config.ServiceSpec{
		Name:    "orders",
		BaseURL: "https://orders.uat.example.com",
	})
	if err != nil || !created || path != filepath.Join(dir, ".semar", "semar.yaml") {
		t.Fatalf("WriteService = %q, %v, %v", path, created, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".semar", ".gitignore")); err != nil {
		t.Fatalf("expected .gitignore: %v", err)
	}
	if _, created, err := config.WriteEnvironment(dir, "prod", config.EnvSpec{
		Kind:  config.KindProduction,
		Hosts: []string{"orders.example.com"},
	}); err != nil || created {
		t.Fatalf("WriteEnvironment = %v, %v", created, err)
	}
	if _, created, err := config.WriteAccount(dir, "support", config.AccountSpec{
		TokenEnv:    "SUPPORT_TOKEN",
		Description: "Support agent",
	}); err != nil || created {
		t.Fatalf("WriteAccount = %v, %v", created, err)
	}
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Environments) != 2 || cfg.AuthProfiles["support"].Secrets["TOKEN"] != "env:SUPPORT_TOKEN" {
		t.Fatalf("loaded cfg = %+v", cfg)
	}
}

func TestEditExtendFlowStyleRefusal(t *testing.T) {
	flowServices := "version: 1\nenvironments:\n  uat:\n    kind: test\n    hosts: [\"api.uat.example.com\"]\n    methods: [GET]\n    effects: {mode: test_data}\n    services: [{name: orders, baseUrl: https://api.uat.example.com}]\nauthProfiles:\n  default: {}\n"
	if _, err := config.AddService([]byte(flowServices), "uat", config.ServiceSpec{Name: "web", BaseURL: "https://web.uat.example.com"}); err == nil {
		t.Fatal("expected refusal for flow-style services")
	}

	flowEnvs := "version: 1\nenvironments: {uat: {kind: test, hosts: [\"api.uat.example.com\"], methods: [GET], effects: {mode: test_data}, services: [{name: orders, baseUrl: https://api.uat.example.com}]}}\nauthProfiles:\n  default: {}\n"
	if _, err := config.AddEnvironment([]byte(flowEnvs), "staging", config.EnvSpec{Hosts: []string{"api.staging.example.com"}}); err == nil {
		t.Fatal("expected refusal for flow-style environments")
	}

	flowProfs := "version: 1\nenvironments:\n  uat:\n    kind: test\n    hosts: [\"api.uat.example.com\"]\n    methods: [GET]\n    effects: {mode: test_data}\n    services:\n      - name: orders\n        baseUrl: https://api.uat.example.com\nauthProfiles: {default: {}}\n"
	if _, err := config.AddAccount([]byte(flowProfs), "bob", config.AccountSpec{TokenEnv: "BOB_TOKEN"}); err == nil {
		t.Fatal("expected refusal for flow-style authProfiles")
	}
}

func TestEditExtendCRLFNoTrailingNewlineAndEmptyLiteralEOF(t *testing.T) {
	// CRLF with no trailing newline.
	crlf := strings.ReplaceAll(strings.TrimRight(sampleYAMLWithComments, "\n"), "\n", "\r\n")
	out, err := config.AddService([]byte(crlf), "uat", config.ServiceSpec{Name: "web", BaseURL: "https://web.uat.example.com"})
	if err != nil {
		t.Fatalf("AddService CRLF: %v", err)
	}
	if !strings.Contains(string(out), "name: web") {
		t.Fatalf("missing web service:\n%s", out)
	}

	// Empty literal scalar at EOF without trailing newline should not panic.
	eofLiteral := "version: 1\nenvironments:\n  uat:\n    kind: test\n    hosts: [\"api.uat.example.com\"]\n    methods: [GET]\n    effects:\n      mode: test_data\n    services:\n      - name: orders\n        baseUrl: https://api.uat.example.com\nauthProfiles:\n  default:\n    description: |"
	out, err = config.AddAccount([]byte(eofLiteral), "bob", config.AccountSpec{TokenEnv: "BOB_TOKEN"})
	if err != nil {
		t.Fatalf("AddAccount empty literal EOF: %v", err)
	}
	if !strings.Contains(string(out), "bob:") {
		t.Fatalf("missing bob account:\n%s", out)
	}
}

func TestAddAccountFlowCharsInWebUserAndNoEchoOnInvalidTokenEnv(t *testing.T) {
	out, err := config.AddAccount([]byte(sampleYAMLWithComments), "tricky", config.AccountSpec{
		NoToken: true,
		Web:     &config.WebSignIn{User: "alice, {admin} [1]", Password: "env:TRICKY_PASS"},
	})
	if err != nil {
		t.Fatalf("AddAccount with flow chars in web.user: %v", err)
	}
	if !strings.Contains(string(out), "tricky:") || !strings.Contains(string(out), "TRICKY_PASS") {
		t.Fatalf("unexpected yaml:\n%s", out)
	}

	// Invalid token-env must NOT echo the raw secret.
	secretInput := "sk-super-secret-value-999"
	_, err = config.AddAccount([]byte(sampleYAMLWithComments), "leak", config.AccountSpec{TokenEnv: secretInput})
	if err == nil {
		t.Fatal("expected error for invalid token-env")
	}
	if strings.Contains(err.Error(), secretInput) {
		t.Fatalf("error echoed raw secret input: %v", err)
	}
}

func TestAddEnvironmentInvalidMethodsAndProdEffects(t *testing.T) {
	for _, bad := range [][]string{
		{""},
		{"get"},
		{"GET, POST"},
		{"TRACE"},
		{"GET\nPOST"},
	} {
		if _, err := config.AddEnvironment([]byte(sampleYAMLWithComments), "staging", config.EnvSpec{
			Kind:    config.KindTest,
			Hosts:   []string{"api.staging.example.com"},
			Methods: bad,
		}); err == nil {
			t.Errorf("expected error for invalid methods %v", bad)
		}
	}
	if _, err := config.AddEnvironment([]byte(sampleYAMLWithComments), "prod", config.EnvSpec{
		Kind:        config.KindProduction,
		Hosts:       []string{"api.example.com"},
		EffectsMode: "test_data",
	}); err == nil {
		t.Fatal("expected error for effects.mode test_data on production")
	}
}

func TestWriteConfigEditRefusesSymlinkSemarDirAndNewServiceIncludesBuildHost(t *testing.T) {
	// Symlink at .semar is refused.
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, ".semar")); err != nil {
		t.Skip("symlinks not supported:", err)
	}
	if _, _, err := config.WriteService(dir, "uat", config.ServiceSpec{Name: "api", BaseURL: "https://api.example.com"}); err == nil {
		t.Fatal("expected refusal when .semar is a symlink")
	}

	// newServiceConfig includes build.url host in hosts.
	out, err := config.AddService(nil, "uat", config.ServiceSpec{
		Name:    "orders",
		BaseURL: "https://api.uat.example.com",
		Build:   &config.BuildProbe{Probe: "http", URL: "https://meta.uat.example.com/version", Commit: "$.commit"},
	})
	if err != nil {
		t.Fatalf("AddService with build URL: %v", err)
	}
	if !strings.Contains(string(out), "api.uat.example.com") || !strings.Contains(string(out), "meta.uat.example.com") {
		t.Fatalf("expected both baseUrl and build.url hosts in:\n%s", out)
	}
}

func TestAddServiceWithAccountRejectsMismatchedExistingProfile(t *testing.T) {
	initial, err := config.AddService(nil, "uat", config.ServiceSpec{
		Name:    "web",
		BaseURL: "https://web.uat.example.com",
	})
	if err != nil {
		t.Fatalf("seed web config: %v", err)
	}
	// Existing default is {}, so requesting tokenEnv: API_TOKEN must fail instead of silently dropping it.
	_, err = config.AddServiceWithAccount(initial, "uat", config.ServiceSpec{
		Name:    "api",
		BaseURL: "https://api.uat.example.com",
	}, &config.AccountSpec{TokenEnv: "API_TOKEN"})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected mismatch error for existing default:{}, got %v", err)
	}
	// Matching noToken profile reuses default: {} cleanly.
	if _, err := config.AddServiceWithAccount(initial, "uat", config.ServiceSpec{
		Name:    "web2",
		BaseURL: "https://web2.uat.example.com",
	}, &config.AccountSpec{NoToken: true}); err != nil {
		t.Fatalf("expected matching noToken reuse to succeed: %v", err)
	}
}
