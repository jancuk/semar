package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancuk/semar/internal/keychain"
	"github.com/jancuk/semar/internal/smoke"
)

func TestSmokeCommandZeroConfigAndExitCodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer my-secret-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/ping" {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	dir := t.TempDir()
	spec := `openapi: 3.0.3
info:
  title: Ping
  version: 1.0.0
paths:
  /ping:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema:
                type: object
                required: [ok]
                properties:
                  ok:
                    type: boolean
`
	if err := os.WriteFile(filepath.Join(dir, "openapi.yaml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{
		"smoke", srv.URL, "--dir", dir, "--token-env", "API_TOKEN", "--json",
	}, &stdout, &stderr, options{
		Keychain: keychain.Memory(),
		LookupEnv: func(k string) (string, bool) {
			if k == "API_TOKEN" {
				return "my-secret-token", true
			}
			return "", false
		},
	})
	if code != ExitOK {
		t.Fatalf("exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "my-secret-token") {
		t.Fatalf("token leaked into stdout: %s", stdout.String())
	}
	var sum smoke.Summary
	if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
	}
	if sum.Ran != 1 || sum.Passed != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	// Without token -> 401 undeclared -> ExitFailed (1).
	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), []string{"smoke", srv.URL, "--dir", dir}, &stdout, &stderr, options{
		Keychain:  keychain.Memory(),
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != ExitFailed {
		t.Fatalf("expected ExitFailed (1), got %d; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestSmokeCommandRefusesAllowWritesOnProdAndReadOnlyBeforeSpecFetch(t *testing.T) {
	specFetched := false
	specSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		specFetched = true
		w.WriteHeader(http.StatusOK)
	}))
	defer specSrv.Close()

	dir := t.TempDir()
	semarDir := filepath.Join(dir, ".semar")
	if err := os.MkdirAll(semarDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `apiVersion: semar/v1
kind: Config
defaultEnvironment: prod
environments:
  prod:
    kind: production
    hosts: [127.0.0.1]
    services:
      - name: api
        baseUrl: http://127.0.0.1:8080
  ro:
    kind: test
    hosts: [127.0.0.1]
    effects:
      mode: read_only
    services:
      - name: api
        baseUrl: http://127.0.0.1:8080
`
	if err := os.WriteFile(filepath.Join(semarDir, "semar.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, env := range []string{"prod", "ro"} {
		specFetched = false
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{
			"smoke", "http://127.0.0.1:8080",
			"--env", env,
			"--allow-writes",
			"--spec", specSrv.URL + "/openapi.yaml",
			"--dir", dir,
		}, &stdout, &stderr, options{Keychain: keychain.Memory()})
		if code == ExitOK {
			t.Fatalf("env %s: expected refusal for --allow-writes", env)
		}
		if specFetched {
			t.Fatalf("env %s: remote --spec was fetched before --allow-writes refusal", env)
		}
	}
}

func TestSmokeCommandMalformedConfigExitUndecidedAndHeaderErrorRedaction(t *testing.T) {
	// 1. Malformed semar.yaml must fail even without --env.
	badDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(badDir, ".semar"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, ".semar", "semar.yaml"), []byte("environments: [broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"smoke", "http://127.0.0.1:1", "--dir", badDir}, &stdout, &stderr, options{Keychain: keychain.Memory()})
	if code == ExitOK {
		t.Fatal("expected failure for malformed semar.yaml")
	}

	// 2. Missing semar.yaml with --env or --service must fail.
	emptyDir := t.TempDir()
	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), []string{"smoke", "http://127.0.0.1:1", "--env", "staging", "--dir", emptyDir}, &stdout, &stderr, options{Keychain: keychain.Memory()})
	if code == ExitOK {
		t.Fatal("expected failure when --env is passed without semar.yaml")
	}

	// 3. ExitUndecided (2) when Ran == 0 (spec has only write op and --allow-writes is false).
	writeOnlySpec := `openapi: 3.0.3
info:
  title: Write Only
  version: 1.0.0
paths:
  /orders:
    post:
      responses:
        "201":
          description: created
`
	specPath := filepath.Join(emptyDir, "openapi.yaml")
	if err := os.WriteFile(specPath, []byte(writeOnlySpec), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), []string{"smoke", "http://127.0.0.1:1", "--spec", specPath, "--dir", emptyDir}, &stdout, &stderr, options{Keychain: keychain.Memory()})
	if code != ExitUndecided {
		t.Fatalf("expected ExitUndecided (%d), got %d; stdout=%q stderr=%q", ExitUndecided, code, stdout.String(), stderr.String())
	}

	// 4. --header error must not echo raw secret value.
	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), []string{
		"smoke", "http://127.0.0.1:1",
		"--header", "Authorization Bearer SUPER_SECRET_HEADER_LEAK",
		"--dir", emptyDir,
	}, &stdout, &stderr, options{Keychain: keychain.Memory()})
	if code == ExitOK {
		t.Fatal("expected error for malformed --header")
	}
	if strings.Contains(stderr.String(), "SUPER_SECRET_HEADER_LEAK") || strings.Contains(stdout.String(), "SUPER_SECRET_HEADER_LEAK") {
		t.Fatalf("malformed --header echoed secret value: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestSmokeCommandReportsAuthProfileSessionError(t *testing.T) {
	dir := t.TempDir()
	semarDir := filepath.Join(dir, ".semar")
	if err := os.MkdirAll(semarDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: 1
environments:
  dev:
    kind: test
    hosts: ["127.0.0.1:1"]
    methods: [GET]
    effects:
      mode: test_data
    services:
      - name: api
        baseUrl: http://127.0.0.1:1
authProfiles:
  default:
    session: {header: Authorization, value: "Bearer {{secret.TOKEN}}"}
    secrets: {TOKEN: "env:SEMAR_SMOKE_MISSING_TOKEN"}
`
	if err := os.WriteFile(filepath.Join(semarDir, "semar.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"smoke", "--dir", dir, "--spec", filepath.Join(dir, "none.yaml")}, &stdout, &stderr, options{Keychain: keychain.Memory(), LookupEnv: func(string) (string, bool) { return "", false }})
	if code == ExitOK {
		t.Fatal("expected failure")
	}
	if !strings.Contains(stderr.String(), "auth profile") || !strings.Contains(stderr.String(), "SEMAR_SMOKE_MISSING_TOKEN") {
		t.Fatalf("session error was swallowed or unclear: %q", stderr.String())
	}
}
